import { debugLog } from "./debug.js";
import { identity, integer, price, sats, validateFees, validateQuote } from "./math.js";
import { deriveFileInfo, parseManifestPayload, sameManifest, tailBlockId } from "./manifest.js";
import type { Event, Quote, Seller, State } from "./types.js";

function ensureSeller(s: State, id: string, online: boolean): Seller {
  return s.sellers[id] ??= {
    id, online, quote: null, bytesTotal: 0, timeMsTotal: 0,
    measured: false, lastAt: null, blacklisted: false, failureCount: 0,
  };
}

/** 记录一次失败尝试的已传字节与耗时：零字节尝试保持 0 速，与未测速分开。 */
export function recordFailedAttempt(seller: Seller, bytes: number, startedAt: number, at: number) {
  seller.bytesTotal += bytes;
  seller.timeMsTotal += Math.max(1, at - startedAt);
  seller.measured = true; seller.lastAt = at;
}

/** 登记 Seed；每个任务恰好一个，id 等于 seedHash。 */
export function registerSeed(s: State) {
  s.content[s.seedHash] = { id: s.seedHash, kind: "seed" };
}

/**
 * 追加复用块（可重复调用）：不能覆盖购买记录、不能解除未决认领。
 * 已 purchased 的块保持 purchased；已 reused 的块不变。
 */
export function markReused(s: State, reused: string[], blocks: Set<string>) {
  const unique = [...new Set(reused)];
  for (const id of unique) {
    if (!blocks.has(id)) throw new Error("Unknown reused content");
  }
  for (const id of unique) {
    if (Object.values(s.requests).some(r => ["planned", "pending", "unresolved"].includes(r.state) && r.contentIds.includes(id))) {
      throw new Error("Reusing unresolved content");
    }
  }
  for (const id of unique) {
    if (s.completed[id] === "purchased") continue;
    s.completed[id] ??= "reused";
  }
}

/** 已校验的文件信息写入状态：登记唯一块、标记复用块、记录清单。 */
export function applyFileInfo(s: State, derived: ReturnType<typeof deriveFileInfo>, reused: string[] = []) {
  for (const id of derived.blocks) {
    const old = s.content[id];
    if (old) {
      if (old.kind !== "block") throw new Error("Conflicting content identity");
      continue;
    }
    s.content[id] = { id, kind: "block" };
  }
  markReused(s, reused, derived.blocks);
  s.manifest = { blockHashes: [...derived.manifest.blockHashes] };
}

export function validateSeatSessions(sessions: Record<string, string>, config: State["config"]): Record<string, string> {
  if (!sessions || typeof sessions !== "object" || Array.isArray(sessions)
    || Object.keys(sessions).some(index => !/^(0|[1-9][0-9]*)$/.test(index) || Number(index) >= (config.seatsPerSeller || 1))) {
    throw new Error("Invalid seller seats");
  }
  for (const session of Object.values(sessions)) identity(session);
  return { ...sessions };
}

export function validatePriorityBlocks(s: State, ids: unknown): asserts ids is string[] {
  if (!Array.isArray(ids) || ids.some(id => typeof id !== "string" || s.content[id]?.kind !== "block")
      || new Set(ids).size !== ids.length) {
    throw new Error("Invalid priority blocks");
  }
}

export function nextId(s: State, kind: string) { return `${s.seedHash}/${kind}/${++s.sequence}`; }

export function reduce(s: State, e: Event) {
  switch (e.type) {
    case "start": case "resume":
      if (s.intent !== "cancel") {
        s.intent = "run";
        if (e.type === "resume" && s.quoteDiscovery && !s.quoteDiscovery.pendingCommandId) {
          s.quoteDiscovery.requested = false; s.quoteDiscovery.failed = false;
        }
      }
      break;
    case "quote-source":
      if (typeof e.enabled !== "boolean") throw new Error("Missing quote source capability");
      s.quoteDiscovery ??= { enabled: false, armed: false, requested: false, failed: false, pendingCommandId: null };
      s.quoteDiscovery.enabled = e.enabled;
      break;
    case "quotes-requested": case "quotes-request-failed":
      if (s.quoteDiscovery?.pendingCommandId === e.commandId) {
        s.quoteDiscovery.pendingCommandId = null;
        s.quoteDiscovery.failed = e.type === "quotes-request-failed";
        if (s.quoteDiscovery.failed) s.quoteDiscovery.armed = false;
      }
      break;
    case "pause": if (s.intent !== "cancel") s.intent = "pause"; break;
    case "cancel": s.intent = "cancel"; break;
    case "tick": break;
    case "prioritize-blocks":
      validatePriorityBlocks(s, e.blockHashes);
      if (e.blockHashes.length) s.priorityBlocks = [...e.blockHashes];
      else delete s.priorityBlocks;
      break;
    case "limits":
      if (e.maxBlockPrice !== undefined) { sats(e.maxBlockPrice); s.config.maxBlockPrice = e.maxBlockPrice; }
      if (e.baseSeats !== undefined) { integer(e.baseSeats, 1); s.config.baseSeats = e.baseSeats; }
      if (e.floatingSeats !== undefined) { integer(e.floatingSeats, 1); s.config.floatingSeats = e.floatingSeats; }
      break;
    case "slider":
      sats(e.value);
      if (e.slider !== "price") throw new Error("Invalid slider");
      s.price = { mode: "manual", manualValue: e.value }; break;
    case "automatic":
      if (e.slider !== "price") throw new Error("Invalid slider");
      s.price.mode = "auto"; break;
    case "manifest": {
      if (!Array.isArray(e.blockHashes)) throw new Error("Invalid manifest");
      const parsed = parseManifestPayload(s.seedHash, e);
      if (s.manifest) {
        // 清单（含顺序与重复次数）一旦确定不得变更；相同信息重复提供时只允许追加合法复用块。
        if (!sameManifest(s.manifest, parsed.derived.manifest)) throw new Error("Conflicting manifest");
        markReused(s, parsed.reused, parsed.derived.blocks);
        break;
      }
      applyFileInfo(s, parsed.derived, parsed.reused);
      break;
    }
    case "quote": {
      // 旧报价字段在入口忽略并移除，保证成功生成的状态可恢复；新调用方不得再传。
      const { blockBytes: _removed, ...clean } = e.quote as Quote & { blockBytes?: unknown };
      validateQuote(clean);
      const q = clean;
      const seller = ensureSeller(s, q.sellerId, true);
      if (!seller.quote || q.version > seller.quote.version) seller.quote = { ...q };
      break;
    }
    case "seller": {
      identity(e.sellerId);
      const seller = ensureSeller(s, e.sellerId, false);
      seller.online = e.online;
      if (e.seatSessions !== undefined) seller.seatSessions = validateSeatSessions(e.seatSessions, s.config);
      break;
    }
    case "fees": {
      validateFees(e.fees);
      const pool = s.pools[e.poolId];
      if (!pool) throw new Error("Unknown fee contract");
      if (e.fees.version > pool.fees.version) pool.fees = { ...e.fees };
      break;
    }
    case "pool-available": {
      identity(e.poolId); identity(e.sellerId); identity(e.sessionId);
      sats(e.amount); sats(e.committed); validateFees(e.fees);
      if (sats(e.committed) > sats(e.amount)) throw new Error("Corrupt pool commitment");
      const old = s.pools[e.poolId];
      if (old) {
        if (old.sellerId !== e.sellerId || old.sessionId !== e.sessionId || old.amount !== e.amount || old.committed !== e.committed) throw new Error("Conflicting pool observation");
        break;
      }
      ensureSeller(s, e.sellerId, true);
      s.pools[e.poolId] = { id: e.poolId, sellerId: e.sellerId, sessionId: e.sessionId,
        openingFee: "0", fees: { ...e.fees }, amount: e.amount, committed: e.committed,
        blockCapacity: 0, purchasedBlocks: 0, funding: "open", scheduling: "idle",
        openCommandId: "", closeCommandId: null, requestId: null, drainReason: null,
        returned: null, refundAvailable: false, openingObserved: true };
      break;
    }
    case "opening-sent": {
      const p = s.pools[e.poolId];
      if (!p || p.openCommandId !== e.commandId) throw new Error("Uncorrelated opening");
      break;
    }
    case "opened": {
      const p = s.pools[e.poolId];
      if (!p || p.openCommandId !== e.commandId) throw new Error("Uncorrelated opening");
      if (p.openingObserved) break;
      if (!["opening", "problem"].includes(p.funding)) break;
      const openingFee = e.actualOpeningFee ?? p.openingFee;
      s.spent = String(sats(s.spent) + sats(openingFee));
      p.openingFee = openingFee;
      p.openingObserved = true;
      // 晚到的可信事实照常记录；problem 池不因此回到调度。
      if (p.funding === "opening") p.funding = "open";
      break;
    }
    case "open-failed": {
      const p = s.pools[e.poolId];
      if (!p || p.openCommandId !== e.commandId) throw new Error("Uncorrelated failure");
      if (p.openingObserved || !["opening", "problem"].includes(p.funding)) break;
      p.funding = e.released ? "failed" : "problem";
      if (e.insufficientFunds) s.failure ??= {code: "insufficient-funds", sellerId: p.sellerId, required: String(sats(p.amount) + sats(p.openingFee))};
      const work = p.requestId ? s.requests[p.requestId] : undefined;
      // 开池未知没有发出内容授权，计划工作可以解除，资金责任仍保留。
      if (work?.state === "planned") { work.state = "rejected"; p.requestId = null; }
      p.scheduling = "retired"; break;
    }
    case "unknown": {
      const p = s.pools[e.poolId];
      if (!p) throw new Error("Unknown pool result");
      const request = Object.values(s.requests).find(r => r.poolId === p.id && r.commandId === e.commandId);
      if (request && ["settled", "rejected"].includes(request.state) && e.commandId !== p.openCommandId) break;
      if (e.commandId === p.openCommandId && p.openingObserved) break;
      if (![p.openCommandId, p.closeCommandId, request?.commandId].includes(e.commandId)) throw new Error("Uncorrelated unknown result");
      if (["closed", "failed", "problem"].includes(p.funding)) break;
      // 结果未知就是错误：池移出调度进问题池，等事后清理，不自动查链、不自动重试。
      debugLog("reduce.unknown.before", () => ({
        poolId: p.id, commandId: e.commandId, funding: p.funding,
        requestId: p.requestId,
        request: request ? { id: request.id, state: request.state, commandId: request.commandId } : undefined,
      }));
      if (request?.state === "planned") { request.state = "rejected"; p.requestId = null; }
      else if (request) request.state = "unresolved";
      p.funding = "problem"; p.scheduling = "retired";
      debugLog("reduce.unknown.after", () => ({
        poolId: p.id, commandId: e.commandId, funding: p.funding,
        requestId: p.requestId,
        request: request ? { id: request.id, state: request.state, commandId: request.commandId } : undefined,
      }));
      break;
    }
    case "progress": {
      identity(e.requestId);
      const r = s.requests[e.requestId];
      if (!r || r.state !== "pending") break;
      integer(e.bytes);
      if (e.bytes > r.transferredBytes) { r.transferredBytes = e.bytes; r.lastProgressAt = s.now; }
      break;
    }
    case "delivery": {
      identity(e.requestId);
      const r = s.requests[e.requestId];
      if (!r) throw new Error("Unknown delivery request");
      if (r.state === "settled") break;
      if (!["pending", "unresolved"].includes(r.state)) throw new Error("Delivery without outstanding purchase authorization");
      const p = r.poolId === null ? undefined : s.pools[r.poolId];
      if (p && ["closed", "failed"].includes(p.funding)) throw new Error("Delivery after pool settlement");
      integer(e.startedAt); integer(e.endedAt, e.startedAt + 1);
      if (e.endedAt > s.now) throw new Error("Future delivery");
      if (new Set(e.accepted).size !== e.accepted.length || e.accepted.some(id => !r.contentIds.includes(id))) throw new Error("Invalid accepted content");
      integer(e.acceptedBlockBytes, 0);
      const acceptedBlocks = e.accepted.filter(id => s.content[id].kind === "block");
      // acceptedBlockBytes 仅统计本次 accepted 中已通过 Hash 验收的正文块实际字节，
      // 不含 Seed，不按重复位置倍增。协议正文载荷非空（BitFSProtocol content），
      // 宿主已验正文时合计必为正；无正文时必须为零。
      if (acceptedBlocks.length === 0 ? e.acceptedBlockBytes !== 0 : e.acceptedBlockBytes <= 0) throw new Error("Invalid accepted bytes");
      const expected = e.accepted.reduce((n, id) => n + sats(r.prices[id]), 0n);
      if (sats(e.paid) !== expected) throw new Error("Payment differs from authorization");
      if (p) {
        if (sats(p.committed) + expected > sats(p.amount)) throw new Error("Pool overspend");
        p.committed = String(sats(p.committed) + expected);
        p.purchasedBlocks += acceptedBlocks.length;
      }
      s.spent = String(sats(s.spent) + expected);
      // A paid prefix releases only those IDs. Carry the rest forward on the
      // same pool (or the same pool-less session) and frozen quote, without
      // asking the planner to select work.
      const continuing = acceptedBlocks.length > 0 && e.accepted.length < r.contentIds.length
        && e.accepted.every((id, i) => id === r.contentIds[i]) && r.state === "pending"
        && (!p || (p.funding === "open" && p.scheduling === "serving")) && s.intent === "run" && !s.failure;
      r.state = "settled";
      if (p) p.requestId = null;
      if (continuing) {
        const contentIds = r.contentIds.slice(e.accepted.length);
        const id = nextId(s, "request");
        const prices = Object.fromEntries(contentIds.map(key => [key, r.prices[key]]));
        s.requests[id] = { id, commandId: "", poolId: p?.id ?? null,
          ...(p ? {} : { sessionId: r.sessionId, seatIndex: r.seatIndex }),
          quote: r.quote, contentIds, prices,
          startedAt: s.now, lastProgressAt: s.now, transferredBytes: 0, state: "planned" };
        if (p) p.requestId = id;
      }
      for (const id of e.accepted) s.completed[id] = "purchased";
      if (p && e.accepted.includes(s.seedHash)) p.seedPurchased = true;
      const seller = s.sellers[p ? p.sellerId : r.quote.sellerId];
      if (!e.accepted.length) {
        // 确定失败：验收为空（坏块 / 内容校验失败）→ 本任务立即拉黑该卖家。
        seller.blacklisted = true; seller.failureCount++;
        recordFailedAttempt(seller, 0, e.startedAt, e.endedAt);
      } else if (acceptedBlocks.length > 0) {
        // 累计口径：只统计已验收交付的正文块实际字节与墙钟耗时。
        seller.bytesTotal += e.acceptedBlockBytes;
        seller.timeMsTotal += e.endedAt - e.startedAt;
        seller.measured = true; seller.lastAt = e.endedAt;
      }
      if (p && p.funding === "open" && p.scheduling !== "draining" && p.scheduling !== "retired") p.scheduling = "serving";
      break;
    }
    case "request-rejected": {
      const r = s.requests[e.requestId];
      if (!r || !["pending", "unresolved"].includes(r.state)) break;
      const p = r.poolId === null ? undefined : s.pools[r.poolId];
      if (r.poolId !== null && !e.safeToRetry) {
        // 不可安全重试不是“卖家有错”的证据，更不能释放已发授权。
        r.state = "unresolved";
        if (p) { p.funding = "problem"; p.scheduling = "retired"; }
      } else {
        r.state = "rejected";
        if (p) p.requestId = null;
        if (p && p.scheduling !== "retired") { p.scheduling = "draining"; p.drainReason = "request-rejected"; }
      }
      break;
    }
    case "closed": {
      const p = s.pools[e.poolId];
      if (!p || p.closeCommandId !== e.commandId || p.requestId) throw new Error("Uncorrelated or unsafe close");
      if (p.funding === "closed") break;
      if (sats(e.returned) + sats(e.spent) + sats(p.committed) !== sats(p.amount)) throw new Error("Close money mismatch");
      p.funding = "closed"; p.scheduling = "retired"; p.returned = e.returned;
      s.spent = String(sats(s.spent) + sats(e.spent)); break;
    }
    case "refund-available": {
      const p = s.pools[e.poolId];
      if (!p || p.funding !== "closed") throw new Error("Refund before close observation");
      p.refundAvailable = true; break;
    }
    default: throw new Error("Unknown scheduler event");
  }
}

export function assertRequestPrices(s: State) {
  const tail = tailBlockId(s.manifest);
  for (const r of Object.values(s.requests)) {
    for (const id of r.contentIds) {
      const item = s.content[id];
      if (sats(r.prices[id]) !== price(r.quote, item, item.kind === "block" && id === tail)) throw new Error("Corrupt request prices");
    }
  }
}

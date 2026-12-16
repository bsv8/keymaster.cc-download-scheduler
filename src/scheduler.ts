import { debugEnabled, debugLog } from "./debug.js";
import { availableContent, hasArchive, pendingContent, recommendations, seatCap, sellerSpeed, unmeasuredCap, validQuotes, view } from "./recommend.js";
import { identity, integer, price, reserve, sats, validateFees, validateQuote } from "./math.js";
import { nextId, applyFileInfo, assertRequestPrices, recordFailedAttempt, reduce, registerSeed, validatePriorityBlocks, validateSeatSessions } from "./reducer.js";
import { deriveFileInfo, parseResume, tailBlockId, type DerivedFileInfo } from "./manifest.js";
import type { Command, Config, Content, CreateTaskInput, Event, Pool, Quote, Result, State } from "./types.js";

function clone<T>(value: T): T { return JSON.parse(JSON.stringify(value)) as T; }
function validateConfig(c: Config) {
  if (integer(c.seatsPerSeller ?? 0) > 16) throw new Error("Invalid seats per seller");
  sats(c.maxBlockPrice);
  for (const value of [c.baseSeats, c.floatingSeats, c.poolBlocks, c.requestTimeoutMs]) integer(value, 1);
}
/** 校验恢复快照的 manifest 字段；非法一律拒绝。 */
function validateRestoredManifest(s: State): DerivedFileInfo | null {
  if (!("manifest" in s)) throw new Error("Unsupported task snapshot");
  if (s.manifest === null) return null;
  if (typeof s.manifest !== "object" || Array.isArray(s.manifest)) throw new Error("Unsupported task snapshot");
  const extra = Object.keys(s.manifest).filter(key => !["blockHashes"].includes(key));
  if (extra.length) throw new Error("Unsupported task snapshot");
  try {
    return deriveFileInfo(s.seedHash, s.manifest.blockHashes);
  } catch {
    throw new Error("Unsupported task snapshot");
  }
}

/** 恢复校验：恰好一个 Seed 且 id 等于 seedHash；块集合与清单去重集合完全一致。 */
function validateRestoredContent(s: State, derived: DerivedFileInfo | null) {
  const entries = Object.values(s.content);
  const seeds = entries.filter(item => item.kind === "seed");
  if (seeds.length !== 1 || seeds[0]!.id !== s.seedHash) throw new Error("Unsupported task snapshot");
  if ("bytes" in (seeds[0] as object)) throw new Error("Unsupported task snapshot");
  const blocks = new Set<string>();
  for (const item of entries) {
    if (item.kind === "seed") continue;
    if (item.kind !== "block") throw new Error("Unsupported task snapshot");
    if ("bytes" in (item as object)) throw new Error("Unsupported task snapshot");
    blocks.add(item.id);
  }
  if (!derived) {
    if (blocks.size !== 0) throw new Error("Unsupported task snapshot");
    return;
  }
  if (blocks.size !== derived.blocks.size) throw new Error("Content key mismatch");
  for (const id of derived.blocks) {
    if (!blocks.has(id)) throw new Error("Content key mismatch");
  }
}

export interface DownloadScheduler {
  /** 冻结的构造配置副本；任务创建时再深拷贝进快照。 */
  readonly config: Readonly<Config>;
  createTask(input: CreateTaskInput): State;
}

/**
 * 创建下载调度器实例；构造即校验配置。一个实例一份配置，同一实例可创建多个任务；
 * 席位仍按任务分别计算。不引入网络、定时器、持久化或自动执行。
 */
export function createDownloadScheduler(config: Config): DownloadScheduler {
  validateConfig(config);
  const defaults = clone(config);
  if (defaults.seatsPerSeller === 0) delete defaults.seatsPerSeller;
  Object.freeze(defaults);
  return {
    config: defaults,
    createTask(input: CreateTaskInput): State {
      if (input === null || typeof input !== "object") throw new Error("Invalid task input");
      if ("taskId" in (input as CreateTaskInput & { taskId?: unknown })) throw new Error("Invalid task input");
      identity(input.seedHash);
      const parsed = parseResume(input.seedHash, input.resume);
      const state: State = {
        version: 1, seedHash: input.seedHash, revision: 0, sequence: 0, now: 0,
        config: clone(defaults), intent: "ready", failure: null, price: { mode: "auto", manualValue: null }, seats: [],
        manifest: null, content: {}, completed: {}, sellers: {}, pools: {}, requests: {},
        spent: "0", seenEvents: {},
      };
      registerSeed(state);
      if (parsed) {
        applyFileInfo(state, parsed.derived, parsed.reused);
        // 提供 resume 即声明本地 Seed 已验证：内核跳过购买。
        state.completed[state.seedHash] = "reused";
      }
      return state;
    },
  };
}

/** 显式恢复快照；重放输入不会重新发出已经持久化的执行意图。 */
export function restoreTask(snapshot: State): State {
  if (!debugEnabled()) return restoreTaskKernel(snapshot);
  debugLog("restore.start", () => ({ snapshot }));
  try {
    const state = restoreTaskKernel(snapshot);
    debugLog("restore.finish", () => ({ state }));
    return state;
  } catch (error) {
    debugLog("restore.rejected", () => ({
      snapshot,
      reason: error instanceof Error ? error.message : String(error),
      requests: Object.values(snapshot.requests ?? {}).map(request => ({
        id: request.id, poolId: request.poolId, state: request.state,
        poolRequestId: request.poolId === null ? undefined : snapshot.pools?.[request.poolId]?.requestId,
      })),
    }));
    throw error;
  }
}
function restoreTaskKernel(snapshot: State): State {
  const s = clone(snapshot);
  // 单一格式：旧格式/附带废弃字段一律拒绝，不做静默剥离或迁移。
  // 下载对象身份只看 seedHash；旧 taskId 字段一律拒绝。
  if (
    "wallet" in (s as State & { wallet?: unknown })
    || "taskId" in (s as State & { taskId?: unknown })
    || Object.values(s.pools ?? {}).some(pool => "walletRevisionAtIntent" in (pool as Pool & { walletRevisionAtIntent?: unknown })
      || "taskId" in (pool as Pool & { taskId?: unknown }))
    || (s.failure && "available" in s.failure)
    || "manifestKnown" in (s as State & { manifestKnown?: unknown })
  ) throw new Error("Unsupported task snapshot");
  if (s.version !== 1 || !s.seedHash) throw new Error("Unsupported task snapshot");
  validateConfig(s.config);
  if (s.config.seatsPerSeller === 0) delete s.config.seatsPerSeller;
  integer(s.now); integer(s.revision); integer(s.sequence);
  s.failure ??= null;
  if (s.quoteDiscovery) {
    for (const key of ["enabled", "armed", "requested", "failed"] as const) {
      if (typeof s.quoteDiscovery[key] !== "boolean") throw new Error("Invalid quote discovery state");
    }
    if (s.quoteDiscovery.pendingCommandId !== null) identity(s.quoteDiscovery.pendingCommandId);
  }
  identity(s.seedHash);
  const derivedManifest = validateRestoredManifest(s);
  if (s.priorityBlocks !== undefined) {
    validatePriorityBlocks(s, s.priorityBlocks);
    if (!s.priorityBlocks.length) delete s.priorityBlocks;
  }
  if (!["ready", "run", "pause", "cancel"].includes(s.intent)) throw new Error("Invalid snapshot intent");
  sats(s.spent);
  if (s.failure !== null) {
    if (s.failure.code !== "insufficient-funds" || !s.sellers[s.failure.sellerId]) throw new Error("Invalid task failure");
    sats(s.failure.required);
  }
  if (!s.price || !["auto", "manual"].includes(s.price.mode)) throw new Error("Invalid snapshot slider");
  if (s.price.manualValue !== null) sats(s.price.manualValue);
  if (s.price.mode === "manual" && s.price.manualValue === null) throw new Error("Missing manual target");
  if (!Array.isArray(s.seats)) throw new Error("Invalid snapshot seats");
  for (const id of s.seats) { identity(id); if (!s.sellers[seatSeller(s, id)]) throw new Error("Unknown seat seller"); }
  for (const [key, c] of Object.entries(s.content)) if (key !== c.id) throw new Error("Content key mismatch");
  validateRestoredContent(s, derivedManifest);
  for (const id of Object.keys(s.completed)) if (!s.content[id]) throw new Error("Unknown completed content");
  for (const [id, seller] of Object.entries(s.sellers)) {
    identity(id);
    if (id !== seller.id) throw new Error("Seller key mismatch");
    if (seller.quote) {
      // 旧报价字段在恢复时同样忽略并移除；旧快照经 manifest 判 Unsupported。
      if ("blockBytes" in (seller.quote as object)) delete (seller.quote as unknown as Record<string, unknown>).blockBytes;
      validateQuote(seller.quote); if (seller.quote.sellerId !== id) throw new Error("Quote seller mismatch");
    }
    if (seller.seatSessions !== undefined) seller.seatSessions = validateSeatSessions(seller.seatSessions, s.config);
    seller.blacklisted ??= false;
    if (typeof seller.blacklisted !== "boolean") throw new Error("Invalid blacklist flag");
    if (seller.failureCount !== undefined) integer(seller.failureCount, 0);
    seller.failureCount ??= 0;
    seller.bytesTotal ??= 0; seller.timeMsTotal ??= 0;
    integer(seller.bytesTotal, 0); integer(seller.timeMsTotal, 0);
    seller.measured ??= false;
    if (typeof seller.measured !== "boolean") throw new Error("Invalid measured flag");
    if (seller.measured && seller.timeMsTotal <= 0) throw new Error("Measured seller without recorded time");
    if (seller.lastAt === undefined) seller.lastAt = null;
    if (seller.lastAt !== null) integer(seller.lastAt, 0);
  }
  for (const p of Object.values(s.pools)) {
    if (p.quote) {
      if ("blockBytes" in (p.quote as object)) delete (p.quote as unknown as Record<string, unknown>).blockBytes;
      validateQuote(p.quote);
    }
    p.openingFee ??= p.quote?.fees.opening ?? "0";
    sats(p.openingFee); validateFees(p.fees);
    if (integer(p.seatIndex ?? 0) >= (s.config.seatsPerSeller || 1)) throw new Error("Invalid pool seat");
    if (!s.sellers[p.sellerId] || (p.quote && p.quote.sellerId !== p.sellerId)) throw new Error("Missing pool seller");
    if (!["opening", "open", "closing", "closed", "failed", "problem"].includes(p.funding)) throw new Error("Invalid funding state");
    integer(p.blockCapacity); integer(p.purchasedBlocks);
    // 累计购买量不限制池寿命；每次派发按金额和实际费用重新判断。
    sats(p.amount); sats(p.committed);
    if (sats(p.committed) > sats(p.amount)) throw new Error("Corrupt pool commitment");
    if (p.requestId && !s.requests[p.requestId]) throw new Error("Missing unresolved request");
  }
  const claims = new Set<string>();
  for (const r of Object.values(s.requests)) {
    if ((r.poolId !== null && !s.pools[r.poolId]) || r.contentIds.some(id => !s.content[id])) throw new Error("Orphan request");
    if (new Set(r.contentIds).size !== r.contentIds.length) throw new Error("Duplicate request content");
    if (!r.quote) {
      if (r.poolId === null) throw new Error("Missing purchase quote evidence");
      const original = s.pools[r.poolId].quote;
      if (!original) throw new Error("Missing purchase quote evidence");
      r.quote = clone(original);
    }
    if ("blockBytes" in (r.quote as object)) delete (r.quote as unknown as Record<string, unknown>).blockBytes;
    validateQuote(r.quote);
    if (["planned", "pending", "unresolved"].includes(r.state)) {
      if (r.poolId !== null && s.pools[r.poolId].requestId !== r.id) throw new Error("Request ownership mismatch");
      for (const id of r.contentIds) { if (claims.has(id) || s.completed[id]) throw new Error("Duplicate outstanding content"); claims.add(id); }
    }
  }
  assertRequestPrices(s);
  return s;
}


function base(s: State, reason: string) {
  return { commandId: nextId(s, "command"), seedHash: s.seedHash, revision: s.revision, reason };
}
/** 任务调度内的存活池：已关闭、已失败和问题池都不再参与。 */
function live(p: Pool) { return !["closed", "failed", "problem"].includes(p.funding); }
function active(p: Pool) { return p.scheduling !== "draining" && p.scheduling !== "retired"; }
function drain(s: State, p: Pool, commands: Command[], reason: string) {
  if (p.scheduling === "draining" || p.scheduling === "retired") return;
  p.scheduling = "draining"; p.drainReason = reason;
  commands.push({ ...base(s, reason), type: "drain", poolId: p.id });
}
/** 确定性伪随机：同一状态与候选集合在重放中必然选中同一卖家。 */function pickRandom(s: State, ids: string[]): string {
  const sorted = [...ids].sort();
  let h = 2166136261;
  const seed = `${s.seedHash}|${s.sequence}|${sorted.join(",")}`;
  for (let i = 0; i < seed.length; i++) { h ^= seed.charCodeAt(i); h = Math.imul(h, 16777619) >>> 0; }
  return sorted[h % sorted.length];
}

function seatKey(s: State, sellerId: string, index: number): string {
  return (s.config.seatsPerSeller || 1) === 1 ? sellerId : `${index}:${sellerId}`;
}

function seatSeller(s: State, id: string): string {
  return (s.config.seatsPerSeller || 1) === 1 ? id : id.slice(id.indexOf(":") + 1);
}

function poolSeat(s: State, p: Pool): string {
  return seatKey(s, p.sellerId, p.seatIndex ?? 0);
}

function requestSeat(s: State, r: State["requests"][string]): string {
  return r.poolId === null ? seatKey(s, r.quote.sellerId, r.seatIndex ?? 0) : poolSeat(s, s.pools[r.poolId]);
}

function hasInFlight(s: State, id: string): boolean {
  if (Object.values(s.pools).some(p => {
    const r = p.requestId ? s.requests[p.requestId] : undefined;
    return poolSeat(s, p) === id && !!r && (r.state === "pending" || r.state === "unresolved");
  })) return true;
  // 无池（零额）请求同样占用席位在途名额，按其会话+席位归属判定。
  return Object.values(s.requests).some(r => r.poolId === null
    && (r.state === "pending" || r.state === "unresolved")
    && seatKey(s, r.quote.sellerId, r.seatIndex ?? 0) === id);
}

function seatMeasured(s: State, id: string) { return hasArchive(s, seatSeller(s, id)); }
function seatSpeed(s: State, id: string) { return sellerSpeed(s, seatSeller(s, id)) ?? 0; }
function speedFirst(s: State) {
  return (a: string, b: string) => seatSpeed(s, b) - seatSpeed(s, a) || a.localeCompare(b);
}

function bestSeatFirst(s: State) {
  return (a: string, b: string) =>
    Number(hasInFlight(s, b)) - Number(hasInFlight(s, a))
    || Number(seatMeasured(s, b)) - Number(seatMeasured(s, a))
    || speedFirst(s)(a, b);
}

function reviewSeat(s: State, id: string, desired: Set<string>, qualified: string[]) {
  if (!desired.has(id) || !seatMeasured(s, id) || hasInFlight(s, id)) return;
  const ranked = [...desired].filter(seat => seatMeasured(s, seat)).sort(speedFirst(s));
  if (ranked.indexOf(id) + 1 <= s.config.baseSeats) return;
  const idle = qualified.filter(seat => !desired.has(seat));
  const [faster] = idle.filter(seat => seatMeasured(s, seat)).sort(speedFirst(s));
  if (faster && seatSpeed(s, faster) > seatSpeed(s, id)) {
    desired.delete(id); desired.add(faster);
    return;
  }
  const unmeasuredIdle = idle.filter(seat => !seatMeasured(s, seat));
  if (unmeasuredIdle.length && [...desired].filter(seat => !seatMeasured(s, seat)).length < s.config.floatingSeats) {
    desired.delete(id); desired.add(pickRandom(s, unmeasuredIdle));
  }
}

function contentCost(s: State, q: Quote, items: Content[]): bigint {
  const tail = tailBlockId(s.manifest);
  return items.reduce((n, item) => n + price(q, item, item.kind === "block" && item.id === tail), 0n);
}

/** 一份工作从准备资金起排他占用内容；池可用后发出同一份工作。
 * 零额批次 p 为 null：直接派发，poolId 为 null，不触达任何池状态。 */
function dispatch(s: State, p: Pool | null, r: State["requests"][string], commands: Command[]) {
  r.state = "pending"; r.startedAt = s.now; r.lastProgressAt = s.now;
  const command: Command = { ...base(s, s.content[r.contentIds[0]].kind === "seed" ? "seed-first" : "download"),
    type: "download", poolId: p?.id ?? null, seatIndex: p?.seatIndex ?? r.seatIndex ?? 0, requestId: r.id, quote: clone(r.quote), contentIds: [...r.contentIds], prices: { ...r.prices },
    maxPayment: String(Object.values(r.prices).reduce((n, v) => n + sats(v), 0n)),
    priceLimit: String(recommendations(s).effective), feeVersion: p?.fees.version ?? r.quote.fees.version };
  r.commandId = command.commandId;
  if (p) { p.requestId = r.id; p.scheduling = "serving"; }
  commands.push(command);
}

// Restore may receive a JSON object written with a different key order.
function inCreationOrder<T extends { id: string }>(items: Record<string, T>): T[] {
  const sequence = (id: string) => {
    const slash = id.lastIndexOf("/");
    const suffix = id.slice(slash + 1);
    if (slash < 0 || !/^[+-]?\d+$/.test(suffix)) return 0n;
    const value = BigInt(suffix);
    return BigInt.asIntN(64, value) === value ? value : 0n;
  };
  return Object.values(items).sort((a, b) => {
    const first = sequence(a.id), second = sequence(b.id);
    return first < second ? -1 : first > second ? 1 : a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
  });
}

function plan(s: State, reviewedSeller?: string, rejectedId?: string): Command[] {
  const commands: Command[] = [];
  const pools = inCreationOrder(s.pools);
  const requests = inCreationOrder(s.requests);
  // 本轮暂不再选刚失败的席位，下一次外部事件仍按原策略评估。
  const failedSeats = new Set<string>();
  for (const r of requests) {
    if (r.id === rejectedId && r.state === "rejected") failedSeats.add(requestSeat(s, r));
    if (r.state !== "pending" || s.now < r.lastProgressAt + s.config.requestTimeoutMs) continue;
    const p = r.poolId === null ? undefined : s.pools[r.poolId];
    // 超时不能证明已发授权的责任消失。留作未决，不能重买原内容。
    if (!p) failedSeats.add(requestSeat(s, r));
    r.state = r.poolId === null ? "rejected" : "unresolved";
    recordFailedAttempt(s.sellers[p ? p.sellerId : r.quote.sellerId], r.transferredBytes, r.startedAt, s.now);
    if (p) {
      drain(s, p, commands, "request-timeout");
      p.funding = "problem"; p.scheduling = "retired";
    }
  }
  const rec = recommendations(s);
  if (s.quoteDiscovery && validQuotes(s).length) {
    s.quoteDiscovery.armed = true; s.quoteDiscovery.failed = false;
  }
  const complete = s.manifest !== null && pendingContent(s).length === 0;
  const enabled = s.intent === "run" && !s.failure && !complete;
  const awaitingManifest = s.manifest === null && pendingContent(s).length === 0;
  const seedPoolId = pools.find(p => p.seedPurchased)?.id
    ?? (s.completed[s.seedHash] === "purchased" ? (requests
      .filter(r => r.state === "settled" && r.contentIds.includes(s.seedHash))
      .sort((a, b) => b.startedAt - a.startedAt || (b.id < a.id ? -1 : b.id > a.id ? 1 : 0))[0]?.poolId ?? undefined) : undefined);
  const awaitingSeedClose = seedPoolId !== undefined && s.pools[seedPoolId]?.funding !== "closed";
  const qualified = enabled ? rec.quotes : [];
  const seats = new Map(qualified.flatMap(quote => (
    s.sellers[quote.sellerId].seatSessions
      ? Object.entries(s.sellers[quote.sellerId].seatSessions!).map(([index, sessionId]) => ({ index: Number(index), sessionId }))
      : Array.from({ length: s.config.seatsPerSeller || 1 }, (_, index) => ({ index, sessionId: quote.sessionId }))
  ).filter(seat => !failedSeats.has(seatKey(s, quote.sellerId, seat.index))).map(seat => [seatKey(s, quote.sellerId, seat.index), { quote, ...seat }] as const)));
  const ids = [...seats.keys()];
  const desired = new Set(s.seats.filter(id => awaitingManifest || seats.has(id)));
  const trimmed = new Set<string>();
  let unmeasured = 0, kept = 0;
  for (const id of [...desired].sort(bestSeatFirst(s))) {
    const measured = seatMeasured(s, id);
    if (kept >= seatCap(s) || (!measured && unmeasured >= unmeasuredCap(s))) {
      desired.delete(id); trimmed.add(id);
    } else { kept++; if (!measured) unmeasured++; }
  }
  if (enabled && reviewedSeller) reviewSeat(s, reviewedSeller, desired, ids);
  if (enabled && !awaitingManifest) {
    const idle = ids.filter(id => !desired.has(id) && !trimmed.has(id));
    const measured = idle.filter(id => seatMeasured(s, id)).sort(speedFirst(s));
    for (const id of measured) { if (desired.size >= seatCap(s)) break; desired.add(id); }
    const newcomers = idle.filter(id => !seatMeasured(s, id));
    unmeasured = [...desired].filter(id => !seatMeasured(s, id)).length;
    while (desired.size < seatCap(s) && unmeasured < unmeasuredCap(s) && newcomers.length) {
      const id = pickRandom(s, newcomers); newcomers.splice(newcomers.indexOf(id), 1);
      desired.add(id); unmeasured++;
    }
  }
  s.seats = [...desired];

  // 取消尚未形成购买授权的工作；pending/unresolved 责任不能因此解除。
  for (const p of pools.filter(live)) {
    const exit = p.id === seedPoolId ? "seed-complete" : !enabled ? (s.failure?.code ?? (complete ? "content-complete" : s.intent))
      : !awaitingManifest && !desired.has(poolSeat(s, p)) ? "strategy-change" : undefined;
    if (!exit || (s.intent === "ready" && !s.failure && !complete)) continue;
    const r = p.requestId ? s.requests[p.requestId] : undefined;
    if (r?.state === "planned" && (!s.failure || s.intent !== "run" || complete)) { r.state = "rejected"; p.requestId = null; }
    drain(s, p, commands, exit);
  }

  // 无池计划工作（部分交付续批）继续派发：席位仍被期望且报价未过期时直接发出；
  // 退出/终态条件下取消尚未形成购买授权的计划工作（pending/unresolved 责任保留）。
  if (!awaitingSeedClose) for (const r of requests) {
    if (r.state !== "planned" || r.poolId !== null) continue;
    const seatId = seatKey(s, r.quote.sellerId, r.seatIndex ?? 0);
    if (!enabled) {
      if (!s.failure || s.intent !== "run" || complete) r.state = "rejected";
      continue;
    }
    if (s.failure || r.quote.expiresAt <= s.now || (!awaitingManifest && !desired.has(seatId))) { r.state = "rejected"; continue; }
    dispatch(s, null, r, commands);
  }

  // 已分配且已持久化的工作继续；终态错误仅阻止新分配，不能随回调顺序撤销它。
  if (s.intent === "run" && !complete) for (const p of pools) {
    const r = p.requestId ? s.requests[p.requestId] : undefined;
    if (p.funding !== "open" || r?.state !== "planned") continue;
    const items = r.contentIds.map(id => s.content[id]);
    if (sats(r.quote.blockPrice) > rec.effective || r.quote.expiresAt <= s.now
      || contentCost(s, r.quote, items) + reserve(p.fees, items.length) > sats(p.amount) - sats(p.committed)) {
      r.state = "rejected"; p.requestId = null;
      drain(s, p, commands, "work-invalidated");
    } else dispatch(s, p, r, commands);
  }

  const claimed = new Set(requests
    .filter(r => ["planned", "pending", "unresolved"].includes(r.state)).flatMap(r => r.contentIds));
  const measuredOrder = [...desired].filter(id => seatMeasured(s, id)).sort(speedFirst(s));
  const randomOrder: string[] = [];
  const remaining = [...desired].filter(id => !seatMeasured(s, id));
  while (remaining.length) { const id = pickRandom(s, remaining); remaining.splice(remaining.indexOf(id), 1); randomOrder.push(id); }
  const priority = new Map(s.priorityBlocks?.map((id, index) => [id, index]));

  if (enabled && !awaitingManifest && !awaitingSeedClose) for (const id of [...measuredOrder, ...randomOrder]) {
    if (s.failure) break;
    let p = pools.find(p => poolSeat(s, p) === id && live(p) && active(p));
    const old = p?.requestId ? s.requests[p.requestId] : undefined;
    if (old) continue;
    if (hasInFlight(s, id)) continue;
    const seat = seats.get(id);
    if (!seat) continue;
    const q = seat.quote;
    let items = availableContent(s, q).filter(item => !claimed.has(item.id));
    if (priority.size) {
      items.sort((a, b) => (priority.get(a.id) ?? priority.size) - (priority.get(b.id) ?? priority.size));
    }
    items = items.slice(0, items[0]?.kind === "seed" ? 1 : s.config.poolBlocks);
    if (!items.length) continue;
    // 一份池计划可跨多个 Kind 5。批次金额从零变为正额或反向变化时，
    // 后续内容留给下一次分配，不能沿用前批的付款责任。
    const firstZero = contentCost(s, q, items.slice(0, q.maxBlocks)) === 0n;
    for (let i = q.maxBlocks; i < items.length; i += q.maxBlocks) {
      if ((contentCost(s, q, items.slice(i, i + q.maxBlocks)) === 0n) !== firstZero) {
        items = items.slice(0, i);
        break;
      }
    }
    // 本批金额（含混合报价下仅 Seed 免费等组合）为零时直接派发，不要求池已开、
    // 不推进任何池状态；金额大于零才走既有开池/复用池路径。
    {
      const tailForAmount = tailBlockId(s.manifest);
      const batchPrices = Object.fromEntries(items.map(item => [item.id, String(price(q, item, item.kind === "block" && item.id === tailForAmount))]));
      const batchAmount = Object.values(batchPrices).reduce((n, v) => n + sats(v), 0n);
      if (batchAmount === 0n) {
        const requestId = nextId(s, "request");
        const work: State["requests"][string] = { id: requestId, commandId: "", poolId: null,
          sessionId: seat.sessionId, seatIndex: seat.index, quote: clone(q), contentIds: items.map(item => item.id), prices: batchPrices,
          startedAt: s.now, lastProgressAt: s.now, transferredBytes: 0, state: "planned" };
        s.requests[requestId] = work;
        for (const item of items) claimed.add(item.id);
        dispatch(s, null, work, commands);
        continue;
      }
    }
    if (p && p.funding !== "open") continue;
    if (p) {
      const affordable = [...items];
      while (affordable.length && contentCost(s, q, affordable) + reserve(p.fees, affordable.length) > sats(p.amount) - sats(p.committed)) affordable.pop();
      if (affordable.length) items = affordable;
      else {
        drain(s, p, commands, "pool-exhausted");
        if (s.config.seatsPerSeller) continue;
        p = undefined;
      }
    }
    // New funding is demand-driven. Only the wallet manager can reject it
    // for insufficient funds; never shrink work to consume the remaining balance.
    if (!p && s.config.seatsPerSeller
      && pools.some(pool => poolSeat(s, pool) === id && live(pool))) continue;
    const requestId = nextId(s, "request");
    const poolId = p?.id ?? nextId(s, "pool");
    const tail = tailBlockId(s.manifest);
    const prices = Object.fromEntries(items.map(item => [item.id, String(price(q, item, item.kind === "block" && item.id === tail))]));
    const work: State["requests"][string] = { id: requestId, commandId: "", poolId,
      quote: clone(q), contentIds: items.map(item => item.id), prices,
      startedAt: s.now, lastProgressAt: s.now, transferredBytes: 0, state: "planned" };
    s.requests[requestId] = work;
    for (const item of items) claimed.add(item.id);
    if (p) { dispatch(s, p, work, commands); continue; }
    const budget = contentCost(s, q, items), reserved = reserve(q.fees, items.length);
    const count = items.filter(item => item.kind === "block").length;
    const command: Command = { ...base(s, "work-assigned"), type: "open", poolId,
      sellerId: q.sellerId, sessionId: seat.sessionId, quote: clone(q), amount: String(budget + reserved),
      contentBudget: String(budget), reserve: String(reserved), openingFee: q.fees.opening,
      blockCapacity: count, requestId, contentIds: [...work.contentIds] };
    work.commandId = command.commandId;
    s.pools[poolId] = { id: poolId, sellerId: q.sellerId, sessionId: seat.sessionId,
      quote: clone(q), openingFee: q.fees.opening, fees: clone(q.fees), amount: command.amount, committed: "0", blockCapacity: count, purchasedBlocks: 0,
      funding: "opening", scheduling: "idle", openCommandId: command.commandId,
      closeCommandId: null, requestId, drainReason: null, returned: null, refundAvailable: false,
      openingObserved: false, ...(seat.index > 0 ? { seatIndex: seat.index } : {}) };
    commands.push(command);
  }

  const discovery = s.quoteDiscovery;
  if (s.intent === "run" && !s.failure && !complete && !awaitingManifest && !awaitingSeedClose
    && discovery?.enabled && !discovery.pendingCommandId && (!discovery.requested || discovery.armed)
    && !validQuotes(s).length && pendingContent(s).some(item => !claimed.has(item.id))) {
    const command: Command = { ...base(s, "quotes-unavailable"), type: "discover" };
    discovery.pendingCommandId = command.commandId; discovery.requested = true; discovery.armed = false;
    commands.push(command);
  }
  if (s.failure) for (const p of pools.filter(live)) drain(s, p, commands, s.failure.code);
  for (const p of pools) {
    if (p.funding !== "open" || p.requestId || p.scheduling !== "draining") continue;
    const command: Command = { ...base(s, p.drainReason ?? "drain-complete"), type: "close", poolId: p.id, committed: p.committed };
    p.funding = "closing"; p.closeCommandId = command.commandId; commands.push(command);
  }
  return commands;
}

export function nextWakeAt(s: State): number | null {
  const times: number[] = [];
  for (const seller of Object.values(s.sellers)) {
    if (seller.quote && seller.quote.expiresAt > s.now) times.push(seller.quote.expiresAt);
  }
  for (const p of Object.values(s.pools)) {
    if (p.requestId) {
      const r = s.requests[p.requestId];
      if (r.state === "pending") times.push(r.lastProgressAt + s.config.requestTimeoutMs);
    }
  }
  for (const r of Object.values(s.requests)) {
    if (r.poolId === null && r.state === "pending") times.push(r.lastProgressAt + s.config.requestTimeoutMs);
  }
  const future = times.filter(t => t > s.now);
  return future.length ? Math.min(...future) : null;
}

export function step(previous: State, event: Event): Result {
  if (!debugEnabled()) return stepKernel(previous, event);
  debugLog("operation.start", () => ({ operation: "step", input: event, state: previous }));
  try {
    const result = stepKernel(previous, event);
    debugLog("operation.finish", () => ({ operation: "step", result }));
    return result;
  } catch (error) {
    debugLog("operation.rejected", () => ({ operation: "step", reason: error instanceof Error ? error.message : String(error) }));
    throw error;
  }
}
function stepKernel(previous: State, event: Event): Result {
  identity(event.eventId);
  if (event.seedHash !== previous.seedHash || !event.eventId) throw new Error("Wrong task event");
  integer(event.receivedAt); integer(event.occurredAt);
  if (event.occurredAt > event.receivedAt) throw new Error("Event received before occurrence");
  if (previous.seenEvents[event.eventId]) return { state: previous, commands: [], view: view(previous), nextWakeAt: nextWakeAt(previous) };
  if (event.receivedAt < previous.now) throw new Error("Receive clock moved backwards");
  const s = clone(previous);
  s.now = event.receivedAt; s.revision++; s.seenEvents[event.eventId] = true;
  reduce(s, event);
  const reviewedRequest = event.type === "delivery" ? previous.requests[event.requestId] : undefined;
  const reviewedSeat = reviewedRequest && reviewedRequest.state !== "settled"
    ? requestSeat(previous, reviewedRequest) : undefined;
  const commands = plan(s, reviewedSeat, event.type === "request-rejected" ? event.requestId : undefined);
  return { state: s, commands, view: view(s), nextWakeAt: nextWakeAt(s) };
}

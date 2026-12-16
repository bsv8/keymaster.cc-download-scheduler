# keymaster-trade-scheduler

TypeScript 文件采购策略器，唯一源码位于本仓 `src/`；钱包消费本包，不保留内置副本。运行时零依赖，不访问真实时钟、网络、钱包或数据库，不执行签名和广播。Go 唯一实现位于本仓根目录 `scheduler/`，`go.mod` 位于仓库根目录，module `github.com/bsv8/keymaster.cc-download-scheduler`；CLI 消费该模块，不保留内部副本。两语言遵循同一 TS 业务规则，不允许独立演进。

## 构建与使用

Node.js 22、TypeScript 5.9。本仓运行 `pnpm install && pnpm build`，或使用 TypeScript 编译器执行 `tsc -p tsconfig.json`，输出到 `dist/`；消费前先构建，包导出仅指向 `dist/`。本版本 npm 清单为 `keymaster-trade-scheduler@0.5.0`，npm 上传独立执行，是否已公开以 registry 为准。宿主使用已发布的精确版本，不使用本地 `file:` 或源码 alias 冒充发布依赖。Go 在仓库根目录运行 `go build ./...`，仅依赖标准库；Go 使用根标签 `v0.5.0` 发布，不使用 `go/v...`；导入 `github.com/bsv8/keymaster.cc-download-scheduler/scheduler`，构建不依赖 Node.js。

```ts
import { createDownloadScheduler, step, restoreTask } from 'keymaster-trade-scheduler';

const scheduler = createDownloadScheduler({
  maxBlockPrice: '10', // 未设置任务价格杆时的缺省块最高价
  baseSeats: 6, floatingSeats: 2,
  poolBlocks: 4, // 每池规划块数，由下载端在池内分批付款
  requestTimeoutMs: 5000, // 无新字节的停摆时限
});

// 新建：清单未知，先买 Seed。
let state = scheduler.createTask({ seedHash: 'file-seed-hash' });

// 续传：宿主已验证本地 Seed，只买缺失块；[] 表示已知没有正文块。
state = scheduler.createTask({
  seedHash: 'file-seed-hash',
  resume: { blockHashes: ['block-hash-1'], reusedBlockHashes: [] },
});
const result = step(state, {
  type: 'start', eventId: 'event-1', seedHash: state.seedHash,
  occurredAt: 0, receivedAt: 0,
});
state = result.state;
const restored = restoreTask(JSON.parse(JSON.stringify(state)));
```

金额是规范十进制整数 sats 字符串；速度为 bytes/s；时间由宿主注入。`step` 不修改输入，返回 `state / commands / view / nextWakeAt`。宿主原子保存状态和命令 outbox，之后按 `commandId` 幂等执行，并输入经过验证的结果。

## 可选诊断（当前源码）

TS `setDebugSink(sink)` / `debugEnabled()`，Go `SetDebugSink(sink)` / `DebugEnabled()`；默认关闭，由宿主在 dev 模式显式连接自己的日志出口。组件不读环境、时钟或磁盘，不依赖 BitFS；时间戳、序号和运行实例由宿主补充。事件统一为 `{component, event, details}`，component=`trade-scheduler`。

每次 step 记录 `operation.start` 的输入事件与原状态，成功时 `operation.finish` 记录新状态、命令、view 和 nextWakeAt；`operation.rejected` 记录拒绝原因。`restoreTask` 另记录 `restore.start / finish / rejected`，恢复失败时保留快照及每个 request 对应的 pool requestId；`unknown` 事件记录 `reduce.unknown.before / after` 的池与请求归属。状态包含报价/费用、卖家累计速度、席位、planned/pending/unresolved 请求、池容量/占用、资金、failure 和理由，可追踪为何不再新增工作、为何输出开池/购买/关闭命令。step 输出是候选决策，宿主原子落盘后才可称持久成功。

sink 异常不能改变决策，输入/输出经分离脱敏，不输出秘密、正文、原始交易或签名；二进制仅 byteLength。日志不是恢复事实或业务输入，关闭时不计算日志摘要。

## 策略

- 块最高价决定准入；上限内速度优先，不选择便宜卖家弥补资金不足，不提供价格偏好、任务总支出授权或自动价格建议。清单末项 Hash 使用 `tailPrice`（缺省回退 `blockPrice`），不改变准入与席位选择。
- 席位上限为基础名额加浮动名额；未测速在席数不超过浮动名额。速度按长期累计已验收正文实际字节除以累计耗时计算，未测速与已测零速不同。
- 每次购买结果明确后，只评审对应卖家，按基础排名及候补一换一；其他在途卖家不被打断，没有全局轮次。
- 先安排卖家及具体内容，再配资金。工作进入 `planned` 后即排他占用内容；池可用后执行同一份工作。
- 已测在席卖家按累计速度降序获得工作和资金；未测速者按可重放随机顺序。
- 新池按完整内容需求申请金额，不读钱包余额或按余额缩量；完整成本包括内容、适用仲裁和结算预留，开池费另计。现有协议池仍按面额减已承诺金额检查容量，不用预计回款。
- 池不受累计块数限制。金额足够可多次购买；池和报价分开，请求保存自己的报价。`pool-available` 可以输入没有开池报价的既存池及累计付款事实。
- manager 拒绝本次申请后，宿主回灌带 `insufficientFunds: true` 的 `open-failed`，记录持久 `failure: insufficient-funds`，不缩量或试探钱包余额。同次状态提交中此前已分配的可支付工作保留，之后不新增分配；已有工作完成和资金结算继续。充值、resume 或内容齐全不能清除此错误。
- 停摆或不可安全重试拒绝不证明授权责任消失：请求保留 `unresolved` 和内容归属，池进入 `problem`，不自动关池或重买。开池未知可解除尚未形成购买授权的计划，但保留问题池及资金占用。可信晚到结果仍可记录。
- 内容完成、退出、枯竭或错误后的关闭由内核输出。执行层仍验证合同、费用版本、资金、内容、签名和历史责任；不能自行改金额、换卖家、补池或续购。

## 输入输出契约

- 命令为 `discover / open / download / drain / close`；`discover` 是保留的报价发现候选接口，钱包尚未接入，不能视为已确定的自动重查政策。`open` 携带排他的 `requestId / contentIds`；`download` 携带独立报价、逐项价格及最大付款。
- 不接受钱包余额／版本事件，不维护 `reflectedCommands` 或本地钱包预算扣减。钱包输入只由 UTXO manager 申请和冻结；内核保存的池状态属于采购／结算业务。
- `opened / pool-available` 是真实可用池事实；`delivery` 是内容已验收、付款责任已明确的事实，必填已验收正文实际字节用于测速。
- 内容身份只看 Hash；清单末项为尾块，报价缺省回退块价；`progress` 只做累计传输与停摆判定，不做长度上限校验。
- `closed / refund-available` 分别确认池关闭和回款事实；内核不计算钱包余额。
- `fees` 只能输入确实适用于对应池的费用事实。池合同变化不能由宿主静默改写命令。
- `view` 分开表达执行、内容和资金状态，并保留任务失败原因。仲裁和结算预留不属于实际支出。
- 快照和幂等记录可重放；未决命令由 outbox 对账，恢复不会自动重发历史命令或清除责任。

## 独立验证

从工程仓库运行：

```sh
pnpm run parity:download-scheduler
SCHEDULER_SEEDS=100 pnpm run parity:download-scheduler
```

工程仓 `pnpm run parity:components` 是双组件源码交叉门禁，不代替发布版验收；发布依赖和源码候选分别报告。调度器交叉测试逐步比较完整状态、命令、视图、唤醒和完整错误文本，拒绝事件不得修改输入；还将双方快照交换后续跑，与原轨迹逐步比较，不只各自恢复自己的快照。

独立模型测试不等于真实钱包、协议和链上集成通过，也不是所有输入的穷尽证明。当前能力及执行层边界见工程仓库 `docs/download-scheduler/当前实现.md`。

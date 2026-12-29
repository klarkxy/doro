# 单窗口跨轮 Promise 与后台活动

在同一命名窗口连续调用现有的 `run_code`。第一轮把 Promise 绑定到变量，声明语句完成后即可提交下一轮。匿名调用结束时窗口会关闭。

| 轮次 | `inputs` | `code` |
| --- | --- | --- |
| 1 | `{"name":"Alice"}` | `let runs = 0; const work = sleep(1000).then(() => { runs++; console.log(inputs.name); return inputs.name })` |
| 2 | `{"name":"Bob"}` | `[inputs.name, (await session.status()).background_activity]` |
| 3 | `{}` | `[await work, await work, runs]` |

第二轮可立即执行，看到 Bob。若延时已到，活动可能已经结束。第三轮得到 `["Alice","Alice",1]`。等待同一个 Promise 不会重放操作。显式 `return work` 或把 Promise 作为末尾表达式时，前台占用一直持续到它结算。同窗口并发提交按既有约定返回 `busy`，调用方等前台完成后再提交。

回调直接引用 `inputs` 时，闭包会保留定义回调那一轮的 `inputs`。例如，第一轮用 Alice 的输入定义 `const readName = () => inputs.name`，第二轮用 Bob 的输入注册 `work.then(readName)`，回调仍会读到 Alice。第二轮新写的 `work.then(() => inputs.name)` 则读到 Bob。

已结束轮次的日志、定时器异常和未处理拒绝进入有界的 `background_logs`，在下一次公开提交开始时取走。若它们在某轮等待期间产生，下一轮才收到。后台错误不会改写前台结果、`_` 或 `_error`。

## 跨轮数据完整性

异步宿主调用在发起轮次结束后才交付部分数据时，`run_code` 在公开提交结束前收取 `background_source_warnings`。每条都带原始 `turn_seq`，包括旧轮次的定时器和 Promise 回调后来发起的调用。当前轮等待旧 Promise 并只返回统计值时，也能收到等待期间产生的警告。若其他提交已经收取，重复等待不会重发。

例如第 40 轮保存了分页请求，第 42 轮可能收到以下字段。

```json
{"background_source_warnings":[{"turn_seq":40,"source":"probe.page","reason":"limit","truncated":true,"next_offset":2,"hint":"Continue at offset 2."}]}
```

这条记录只说明第 40 轮的某次调用有后续数据。它不会触发收取轮次的 `source_warnings` 或输出 `truncated`。条目中 `truncated: false` 表示无法确认覆盖范围。后台每批独立保留前 8 个不同的「原轮次、警告」组合，未覆盖的调用计入 `background_source_warnings_dropped`。去重在脱敏前进行。内部初始化不收取，旧 VM 的待取记录不迁移。

宿主仅为直接兑现原值的异步返回登记警告。若读取 `then` 抛错，或返回值被当作 thenable 接管，就没有原值交付凭据。数组元数据需要避开索引、原型属性、`length`、`then` 和 `toJSON`。冲突会使调用失败，正常的 `map`、`sort` 等方法仍可使用。

## 读取状态

命名 MCP 窗口使用 `(await session.status()).background_activity`。若服务设置了 `InputLimits.MaxDepth = 1`，`session.status()` 和 `require("session").status()` 只返回原有的扁平字段，省略 `background_activity`。字段缺失时无法据此判断窗口是否空闲。

独立窗口和 Host 桥接窗口可同步读取 `session.status().background_activity`。在 `OnSessionReady` 中调用 `session.status()`，读到的是当前正在初始化的 VM 代次和活动。Go 侧可通过 `Session.BackgroundActivity()` 读取物理 VM 快照，或通过 `SessionControl.Status()` 查询逻辑会话及其活动。查询不会执行 JS 回调或取走日志。

| 字段 | 含义 |
| --- | --- |
| `state` | `running` 表示有已登记的后台工作，`idle` 表示当前计数已归零。VM 已停止或会话已归档且没有挂载 VM 时为 `stopped`。自定义 VM 无法提供数据，或查询重试后仍无法确认活动与会话状态一致时为 `unknown`，此时不能把零值当作已结束的证据。 |
| `timers` | 后台的 `setTimeout`、`setInterval`、`setImmediate` 和 `sleep` 数量，包括已排队的回调。重复定时器只算一次。 |
| `pending_calls` | 后台异步宿主调用数，从发起到结果交付事件循环，包含等待交付的阶段。 |
| `unconfirmed_calls` | 本代 VM 因中断、销毁或交付结果时发生虚拟机错误而未能确认交付的异步宿主调用累计数。例如，返回值的 `then` 访问器导致栈溢出时，会话仍可继续使用，计数也会增加。外部副作用仍需向实际系统核实。 |

`timers` 和 `pending_calls` 只统计已结束轮次遗留的工作，排除仍在执行或等待的前台帧。活动快照只含这四个字段，不枚举任务、参数或堆对象。没有定时器或宿主调用驱动的纯 JS Promise 可以一直未决，此时 `state` 仍可为 `idle`。宿主返回拒绝也不证明外部操作已回滚。

## 生命周期

| 事件 | 对后台工作的影响 |
| --- | --- |
| 正常返回 | 已启动的异步宿主调用可继续。请求结束时的例行清理不会提前取消它。原调用方和该轮超时给出的最早截止时间仍有效，再次 `await` 不延长期限。 |
| 软中断或超时 | 取消受影响帧的定时器，通知该帧的宿主调用取消，丢弃这些调用的迟到结果。先前正常结束轮次的后台工作通常可继续，即便本轮正在等待它。动态 `eval` 编译的原生 `await` 有下述例外。 |
| 重置、归档、硬销毁 | 释放旧 VM 的定时器和队列，取消宿主上下文。唤醒或重建时启动新 VM，旧回调和 Promise 不迁移。后台工作不延长前台空闲期限。需要跨归档保留数据时，先将已完成的结果保存为可恢复的 JSON 变量。 |
| 关闭 | 停止该窗口的 VM 并结束逻辑会话。同名重建使用新身份。未响应取消的外部工作可能继续，无法回到新 VM。 |

动态 `eval` 编译的异步函数使用原生 `await` 时，软中断的影响取决于时机。详见[复现步骤与对照](async_interrupt.md)。

- **等待期间中断**的函数仍可能在 Promise 结算后恢复执行，修改窗口状态。
- **恢复执行后中断**可能导致同批尚未执行的回调丢失。即使源 Promise 仍可读取，其他轮次已注册的 Promise 链也可能永久未决。

将快照与 `session_id`、`vm_generation` 一起解读。新 VM 从零计数，无法据此推断上一代的外部操作是否成功。若需要确认外部副作用，先查原操作的结果再决定是否重试。

## 离线验收

从仓库根目录执行 `go -C mode test ./...` 和 `go test ./internal/host ./internal/mcpserver ./internal/window`。依赖已缓存时可设置 `GOPROXY=off`。

- 已有覆盖包括 `TestSession_PerTurnInputsAliceBobAndConsoleSeparation`、`TestSession_PriorTurnTimerDoesNotPolluteNextTurnLogs`、`TestRuntime_UnhandledRejectionFiltering`、`TestSession_SoftInterruptCancelsTurnTimersAndIsolatesPromises` 和 `TestEventLoop_TerminateIdleAndRunningZeroLeaks`。
- `TestMCPWindowCrossTurnPromise` 通过 MCP 验证单次调用、跨轮复用回调时的 `inputs` 和日志归属。`TestMCPWindowReturnedPromiseKeepsForeground`、`TestMCPWindowDelayedErrorsStayInBackground` 检查执行顺序和错误隔离。
- 新增 `TestBackgroundCallKeepsOriginalDeadline`、`TestForegroundCallCannotCatchItsOwnTimeout` 和 `TestBackgroundActivity*` 用可控时钟覆盖截止时间、定时器、取消与迟到结果。
- `TestBackgroundSourceWarningsConcurrentSettlement` 同时释放多轮宿主调用，核对排队计数、取消后的订阅和同一警告的轮次归属。动态 `eval` 的原生 `await` 另有[软中断限制](async_interrupt.md)。
- `TestBackgroundSourceWarningsBoundedByOrigin`、`TestMCPWindowBackgroundSourceWarnings` 和 `TestAsyncHostResultRequiresOriginalFulfillment` 覆盖原轮次、收取时机、脱敏限额和异步交付。
- `TestMCPWindowCrossTurnReadAndArchive` 分别在 `--cap fs:read` 和 `--cap fs,exec` 宿主能力下核对跨轮读取、目录限长和冷归档。支持分页的宿主模块还会核对原轮次警告。普通数组没有分页凭据，`TestMCPWindowBackgroundSourceWarnings` 用宿主探针验证分页属性和警告。`TestMCPWindowIdleSweepWithBackgroundActivity` 验证后台工作不阻止空闲回收。`TestMCPWindowBackgroundWarningOnTimeout` 检查超时响应中已交付的后台警告。
- `TestMCPWindowBackgroundActivity`、`TestMCPWindowReclaimsBackgroundActivity` 和 `TestMCPWindowStatusInputDepth` 覆盖 MCP 查询、回收与浅层配置。`TestWindowBackgroundActivity` 和 `TestWindowStatusFailedBootstrap` 检查初始化时的 VM 归属和失败后的窗口状态。
- `TestStatusWithoutObservableActivity`、`TestStatusNilActivityVM`、`TestStatusDuringVMReplacement` 和 `TestStatusDuringMetadataChanges` 检查自定义 VM、并发替换和连续变化时的快照。

# 单窗口跨轮 Promise 与后台活动

在同一命名窗口连续调用现有的 `run_code`。第一轮把 Promise 绑定到变量，声明语句完成后即可提交下一轮。匿名调用结束时窗口会关闭。

| 轮次 | `inputs` | `code` |
| --- | --- | --- |
| 1 | `{"name":"Alice"}` | `let runs = 0; const work = sleep(1000).then(() => { runs++; console.log(inputs.name); return inputs.name })` |
| 2 | `{"name":"Bob"}` | `[inputs.name, (await session.status()).background_activity]` |
| 3 | `{}` | `[await work, await work, runs]` |

第二轮可立即执行，看到 Bob。若延时已到，活动可能已经结束。第三轮得到 `["Alice","Alice",1]`。等待同一个 Promise 不会重放操作。显式 `return work` 或把 Promise 作为末尾表达式时，前台占用一直持续到它结算。同窗口并发提交按既有约定返回 `busy`，调用方等前台完成后再提交。

延迟回调使用注册时所在轮次的 `inputs`。已结束轮次的日志、定时器异常和未处理拒绝进入有界的 `background_logs`，在下一次公开提交开始时取走。若它们在某轮等待期间产生，下一轮才收到。后台错误不会改写前台结果、`_` 或 `_error`。

## 跨轮数据完整性

异步宿主调用在发起轮次结束后才交付部分数据时，`run_code` 在公开提交结束前收取 `background_source_warnings`。每条都带原始 `turn_seq`，包括旧轮次的定时器和 Promise 回调后来发起的调用。当前轮等待旧 Promise 并只返回统计值时，也能收到等待期间产生的警告。若其他提交已经收取，重复等待不会重发。

例如第 40 轮保存了分页请求，第 42 轮可能收到以下字段。

```json
{"background_source_warnings":[{"turn_seq":40,"source":"probe.page","reason":"limit","truncated":true,"next_offset":2,"hint":"Continue at offset 2."}]}
```

这条记录只说明第 40 轮的某次调用有后续数据。它不会触发收取轮次的 `source_warnings` 或输出 `truncated`。条目中 `truncated: false` 表示无法确认覆盖范围。后台每批独立保留前 8 个不同的「原轮次、警告」组合，未覆盖的调用计入 `background_source_warnings_dropped`。去重在脱敏前进行。内部初始化不收取，旧 VM 的待取记录不迁移。

宿主仅为直接兑现原值的异步返回登记警告。若读取 `then` 抛错，或返回值被当作 thenable 接管，就没有原值交付凭据。数组元数据需要避开索引、原型属性、`length`、`then` 和 `toJSON`。冲突会使调用失败，正常的 `map`、`sort` 等方法仍可使用。

## 读取状态

命名 MCP 窗口使用 `(await session.status()).background_activity`。独立窗口和 Host 桥接窗口可同步读取相同字段。Go 侧通过 `Session.BackgroundActivity()` 读取物理 VM 快照。查询本身不执行用户回调，也不消耗日志。

| 字段 | 含义 |
| --- | --- |
| `state` | `running` 表示有已登记的后台工作，`idle` 表示当前计数已归零。VM 已停止或从逻辑窗口卸下时为 `stopped`。自定义 VM 无法提供数据时为 `unknown`，此时不能把零值当作已结束的证据。 |
| `timers` | 后台的 `setTimeout`、`setInterval`、`setImmediate` 和 `sleep` 数量，包括已排队的回调。重复定时器只算一次。 |
| `pending_calls` | 后台异步宿主调用数，从发起到结果交付事件循环，包含等待交付的阶段。 |
| `unconfirmed_calls` | 本代 VM 因中断或销毁放弃接收结果的异步宿主调用累计数。窗口已停止等待，外部副作用仍需向实际系统核实。 |

统计只含已结束轮次遗留的工作，排除仍在执行或等待的前台帧。快照只含这四个字段，不枚举任务、参数或堆对象。没有定时器或宿主调用驱动的纯 JS Promise 可以一直未决，此时 `state` 仍可为 `idle`。宿主返回拒绝也不证明外部操作已回滚。

## 生命周期

| 事件 | 对后台工作的影响 |
| --- | --- |
| 正常返回 | 已启动的异步宿主调用可继续。请求结束时的例行清理不会提前取消它。原调用方和该轮超时给出的最早截止时间仍有效，再次 `await` 不延长期限。 |
| 软中断或超时 | 取消受影响帧的定时器，通知该帧的宿主调用取消，丢弃迟到结果。先前正常结束轮次的后台工作可继续，即便本轮正在等待它。 |
| 重置、归档、硬销毁 | 释放旧 VM 的定时器和队列，取消宿主上下文。唤醒或重建时启动新 VM，旧回调和 Promise 不迁移。后台工作不延长前台空闲期限。需要跨归档保留数据时，先将已完成的结果保存为可恢复的 JSON 变量。 |
| 关闭 | 停止该窗口的 VM 并结束逻辑会话。同名重建使用新身份。未响应取消的外部工作可能继续，无法回到新 VM。 |

将快照与 `session_id`、`vm_generation` 一起解读。新 VM 从零计数，无法据此推断上一代的外部操作是否成功。若需要确认外部副作用，先查原操作的结果再决定是否重试。

## 离线验收

从仓库根目录执行 `go -C mode test ./...` 和 `go test ./internal/host ./internal/mcpserver ./internal/window`。依赖已缓存时可设置 `GOPROXY=off`。

- 已有覆盖包括 `TestSession_PerTurnInputsAliceBobAndConsoleSeparation`、`TestSession_PriorTurnTimerDoesNotPolluteNextTurnLogs`、`TestRuntime_UnhandledRejectionFiltering`、`TestSession_SoftInterruptCancelsTurnTimersAndIsolatesPromises` 和 `TestEventLoop_TerminateIdleAndRunningZeroLeaks`。
- 新增 `TestMCPWindowCrossTurnPromise`、`TestMCPWindowReturnedPromiseKeepsForeground`、`TestMCPWindowDelayedErrorsStayInBackground` 通过 MCP 验证单次调用、跨轮归属、顺序和错误隔离。
- 新增 `TestBackgroundCallKeepsOriginalDeadline`、`TestForegroundCallCannotCatchItsOwnTimeout` 和 `TestBackgroundActivity*` 用可控时钟覆盖截止时间、定时器、取消与迟到结果。
- `TestBackgroundSourceWarningsConcurrentSettlement` 同时释放多轮宿主调用，核对排队计数、取消后的订阅和同一警告的轮次归属。动态 `eval` 的原生 `await` 另有[软中断限制](async_interrupt.md)。
- `TestBackgroundSourceWarningsBoundedByOrigin`、`TestMCPWindowBackgroundSourceWarnings` 和 `TestAsyncHostResultRequiresOriginalFulfillment` 覆盖原轮次、收取时机、脱敏限额和异步交付。
- `TestMCPWindowCrossTurnReadAndArchive` 通过 `readonly` 和 `coding` 预设核对跨轮读取、目录限长和冷归档。支持分页的预设还会核对原轮次警告。普通数组没有分页凭据，`TestMCPWindowBackgroundSourceWarnings` 用宿主探针验证分页属性和警告。`TestMCPWindowIdleSweepWithBackgroundActivity` 验证后台工作不阻止空闲回收。`TestMCPWindowBackgroundWarningOnTimeout` 检查超时响应中已交付的后台警告。
- 新增 `TestMCPWindowBackgroundActivity`、`TestMCPWindowReclaimsBackgroundActivity`、`TestWindowBackgroundActivity` 和 `TestStatusWithoutObservableActivity` 覆盖窗口查询、回收和不可观测状态。

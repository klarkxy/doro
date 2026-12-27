# 跨轮 Promise、软中断验证与动态 `eval` 边界（#193 / #344 / #346 / #352）

`mode` 使用纯 Go 解释器引擎 **MoeJS**（`github.com/MoeForge/moejs v0.2.0-alpha.7`，无实验性 JIT，`CGO_ENABLED=0`）。在裸 MoeJS 中，`rt.Interrupt(...)` 触发中断时会通过 `dropJobs` 清空当前原生微任务队列；Doro 的引擎适配层（`mode/internal/engine`）通过 `PublicPromise`、`subscribeTracked`、`gateAwait` 与 `recoverDroppedReactions()` 完整收口了共享链恢复、迟到宿主准入与软中断隔离。

## 核心保证与运行时边界

- **普通提交、CommonJS、直接 `eval` 与显式 `.then` 链全收口（#346）**：
  - 提交正文、CommonJS 模块与调用点改写的直接 `eval(...)`（不替换 `globalThis.eval`，保留原生 `%eval%` 与遮蔽语义）中的 `await` / `for await` / `async` 函数 `return thenable` 均经 AST 改写走 `gateAwait` / `<doro:await>.ret`；普通 `Promise.prototype.then`、`new Promise`、`Promise.resolve` 与标准 `Promise` 子类均经 `PublicPromise` + `subscribeTracked` + `adoptThenable` 跟踪每条注册的归属轮次。
  - 在裸 MoeJS 对照测试（无 Doro 适配层）下，7 种中断时机 × 6 次运行 = 42 次中断中，原生 `dropJobs` 导致 `0/42` 条共享链完成；在 Doro MoeJS 适配层下，同样的 7 种时机 × 6 次（3 次显式上下文取消 `turnBCancel` + 3 次真实 `while (true) {}` CPU 死循环超时软中断）= **42/42 全通过**（`ok123` 完成、顺序 `1,2,3` 严格各 1 次、无重放、原 `Runtime` 指针存活、新订阅 `ok!` 正常完成）。公开 `Session.InterruptTop()` 路径另由 [async_reaction_test.go](async_reaction_test.go) 与 [async_test.go](async_test.go) 独立覆盖验证。
- **已取消轮次的迟到宿主操作默认拒绝（fail-closed，#344）**：
  - 无论第 2 轮因超时还是 `InterruptTop()` 取消，直接 `eval(...)` 的异步 `await` 会随所属轮次直接取消（连纯 JS 迟到写入一并阻止）；而未改写的间接 `(0, eval)` / `new Function` 原生续体在后续轮次结算共享 Promise 时，因微任务排空前已通过同步切片退出与 `clearExecScopeForDrain()` 清除 `execScope`（未归属 `{}`），经过 `wrapHostFunc` 的同步/异步宿主函数（含直接调用、多层嵌套 thenable 内的调用）均会在参数提取（`extractJSArgs`）与进入 Go handler 前被拒绝，真实宿主调用数为 `0`，不会借用结算轮次或其他轮次的授权。
  - 内建异步与控制操作按作用域隔离：`setTimeout`/`setInterval`/`setImmediate` 阻止定时器注册；`sleep` 阻止调度；`exit()` 不会退出或中断其他轮次；`console.log` 不会混入其他轮次的前台 `Logs`。
  - 已启动并在途的异步调用与从未发起的迟到调用分开记录（`unconfirmed_calls` 仅计已启动但未确认交付的调用，且宿主拦截不能撤销取消前已发生的外部副作用）。
- **普通旧链在动态 `eval` 中断后可恢复（#193）**：
  - 即使未改写的间接 `(0, eval)` / `new Function` 续体恢复后触发软中断导致 MoeJS `dropJobs` 清空当前微任务队列，`recoverDroppedReactions()` 仍会在本轮微任务退出后按注册顺序恢复存活轮次的已结算旧链（`ok123`），新订阅（`ok!`）正常完成、窗口可继续使用且回调不重放。
- **剩余纯 JS 写入边界（间接 `(0, eval)` / `new Function`）**：
  - 直接 `eval(...)` 的异步 `await` 已由调用点 AST 改写纳入 `gateAwait`，等待期间取消后不会再恢复执行纯 JS 迟到写入。MoeJS 没有引擎级 `AsyncContextTracker`，未改写的间接 `(0, eval)` / `new Function` 原生 `await` 续体在**等待期间取消**后，共享 Promise 结算时仍可能执行纯 JS 状态写入（如 `seen.push('late')`），但所有宿主函数、定时器、`exit()` 与前台日志均以 fail-closed 拦截。若需要同时阻止纯 JS 迟到写入，请使用普通提交、CommonJS 模块、直接 `eval(...)` 或显式 `shared.then(...)`。

## 42/42 vs 0/42 软中断矩阵对照（#346）

测试实现位于 [soft_interrupt_test.go](internal/engine/soft_interrupt_test.go)（`TestSoftInterrupt_BareMoeJSControl_DropsQueuedReactions` 与 `TestSoftInterrupt_SharedChainMatrix_42of42`），覆盖 7 种中断时机 × 6 次运行（每时机 3 次显式上下文取消 `turnBCancel` + 3 次 `while (true) {}` 超时软中断）；公开 `Session.InterruptTop()` 路径另由 [async_reaction_test.go](async_reaction_test.go)（`TestInterruptAfterAwaitKeepsSharedChain`、`TestCrossTurnCancelBlocksLateHostCalls`、`TestCrossTurnEvalInterruptKeepsSharedChain`、`TestInterruptRunningSubscriberPreservesSharedReactions`）与 [async_test.go](async_test.go) 覆盖：

| 中断时机（每项 6 次运行） | 裸 MoeJS 对照（无 Doro 适配层，`dropJobs`） | Doro MoeJS 适配层（`mode/internal/engine`） |
| --- | --- | --- |
| 1. 顶层 `await shared` | `0/6` 旧链完成（`6/6` 新订阅 `ok!`） | `6/6` 旧链 `ok123` 完成 + 无重放 + 原 VM 存活 |
| 2. 异步订阅者 `shared.then(async () => ...)` | `0/6` 旧链完成（`6/6` 新订阅 `ok!`） | `6/6` 旧链 `ok123` 完成 + 无重放 + 原 VM 存活 |
| 3. 嵌套异步 IIFE `(async () => { await shared; ... })()` | `0/6` 旧链完成（`6/6` 新订阅 `ok!`） | `6/6` 旧链 `ok123` 完成 + 无重放 + 原 VM 存活 |
| 4. 类异步方法 `class Reader { async read() { await shared; ... } }` | `0/6` 旧链完成（`6/6` 新订阅 `ok!`） | `6/6` 旧链 `ok123` 完成 + 无重放 + 原 VM 存活 |
| 5. 遮蔽参数 `(async (__doro_await) => { await shared; ... })(0)` | `0/6` 旧链完成（`6/6` 新订阅 `ok!`） | `6/6` 旧链 `ok123` 完成 + 无重放 + 原 VM 存活 |
| 6. 链式 `.then` `shared.then(() => 1).then(...)` | `0/6` 旧链完成（`6/6` 新订阅 `ok!`） | `6/6` 旧链 `ok123` 完成 + 无重放 + 原 VM 存活 |
| 7. 同步结算等待者 `const task = (async () => { await shared; ... })(); start(); await task` | `0/6` 旧链完成（`6/6` 新订阅 `ok!`） | `6/6` 旧链 `ok123` 完成 + 无重放 + 原 VM 存活 |
| **合计** | **`0/42` 旧链完成（`42/42` 新订阅 `ok!`）** | **`42/42` 全通过** |

## 复核方式（`run_code` 与 Go 测试分工）

- **`run_code` 手动复核**（仅接受 JSON `inputs`，无法注入 Go `HostFunc`，也无法直接调用 `InterruptTop()`）：每组使用一个新的命名窗口，组内沿用同一 `session`，可直接验证共享链 `ok123`、新订阅 `ok!`、`exit`/`setTimeout` 隔离，以及取消后 `session_id` 和 `vm_generation` 保持不变。
- **Go 层宿主计数与 `InterruptTop()` 复核**：验证 `inputs.mark()` 真实 Go handler 调用数为 `0`、参数 getter 在取消前被拦截以及 `InterruptTop()` 路径，见下方对照表与 [async_reaction_test.go](async_reaction_test.go)。

### 1. 等待期间取消（超时 / `InterruptTop`）：纯 JS `late` 与宿主拦截对照

**第 1 轮**创建可控共享 Promise 与三段普通 `.then` 链：

```js
let resolve
const seen = []
const shared = new Promise(r => { resolve = r })
const first = shared.then(v => { seen.push(1); return v + "1" })
const tail = first.then(v => { seen.push(2); return v + "2" })
                  .then(v => { seen.push(3); return v + "3" })
```

**第 2 轮**等待 `shared` 并在等待期间取消（Go 测试由 `mode.NewHostFunc` 注入计数桩 `inputs.mark`）：

```js
await eval("(async () => { await shared; seen.push('late'); inputs.mark() })()")
```

**第 3 轮**结算 `shared`、等待原链并追加新订阅：

```js
resolve("ok");
[await shared, await first, await tail, await shared.then(v => v + "!"), seen.join(",")].join("|")
```

Go 回归测试在超时与 `InterruptTop()` 两种路径下的对照结果：

| 第 2 轮的等待方式 | `tail` | 新订阅 | `seen`（纯 JS `late` 写入） | `inputs.mark()` 真实调用数 |
| --- | --- | --- | --- | --- |
| `await eval("(async () => { await shared; seen.push('late'); inputs.mark() })()")` | `ok123` | `ok!` | `1,2,3`（直接 `eval` 已 AST 改写，无 `late`） | `0` |
| `await (0, eval)("(async (p, seen, mark) => { await p; seen.push('late'); mark() })")(shared, seen, inputs.mark)` | `ok123` | `ok!` | 含 `1,2,3`（可能有纯 JS `late` 写入） | `0`（参数提取与 handler 前拒绝） |
| `await new Function(...)` 或间接 `(0, eval)` 内经多层嵌套 thenable 调用 `inputs.mark()` | `ok123` | `ok!` | 含 `1,2,3`（可能有纯 JS `late` 写入） | `0`（不借用第 3 轮或第 1 轮授权） |
| `await eval("shared.then(() => { seen.push('late'); inputs.mark() })")` | `ok123` | `ok!` | `1,2,3`（无 `late`） | `0` |
| `await (0, eval)("(p, seen, mark) => p.then(() => { seen.push('late'); mark() })")(shared, seen, inputs.mark)` | `ok123` | `ok!` | `1,2,3`（无 `late`） | `0` |

正常完成轮次留下的后台任务（定时器、普通 Promise 与 `Promise` 子类嵌套 thenable 链）仍沿用其原始后台作用域与截止时间，不会借用结算轮次的前台权限；后续轮次主动调用之前保存的函数（含已取消轮次之前保存的闭包）按当前合法调用轮次执行，不受误伤。

### 2. 动态 `eval` 恢复执行后中断与 `recoverDroppedReactions()`

**第 1 轮**保存三段链，并用 `trigger` 控制结算时机：

```js
const seen = []
let start
const trigger = new Promise(r => { start = r })
const shared = new Promise(r => trigger.then(() => setTimeout(() => r("ok"), 0)))
const first = shared.then(v => { seen.push(1); return v + "1" })
const tail = first.then(v => { seen.push(2); return v + "2" })
                  .then(v => { seen.push(3); return v + "3" })
function spin() {
  seen.push("entered")
  const end = Date.now() + 1000
  while (Date.now() < end) {}
}
```

**第 2 轮**设置超时或在 `spin` 内触发 `InterruptTop()`，预期收到软中断/超时：

```js
start()
await eval("(async () => { await shared; spin() })()")
```

**第 3 轮**检查原链与新订阅：

```js
const result = await Promise.race([tail, sleep(50).then(() => "pending")]);
[await shared, await first, result, seen.join(","), await shared.then(v => v + "!")].join("|")
```

在 MoeJS 上，直接 `eval(...)` 经调用点 AST 改写进入隔离 `gateAwait`（第 1 轮共享链先完成 `1,2,3` 再进入 `spin`）；而间接 `(0, eval)` 的未改写 `await shared` 经由 MoeJS `awaitTarget` 的 `PromiseResolveThenableJob` 路由到 `Promise.prototype.then`（比 `first` 的第 2 段反应晚 1 个微任务拍），因此 `spin()` 在 `seen` 记录 `1,2` 后触发中断并由 `dropJobs` 清空第 3 段，随后 `recoverDroppedReactions()` 完整恢复第 3 段：

| 第 2 轮的等待方式 | `seen` | `result` | 新订阅 |
| --- | --- | --- | --- |
| `start(); await eval("(async () => { await shared; spin() })()")` | `1,2,3,entered` | `ok123` | `ok!` |
| `start(); await (0,eval)("(async (p,f)=>{await p;f()})")(shared,spin)` | `1,2,entered,3` | `ok123` | `ok!` |
| 同步结算 `const task = eval("(async () => { await shared; spin() })()"); start(); await task` | `1,2,3,entered` | `ok123` | `ok!` |
| 常规提交 `start(); await (async () => { await shared; spin() })()` | `1,2,3,entered` | `ok123` | `ok!` |
| `start(); await eval("shared.then(spin)")` | `1,entered,2,3` | `ok123` | `ok!` |

## 原因与实现机制

- **AST 改写与 Promise 适配**：提交正文（[rewrite.go](internal/engine/rewrite.go)）、CommonJS 模块（[commonjs_positions.go](internal/engine/commonjs_positions.go)）与直接 `eval` 字符串（[rewrite_eval.go](internal/engine/rewrite_eval.go)）基于 MoeJS 原生 `syntax` AST 将 `await`、`for await` 与 `async` `return` 路由到私有不可伪造的 `<doro:await>` / `<doro:frame>`（同步切片退出，不向 `globalThis` 暴露特权能力）或严格隔离的 `globalThis["<doro:await>"]`；[promise.go](internal/engine/promise.go) 用冻结的 `NativePromise` + `PublicPromise` + `subscribeTracked` + `adoptThenable` 跟踪每条 `.then` / `new Promise` / `Promise.resolve` 回调的注册轮次，并在独立 `awaitJob` 内使用 `HoldJobs` -> `SettlePromise` -> 原生 `queueMicrotask(awaitExit)` -> `ReleaseJobs` 隔离微任务排空。
- **宿主准入两阶段 fail-closed 拦截**：[hostfunc.go](internal/engine/hostfunc.go) 在每次宿主调用入口执行两阶段检查：
  1. **参数提取前**：若当前 `execScope` 未归属（`origin == {}`）或已取消，在 `extractJSArgs` 之前直接拒绝，不触发参数 getter；
  2. **参数提取后、handler 派发前**（`stopDispatch` 及异步 goroutine 入口）：再次校验 `origin` 取消状态、`hostLifetime` 的终止/截止时间/`frameCtx` 状态。
- **队列丢失恢复**：当运行中的同步循环或动态 `eval` 续体触发软中断导致 MoeJS `dropJobs` 清空剩余微任务队列时，[eventloop.go](internal/engine/eventloop.go) 与 [promise.go](internal/engine/promise.go) 的 `recoverDroppedReactions()` 会在 `runJobSafe` 退出时按注册顺序重排存活轮次尚未启动的已结算 `pendingSubs`（普通 `.then` 链、标准子类 `.then` 链、thenable 采纳与 `gateAwait` 观察者），并保证每条回调严格至多执行一次（`claimReactionExecution`）。

常规与回归测试位于 `mode` 目录，可执行：

```sh
go test -race -count=1 ./...
go test -count=20 -run 'TestSoftInterrupt|TestInterrupt|TestCrossTurn' ./...
```

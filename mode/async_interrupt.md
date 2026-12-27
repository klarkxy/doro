# 跨轮 Promise 与动态 `eval` 的软中断（#193 / #344）

在 `mode` 当前使用的 goja `9812e7653544` 上，动态 `eval` / `new Function` 编译的原生 `await` 会绕过提交正文和 CommonJS 的 AST 改写，但 **#193 与 #344 已分别收口丢链恢复与迟到宿主调用准入**：

- **已取消轮次的迟到宿主操作已被拦截（#344）**：无论第 2 轮是因超时还是 `InterruptTop()` 软中断取消，其原生动态续体即便在后续轮次结算共享 Promise 时恢复执行：
  - 经过 `wrapHostFunc` 的同步/异步宿主函数（含直接调用、`await`/`return`/`new Promise` 及任意多层嵌套 thenable 内的调用）均会在参数提取（`extractJSArgs`）与进入 Go handler 前被拒绝，真实宿主调用数为 `0`，不会借用结算轮次或其他轮次的授权。
  - 内建异步与控制操作同样按作用域隔离：`setTimeout`/`setInterval`/`setImmediate` 阻止定时器注册（注：内建定时器仍会先完成延迟参数转换如 `valueOf`，再于注册前因作用域取消而拒绝注册）；`sleep` 阻止调度；`exit()` 不会退出或中断其他轮次；`console.log` 不会混入其他轮次的前台 `Logs`。
  - 已启动并在途的异步调用与从未发起的迟到调用分开记录（`unconfirmed_calls` 仅计已启动但未确认交付的调用，且宿主拦截不能撤销取消前已发生的外部副作用）。
- **普通旧链在中断后可恢复（#193）**：普通 `Promise.prototype.then` 链、`Promise.resolve` thenable 采纳以及改写后的 `await` 观察者均通过 `subscribeTracked` / `registerAwaitObserver` 跟踪。即使动态 `eval` 续体恢复后发生软中断触发 goja `leaveAbrupt` 清空当前微任务队列，`recoverDroppedReactions()` 仍会在本轮微任务退出后按注册顺序恢复存活轮次的已结算旧链（`ok123`），新订阅（`ok!`）正常完成、窗口可继续使用且回调不重放。此前文档中“中断导致三段普通 `.then` 链永久挂起为 `pending`”的描述在 #193 合入后已不再复现。
- **剩余纯 JS 写入限制（不等同于完整续体取消）**：在 Goja 上，`AsyncContextTracker` 只负责传递执行作用域，无法阻止原生 `asyncRunner` 续体进入函数体。因此，**等待期间取消**的动态 `eval` / `new Function` 原生 `await` 在共享 Promise 结算后仍可能执行纯 JS 状态写入（如 `seen.push('late')`）。若需要同时阻止纯 JS 迟到写入，可使用普通提交、CommonJS 模块或显式 `shared.then(...)`。彻底消除原生动态续体的纯 JS 恢复属于运行时迁移范围（#343 / #349，并配合 #346 复验两种中断）。

## 复核方式（`run_code` 与 Go 测试分工）

- **`run_code` 手动复核**（仅接受 JSON `inputs`，无法注入 Go `HostFunc`，也无法直接调用 `InterruptTop()`）：每组使用一个新的命名窗口，组内沿用同一 `session`，可直接验证纯 JS `late` 写入、共享链 `ok123`、新订阅 `ok!`、`exit`/`setTimeout` 隔离，以及取消后 `session_id` 和 `vm_generation` 保持不变。
- **Go 层宿主计数与 `InterruptTop()` 复核**：验证 `inputs.mark()` 真实 Go handler 调用数为 `0`、参数 getter 在取消前被拦截以及 `InterruptTop()` 路径，需在 Go 侧通过 `mode.Session` 与 `mode.NewHostFunc` 注入计数桩，见下方第 1 节对照表与 [async_reaction_test.go](async_reaction_test.go)。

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

**第 2 轮**等待 `shared` 并在等待期间取消：
- 在 `run_code` 中仅复核纯 JS `late` 写入与内建隔离时，可不传 `inputs.mark`（改用 `exit(99)` / `setTimeout(...)`）并设置 `timeout_ms` 超时：

```js
await eval("(async () => { await shared; seen.push('late'); exit(99) })()")
```

- 在 Go 测试中复核宿主调用计数与 `InterruptTop()` 时，由 Go 侧通过 `mode.NewHostFunc` 注入计数宿主桩 `inputs.mark`，并在超时或 `s.InterruptTop()` 下执行：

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
| `await eval("(async () => { await shared; seen.push('late'); inputs.mark() })()")` | `ok123` | `ok!` | `1,late,2,3`（仍有纯 JS 写入） | `0`（参数提取与 handler 前拒绝） |
| `await (0, eval)("(async (p, seen, mark) => { await p; seen.push('late'); mark() })")(shared, seen, inputs.mark)` | `ok123` | `ok!` | `1,late,2,3`（仍有纯 JS 写入） | `0`（参数提取与 handler 前拒绝） |
| 上述动态 `eval` 内再经 `await`/`return`/`new Promise` 或多层嵌套 thenable（含 3+ 层与当前轮次并发）调用 `inputs.mark()` | `ok123` | `ok!` | 含 `late`（仍有纯 JS 写入） | `0`（不借用第 3 轮或第 1 轮授权） |
| `await eval("shared.then(() => { seen.push('late'); inputs.mark() })")` | `ok123` | `ok!` | `1,2,3`（无 `late`） | `0` |
| `await (0, eval)("(p, seen, mark) => p.then(() => { seen.push('late'); mark() })")(shared, seen, inputs.mark)` | `ok123` | `ok!` | `1,2,3`（无 `late`） | `0` |

正常完成轮次留下的后台任务（定时器、普通 Promise 与 `Promise` 子类嵌套 thenable 链）仍沿用其原始后台作用域与截止时间，不会借用结算轮次的前台权限；后续轮次主动调用之前保存的函数（含已取消轮次之前保存的闭包）按当前合法调用轮次执行，不受误伤。

### 2. 恢复执行后中断（与早期丢链现象对照）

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

**第 2 轮**设置 `timeout_ms=150`（或在 `spin` 内触发 `InterruptTop()`），预期收到软中断/超时：

```js
start()
await eval("(async () => { await shared; spin() })()")
```

**第 3 轮**检查原链与新订阅：

```js
const result = await Promise.race([tail, sleep(50).then(() => "pending")]);
[await shared, await first, result, seen.join(","), await shared.then(v => v + "!")].join("|")
```

#193 引入 `recoverDroppedReactions()` 后，第 3 轮实测结果（含同步结算 `const shared = new Promise(r => { start = () => r("ok") })` 与 `const task = eval(...); start(); await task`）均为原链完成、不再丢链：

| 第 2 轮的等待方式 | `seen` | `result` | 新订阅 |
| --- | --- | --- | --- |
| `start(); await eval("(async () => { await shared; spin() })()")` | `1,entered,2,3` | `ok123` | `ok!` |
| `start(); await (0,eval)("(async (p,f)=>{await p;f()})")(shared,spin)` | `1,entered,2,3` | `ok123` | `ok!` |
| 同步结算 `const task = eval("(async () => { await shared; spin() })()"); start(); await task` | `1,entered,2,3` | `ok123` | `ok!` |
| `start(); await (async () => { await shared; spin() })()` | `1,2,3,entered` | `ok123` | `ok!` |
| `start(); await eval("shared"); spin()` | `1,2,3,entered` | `ok123` | `ok!` |
| `start(); await eval("shared.then(spin)")` | `1,entered,2,3` | `ok123` | `ok!` |

## 原因与测试边界

- goja 的 `Runtime.eval` 自行编译字符串，绕过 doro 对提交正文和 CommonJS 的 [await 处理](internal/engine/rewrite.go)；其原生 `asyncRunner.step` 直接调用 `Promise.addReactions`，也绕过 [显式 then 回调的中断保护](internal/engine/promise.go)。因此纯 JS 续体在“等待期间取消”后仍可能恢复并写入 `late`。
- 在宿主准入与作用域边界上，[promise.go](internal/engine/promise.go) 与 [eventloop.go](internal/engine/eventloop.go) 通过 `loopAsyncTracker` 为原生续体恢复作用域，对普通 `Promise` 及标准 `Promise` 子类经 `subscribeTracked` 与 `adoptThenable` 跟踪嵌套 thenable，在共享微任务排空中用配对的起止标记、按存活标记序列号递增重装的 `waveGuard` 与单次 `waveCarry` 隔离未跟踪的原生 `newPromiseResolveThenableJob`，并在内部标记注册窗口内通过 `markingScope` 暂存并补发软中断；[hostfunc.go](internal/engine/hostfunc.go) 分两阶段拦截迟到宿主调用：
  1. **参数提取前**：检查 `currentScopeCanceled()`（超时或 `InterruptTop()` 标记的作用域取消记录），已取消轮次的 `wrapHostFunc` 调用在 `extractJSArgs` 之前直接拒绝，不触发参数 getter；
  2. **参数提取后、handler 派发前**（`stopDispatch` 及异步 goroutine 入口）：再次检查 `isScopeCanceled()` 及 `hostLifetime` 的终止/截止时间/`frameCtx` 状态，确保普通执行失败或已过期轮次的新宿主调用同样不会进入 Go handler（注：未标记作用域取消的普通失败轮次仍可能在派发拦截前先执行纯 JS 参数 getter）。
- 当运行中的原生动态续体发生软中断触发 goja `leaveAbrupt` 清空剩余微任务队列时，[eventloop.go](internal/engine/eventloop.go) 与 [promise.go](internal/engine/promise.go) 的 `recoverDroppedReactions()` 会在 `runJobSafe` 退出时重排存活轮次尚未启动的已结算 `pendingSubs`（普通 `.then` 链、标准子类 `.then` 链、thenable 采纳与 `gateAwait` 观察者）。但若存活轮次自身也依赖未受 `subscribeTracked` 保护的原生 `eval` `await` 或自定义 `[Symbol.species]` 异构子类回调，仍不在队列恢复覆盖范围内。

常规与回归测试位于 `mode` 目录，可执行：

```sh
go test -race -count=1 ./...
go test -count=20 -run '^(TestCrossTurn|TestInterruptAfterAwaitKeepsSharedChain|TestInterruptedSubscriberLeavesSharedHostPromiseIntact)' .
go test -count=20 -run '^TestInterruptDuringNativeMarkerRegistrationIsDelivered$' ./internal/engine
```

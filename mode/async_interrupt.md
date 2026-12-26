# 跨轮 Promise 与动态 `eval` 的软中断（#193）

在 `mode` 使用的 goja `9812e7653544` 上，动态 `eval` 中的原生 `await` 恢复后若发生软中断，其他轮次的 Promise 链可能一直挂起。窗口仍能执行代码，已完成的源 Promise 也能再次读取。继续等待链尾无法找回丢失的回调。涉及外部写入时，先核对操作是否已完成，避免重复提交。

## 在 `run_code` 中复核

每组使用一个新的命名窗口，组内沿用同一 `session`。确认超时后 `session_id` 和 `vm_generation` 保持不变。以下代码仅操作窗口内的变量和定时器。

**第 1 轮**保存三段链。用 `trigger` 让第 1 轮的定时器在第 2 轮订阅后才结算 `shared`，避免依赖两次提交之间的时间间隔。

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

**第 2 轮**设置 `timeout_ms=150`。`spin()` 最多运行约 1 秒，用来触发执行中的软中断。预期收到 `timeout`。若下一轮看不到 `entered`，说明中断发生得太早，需重新试验。

```js
start()
await eval("(async () => { await shared; spin() })()")
```

**第 3 轮**用有界等待检查原链，并给同一个源 Promise 添加新订阅。

```js
const result = await Promise.race([tail, sleep(50).then(() => "pending")]);
[await shared, await first, result, seen.join(","), await shared.then(v => v + "!")].join("|")
```

实测得到 `ok|ok1|pending|1,entered|ok!`。再次提交 `await Promise.race([tail, sleep(50).then(() => "pending")])` 仍得到 `pending`。

保留第 2 轮的 `start()`，仅替换下一行，可对照中断位置和旧链结果。

| 第 2 轮的等待方式 | `seen` | `result` |
| --- | --- | --- |
| `await (0,eval)("(async (p,f)=>{await p;f()})")(shared,spin)` | `1,entered` | `pending` |
| `await (async () => { await shared; spin() })()` | `1,2,3,entered` | `ok123` |
| `await eval("shared"); spin()` | `1,2,3,entered` | `ok123` |
| `await eval("shared.then(spin)")` | `1,entered,2,3` | `ok123` |

## 另外两种时序

- **等待期间超时**。第 2 轮仅提交 `await eval("(async () => { await shared; seen.push('late') })()")`，把 `start()` 移到第 3 轮开头。旧链得到 `ok123`，但已超时的动态函数仍写入了 `late`。改用 `await eval("shared.then(() => seen.push('late'))")` 时没有这次写入。
- **等待方同步结算**。第 1 轮把声明 `trigger` 和 `shared` 的两行换成 `const shared = new Promise(r => { start = () => r("ok") })`。第 2 轮提交 `const task = (async () => { await shared; spin() })(); start(); await task`。当前普通提交得到 `1,2,3,entered` 和 `ok123`。把 `task` 的初值换成 `eval("(async () => { await shared; spin() })()")`，仍会得到 `1,entered` 和 `pending`。

## 原因与测试边界

goja 的 `Runtime.eval` 自行编译字符串，绕过 doro 对提交正文和 CommonJS 的 [await 处理](internal/engine/rewrite.go)。`asyncRunner.step` 直接调用 `Promise.addReactions`，也绕过 [显式 then 回调的中断保护](internal/engine/promise.go)。`AsyncContextTracker` 只传递执行上下文，无法单独拦截原生回调的中断。中断传到宿主时，`Runtime.leave` 停止执行当前批次，`leaveAbrupt` 清空后续队列。已经结算的源 Promise 不会再次调度这些回调。

`mode` 的独立宿主调用探针也复现了这一点。第 1 轮的宿主调用返回 `ok`，第 2 轮从动态 `await` 恢复后调用 `InterruptTop()`。第 1 轮的第一段得到 `ok1`，同批中排在中断后的订阅未执行，两次等待链尾均超时。另一个定时器和新订阅正常完成。普通提交和 CommonJS 对照均得到 `ok123`。

常规测试覆盖可用的写法。在 `mode` 目录运行 `go test -count=1 -run '^(TestInterruptAfterAwaitKeepsSharedChain|TestInterruptedSubscriberLeavesSharedHostPromiseIntact)$' .`。上面的手动复核用于观察限制，修复后应检查旧链能否完成、已取消的函数是否停止写入。

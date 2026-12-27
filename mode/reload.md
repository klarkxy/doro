# CommonJS 重载的缓存与异步边界

`require.reload(name)` 同步初始化一个已加载的本地模块。对于 JS 模块，只有读出 `module.exports` 并成功写入 `module.loaded` 后才提交。候选失败时保留原实例、原有依赖和原配额，放弃本次新增的依赖、绑定和计费。旧引用仍可用。导出 Promise 时，重载不会等待它结算。

## 循环读取与配额

同一调用方用同一模块名或相对路径读取时，首次成功的读取决定目标。若导出 getter 重入，内层读取先成功就先建立绑定。读取正在初始化的模块时，绑定先暂存，等目标初始化成功后再提交。目标失败会撤销这次暂存，调用方失败则清除它建立的绑定，包括已经提交的循环绑定。失败实例留下的局部 `require` 仍可读取模块，但不能为下一实例写入绑定。

直接把 `require` 或 `require.reload` 传给 `Promise.then` 时，加载器在 JS 调用帧内完成本次缓存和配额结算。同一模块的后续加载复用已发布实例。初始化期间同步访问其他模块仍受模块数、字节数和深度限制。

## 回滚后仍会执行的代码

- 初始化期间登记的定时器会取消。已发起的异步宿主调用会收到取消信号，已排队的结果不再交付。外部操作可能已经发生。
- goja 的公开 `AsyncContextTracker` 会记录 Promise 订阅时的重载状态。回滚后，带有该状态的回调仍能读取已发布缓存、写入全局量或调用同步函数，但不能再登记 `setTimeout`、`setInterval`、`setImmediate`、`sleep` 或发起异步宿主调用。被拦截的 `sleep` 和异步调用返回保持未结算的 Promise。其他订阅者不受影响。
- 在当前 goja 版本 `9812e7653544` 中，`eval` 和 `Function` 自行编译的异步函数可在回滚后从原生 `await` 恢复。跟踪器能标记这次恢复，无法阻止 JS 语句执行或撤销其写入。不能据此保证整个回调被取消。
- 自定义 thenable 还有一处限制。对于 `Promise.resolve({ then(resolve) { /* ... */ } }).then(fn)`，goja 单独调用对象的 `then` 方法时没有传递订阅上下文。该方法本身创建的定时器可能存活，后续注册的 `fn` 仍按其订阅来源处理。这个限制也适用于普通源码。涉及长期任务或外部写入时，建议在重载成功后由调用方显式启动。

在 `mode` 目录运行以下回归。thenable 用例会报告显式清理前的定时器数量，并清理它创建的句柄。

```sh
go test -count=1 -v ./internal/engine -run 'Test(Reload|RequirePromiseCallback|RequireReadOnlyLoaded)'
```

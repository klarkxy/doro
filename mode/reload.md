# CommonJS 重载的缓存与异步边界

`require.reload(name)` 同步初始化一个已加载的本地模块。对于 JS 模块，只有读出 `module.exports` 并成功写入 `module.loaded` 后才提交。候选失败时保留原实例、原有依赖和原配额，放弃本次新增的依赖、绑定和计费。旧引用仍可用。导出 Promise 时，重载不会等待它结算。

## 循环读取与配额

同一调用方用同一模块名或相对路径读取时，首次成功的读取决定目标。若导出 getter 重入，内层读取先成功就先建立绑定。读取正在初始化的模块时，绑定先暂存，等目标初始化成功后再提交。若先读到的目标初始化失败，就按读取返回的先后顺序选用下一个成功的目标。调用方失败则清除它建立的绑定，包括已经提交的循环绑定。

初始化失败的模块、已回滚的候选及其新增依赖留下的局部 `require` 仍可读取模块，但不会为下一实例写入绑定。这些引用后续成功读取的目标只绑定到各自的失败实例。再次读取会复用该目标，重载仍须检查来源是否改变。

直接把 `require` 或 `require.reload` 传给 `Promise.then` 时，加载器在 JS 调用帧内完成本次缓存和配额结算。同一模块的后续加载复用已发布实例。初始化期间同步访问其他模块仍受模块数、字节数和深度限制。

## 普通加载失败时的定时器

普通 `require` 初始化失败（包括写入 `module.loaded` 失败）时，加载器移除失败实例，释放它占用的模块数和源码字节配额。已经成功的依赖仍在缓存中。普通加载不保证撤销定时器、宿主调用或其他副作用。定时器按轮次登记，同一轮中可能还有其他模块或依赖创建的任务，不能按整轮或登记先后一并取消。

例如，每次初始化先调用 `setInterval` 再冻结 `module`，首次失败后再试一次就可能留下两个后台定时器。建议在 `require` 成功后由调用方启动长期任务。必须提前启动时，调用方应保留句柄，失败后显式清理。

## 重载候选回滚后仍会执行的代码

- 初始化期间登记的定时器会取消。已发起的异步宿主调用会收到取消信号，已排队的结果不再交付。外部操作可能已经发生。
- 引擎在 MoeJS 上通过 `PublicPromise`、`subscribeTracked` 与 `wrapMicrotask` 记录每次 Promise 订阅和微任务注册时的重载状态（`asyncScope.reload`）。回滚后，带有该状态的回调仍能读取已发布缓存、写入全局量或调用同步函数，但不能再登记 `setTimeout`、`setInterval`、`setImmediate`、`sleep` 或发起异步宿主调用。被拦截的 `sleep` 和异步调用返回保持未结算的 Promise。其他订阅者不受影响。
- 候选通过 `Promise.prototype.then` 订阅时，回滚保护也覆盖派生 Promise 的同步结算，包括读取返回值的 `then` 属性，以及调用 `Symbol.species` 提供的成功或失败结算函数。即使没有提供回调，结算也沿用订阅的重载状态。引擎在订阅时包装这两个函数（`wrapScopedResolver` / `subscribeTrackedWithBridge`），并在每次微任务排空前通过 `clearExecScopeForDrain` 清理作用域，确保未跟踪续体不会借用重载候选或调用方的作用域；读取真实构造器或运行用户代码前会恢复临时属性，异常中断跳过退出路径时，事件循环在任务结束时统一清理残留上下文。
- 若无法安全接管构造器查找（例如 `constructor` 和 `Symbol.species` 同时锁定，或需穿过代理），保留 MoeJS 原生订阅语义。回调仍受保护，结算函数自行创建的任务可能存活。
- 在当前 MoeJS `v0.2.0-alpha.7` 运行时中，`eval` 和 `Function` 自行编译的异步函数可在回滚后从原生 `await` 恢复。这类未改写的原生续体在微任务排空时处于无归属（unattributed）作用域，无法发起异步宿主调用，但引擎无法阻止其纯 JS 语句执行或撤销其写入，不能据此保证整个回调被取消。
- 自定义 thenable 在普通源码与模块中均由 `PublicPromise` / `adoptThenable` 与 `<doro:await>.ret(...)` 跟踪订阅上下文；对于绕过 `PublicPromise` 的异构构造器或 `eval` 原生 `await` 中的自定义 thenable，若其 `then` 方法在无归属排空中运行，则可能执行纯 JS 副作用或保留外部影响。涉及长期任务或外部写入时，建议在重载成功后由调用方显式启动。

在 `mode` 目录运行以下回归。普通加载失败、锁定的构造器和 thenable 用例会报告显式清理前的定时器数量，并清理各自创建的句柄。

```sh
go test -count=1 -v ./internal/engine -run 'Test(Reload|CommonJS|RequirePromiseCallback|RequireReadOnlyLoaded)'
go test -count=1 . -run 'Test(BorrowFloorModuleError|ModuleErrorKeepsPrivateCause)'
```

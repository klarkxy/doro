# doro mode API 参考草案

[首页](README.md) · [命令行设计](CLI.md) · [讨论记录](history/README.md) · [窗口优先总单](https://github.com/klarkxy/doro/issues/72) · [交付计划](https://github.com/klarkxy/doro/issues/1)

本文描述 `doro mode` 运行时与 Host 窗口层的 v0.1 现行契约（CLI 入口与前端策略见 [README.md](README.md) 与 [CLI.md](CLI.md)）。字段名和错误码用于对齐样例，随实现验证；0.x 阶段不承诺公开 Go SDK 稳定性。以下 `exec`、`read` 等表示宿主操作，代码块里的 JS 在窗口内运行。宿主可把执行操作映射为单一 `run_code` 工具入口，`doro mcp` 即如此。

> **v0.1 契约范围。** v0.1 涵盖五层模型与 `Session ≠ VM`、Host 热 VM 池与两拍归档唤醒、同步 `exec`（含调用方期限与软中断）、发言权栈与 `ask`、第 3 节求值规则与窗口内置（`_`、`_n`、`_error`、`help`、`dir`、`sleep`、`exit`）、`session`/`doro`/`user` 窗口对象、`console` 与 `background_logs`、宿主登记的 CommonJS `require(name)`，以及机制层物理安全阀、多工作区与敏感路径护栏和 secrets v0.1。结果能转 JSON 的直接返回，否则返回有界预览并标明 `preview: true`；提交结束后残留定时器的日志和未处理 Promise 拒绝随下一次提交以 `background_logs` 返回。异步观察（`yield_time_ms`、`read`、`write`、`wait`、游标）、`npm` 包按需安装、完整 secrets 句柄与细粒度原位审批在 v0.1 稳定后再规划。

## 1. 五层模型、Session ≠ VM 与生命周期

窗口运行时与宿主层按五层切分职责：

| 层级 | 角色 | 核心职责 |
| --- | --- | --- |
| **L1 参与者（Participant）** | `user`、内置 `doro`、外部 Agent、脚本 | 窗口的平等使用者，通过唯一原语 `ask` 借出与归还发言权 |
| **L2 客户端（Client）** | TUI、CLI（`run`/`-p`）、MCP、ACP、未来 GUI、嵌入式宿主 | 协议适配、渲染折叠、前端执行期限、出口展示预算与确认交互 |
| **L3 宿主管理器（Host）** | `SessionManager`（v0.1 内嵌于各客户端进程，未来可升级为共享本地守护进程） | Session 注册表、热 VM 池调度、冷归档落盘与清理、能力与安全护栏装配 |
| **L4 会话 / 窗口（Session）** | 逻辑工作台 | 逻辑身份（`session_id`、名称、作用域）、每窗口 `cwd`/`env`、公共历史、归档记录与发言权栈 |
| **L5 虚拟机（VM）** | 可回收计算实例（JS 引擎 + 事件循环 + 活堆） | 仅提供 `Eval`、软中断与强制销毁，以及防宿主崩溃的物理安全阀 |

核心关系为：`Client ↔ Session` 为 `M:N`；`Session ↔ Participant` 为 `1:N`；**`Session ↔ VM` 为 `1 : 0..1`**——释放 VM 不等于销毁 Session。在 v0.1 中，Host 内嵌于各客户端进程内（`M:N` 并发共享发生在同一 Host 内，跨进程通过冷归档先后接力；跨进程同时实时 attach 留待后续共享本地守护进程提供）。

### Session 状态机与 Host 热 VM 池

逻辑 Session 的状态机为 **`Hot ⇄ Archived → Closed`**（`Hot` 也可经显式关闭直接转入 `Closed`）：

- **`Hot`**：挂有 1 个活 VM，保留运行中的堆变量与模块缓存；每次为同一 Session 挂起新 VM 时递增 `vm_generation`。
- **`Archived`**：活 VM 与后台定时器已释放，但逻辑身份、`cwd`/`env`（已剔除密钥）、轮次序号、公共历史与归档记录保留。
- **`Closed`**：会话终结，释放 VM、队列、命名表项并清理/墓碑化对应归档索引（避免后续同名提交误命中已关闭会话的旧归档）。匿名一次性调用（如 `doro run`，或在对外暴露 `session` 参数的宿主/`doro mcp` 调用中省略 `session`）执行结束后直接 `Closed`，不进入命名表与归档。内置 Agent 前端（TUI、`-p`、ACP）的 `run_code` 工具本身不暴露 `session` 入参，由宿主在工具参数之外为当前会话隐式绑定持久 `session_id`（`doro -p` 整次任务复用该会话并在任务结束后关闭；交互式前端若显式关闭当前会话，由前端决定结束界面或新建会话重绑）。

Host 不限制逻辑 Session 总数，通过内存中的**热 VM 池**调度活跃计算实例：

- `MaxHotVMs` 默认 **`64`**，`IdleTTL` 默认 **`30m`**（CLI/JSON 配置中均可设为 `0` 表示关闭限制；Go 结构体保留零值走默认并用显式字段表达不限）。`IdleTTL` 与满载 LRU 共享同一套「可安全驱逐」判定：仅对空闲（`!busy`、发言权栈为空且无不可中断宿主调用运行中）的 Session 执行降级；`IdleTTL` 从最后一次前台提交完成起算，不被残留 `setInterval` 续命，也绝不中途回收正在运行的任务。
- 热池满载时，Host 仅按 LRU 将最久未用的可驱逐 Session 降级为 `Archived` 让出 VM，**绝不打断正在执行或持有发言权栈的 VM**。
- 仅当热池已满且不存在可驱逐槽位时，才返回可重试的并发过载错误（`ErrPoolBusy`）。

### 冷归档与两拍归档唤醒

- **冷归档落盘**：默认保存在 `~/.doro/sessions/`（当前用户私有权限，如目录 `0700`、文件 `0600`，且解析后的归档根目录纳入默认 `fs` 读写保护；默认保留 **7 天**，支持配置目录、保留期或关闭落盘），按工作区集合或显式 `namespace` + 会话名隔离索引（会话创建时绑定作用域，不随 `cd()` 漂移），避免不同项目同名会话串台。归档必存元数据（`session_id`、名称、归档时间与原因、`vm_generation`）、当前目录 `cwd`、与其不同时的初始目录 `initial_cwd`、过滤敏感键后的显式环境覆盖项 `env` 和显式删除的变量名 `unset_env`、公共历史记录以及顶层绑定清单（变量名、`isConst`、类型/大小摘要）；对纯 JSON 可序列化且未超体积阈值（如单变量 `<= 1 MiB`、整会话 `<= 8 MiB`）的顶层绑定可附带轻量快照供 `session.restore()` 按需取回，闭包/Promise/宿主句柄/超大值明确标注未归档原因。进程优雅退出时自动归档活跃命名会话。
- 归档不复制宿主的完整环境。新 VM 在宿主提供的基础环境上重放删除和覆盖操作。新写入的 v1 归档采用紧凑 JSON 并以换行结尾，仍可读取旧的缩进格式。旧档缺少 `initial_cwd` 时以原 `cwd` 为初始目录。
- **两拍唤醒（面向无时间感的模型 `run_code` 提交，如 `doro mcp`、ACP 或接入已归档命名会话的 Agent）**：模型没有墙钟时间概念，首次调用命中 `Archived` Session 时，Host **不执行本次提交的 `code`**（避免基于已失效变量产生半截副作用），而是在**同一个旧 Session 下**挂好新空 VM（`vm_generation + 1`，延续原 `session_id`、`cwd`/`env`、轮次序号与 `session.history()`），返回轻量 `status: "session_archived"` 提示，告知旧 VM 已归档、本次代码未执行、新 VM 已就绪以及旧绑定清单与历史入口。下一次调用无需额外参数，直接在新 VM 上续跑。宿主级 `close` 操作或管理通道关闭 `Archived` Session 时直接由 `Archived → Closed`（不分配新 VM，并清理/墓碑化对应归档索引以免后续同名提交误命中）。
- **人类交互客户端（TUI）**：打开或 attach 到 `Archived` Session 时直接挂好新 VM 并展示归档横幅，不拦截第一行输入。
- 在 `doro mcp` 中传 `session: "new"` 会分配唯一名称，适合多个调用方并行工作。后续可传回收据中的 `session` 或 `session_id`，省略则创建一次性窗口。

## 2. 提交代码、执行期限与打断语义

~~~json
{
  "action": "exec",
  "session": "checks",
  "code": "const failed = inputs.rows.filter(x => !x.ok)\nfailed.length",
  "inputs": {"rows": [{"name": "parser", "ok": false}]},
  "timeout_ms": 120000
}
~~~

| 字段 | 行为 |
| --- | --- |
| `session` | 仅对外暴露会话寻址的宿主 / `doro mcp` 入参：可传窗口名称、已分配的 `session_id` 或保留字 `"new"`（分配全局唯一新会话）；省略时按匿名一次性窗口处理，用完即 `Closed`。内置 Agent 前端（TUI、`-p`、ACP）的 `run_code` 工具仅暴露 `code` 与 `inputs`，由宿主隐式绑定持久 `session_id` |
| `code` | 一次提交的源码。语法或运行错误都不会触发自动重跑 |
| `inputs` | 本次提交的数据快照。省略时按空对象处理。宿主可额外绑定函数代理，普通 JSON 不能声明权限或伪造函数 |
| `timeout_ms` | 可选。由调用方或客户端前端提供的本次执行期限。**窗口本身不内置默认超时**；省略时由外层 `ctx` / 前端策略决定（例如 TUI 中人的交互提交与 `doro run` 默认无超时，内置 Agent 单次 `run_code` 默认 30s，`doro mcp` 默认 120s 且支持单次 `timeout_ms` 覆盖或 `--timeout 0` 不限） |
| `yield_time_ms` | 后续异步观察扩展：`0` 表示提交即返回，到期后凭执行 ID 继续观察 |

一次完成的示例回执如下（ID 为示例值，实际调用以返回的标识为准）：

~~~json
{
  "session_id": "s1",
  "vm_generation": 1,
  "execution_id": "e1",
  "index": 1,
  "status": "completed",
  "has_result": true,
  "result": 1,
  "truncated": false
}
~~~

`completed`、`failed`、`interrupted`、`session_archived` 描述前台结果；在异步观察扩展下，另有 `queued`、`running`、`waiting_input`、`waiting_approval` 表示执行尚未结束。普通异常不影响后续提交。

### 统一打断语义（先软中断，后硬销毁）

无论是前端 Ctrl+C、调用方取消 `ctx` 还是前端 `timeout_ms` 到期，窗口机制层只提供同一种两级打断语义（由前端决定取消目标作用域：单次 `timeout_ms` 或人的 Ctrl+C 取消对应的顶层提交，程序主动取消子 `ask` 时仅取消该子帧）：

1. **软中断（默认优先）**：直接中止目标执行帧，**Session、活 VM 与已有变量全部保留**；回执以 `interrupted` 标明执行在半途被打断、部分状态可能已改变，后续可继续在原窗口提交代码。**被中断帧自身无法通过 JS `try/catch/finally` 吞掉中断信号**：同步 JS（如死循环）通过 VM 级软中断直接退栈；挂起在顶层 `await` 或异步宿主调用上的被中断帧通过轮次中止门控拦截，保证在回执 `interrupted` 返回前即彻底停止、不会在后续轮次意外恢复，且该轮挂起的定时器按轮次作用域取消。只有**未被中断的外层帧**在等待一个被单独取消的子 `ask()` 时，才会收到可在其自身 `try/catch` 中捕获的 Promise 拒绝。
2. **硬销毁（宽限期兜底）**：仅当被中断帧卡在不可中断的宿主调用中超过可配置的宽限期（从首次软中断发出起算，目标帧停止即取消计时），或前端在卡住期间显式发出二次强制中止时，才销毁当前 VM。硬销毁会连带终止发言权栈上的全部活动帧并向上返回 VM 失效错误；回执明确标明旧 VM 已硬销毁/旧堆已清空（逻辑 Session 身份与历史记录仍保留，与 `Closed` 终态区分），后续提交由 Host 在同一逻辑 Session 下挂载新空 VM（`vm_generation + 1`）。

### 跨轮等待与宿主调用

同一窗口里，定时器和 Promise 回调通过闭包访问定义它们时的 `inputs`，宿主调用受注册轮次的期限约束。例如第一轮保存 `const source = sleep(1000)`，第二轮保存 `const saved = source.then(() => Promise.resolve({then(resolve) { resolve(inputs.work()) }}))`，第三轮提交 `await saved`。即使由第一轮的定时器唤醒，`work` 仍属于第二轮。第二轮已正常返回时，调用以后台身份运行，第三轮的等待不会延长原期限，也不会授予前台发言权。

前台失败会取消该轮已启动的宿主工作。遗留回调仍可处理拒绝，但不能借用其他轮次的身份重新启动宿主工作。派发前还会检查借用帧是否已结束，以及上下文装饰器给出的更早期限是否已过。

提交正文与 CommonJS 中的 `await`、`for await` 可以在独立的事件循环任务中恢复。跨轮回调可能在当前微任务批次之后、下一个定时器之前执行。引擎等这些续体和同批微任务完成后再报告未处理拒绝。在这之前补上的 `catch` 不会产生后台误报。自定义 Promise 构造器与 `Symbol.species` 使用 goja 原生解析器。goja 没有为任意 thenable 的每一步接管提供作用域通知，涉及多轮交错的自定义解析逻辑时，建议把宿主调用放在显式 `.then` 回调或提交正文的 `await` 之后。

> **共享 Promise 的中断限制（#193）**　`eval` 字符串内的原生 `await` 由 goja 编译。等待期间被软中断，动态函数仍可能在源 Promise 结算后恢复。恢复执行时被软中断，同批中其他轮次的回调可能丢失，使派生 Promise 一直挂起。跨轮共享结果时，可把等待放在字符串外（如 `await eval("shared")`），或用显式 `.then` 注册同步回调。详见[复现步骤与对照结果](mode/async_interrupt.md)。

## 3. 求值规则与窗口内置

~~~js
const rows = inputs.rows
const bad = rows.filter(row => !row.ok)
if (!bad.length) return []
bad.map(row => row.name)
~~~

- 单表达式或末尾表达式产生最终值。`return` 可提前结束，顶层允许 `await`。返回 Promise 时等待它完成。仅声明变量或裸 `return;` 不产生结果。`has_result` 区分无结果与 `undefined`、`null`、`false`、`0`。末尾是赋值表达式（`x = 1`、`a.b = 2`、`x += 1`）时不自动返回，需要取值时请写 `return`。
- 代码只解析一次，失败不换写法重试。单独提交对象字面量须写成 `({a: 1})` 或 `return {a: 1}`。语法错误完全不执行，错误行列对应提交的原文。
- 单轮使用 JS 的词法规则。跨轮可重新声明同名全局变量、函数和类，以最近一次成功绑定为准。`const` 跨轮仍只读：直接赋值抛 `TypeError`，覆盖时重新写 `const` 或 `let`。初始化失败保留旧绑定；已发生的对象修改或外部操作不会自动回滚。
- 已定义的函数读取最新全局绑定。局部闭包、旧对象引用以及每轮独立的 `inputs` 保留原有语义。回调不会意外拿到下一轮的输入。
- 宿主函数默认异步，可作为模块成员或 `inputs` 的成员传入。代理到期或撤权后，再次调用会失败。`try/catch` 可处理常规 JS 异常、宿主调用业务报错，以及未被中断的外层帧等待被单独取消的子 `ask()` 时收到的 Promise 拒绝；被中断帧自身的软中断与 VM 硬销毁均直接退栈，不进入该帧的 `try/catch/finally`。

### 窗口内置接口（机制层，所有宿主均有）

| 窗口内接口 | 语义 |
| --- | --- |
| `_` | 最近一次成功产生的结果（执行失败不覆盖；用户主动给 `_` 赋值后不再自动覆盖） |
| `_n`（如 `_1`、`_2`） | 第 n 轮产生的结果，按引用保存在当前活 VM。`doro mcp` 的 `turn_seq` 和交互窗口的公共轮次在重置、归档唤醒后继续递增。ACP 的执行回执沿用每代 VM 各自编号。出口预览或截断不改变原值，VM 重建会释放旧 `_n`。可用 `session.history()` 查看保留的历史摘要，用 `session.restore()` 取回可恢复的已归档绑定 |
| `_error` | 最近一次执行抛出的错误对象 |
| `help(x)`、`dir(x)` | 无参时列出当前窗口全部全局量与可用模块（未登记能力标明不可用及原因）；有参时输出宿主登记说明或普通对象自有成员。挂载 `fs` 后可用 `help("fs")` 查看方法，用 `help(require("fs").grep)` 检查参数和返回结构。只读、有界，不触发 getter；遇到 `Proxy` 默认输出有限占位说明而不展开成员。常见误用（如 `fs.readFileSync`）在报错中直接给出正确写法 |
| `help.search(query, offset?)` | 按当前窗口的名称、来源、用途和别名检索。空字符串可浏览目录，查询最多 512 个 UTF-8 字节，空格分词须全部命中。每页最多 12 项，先看 `matches`，用 `help(match.id)` 查看详情。若 `truncated`，传回同一查询和 `nextOffset`。若 `partial`，有来源离线或索引不完整，`total` 仅统计当前索引中的命中。目录更新后从头查询。登记状态不保证实际调用获准。 |
| `sleep(ms)` | 异步等待指定毫秒数，响应软中断 |
| `exit(code?)` | 请求结束当前会话或脚本，具体退出行为由前端决定 |
| `console.log(...)`、`console.error(...)` | 产生带序号和来源的日志或错误记录 |

> 后续异步观察扩展（post-v0.1）还规划了 `emit(value)`、`await input(prompt)`、`In[n]`/`Out[n]` 与 `inspect(value, options)`。

## 4. 参与者、发言权栈与窗口对象

### 参与者平等与发言权栈（Floor Stack）

窗口同一时刻仍只允许**发言权栈顶**的一位参与者执行代码，其他并发提交返回 `ErrBusy`。

窗口的执行权建模为**发言权栈**：所有参与者（`user`、内置 `doro`、后续子 Agent）实现同一参与者接口（`name`、`ask`、`status`），唯一原语是 `ask`——把发言权借给对方，等对方在同一个窗口里完成零到多轮执行并给出答复后，再拿回发言权继续运行。

- 外层代码在 `await other.ask(msg)` 处挂起期间，`other` 成为栈顶，可向同一窗口和同一活 VM 提交代码、读写共享变量；完成后答复作为外层表达式结果返回。
- `_n` 编号跨嵌套全局递增；执行上下文（取消 `ctx`、定时器作用域、日志帧与宿主句柄范围）按嵌套帧成对压栈与出栈，确保日志、结果与错误准确归属当前栈顶帧，事件流记录每轮提交的发起者。
- 检测到循环 `ask`（如直接自问或 `doro` 经其他参与者回调自身）时明确报错；交互式人机嵌套（如 `user → doro → user.ask`）允许在最大栈深约束下重入。
- 软中断沿发言权栈展开：程序主动单独取消子 `ask()` 时仅中止子帧（未被中断的外层帧收到可捕获的 Promise 拒绝）；前端超时或人的 Ctrl+C 取消顶层提交时，自顶向下按 LIFO 顺序级联中止受影响的栈帧，被中断帧自身不可通过 `try/catch` 吞掉终止信号。
- **Subagent 客户端边界**：多 Agent / 子 Agent 扩展（`doro.new` / `doro.fork` / `@`）明确限定为 TUI / GUI 专属特化能力，**MCP 与 ACP 不开放 subagent 能力**。

### 窗口与参与者对象

窗口设置与控制都用合法 JS 完成，按作用对象分组。**任何窗口内对象都不可提权**：能力集、工作区范围、信任模式与模型密钥只能通过启动参数或宿主配置设定。

| 对象 / 方法 | 登记时机 | 语义 |
| --- | --- | --- |
| `session.status()` | 跨客户端统一提供 | 只读返回当前工作目录、已挂模块、能力、信任状态、会话状态与 `vm_generation` |
| `session.history()`、`session.show(n)` | 跨客户端统一提供 | 查看公共执行历史，或展开第 n 轮完整记录 |
| `session.save(file)` | TUI / 交互宿主（须具备写文件能力并受工作区与敏感路径护栏约束） | 按发起调用时的目录解析相对路径，将整个会话导出为带注释的合法 JS 文件；零模块 `doro mcp` 不提供隐式宿主写盘 |
| `session.set({...})` | TUI / 交互宿主 | 调整显示折叠等非提权设置 |
| `session.archive()` | 跨客户端统一提供 | 只读返回最近一次归档的元数据、顶层绑定清单与旧历史入口 |
| `session.restore(names?)` | 跨客户端统一提供 | 按需从冷归档轻量快照恢复可序列化顶层变量，并报告不可恢复项 |
| `session.reset()` | 跨客户端统一提供 | 本轮结束后重建 VM（`vm_generation + 1`），保留逻辑 Session 身份、当前目录、环境变更与历史，清空旧 VM 中的变量和结果 |
| `session.close()` | 跨客户端统一提供 | 显式关闭当前 `Hot` Session 并释放 VM（对已 `Archived` Session 的关闭通过宿主级 `close` 操作直接由 `Archived → Closed`，不唤醒新 VM） |
| `doro.ask(msg)` | 接入内置 Agent 时 | 将发言权借给 `doro` 并等待答复（TUI 中纯注释 `// ...` / `/* ... */` 即其语法糖） |
| `doro.set({ model })` | 接入内置 Agent 时 | 仅允许在已配置的模型列表中切换，不接受 `api_key`、`endpoint` 或信任提权 |
| `doro.status()`、`doro.compact()`、`doro.forget()` | 接入内置 Agent 时 | 查看 Agent 状态，压缩或清空 Agent 私有上下文 |
| `user.name`、`user.status()`、`user.ask(prompt)` | 参与者接口 | 向人提问并借出发言权：TUI 在嵌套位置出现提示符（注释返回字符串，表达式返回值），ACP 映射为客户端提问（见 [#54](https://github.com/klarkxy/doro/issues/54)），无人值守入口（`-p`、`run`，含无回答通道的 `-p --json`）抛出可捕获异常（`--json` 同步发出提问事件）。无 `set`/`compact`/`forget` |

### 能力层全局辅助（登记对应能力时提供）

当宿主启用文件与命令能力时，窗口内提供跨平台一致的 JS 语法糖，底层均为 Go 宿主函数：

- `` $`...` ``：`exec.run` 之上的模板语法糖，**不经过 shell**（基于 `strings.raw` 保留反斜杠、按空白与单双引号拆分、数组插值展开为多参数、不做 glob/`$VAR`/`~` 展开，插值不注入，打断时终止整棵进程树），返回可链式调用的 thenable，结算结果为 `{stdout, stderr, exitCode}` 并提供 `.text()` / `.json()` / `.lines()` / `.nothrow()` / `.bytes()`；非零退出默认 reject，`.nothrow()` 关闭默认拒绝。
- `cd(dir)` 同步改变当前窗口的目录，`pwd()` 查询当前位置。不会改变宿主进程的工作目录或工作区边界。`fs.*`、`glob` 与 `exec.run` 在派发时确定目录，之后的 `cd()` 不影响在途调用。
- `coding` 提供 `glob(pattern)` 和极简 `process`（`argv`、每窗口独立可写的 `env`、`exit(code)`、`cwd()`）。`exec.run` 在发起时捕获该窗口的子进程环境。`readonly` 仅提供 `fs.read/list/grep/glob/stat` 与 `require("readonly")` 中的目录和文件查询能力。

## 5. 机制安全阀与客户端出口预算

为避免把「进窗口做大体积数据处理」和「出窗口给模型/终端看」混为一谈，运行时将限制明确拆成两层：

- **机制层与能力层（物理安全阀）**：仅用于防止宿主进程 OOM、栈溢出或挂死，支持配置调整。
- **客户端层（出口展示预算）**：由各前端按受众决定折叠、截断与超时；截断永不修改窗口中 `_n` 与变量保存的原值。

| 维度 | 机制 / 能力层默认安全阀 | 客户端出口示例 |
| --- | --- | --- |
| 执行期限 | **窗口不内置默认超时**，由前端传入 `ctx` / `timeout_ms` | TUI / `run` 无超时；内置 Agent 30s；`doro mcp` 默认 **120s**（支持单次覆盖与 `--timeout 0`） |
| JS 调用栈 | `MaxCallStackSize = 1024`（真死递归返回可恢复 `RangeError`） | — |
| 跨边界数据（`InputLimits`） | `32 MiB` / 深度 `128`（CLI/JSON 配置支持 `0` 不限；Go 结构体零值走默认） | `doro mcp` 结果默认 `64 KiB`、日志 `32 KiB`，截断提示在当前活 VM 的 `_n` 取完整值 |
| CommonJS `ModuleLimits` | 深度 `64` / 模块数 `512` / 总源码 `32 MiB` | — |
| 文件与检索（`fs.*`） | `fs.read` 默认 `4 MiB` / 硬顶 `32 MiB`；`fs.list` 默认 `2000` / 硬顶 `50000` 项；`fs.grep` 默认 `500` 条 / 单文件扫描 `16 MiB` | TUI 按终端高度折叠，提示 `session.show(n)` / `_n` |
| 命令执行（`exec` / `$`） | 不设固定时间硬顶（跟随外层 `ctx` 或显式 `timeoutMs`）；单流 stdout/stderr 默认 `4–8 MiB` / 硬顶 `32 MiB` | 同上 |
| 下游 MCP 桥接 | `maxMCPResultBytes` 默认 `16 MiB`（可配置） | 同上 |

## 6. 异步观察操作（后续扩展）

以下异步观察操作留待 v0.1 稳定后规划（宿主级 `close` 已作为第 1 节 Session 生命周期基本操作在 v0.1 提供），不改变上述软中断与 `Session ≠ VM` 语义：

| 宿主操作 | 用途 |
| --- | --- |
| `list` | 列出有权看到的窗口、前台状态、VM 生命周期与后台活动摘要 |
| `read` | 按 `after` 游标增量读取，可按执行 ID、流或末尾条数筛选 |
| `write` | 向指定输入请求提供内容，不会作为新 JS 执行，也不能回答权限审批 |
| `wait` | 等待完成、新输出、匹配项或需要输入等条件。支持多个目标的 `any` 和 `all` |

~~~json
{
  "action": "wait",
  "targets": [{"session_id": "s1", "execution_id": "e2", "after": 1}],
  "on": "output",
  "pattern": {"text": "Server started"},
  "mode": "any",
  "yield_time_ms": 5000
}
~~~

`read`、`wait`、`write` 不排在前台代码之后。只从指定游标之后匹配，允许文本跨输出块；等待到期只结束观察，不打断窗口执行。缓冲淘汰时明确报告缺口和可读起点，各调用者独立维护游标。

## 7. CommonJS 与 npm

~~~js
const rules = require("review-rules") // 由宿主提供
const report = await rules.check(inputs.text)
return report.slice(0, 5)
~~~

| 接口 | 阶段 | 语义 |
| --- | --- | --- |
| `require(name)` | v0.1 | 按宿主登记模块同步取得模块，加载成功后在本活 VM 内复用实例 |
| `require.resolve(name)` | 后续扩展 | 查询可见的来源身份；不得泄露宿主私有路径 |
| `require.list()`、`require.available()` | v0.1 | 分别列出已加载和当前可直接加载的包 |
| `require.reload(name)` | 后续扩展 | 显式重新初始化当前目标。成功后更新本窗口缓存，失败保留旧实例。不递归更新，不自动升版 |
| `require.dependencies()` | 后续扩展 | 读取已解析版本摘要。完整依赖锁的持久化由宿主负责 |
| `require("npm")` | 后续扩展 | 提供异步的 `search`、`info`、`versions`、`readme`、`install`，来源为配置的 Registry |

使用 `module.exports` 或 `exports` 导出。无静态或动态 `import`、ESM 转译或原生扩展。双入口包只选 CommonJS。宿主私有名称解析失败不能自动查询公网。

## 8. Secrets 原则、敏感护栏、审批与错误

### Secrets 原则

- **API key 不经过窗口（v0.1 见 [#81](https://github.com/klarkxy/doro/issues/81)）**：模型网关与 API key 只能由用户级配置文件或环境变量提供；在读取模型配置的入口中，工作区 `.doro.json` 含 `api_key` 或 `base_url`（含空字符串）时启动报错并指路（`doro mcp` 等不读取模型配置的入口不受影响），`doro.set()` 拒绝 key 与 endpoint。v0.1 将 doro 自身模型 key（`DORO_API_KEY`、`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`OPENAI_API_KEY`、`GEMINI_API_KEY` 及当前生效配置的模型 key）从 `process.env` 与 `$`/`exec` 子进程环境中剔除（下游 stdio MCP 服务如需独立凭据由其显式配置传入，不隐式继承 doro 自身模型 key），并在宿主返回给窗口及出口结果、日志、错误、归档前将原值打码为 `***`（其他无关环境变量在 v0.1 保持原样）。在进程隔离（[#5](https://github.com/klarkxy/doro/issues/5)/[#7](https://github.com/klarkxy/doro/issues/7)）落地前，`exec`/`$` 不受 OS 沙箱约束，建议通过个人网关接入、让 doro 仅持有低价值本地令牌。
- **完整 secrets（后续版本）**：规划只进不出的 `secrets` 对象与不透明句柄，以及通用敏感环境变量脱敏（[#82](https://github.com/klarkxy/doro/issues/82)）。
- **内容过滤归个人网关**：会话文本与工具结果中的业务敏感内容过滤交给个人网关处理，doro 不做内容审查。

### 多工作区与敏感目标护栏

- 支持一次配置多个工作区（CLI 重复 `--workdir` 或用户级配置 `workdirs`）；未开启 `--confine-workdir` 时，`fs.*` 相对路径随每窗口 `cwd` 移动并允许跨目录访问；开启 `--confine-workdir` 时，`fs.*`、`glob`、`cd` 与受控 `cwd`（含符号链接与 Windows NTFS Junction）严格约束在已配置工作区集合内。
- Host / `fs` 能力层默认启用可扩展的敏感目标护栏：
  - **禁写 / 禁删**：`.git/` 内部文件与目录、关键系统目录；
  - **默认读写保护**：`.env` 与 `.env.*`（放行 `.env.example` / `.env.sample` / `.env.template` 等明确模板）、`.doro.json`（模板除外）、所有解析后的用户级 doro 配置文件（含 `~/.doro/config.json`、`<UserConfigDir>/doro/config.json` 与显式 `--config`/`DORO_CONFIG` 路径）、解析后的冷归档目录（默认 `~/.doro/sessions/`）以及常见凭据与密钥路径（`~/.ssh/`、`~/.aws/`、`~/.gnupg/`、`*.pem`、`*.key`、`.netrc` 等）；
  - 拦截报错明确指出触发规则且不泄露敏感内容，支持通过用户级配置或显式 CLI 参数追加自定义受保护路径或放行规则（工作区 `.doro.json` 不可放宽默认护栏或扩大工作区集合）。在进程隔离（#5/#7）与命令级审批（#17）落地前，`exec`/`$` 子进程内部的文件访问不受 OS 沙箱约束。

### 审批与错误处理

已开放的函数可以正常导入和引用。实际操作发生时，运行时按 API 和参数预分类向宿主请求决策（v0.1 CLI 默认 YOLO，细粒度原位审批在后续版本 #17 落地）；通过后原位继续，拒绝时抛出可捕获异常。安装包不等于同意包内的外部操作。

| 典型情况 | 调用者应如何处理 |
| --- | --- |
| 找不到模块或模块格式不兼容 | 查来源、版本或更换包；不会静默切换加载器 |
| 命中已归档会话（`session_archived`，MCP 两拍唤醒） | 本次代码未执行，新空 VM 已在同一 Session 下就绪；按需调用 `session.archive()` / `session.restore()` 后直接重发续跑 |
| 并发冲突（`ErrBusy`）或热池无可驱逐槽位过载（`ErrPoolBusy`） | 非发言权栈顶并发提交，或热池已满且不存在可驱逐空闲槽位；等待或退避重试，而非创建无限重放 |
| 软中断或前端执行超时（`interrupted`） | 窗口与变量通常保留，但中断发生在执行中途、部分状态可能已改变；核对状态后继续提交 |
| VM 硬销毁（宽限期满无法停止、二次强制中止或宿主回收） | 按回执确认 VM 已失效/重建，旧堆变量已清空，不可假定变量仍在（逻辑历史仍可查） |
| 敏感路径护栏拦截、普通 JS 异常或权限拒绝 | 查看触发的规则、错误位置与已执行动作，调整后再提交 |
| 等待到期（异步观察扩展） | 保留执行 ID 与游标，再次观察，避免重复提交 |
| 外部写入结果未知 | 先由宿主核对目标状态，禁止自动重放 |

# doro mode API 参考草案

[首页](README.md) · [命令行设计](CLI.md) · [故障排查](DOCTOR.md) · [快速开始（MCP](docs/quickstart-mcp.md) / [ACP](docs/quickstart-acp.md) / [TUI](docs/quickstart-tui.md) / [GUI](docs/quickstart-gui.md)）· [升级与回退](docs/upgrade-and-rollback.md) · [讨论记录](history/README.md)

本文描述 `doro mode` 运行时与 Host 窗口层的 v0.1 现行契约（CLI 入口与前端策略见 [README.md](README.md) 与 [CLI.md](CLI.md)）。字段名和错误码用于对齐样例，随实现验证；0.x 阶段不承诺公开 Go SDK 稳定性。以下 `exec`、`read` 等表示宿主操作，代码块里的 JS 在窗口内运行。宿主可把执行操作映射为单一 `run_code` 工具入口，`doro mcp` 即如此。

> **v0.1 契约范围。** v0.1 涵盖五层模型与 `Session ≠ VM`、Host 热 VM 池与按边界指纹隔离的冷归档两拍唤醒（含磁盘对账 `ReconcileReport`）、同步 `exec`（含调用方期限与软中断）、发言权栈与 `ask`、第 3 节求值规则与窗口内置（`_`、`_n`、`_error`、`help`、`dir`、`sleep`、`exit`）、`session`/`doro`/`user` 窗口对象（含 `session.undo` 与 `doro.compact()`）、版本化原子文件编辑与变更追踪（`fs.write`/`fs.edit`/`fs.diff`）、后台进程管理（`exec.start`/`status`/`logs`/`waitReady`/`waitExit`/`stop`/`restart`/`list`）、派发期按操作审批（`--approval`）、每窗口 Secret Vault 与不透明 `SecretHandle`（`--secret-env`、`user.ask(..., {secret:true})`）、行动回执（`receipts`）、`console` 与 `background_logs`、宿主登记的 CommonJS `require(name)`，以及机制层物理安全阀与多工作区敏感路径护栏。结果能转 JSON 的直接返回，否则返回有界预览并标明 `preview: true`；提交结束后残留定时器的日志和未处理 Promise 拒绝随下一次提交以 `background_logs` 返回。异步观察（`yield_time_ms`、`read`、`write`、`wait`、游标）、OS 级进程隔离与 `npm` 包按需安装留待后续版本规划。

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

- **冷归档落盘**：默认保存在 `~/.doro/sessions/`（当前用户私有权限，如目录 `0700`、文件 `0600`，且解析后的归档根目录纳入默认 `fs` 读写保护；默认保留 **7 天**，支持配置目录、保留期或关闭落盘），按「逻辑 `namespace` + 能力与资源边界指纹（规范化工作区集合、`HostCaps`、`confine_workdir`、护栏规则、`modules_dir`、下游 MCP 完整目标摘要等）+ 会话名」隔离物理索引（会话创建时绑定作用域，不随 `cd()` 漂移），避免不同项目或不同能力配置的同名会话串台，且不自动回退读取缺少边界信息的旧版归档。归档必存元数据（`session_id`、名称、归档时间与原因、`vm_generation`）、当前目录 `cwd`、与其不同时的初始目录 `initial_cwd`、过滤敏感键后的显式环境覆盖项 `env` 和显式删除的变量名 `unset_env`（当当前窗口未启用 `env` 能力时唤醒会自动丢弃归档中的环境覆写）、公共历史记录以及顶层绑定清单（变量名、`isConst`、类型/大小摘要）；对纯 JSON 可序列化且未超体积阈值（如单变量 `<= 1 MiB`、整会话 `<= 8 MiB`）的顶层绑定可附带轻量快照供 `session.restore()` 按需取回（绝不覆写已挂载模块、窗口控制对象或全局快捷方式），闭包/Promise/宿主句柄/超大值明确标注未归档原因。进程优雅退出时自动归档活跃命名会话。
- 归档不复制宿主的完整环境。新 VM 在宿主提供的基础环境上重放删除和覆盖操作。新写入的 v1 归档采用紧凑 JSON 并以换行结尾，仍可读取旧的缩进格式。旧档缺少 `initial_cwd` 时以原 `cwd` 为初始目录。
- **两拍唤醒与磁盘对账（面向无时间感的模型 `run_code` 提交，如 `doro mcp`、ACP 或接入已归档命名会话的 Agent）**：模型没有墙钟时间概念，首次调用命中 `Archived` Session 时，Host **不执行本次提交的 `code`**（避免基于已失效变量产生半截副作用），而是在**同一个旧 Session 下**挂好新空 VM（`vm_generation + 1`，延续原 `session_id`、`cwd`/`env`、轮次序号与 `session.history()`），返回轻量 `status: "session_archived"` 提示与有界脱敏的磁盘对账报告 `reconcile`（`ReconcileReport`：报告自归档以来的 `externally_modified`、`missing`、`out_of_bounds`、`stopped_bg_procs`、`unrecovered_bindings`、`had_unknown_receipts`），告知旧 VM 已归档、本次代码未执行、新 VM 已就绪以及旧绑定清单与历史入口。下一次调用无需额外参数，直接在新 VM 上续跑。宿主级 `close` 操作或管理通道关闭 `Archived` Session 时直接由 `Archived → Closed`（不分配新 VM，并清理/墓碑化对应归档索引以免后续同名提交误命中）。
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

提交正文与 CommonJS 中的 `await`、`for await` 可以在独立的事件循环任务中恢复。跨轮回调可能在当前微任务批次之后、下一个定时器之前执行。引擎等这些续体和同批微任务完成后再报告未处理拒绝。在这之前补上的 `catch` 不会产生后台误报。非普通 Promise（自定义构造器 / `Symbol.species`）与动态 `eval` 内的原生 `await` 仍走 MoeJS 原生微任务路径；涉及多轮交错的自定义解析逻辑时，建议把宿主调用放在显式 `.then` 回调或提交正文的 `await` 之后。

> **共享 Promise 的软中断边界（#193 / #344 / #346）**　普通提交与 CommonJS 中的 `await` / `for await` 及所有 `.then` 链均受 Doro 软中断隔离与队列恢复保护（42/42 全通过）。`eval` / `new Function` 字符串内的原生 `await` 绕过 AST 改写：等待期间被取消时，其迟到宿主调用/定时器/`exit()` 均在入口前按未归属（fail-closed）作用域拒绝（真实宿主调用数为 `0`），但共享 Promise 结算后仍可能执行纯 JS 状态写入；恢复执行后触发软中断时，`recoverDroppedReactions()` 会恢复存活轮次的已结算 `.then` 链（无丢链、无重放）。详见[复现步骤、42/42 验证矩阵与边界说明](mode/async_interrupt.md)。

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
| `help(x)`、`dir(x)` | `dir()` 列出窗口符号和仍指向启动对象的宿主快捷变量，包括最近登记的最多 64 个结果编号。`help()` 概述全局量、可用模块和能力不可用的原因，最多显示最近 16 个结果编号。有参时输出宿主登记说明或普通对象自有成员。挂载 `fs` 后可用 `help("fs")` 查看方法，用 `help(match.id)` 或 `help(require("fs").grep)` 检查参数和返回结构。只读、有界，不触发 getter；遇到 `Proxy` 默认输出有限占位说明而不展开成员。常见误用（如 `fs.readFileSync`）在报错中直接给出正确写法 |
| `help.search(query, offset?, cursor?)` | 在当前窗口按名称、来源和业务词查找能力。每页最多 12 项。用 `help(match.id)` 查看详细帮助，先用 `nextOffset` 翻页，再用 `nextCursor` 进入下一段。详见下方说明。 |
| `sleep(ms)` | 异步等待指定毫秒数，响应软中断 |
| `exit(code?)` | 请求结束当前会话或脚本，具体退出行为由前端决定 |
| `console.log(...)`、`console.error(...)` | 产生带序号和来源的日志或错误记录 |

> 后续异步观察扩展（post-v0.1）还规划了 `emit(value)`、`await input(prompt)`、`In[n]`/`Out[n]` 与 `inspect(value, options)`。

### 发现、翻页与复核能力（#164、#168）

`help.search` 在当前窗口做本地文本匹配。查询须为有效 Unicode 字符串，最多 512 个 UTF-8 字节。空字符串浏览目录，多个空白分隔的词须全部命中。可查来源、模块、操作、公开用途、别名和中英文关键词。完整 ID、区分大小写的限定名和操作名优先，再比较忽略大小写的名称、关键词和部分匹配。同等相关时按宿主 `Priority` 从高到低，再按 ID 排序。排序针对当前扫描段。已明确指名的公开模块先参与扫描。

`matches` 的每项包含 `id`、`source`、`module`、`name`、`status` 和 `summary`。保留原始 `id`，用 `help(match.id)` 复核该来源的调用方式、已知参数和限制。完整 Schema 不放进候选行。仅当来源、权限、参数和副作用均符合任务时，才按该帮助调用。别名只参与查找。同名来源不会互相替代，过期 ID 需要重新搜索。

| 返回字段 | 读取方式 |
| --- | --- |
| `total`、`truncated`、`nextOffset` | `total` 是本段命中数，与当前页偏移无关。`truncated` 为真表示本段还有下一页。使用相同查询、`nextOffset` 和当前 `cursor`。偏移从 0 开始，须为不超过 2147483647 的整数 |
| `cursor`、`nextCursor` | 第一段可省略 `cursor`。读完当前段后，若存在 `nextCursor`，用它从偏移 0 开始下一段。即使本段没有命中也要检查。游标只在同一窗口、查询和不变的目录上复用 |
| `partial`、`offline`、`incomplete` | `partial` 表示本段不能代表整个目录，原因包括分段、字段裁剪或来源问题。`offline` 表示扫描到离线来源，`incomplete` 表示来源的清单不完整或尚未核实。三个标记独立于本段是否还有下一页。`total === 0 && !partial` 才能直接判定当前目录没有匹配 |

```js discovery
function nextSearchPage(query, page) {
  if (page.nextOffset !== undefined) {
    return help.search(query, page.nextOffset, page.cursor)
  }
  if (page.nextCursor !== undefined) {
    return help.search(query, 0, page.nextCursor)
  }
  return null
}
const query = "fs.read"
const page = help.search(query)
const match = page.matches.find(row => row.id === "function:fs:read")
return match ? help(match.id) : page
```

**可见性与更新**

- `builtin` 标记内置接口，`module` 和 `function` 覆盖主机能力模块及其他宿主原生注册，`package` 表示 CommonJS 包。`available`、`registered` 和 `snapshot` 分别描述内置接口、已登记的元数据和启动时的包清单。查询不初始化模块、不读 JS getter、不执行命令或安装依赖。
- 直接使用 `StaticRegistry` 时，新登记的原生名称对下次查询可见。包装注册表和包清单以本代 VM 启动时的公开候选为上限。未加载的包若被未公开的原生模块遮蔽，两者都不展示。已绑定的顶层包或原生实例继续使用当次绑定，原生 `Discover` 回调仍按次读取。重建 VM 可以重新获取包清单和绑定。配置、工作区或权限改变后应更新宿主、重建受影响的窗口并从头查询。
- MCP 的 `listed` 来自现有清单。`unverified`、`incomplete` 或 `offline` 时，按授权刷新对应模块的 `tools()` 或重新连接。显式声明的 CLI 仅在挂载可执行的 `exec.run` 时展示，`on_path` 和 `not_found` 只反映启动时的 PATH。调用仍由原宿主和对应来源核验。参见 [MCP 标注](integrations/MCP_HINTS.md) 和 [CLI 声明](integrations/CLI_DISCOVERY.md)。

**如何读帮助和文件结果**

- `help()` 的模块概览最多展示 64 项。普通值最多展开 3 层，每层最多 64 项。`dir` 最多展示 200 个完整名称，另附省略提示。视图受 16 KiB 预算约束。遇到省略提示，用 `help.search(query)` 查具体成员，或缩小待检查的值。模块简表和搜索结果不展开完整用法。
- `fs.read` 的文本在 `.content`。先检查 `.truncated`，不要拿脱敏后的 `.bytes` 当成源文件偏移。`fs.list` 和 `fs.glob` 要在切片或序列化前检查原数组。有分页字段时，在稳定目录上用相同选项和数值型 `.nextOffset` 继续，直到 `.complete === true`。缺少字段时无法确认完整性，可按目录拆分。没有续读位置且未确认完成时，按 `.truncatedReason` 排查。使用 `fs.grep` 时还要检查 `.textTruncated` 和 `.ioError`。
- 回执中的 `preview`、`truncated` 表示本轮输出状态。宿主提供 `source_warnings` 时，聚合后的短结果也可能附带上游缺失信息，检查 `reason`、`hint` 和可选的 `next_offset`。恢复窗口中的原值无法补回源端遗漏的数据。
- MCP 和 CLI 示例通过 `inputs.args` 接收显式参数，分别传对象和字符串数组。按 ID 查看结果格式和限制。MCP 工具声明及副作用提示来自下游，缺失信息按未知处理，调用前独立核实权限。

**宿主接口和预算**

- `mode.ModuleCandidates(reg)` 为包装层提供独立、按名称和类型规范化的候选副本。同名 `native` 和 `package` 都可保留，确认当前原生解析结果后再选来源。`mode.Capabilities(reg)` 按 ID 返回已解析的宿主目录，不套用 VM 搜索预算。两者均在 VM 循环外调用，列举包可能涉及 I/O。`AvailableLister` 可在 `ModuleInfo.Description` 里声明本地包的公开业务用途。仅登记包名时按名称查找。
- `NativeModule.Discover` 必须返回当前可见的内存快照，不能做 I/O 或调用业务。每个来源应提供稳定顺序和唯一名称，尤其是跨原始扫描段的大清单。宿主只发布可公开的字段，授权在执行时复核。`Operation.Detail` 用于按需帮助，`Keywords` 可包含别名。`builtin`、`module`、`package`、`function` 由窗口保留。
- 每段最多保留 8192 项，原始扫描最多 32768 步，模块、成员和提供者均计入。单个原生导出表超过 8192 个键时只查精确键，并标记 `partial`。每行用途最多 240 个 UTF-8 字节，检索摘要最多 1024 字节，关键词最多 32 个、每个 128 字节。ID 最多 386 字节，状态最多 64 字节，超限标识不会被截断成其他名称。帮助上限为 16 KiB。深分页仅在当前 VM 保留有界的 ID 位置提示，查询详情时重新核对来源。目录改变或提示失效后重新搜索。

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
| `session.status()` | 跨客户端统一提供 | 只读返回会话状态（公共固定字段含 `session_id`、`state`、`vm_generation`、`turn_count`；`cwd` 在非空时返回，`background_activity` 在常规宿主返回、浅层 `InputLimits.MaxDepth == 1` 宿主省略）；交互式宿主（`doro` TUI / `repl`）额外返回 `modules`、`host_caps`、`trust_mode`、`floor_depth` 与显示配置；命名 MCP 会话额外返回 `name`、`has_archive`，以及按需出现的 `namespace`、`vm_id`、`archived_at`（`archived_at` 仅在存在有效归档时间时返回，空值 `omitempty` 字段可省略；MCP 脚本查询已挂模块与能力请用 `require.available()` / `help()` 或启动参数 `--show-config`） |
| `session.history()`、`session.show(n)` | 跨客户端统一提供 | 查看公共执行历史，或展开第 n 轮完整记录 |
| `session.save(file)` | TUI / 交互宿主（须具备写文件能力并受工作区与敏感路径护栏约束） | 按发起调用时的目录解析相对路径，将整个会话导出为带注释的合法 JS 文件；零模块 `doro mcp` 不提供隐式宿主写盘 |
| `session.set({...})` | TUI / 交互宿主 | 调整显示折叠等非提权设置 |
| `session.archive()` | 跨客户端统一提供 | 只读返回最近一次归档的元数据、顶层绑定清单与旧历史入口 |
| `session.restore(names?)` | 跨客户端统一提供 | 按需从冷归档轻量快照恢复可序列化顶层变量，并报告不可恢复项 |
| `session.undo(path?)` | 具备写文件能力时 | 冲突安全撤销本会话追踪的文件改动（缺省撤销全部已追踪改动或指定单文件）；写回前校验磁盘内容哈希，存在外部漂移（`external_drift`）时拒绝覆写并报错，受 `PathGuard` 与派发审批约束 |
| `session.reset()` | 跨客户端统一提供 | 本轮结束后重建 VM（`vm_generation + 1`），保留逻辑 Session 身份、当前目录、环境变更与历史，清空旧 VM 中的变量和结果，并确定性回收旧代全部后台进程树与临时 Vault |
| `session.close()` | 跨客户端统一提供 | 显式关闭当前 `Hot` Session、回收全部后台进程树并释放 VM（对已 `Archived` Session 的关闭通过宿主级 `close` 操作直接由 `Archived → Closed`，不唤醒新 VM） |
| `doro.ask(msg)` | 接入内置 Agent 时 | 将发言权借给 `doro` 并等待答复（TUI 中纯注释 `// ...` / `/* ... */` 即其语法糖） |
| `doro.set({ model })` | 接入内置 Agent 时 | 仅允许在已配置的模型列表中切换，不接受 `api_key`、`endpoint` 或信任提权 |
| `doro.status()`、`doro.compact()`、`doro.forget()` | 接入内置 Agent 时 | 查看 Agent 状态；`doro.compact()` 触发面向开发的任务检查点压缩（`DevCompactor`，保留已修改文件、命令摘要与工作进度）；`doro.forget()` 清空 Agent 私有上下文 |
| `user.name`、`user.status()`、`user.ask(prompt, opts?)` | 参与者接口 | 向人提问并借出发言权：普通问答在 TUI 嵌套位置出现提示符（注释返回字符串，表达式返回值），在 ACP 映射为客户端提问，在无人值守入口（`-p`、`run`）抛出可捕获异常；传入 `{ secret: true }` 时返回不透明 `SecretHandle`（TUI TTY 无回显且不入历史、GUI 掩码密码框、ACP/非 TTY 明确安全失败 `ErrSecretInputUnavailable`），仅可传给子进程 `secretEnv`。无 `set`/`compact`/`forget` |

### 能力层中性模块与全局快捷方式（按 `HostCaps` 按需挂载）

宿主按规范化 `HostCaps`（`none`、`fs:read`、`fs`、`exec`、`env`；其中 `exec` 自动包含 `env`，`fs` 覆盖 `fs:read`）构建中性模块，并自动为已挂载模块生成同名全局快捷方式（均与对应 `require(...)` 导出严格同一引用）：

- **`fs`**（启用 `fs:read` 或 `fs` 时挂载；同时导出全局 `fs` 与 `glob = fs.glob`）：
  - `fs:read` 暴露只读方法：`read`（返回 `content`、`bytes`、`truncated` 及乐观锁 `version`）、`list`、`grep`、`glob`、`stat`、`diff(path?)`（返回本会话变更追踪信息，含 `pre_task_git`、`additions`、`deletions`、`unified`、`can_undo`、`external_drift`）。
  - `fs` 在此基础上额外暴露写删方法：`write`（支持 `expectedVersion` 乐观锁、`dryRun` 预览、同目录临时文件原子写入并保留原文件换行符/BOM/权限）、`edit`（支持单处替换或多处原子替换 `{ edits: [{ target, replacement, replaceAll? }] }`、`expectedVersion`、`dryRun`）、`remove`。同一份只读 `require("fs")` + `require("workspace")` 脚本可在 `fs:read`、`fs`、`fs,exec` 下零修改复用。
- **`workspace`**（启用任意 `fs` 或 `exec` 能力时挂载；同时导出全局 `cd = workspace.cd`、`pwd = workspace.pwd`；不导出全局 `workspace` 对象）：仅提供 `{ cd, pwd }`。`cd(dir)` 同步改变当前窗口目录，`pwd()` 查询当前位置，不改变宿主进程工作目录或工作区边界。`fs.*`、`glob`、`exec.run` 与 `exec.start` 在派发时确定目录，之后的 `cd()` 不影响在途调用。
- **`exec` 与 `$`**（启用 `exec` 时挂载，并自动包含 `env` 能力；同时导出全局 `exec` 与 `$`）：
  - `exec.run(command, args, options)` 提供结构化同步子进程执行，发起时捕获该窗口的当前工作目录与子进程环境，支持单次 `options.cwd`、`options.env`、`options.secretEnv`（接收不透明 `SecretHandle`，禁止注入模型 key）与 `options.timeoutMs`，并发互不串扰、不修改窗口 `cwd` 或 `process.env`。
  - **后台进程管理（[#413](https://github.com/klarkxy/doro/issues/413)）**：`exec.start(command, args, options)` 启动受管后台进程（支持 `cwd`、`env`、`secretEnv`）；配套 `exec.status(id)`、`exec.logs(id, opts?)`、`exec.waitReady(id, opts)`（等待输出/端口就绪，**超时不会终止进程**）、`exec.waitExit(id, opts?)`、`exec.stop(id)`、`exec.restart(id)` 与 `exec.list()`。在 `session.reset()`、`session.close()`、归档驱逐、ACP 断连或 MCP 服务退出时，宿主自动终止全部受管后台进程树（0 孤儿进程）。
  - `` $`...` `` 是 `exec.run` 之上的模板语法糖，**不经过 shell**（基于 `strings.raw` 保留反斜杠、按空白与单双引号拆分、数组插值展开为多参数、不做 glob/`$VAR`/`~` 展开，插值不注入，打断时终止整棵进程树），返回可链式调用的 thenable（支持 `.env(map)`、`.secretEnv(map)`、`.stdin(str)`、`.timeout(ms)`、`.quiet()`、`.nothrow()`；需要单次覆盖工作目录时请使用 `exec.run(command, args, { cwd })` 或先调用 `cd(dir)`），结算结果为 `{stdout, stderr, exitCode}` 并提供 `.text()` / `.json()` / `.lines()` / `.bytes()`；非零退出默认 reject，`.nothrow()` 关闭默认拒绝。
- **`process`**（`doro run` 始终挂载；其他入口仅在启用 `env` 或 `exec` 时挂载；同时导出全局 `process`）：
  - 所有已挂载的 `process` 模块均提供 `cwd()` 与 `platform`；在启用 `env`（含 `exec`）时额外提供每窗口独立可写的 `process.env`（已剔除模型 API key）。
  - 在 `doro run` 中额外提供 `argv`、`stdin`、`exit(code)`；执行 `doro run --cap none` 时仍挂载 `process`（含 `argv`、`stdin`、`cwd()`、`platform`、`exit(code)`），但 `process.env === undefined` 且 `"env" in process === false`。
  - 在非 `run` 入口且未启用 `env`/`exec` 时不挂载 `process`，访问或查询 `help("process")` / `help("process.env")` 会明确提示启用 `--cap env` 或 `--cap exec`。
- 旧 `require("coding")`、`require("readonly")` 已移除并直接返回迁移提示，引导改用 `fs`、`workspace`、`exec` 与 `$`。

## 5. 机制安全阀与客户端出口预算

为避免把「进窗口做大体积数据处理」和「出窗口给模型/终端看」混为一谈，运行时将限制明确拆成两层：

- **机制层与能力层（物理安全阀）**：仅用于防止宿主进程 OOM、栈溢出或挂死，支持配置调整。
- **客户端层（出口展示预算）**：由各前端按受众决定折叠、截断与超时；截断永不修改窗口中 `_n` 与变量保存的原值。

| 维度 | 机制 / 能力层默认安全阀 | 客户端出口示例 |
| --- | --- | --- |
| 执行期限 | **窗口不内置默认超时**，由前端传入 `ctx` / `timeout_ms` | TUI / `run` 无超时；内置 Agent 30s；`doro mcp` 默认 **120s**（支持单次覆盖与 `--timeout 0`） |
| JS 调用栈 | `MaxCallStackSize = 1024`（真死递归返回可恢复 `RangeError`） | — |
| 跨边界数据（`InputLimits`） | `doro mcp` 设置 `68 MiB`，独立 Go 嵌入端使用零值时默认 `32 MiB`。两者默认深度均为 `128` | `doro mcp` 结果默认 `64 KiB`、前后台日志各 `32 KiB`，截断时按回执回读当前 VM 的 JS 值 |
| CommonJS `ModuleLimits` | 深度 `64` / 模块数 `512` / 总源码 `32 MiB` | — |
| 文件与检索（`fs.*`） | `fs.read` 默认 `4 MiB` / 硬顶 `32 MiB`；`fs.list` 默认 `2000` / 硬顶 `50000` 项；`fs.grep` 默认 `500` 条 / 单文件扫描 `16 MiB` | TUI 按终端高度折叠，提示 `session.show(n)` / `_n` |
| 命令执行（`exec` / `$`） | 不设固定时间硬顶（跟随外层 `ctx` 或显式 `timeoutMs`）；stdout/stderr 每个流默认 `4 MiB` / 硬顶 `32 MiB` | 同上 |
| 下游 MCP 桥接 | `maxMCPResultBytes` 默认 `16 MiB`（可配置） | 同上 |

### MCP 大结果回读

`run_code` 返回的顶层 `truncated` 只描述 JS 结果预览。请在读取当轮核对源数据标志，保存实际取得的范围和缺口。仅凭标量回执无法判断源数据是否齐全。前后台日志是否超限、外层客户端是否转存也需分别核对。命名窗口的 `notice` 会在预览截断时指出可用引用或失效原因，并在能够确定时给出 JS 值的总量和取样范围。字符串范围按 UTF-16 码元计算，数组范围按元素计算。优先保留命名变量，在窗口内计算后只返回需要的部分。详见[回读、分批与输出预算实测](integrations/large-results.md)。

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
| `require.resolve(name)` | v0.1 | 同步定向查询当前窗口可见的顶层模块，返回可交给 `help(id)` 的目录 ID，或 `null`。不初始化模块，不探测文件，不返回宿主路径 |
| `require.available()` | v0.1 | 列出当前可见的模块名。虚拟包以本代 VM 的启动清单为准 |
| `require.list()` | v0.1 | 列出已加载的公开原生模块名和虚拟 CommonJS 文件 ID。已加载的子文件即使没有顶层入口，也可能出现在这里 |
| `require.reload(name)` | v0.1 本地模块 | 同步重载已从 `--modules-dir` 加载的单个目标，返回新导出。成功只替换当前窗口的缓存，旧引用和已缓存的依赖继续可用。失败抛错并保留旧实例，不自动重试。外部副作用无法回滚。见[重载说明与可运行示例](examples/reload.md) |
| `require.dependencies()` | 后续扩展 | 读取已解析版本摘要。完整依赖锁的持久化由宿主负责 |
| `require("npm")` | 后续扩展 | 提供异步的 `search`、`info`、`versions`、`readme`、`install`，来源为配置的 Registry |

已知模块名时，可以直接查询其来源。下面的示例在未挂载 `fs` 时返回 `null`。

```js resolve
const id = require.resolve("fs")
return id === null ? null : help(id)
```

`require.resolve` 接受最多 512 个 UTF-8 字节的字符串，去除首尾空白后精确匹配。可以查询带作用域的包和独立注册的完整原生名称，例如 `mcp/<name>`。非字符串、空名、路径、未公开的依赖、普通包子路径、超出预算或被脱敏的标识都返回 `null`。包内的 `require.resolve` 也只看窗口顶层目录。查询不会读取工具清单或调用业务。

把 ID 原样传给同一窗口的 `help(id)`，加载仍用原名 `require(name)`。ID 标识来源与名称，不保证特定版本或加载成功。换窗口或目录改变后重新核对。交互窗口的全局 `session` 可以单独存在，命名 MCP 窗口另有可查询的 `session` 模块。

使用 `module.exports` 或 `exports` 导出。无静态或动态 `import`、ESM 转译或原生扩展。双入口包只选 CommonJS。宿主私有名称解析失败不能自动查询公网。

## 8. Secrets 原则、敏感护栏、审批与错误

### Secrets 原则与每窗口 Vault

- **API key 永不进入窗口（[#81](https://github.com/klarkxy/doro/issues/81)）**：模型网关与 API key 只能由用户级配置文件或环境变量提供；在读取模型配置的入口中，工作区 `.doro.json` 含 `api_key` 或 `base_url`（含空字符串）时启动报错并指路（`doro mcp` 等不读取模型配置的入口不受影响），`doro.set()` 拒绝 key 与 endpoint。doro 自身模型 key（`DORO_API_KEY`、`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`OPENAI_API_KEY`、`GEMINI_API_KEY` 及当前生效配置的模型 key）始终从 `process.env` 与 `$`/`exec` 子进程环境中剔除（下游 stdio MCP 服务如需独立凭据由其显式配置传入，不隐式继承 doro 自身模型 key），并在宿主返回给窗口及出口结果、日志、错误、归档与确认卡片前将原值打码为 `***`。
- **每窗口 Secret Vault 与不透明句柄（[#412](https://github.com/klarkxy/doro/issues/412)）**：用户可通过 `--secret-env <VAR>`、用户级配置 `extra_secret_env_vars`（严禁写在工作区 `.doro.json`）隐藏额外敏感环境变量，或在交互窗口通过 `await user.ask(prompt, { secret: true })` 采集秘密（TUI TTY 无回显且不入历史、GUI 掩码密码框、ACP/非 TTY 明确安全失败 `ErrSecretInputUnavailable`）。秘密存入当前窗口私有 `Vault`，向 JS 仅返回不可序列化的冻结不透明 `SecretHandle`，仅能经 `exec.run` / `exec.start` / `` $ `` 的 `secretEnv` 定向注入子进程（拒绝注入模型 API key），并在 VM 重置/关闭时清零。
- **内容过滤归个人网关**：会话文本与工具结果中的业务敏感内容过滤交给个人网关处理，doro 不做内容审查。在 OS 级进程隔离落地前，仍建议通过个人网关接入并仅向 doro 提供低价值本地令牌。

### 多工作区与敏感目标护栏

- 支持一次配置多个工作区（CLI 重复 `--workdir` 或用户级配置 `workdirs`）；未开启 `--confine-workdir` 时，`fs.*` 相对路径随每窗口 `cwd` 移动并允许跨目录访问；开启 `--confine-workdir` 时，`fs.*`、`glob`、`cd` 与受控 `cwd`（含符号链接与 Windows NTFS Junction）严格约束在已配置工作区集合内。
- Host / `fs` 能力层默认启用可扩展的敏感目标护栏：
  - **禁写 / 禁删**：`.git/` 内部文件与目录、关键系统目录；
  - **默认读写保护**：`.env` 与 `.env.*`（放行 `.env.example` / `.env.sample` / `.env.template` 等明确模板）、`.doro.json`（模板除外）、所有解析后的用户级 doro 配置文件（含 `~/.doro/config.json`、`<UserConfigDir>/doro/config.json` 与显式 `--config`/`DORO_CONFIG` 路径）、解析后的冷归档目录（默认 `~/.doro/sessions/`）以及常见凭据与密钥路径（`~/.ssh/`、`~/.aws/`、`~/.gnupg/`、`*.pem`、`*.key`、`.netrc` 等）；
  - 拦截报错明确指出触发规则且不泄露敏感内容，支持通过用户级配置或显式 CLI 参数追加自定义受保护路径或放行规则（工作区 `.doro.json` 严禁声明 `host_caps`、`presets`、`trust_mode`、`approval`、`extra_secret_env_vars`、`mcp_servers`、`modules_dir`、`cli`、`mcp_hints`、`workdirs`、`confine_workdir`、`guardrails.allowed_paths`，不可放宽默认护栏或扩大工作区集合）。`PathGuard` 是宿主进程内路径护栏而非操作系统沙箱：在 OS 级进程隔离（#5/#7）落地前，启用 `exec`（包括 `fs:read,exec`）后窗口绝非只读模式，`exec`/`$` 子进程内部的文件与网络访问不受 OS 沙箱约束。

### 派发期审批、行动回执与错误处理

已开放的函数可以正常导入和引用。实际操作发生时，宿主按动作类型、目标、引用的秘密变量名与护栏边界执行派发期审批（`--approval <yolo|mutating|all|readonly>`，CLI 默认 `yolo`、Desktop GUI 默认 `mutating`、无交互审批通道的 `doro mcp` 在 `mutating`/`all` 下返回结构化 `approval_required` / `ErrNoChannel`）；通过后原位继续，拒绝/取消/超时均抛出可捕获异常并保证 **0 副作用**。每次有副作用或宿主调用的轮次都会生成受控脱敏的行动回执 `receipts`（`total`/`completed`/`failed`/`denied`/`unknown`/`has_unknown_write`/`mutated_paths`），安装包不等于同意包内的外部操作。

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

# doro 命令行

[首页](README.md) · [API 参考草案](API.md) · [讨论记录](history/README.md) · [窗口优先总单](https://github.com/klarkxy/doro/issues/72) · [命令行总单](https://github.com/klarkxy/doro/issues/46)

本文描述 `doro` 命令的现行 v0.1 契约与实现状态。项目分两部分：运行时 `doro mode`（`github.com/klarkxy/doro/mode`）给宿主嵌入；`doro` 命令建在运行时与 Host 管理器之上，围绕同一个常驻 JS 窗口提供 **TUI、MCP、ACP** 三个核心前端，以及 `run`、`-p` 等轻量 CLI 变体，后续 `doro code` 等形态也挂在它下面。命令本身也是客户端/宿主，与 Dorothy 等原生嵌入方地位相同。

## 命令

| 命令 | 用途 | 状态 / 计划 |
| --- | --- | --- |
| `doro` | 直接打开 IPython 式滚动终端窗口。配置了模型时人与 `doro` 共用同一窗口（注释即指令，代码直接执行）；未配置模型时就是纯 JS REPL | v0.1（当前主干支持需模型配置的行模式；无模型纯 REPL、IPython 式 TUI 与首次运行配置待 [#55](https://github.com/klarkxy/doro/issues/55)、[#80](https://github.com/klarkxy/doro/issues/80) 合入） |
| `doro -p "..."` | 一次性 Agent 任务。`--json` 逐行输出 NDJSON 事件流，支持 `--timeout 0` 与 `--max-steps 0` | v0.1（基础已实现；收敛提醒与 `--timeout 0`/`--max-steps 0` 待 [#86](https://github.com/klarkxy/doro/issues/86)、[#92](https://github.com/klarkxy/doro/issues/92) 合入） |
| `doro run task.js [args...]` | 在匿名临时窗口执行脚本，不调用模型；支持参数、stdin、流式输出与 shebang（`#!/usr/bin/env -S doro run`），结束即关闭释放 VM | v0.1（基础已实现；标准库与无超时策略待 [#77](https://github.com/klarkxy/doro/issues/77)、[#78](https://github.com/klarkxy/doro/issues/78)、[#92](https://github.com/klarkxy/doro/issues/92) 合入） |
| `doro repl` | 不接 Agent 的纯 JS 窗口（待 [#80](https://github.com/klarkxy/doro/issues/80) 合入后与无模型 `doro` 合并并保留为别名） | v0.1（当前主干可用；后续作为别名保留） |
| `doro mcp` | MCP stdio 服务，仅暴露单工具 `run_code`；显式挂载能力与下游 `--mcp-server`，由 Host 热 VM 池调度多会话并支持两拍归档唤醒 | v0.1（基础已实现；热 VM 池与两拍唤醒等增强待 [#87](https://github.com/klarkxy/doro/issues/87)、[#90](https://github.com/klarkxy/doro/issues/90)–[#93](https://github.com/klarkxy/doro/issues/93) 合入） |
| `doro acp` | ACP stdio 服务端（v0.1 默认 YOLO，复用同一事件流，`user.ask()` 映射为客户端提问） | v0.1（待实现，[#54](https://github.com/klarkxy/doro/issues/54)） |
| `doro code` | 按会话运行的编程形态 | 待排期（[#57](https://github.com/klarkxy/doro/issues/57)） |

内部 Worker 入口不列入用户命令。

## 只给模型一个工具

所有接入模型的入口（`doro` TUI、`-p`、`doro acp`、`doro mcp`）都只向模型暴露一个执行代码的工具 `run_code`。其中内置 Agent 入口（TUI、`-p`、ACP）的 `run_code` 只暴露 `code` 与 `inputs`，由前端/宿主为当前会话隐式绑定持久 `session_id`；`doro mcp` 的 `run_code` 额外暴露 `session`（与可选 `timeout_ms`）以供外部多会话调度。读写文件、执行命令（`$` / `exec`）、下游 MCP 工具以及窗口控制（`session.*`）都作为窗口里的模块或对象提供，Agent 循环本身不内置额外工具。一行表达式也是一个程序：`fs.read("go.mod")` 和几十行的批处理走同一个入口。

窗口采用**公共记录原则**：上了屏幕的输入和输出就是公共记录，Agent 的推理过程私有；发给 Agent 的版本与终端显示保持一致折叠，当前活 VM（同一 `vm_generation`）内需要完整数据时模型在窗口内读 `_n`，VM 重建或归档后通过 `session.show(n)` / `session.history()` 查阅已留存记录（原值不可得时明确报告）。循环提供上下文管理与临近 `MaxSteps` 收敛提醒等机制，保留策略由宿主决定；Dorothy 嵌入时由它自己的 Segment 决定。

## IPython 式滚动窗口（TUI）

`doro` 的交互式终端参照 IPython 留在终端滚动历史中，不采用固定底部的输入框或全屏界面：

- **提示符与发言权**：一轮结束后在光标处打印下一行提示符，运行期间不显示提示符，Ctrl+C 软中断后恢复。提示符为 `user ›` / `doro ›`，续行用对齐的 `·`，嵌套 `ask` 用缩进表示；输出前面不加前缀，以颜色区分结果、日志和 stderr。状态通过 `session.status()` / `doro.status()` 按需查看。
- **所有输入保持合法 JS**：在已配置模型的窗口里，仅当一次提交解析后不包含任何 JS 语句（只有纯注释 `// ...` 或 `/* ... */`）时，才作为 `await doro.ask("...")` 的语法糖；包含 JS 语句的提交一律按普通 JS 执行（语句中的注释按常规 JS 注释处理）。未配置模型时纯注释为空操作，并在首次出现时提示未配置模型。窗口与 Agent 设置也通过 JS 完成（`session.*` / `doro.*`）。
- **只追加不回写与按需折叠**：内容进入滚动历史后不再修改。大结果和长段 Agent 代码在打印时折叠，并提示完整值保留在 `_n`（可用 `session.show(n)` 查看，`session.save(file)` 始终导出完整记录）。
- **编辑体验与回退**：行编辑器支持多行输入、历史、高亮与中文输入法（Windows Terminal 中文 IME 候选框与 CJK 宽度纳入 v0.1 硬性验收）。在 `NO_COLOR`、非 TTY 或输出重定向时自动回退到行模式。

## 边界

1. **独立 module。** 仓库根目录 `github.com/klarkxy/doro` 是 CLI 与各前端入口。运行时在 `mode/` 下单独一个 module（`github.com/klarkxy/doro/mode`），模型 SDK、MCP、ACP 和 TUI 依赖都不进 `mode/go.mod`。CLI 打 `vX.Y.Z` 标签，运行时打 `mode/vX.Y.Z`，版本各自独立。
2. **`mcp` 不碰模型。** 不读取模型配置，没有模型配置也能启动。stdout 只写协议，诊断写 stderr。
3. **按入口区分能力默认值（`mcp` 保持零模块）。** 能力默认值按调用方与信任边界区分：本机用户直接运行的 `doro`（含无模型纯窗口与 `doro repl`）和 `doro run` 默认提供标准本机能力（`fs`、`$`/`exec`、`cd`/`pwd`/`glob`/`process`）；`doro -p` 与 `doro acp` 默认零模块，由启动参数或用户配置显式启用预设；`doro mcp` 的调用方是外部 Agent，**继续保持默认零模块**，可用能力必须通过启动配置（如 `--preset coding`、`--modules-dir`、`--mcp-server`）显式声明。信任级别与能力集合只能由启动参数或用户级配置设定，窗口内 `session.*` / `doro.*` 均不可提权。
4. **第一阶段默认 YOLO，多工作区与敏感目标护栏（[#93](https://github.com/klarkxy/doro/issues/93)）默认生效。** 在细粒度原位审批（[#17](https://github.com/klarkxy/doro/issues/17)）与进程隔离（[#5](https://github.com/klarkxy/doro/issues/5)、[#7](https://github.com/klarkxy/doro/issues/7)）到来前，v0.1 CLI 默认启用信任模式（`--trust-mode=true`）；Agent 入口保留 `--confirm` 按次确认，传入 `--trust-mode=false` 时显式拒绝在进程内运行模型生成代码（`doro` 含模型、`-p`、`acp`）、`doro mcp` 或显式开启需信任的宿主预设/下游 MCP（纯无模型 `doro`/`repl` 与 `doro run` 在 `--trust-mode=false` 下退回零模块纯 JS 运行，不挂载默认本机文件/命令能力）。支持一次性配置多个工作区（重复传 `--workdir` 或用户级配置 `workdirs` 数组），`fs.*` 默认随每窗口 `cwd` 自由移动，按需通过 `--confine-workdir` 将 `fs.*`、`glob`、`cd` 与受控 `cwd` 约束在已配置工作区集合内（含符号链接 / NTFS Junction 越界拦截）。无论是否开启目录约束，默认保护 `.git/` 与关键系统目录禁写/禁删，默认读写保护 `.env` / `.env.*`（`.env.example` 等模板除外）、`.doro.json`（模板除外）、用户级 doro 配置文件（含 `~/.doro/config.json`、`<UserConfigDir>/doro/config.json` 与显式 `--config`/`DORO_CONFIG` 解析路径）、冷归档目录（默认 `~/.doro/sessions/`）以及 `~/.ssh/`、`~/.aws/`、`~/.gnupg/`、`*.pem`、`*.key`、`.netrc` 等凭据路径，并支持通过用户级配置或 CLI 参数扩展保护/放行规则（工作区 `.doro.json` 不可放宽默认护栏或扩大工作区集合）。在进程隔离与命令级审批落地前，`exec`/`$` 子进程内部的文件访问不受 OS 沙箱约束，本护栏用于防无意泄露与误操作，并作为 #17 审批预分类的直接底座。
5. **Secrets 原则（API key 不进窗口，v0.1 见 [#81](https://github.com/klarkxy/doro/issues/81)）。** 模型网关与 API key 只能通过用户级配置文件或环境变量提供（首次运行引导以不回显方式写入用户级配置，不经过 JS 窗口）；在读取模型配置的入口中，工作区 `.doro.json` 含非空 `api_key` 时启动报错并提示改用用户级配置或环境变量（`doro mcp` 等不读取模型配置的入口不受影响），`doro.set({ model })` 只允许在已配置模型中切换。v0.1 交付后将把 doro 自身模型 key（`DORO_API_KEY`、`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`OPENAI_API_KEY`、`GEMINI_API_KEY` 及当前生效配置的模型 key）从 `process.env` 与 `$`/`exec` 子进程环境中剔除，并在宿主返回给窗口及出口结果/日志/错误前将原值打码为 `***`（其他无关环境变量在 v0.1 保持原样）。在进程隔离到来前，建议通过个人网关接入、仅向 doro 提供低价值本地令牌；会话内容中的敏感信息过滤交给个人网关，doro 不处理。
6. **防止递归与 Subagent 边界。** 开启命令能力后，子进程自动继承 `DORO_NESTED` 与嵌套深度标记，默认深度 1 拒绝嵌套启动子 `doro` Agent，仅在显式 `--allow-nested` 时放行。多 Agent / 子 Agent（`doro.new`、`doro.fork`、`@`，[#83](https://github.com/klarkxy/doro/issues/83)）限定为 **TUI / GUI 专属特化能力**，**`doro mcp` 与 `doro acp` 不开放 subagent 能力**（编排权归上游 Harness）。

## 前端策略差异

窗口运行时本身不内置默认超时，也不决定展示长度；执行期限、出口预算与归档交互由各客户端前端按场景设定（详见 [API.md](API.md)）：

| 策略项 | `doro`（TUI / 无模型与 `repl`） | `doro run` | `doro -p` / 内置 Agent | `doro mcp` | `doro acp` |
| --- | --- | --- | --- | --- | --- |
| 默认能力 | 本机标准能力 | 本机标准能力 | 零模块（须显式 `--preset` 或用户配置） | 零模块（须显式挂载） | 零模块（须显式 `--preset` 或用户配置） |
| 默认执行期限 | 人提交：无超时（Ctrl+C 软中断）；内置 Agent 单次 `run_code`：30s（支持 `--timeout 0`） | 无超时（支持 `--timeout`） | 单次 `run_code` 30s（支持 `--timeout 0`） | 单次 `run_code` **120s**（支持 `timeout_ms` 覆盖与 `--timeout 0`） | 单次 `run_code` 30s（复用 Agent 循环策略，支持 `--timeout 0`） |
| 出口展示预算 | 按终端高度折叠，完整值留在当前活 VM 的 `_n` | 流式直接打印 | 按事件流与上下文策略折叠 | 结果默认 `64 KiB` / 日志 `32 KiB`，完整值留在当前活 VM 的 `_n` | 按 ACP 事件流转发 |
| `Archived` 会话续接 | 打开/attach 直接挂新 VM 并显示归档横幅，不拦截首行输入 | 匿名一次性，结束即 `Closed` | 整次任务绑定持久会话并在结束后关闭；若接入已归档命名会话，模型首拍走 `session_archived` 两拍唤醒 | **两拍唤醒**：首次不执行代码，就绪新 VM 并返回 `session_archived`，下轮续跑 | 模型首拍走 `session_archived` 两拍唤醒并同步会话事件通知客户端 |
| `user.ask()` | 嵌套位置出现提示符（注释返字符串，表达式返回值） | 无人值守抛可捕获异常 | 无人值守抛可捕获异常（`--json` 先发提问事件再报错） | 不适用（调用方为外部 Agent） | 映射为 ACP 客户端提问（见 [#54](https://github.com/klarkxy/doro/issues/54)） |

`doro mcp` 与其他入口共用 Host 热 VM 池（默认 `MaxHotVMs = 64`、`IdleTTL = 30m`，均可配置及设 `0` 关闭），不限制逻辑 Session 总数，并支持 Host 分配全局唯一会话 ID，避免多 subagent 并发撞名。

## 事件流

行模式、`--json`、TUI 和 ACP 消费同一份 ACP 形状的事件流：发起者身份（人 / Agent）、模型文本与推理增量、代码提交、执行结果、`background_logs`、`user.ask()` 与权限请求/答复、收敛提醒、用量和本轮结束。循环、能力边界和审批逻辑不放进任何界面层，因此各入口的结果、权限和副作用保持一致。

## 中断

打断在所有前端遵循同一套**先软中断、后硬销毁**语义（与 [API.md](API.md) 一致）：

| 正在发生 | Ctrl+C 的效果 |
| --- | --- |
| 模型流式输出 | 取消本轮模型请求，窗口和变量保留 |
| JS 执行中（首次 Ctrl+C） | 向当前交互提交发送**软中断**（被中断帧直接退栈中止、其自身 `try/catch` 不能吞掉中断信号；仅当程序内部单独取消子 `ask()` 时，未被打断的外层帧才会收到可捕获的 Promise 拒绝），**窗口与变量保留**，提示中断发生在中途、部分状态可能已改变，随后恢复提示符 |
| 卡在不可中断宿主调用且宽限期满，或卡住期间再次按下 Ctrl+C | 强制销毁当前 VM，报告旧堆变量已清空；逻辑 Session 历史仍留存 |

`doro mcp` 与 Agent 循环触发执行超时时同样先走软中断以保留会话与变量，仅在宽限期满仍停不下来时才销毁 VM。

## 版本顺序

| 阶段 | 内容 | 前置 |
| --- | --- | --- |
| **`doro` v0.1.0（窗口优先，默认 YOLO）** | 窗口优先定位与契约；前端期限与软中断、发言权栈与 `ask`；`_`/`_n`/`_error`/`help`/`dir`/`sleep`/`exit`；`$` 跨平台宿主层与每窗口 `cd`/`pwd`/`glob`/`process`；`session`/`doro`/`user` 对象；Host 热 VM 池（`Session ≠ VM`）、冷归档与两拍唤醒；安全阀重构、多工作区与敏感路径护栏；secrets v0.1（API key 不进窗口）；IPython 式滚动 TUI（保留行模式回退，中文 IME 与 CJK 宽度验收）、`doro mcp` 增强、`doro acp` | 运行时 `mode/v0.1.0` |
| 后续版本（权限、完整 secrets 与多 Agent） | 细粒度运行时原位审批（[#17](https://github.com/klarkxy/doro/issues/17)）映射至 ACP/TUI、进程隔离（[#5](https://github.com/klarkxy/doro/issues/5)、[#7](https://github.com/klarkxy/doro/issues/7)）、完整 secrets 句柄与打码（[#82](https://github.com/klarkxy/doro/issues/82)）、TUI/GUI 专属多 Agent（`doro.new`/`fork`/`@`，[#83](https://github.com/klarkxy/doro/issues/83)）、异步观察、npm 包加载与可选本地共享守护进程 | 运行时 `mode/v0.2+` / `v0.3+` |
| 待排期 | `doro code`（[#57](https://github.com/klarkxy/doro/issues/57)） | `doro` v0.1.0 稳定 |
| 以后 | GUI | 优先由 ACP 客户端或同一 Host 协议扩展 |

第一阶段以默认 YOLO 交付完整的窗口优先体验（MCP、IPython 式 TUI 与 ACP），具体版本号发布时按版本规则确定，不走 npm 分发；细粒度审批与进程隔离在后续版本渐进补齐，不重写事件模型。

## 与 Dorothy 的关系

Dorothy 是 doro 的接入方：可以通过 ACP 连接 `doro acp`，也可以把运行时和循环嵌入为原生底座。人格、记忆、Life Loop、Segment、反射和授权策略留在 Dorothy。Dorothy 原有的 `doro` 命令改名为 `dorothy`（[klarkxy/dorothy#136](https://github.com/klarkxy/dorothy/issues/134)）。

`doro code` 只做按会话运行的编程形态，doro 不依赖 Life Loop。长期驻留项目、跟进 CI 和 Review 的部分属于 Dorothy 的项目形态。原 [klarkxy/dorothy#121](https://github.com/klarkxy/dorothy/issues/121) 中 Doro CLI 的部分迁至本仓库，对应关系见[命令行总单](https://github.com/klarkxy/doro/issues/46)。

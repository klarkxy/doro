# doro 命令行

[首页](README.md) · [API 参考草案](API.md) · [讨论记录](history/README.md) · [窗口优先总单](https://github.com/klarkxy/doro/issues/72) · [命令行总单](https://github.com/klarkxy/doro/issues/46)

本文描述 `doro` 命令的现行 v0.1 契约与实现状态。项目分两部分：运行时 `doro mode`（`github.com/klarkxy/doro/mode`）给宿主嵌入；`doro` 命令建在运行时与 Host 管理器之上，围绕同一个常驻 JS 窗口提供 **TUI、MCP、ACP** 三个核心前端，以及 `run`、`-p` 等轻量 CLI 变体，后续 `doro code` 等形态也挂在它下面。命令本身也是客户端/宿主，与 Dorothy 等原生嵌入方地位相同。

## 命令

| 命令 | 用途 | 状态 / 计划 |
| --- | --- | --- |
| `doro` | 直接打开 IPython 式滚动终端窗口。配置了模型时人与 `doro` 共用同一窗口（注释即指令，代码直接执行）；未配置模型时就是纯 JS REPL | v0.1（已实现 IPython 式 TUI、无模型纯 REPL、首次运行配置与非 TTY 行模式回退） |
| `doro -p "..."` | 一次性 Agent 任务。支持 System Prompt 覆盖/追加、`-o` 原子落盘、`--effort`/`--max-duration`/`--max-tokens-budget`/`--context-window` 预算参数与 `--json` NDJSON 事件流 | v0.1（已实现，含收敛提醒、无人值守 `user.ask()`、原子 `-o` 落盘与机器可读退出分类） |
| `doro run task.js [args...]` | 在匿名临时窗口执行脚本，不调用模型；支持参数、stdin、流式输出与 shebang（`#!/usr/bin/env -S doro run`），结束即关闭释放 VM | v0.1（已实现，含 `$`/`cd`/`pwd`/`glob`/`process` 标准宿主层与默认无超时） |
| `doro repl` | 不接 Agent 的纯 JS 窗口（与无模型 `doro` 共用同一 IPython 式滚动窗口并保留为别名） | v0.1（已实现，保留为无模型纯窗口别名；`--json` 保留逐轮结构化结果） |
| `doro mcp` | MCP stdio 服务，仅暴露单工具 `run_code`；显式挂载能力与下游 `--mcp-server`，由 Host 热 VM 池调度多会话并支持两拍归档唤醒 | v0.1（已实现，含热 VM 池、冷归档与两拍唤醒） |
| `doro acp` | ACP stdio 服务端（v0.1 默认 YOLO，复用同一事件流，`user.ask()` 映射为客户端提问） | v0.1（已实现） |
| `doro code` | 按会话运行的编程形态 | 待排期（[#57](https://github.com/klarkxy/doro/issues/57)） |

内部 Worker 入口不列入用户命令。

查看帮助可用 `doro --help`。`doro -p --help` 和 `doro --prompt -h` 也只显示本地帮助，不会调用模型。若提示词本身就是 `--help` 或 `-h`，请使用 `doro -p=--help`、`doro --prompt=-h` 或通过 `doro -p -` 从标准输入传入。

## 只给模型一个工具

所有接入模型的入口（`doro` TUI、`-p`、`doro acp`、`doro mcp`）都只向模型暴露一个执行代码的工具 `run_code`。其中内置 Agent 入口（TUI、`-p`、ACP）的 `run_code` 只暴露 `code` 与 `inputs`，由前端/宿主为当前会话隐式绑定持久 `session_id`；`doro mcp` 的 `run_code` 额外暴露 `session`（与可选 `timeout_ms`）以供外部多会话调度。读写文件（`node:fs/promises` + `doro/edit` + `doro/grep`）、执行命令（`$` / `exec` / `node:child_process`）、受控 `npm` 包安装、下游 MCP 工具以及窗口控制（`session.diff()`/`session.undo()`/`session.*`）都作为窗口里的模块或对象提供，Agent 循环本身不内置额外工具。一行表达式也是一个程序：`await fs.readFile("go.mod", "utf8")` 和几十行的批处理走同一个入口。

窗口采用**公共记录原则**：上了屏幕的输入和输出就是公共记录，Agent 的推理过程私有；发给 Agent 的版本与终端显示保持一致折叠，当前活 VM（同一 `vm_generation`）内需要完整数据时模型在窗口内读 `_n`，VM 重建或归档后通过 `session.show(n)` / `session.history()` 查阅已留存记录（原值不可得时明确报告）。循环提供上下文管理与临近 `MaxSteps` 收敛提醒等机制，保留策略由宿主决定；Dorothy 嵌入时由它自己的 Segment 决定。

## IPython 式滚动窗口（TUI）

`doro` 的交互式终端参照 IPython 留在终端滚动历史中，不采用固定底部的输入框或全屏界面：

- **提示符与发言权**：一轮结束后在光标处打印下一行提示符，运行期间不显示提示符，Ctrl+C 软中断后恢复。活动提示符明确显示当前模式与收件人：`JS › ` / `问 doro › ` / `问 <收件人> › `（非 TTY/管道回退保留 `user › `），续行用按显示宽度对齐的 `· `；提交后的历史简化为 `› `（JS）与 `? `（AI 提问），Agent 连续发言按段署名（`◉ doro`，迟到回包标注 `◉ doro (延迟)`），嵌套 `ask` 用缩进表示；输出前面不加前缀，以颜色区分结果、日志和 stderr，并在 `NO_COLOR`/单色终端下保持完整可读。支持 `Ctrl+/`（不提交、保留草稿与独立历史）以及 `.mode js` / `.mode ai [收件人]` / `.mode toggle` / `.to <收件人>`（第一阶段内置默认收件人 `doro`，额外收件人由宿主配置或第二阶段 `.invite` 接入后生效）。状态通过 `session.status()` / `doro.status()` 按需查看。
- **所有输入保持合法 JS**：在已配置模型的窗口里，仅当一次提交解析后不包含任何 JS 语句（只有纯注释 `// ...` 或 `/* ... */`）时，才作为 `await doro.ask("...")` 的语法糖；包含 JS 语句的提交一律按普通 JS 执行（语句中的注释按常规 JS 注释处理）。未配置模型时纯注释为空操作，并在首次出现时提示未配置模型。窗口与 Agent 设置也通过 JS 完成（`session.*` / `doro.*`）。
- **只追加不回写与按需回查**：内容进入滚动历史后不再修改，后台通知不覆盖活动输入。大结果和长段 Agent 代码在打印时折叠，并提示完整值保留在 `_n`（可用 `session.show(n)` 查看，`session.save(file)` 始终导出完整记录）。交互终端支持只追加的回查与协作命令：`.trace [step|_n|call_id]`、`.failures`、`.receipts`、`.diff [path]`、`.undo [path]`、同窗参与者命令（`.invite` / `.participants` / `.to` / `.leave` 与单次 `@<name>`）、以及独立子任务与跨任务审批命令（`.tasks` / `.task <id|open|result|cancel>` / `.approvals` / `.approve` / `.deny`），均不重写历史、不执行 JS、不改写 Agent 上下文；Deep View 在终端下提供文本图表/对齐表格/编号选项回退，不支持的图形类型给出明确提示。
- **编辑体验与回退**：行编辑器支持多行输入、独立 JS/AI/收件人历史、高亮与中文输入法（Windows Terminal 中文 IME 候选框与 CJK 宽度纳入 v0.1 硬性验收）。在 `NO_COLOR`、非 TTY 或输出重定向时自动回退到行模式。

## 边界

1. **独立 module。** 仓库根目录 `github.com/klarkxy/doro` 是 CLI 与各前端入口。运行时在 `mode/` 下单独一个 module（`github.com/klarkxy/doro/mode`），模型 SDK、MCP、ACP 和 TUI 依赖都不进 `mode/go.mod`。CLI 打 `vX.Y.Z` 标签，运行时打 `mode/vX.Y.Z`，版本各自独立。
2. **`mcp` 不碰模型。** 不读取模型配置，没有模型配置也能启动。stdout 只写协议，诊断写 stderr。
3. **按入口区分能力默认值（`HostCaps`，`mcp` 保持零模块）。** 主机能力通过 `--cap`（可重复或逗号分隔）与配置字段 `host_caps` 显式组合，支持 `none`、`fs:read`、`fs`、`exec`、`env` 五个词元，规范化为 **9 种标准组合**：
   - `fs` 自动覆盖 `fs:read`；**`exec` 自动包含 `env`**（允许执行子进程时默认包含 `process.env`）；`none` 必须单独使用，用于显式清空默认能力；空值、未知词元与 `all` 均以退出码 `2` 拒绝。
   - **默认能力**：本机用户直接运行的 `doro`（含无模型纯窗口与 `doro repl`）和 `doro run` 默认启用 `fs,exec`（规范化为 `["fs", "exec", "env"]`，挂载 `fs`、`workspace`、`exec`、`$`、`process`）；`doro -p` 与 `doro acp` 默认零模块，由 `--cap` 或用户级配置 `host_caps` 显式启用；`doro mcp` 的调用方是外部 Agent，**继续保持默认零模块**，且只接受显式 `--cap`、`--config`（MCP 文件 `host_caps`）、`--modules-dir` 或 `--mcp-server`，不继承用户配置里的 `host_caps`。
   - **解析优先级**：`--cap` > 显式配置文件中的 `host_caps`（模型入口 `doro`、`doro -p`、`doro acp` 优先使用 `--config`，未指定时读取环境变量 `DORO_CONFIG`；`doro mcp` 仅接受 `--config`；`doro run`、`doro repl` 与 `doro mcp` 均忽略 `DORO_CONFIG`，其中 `run` 与 `repl` 不注册 `--config` 但仍读取默认用户级配置文件） > 默认用户级配置 `host_caps` > 入口默认值。注意两种配置文件的 `host_caps` 结构不同：用户级配置（`~/.doro/config.json` 或 `<UserConfigDir>/doro/config.json`）使用按入口映射的对象（例如 `{"interactive": ["fs", "exec"], "prompt": ["fs:read"]}`，不允许包含 `"mcp"` 键），而 `doro mcp --config` 文件使用扁平数组（例如 `["fs", "exec"]`）。信任级别与能力集合只能由启动参数或用户级/显式 MCP 配置设定，工作区 `.doro.json` 严禁声明 `host_caps`、`presets`、`trust_mode`、`mcp_servers`、`modules_dir`、`cli`、`mcp_hints`、`workdirs`、`confine_workdir`、`guardrails.allowed_paths`，窗口内 `session.*` / `doro.*` 均不可提权。
   - **Node-first 能力与回滚开关（`#434`/`#435`/`#436`/`#437`）**：默认提供标准 `node:fs/promises`、`node:fs`、`node:path`、`node:buffer`、`node:url`、`node:events`、`node:stream`、`node:util`、`node:os`、`node:process`、`node:child_process` 等内置模块，外加独立的 `doro/edit`（需 `--cap fs`）、`doro/grep`（需 `--cap fs:read`+）与会话级 `session.diff()`/`session.undo()`；全局 `fs`/`glob` 不再默认注入（如需兼容旧版 `fs.read`/`fs.write`/`fs.diff` 脚本，可显式传入 `--compat-legacy-fs` 或在 MCP 配置中设置 `"compat_legacy_fs": true`，详见 [docs/upgrade-and-rollback.md](docs/upgrade-and-rollback.md)）。受控 npm 选项通过 `--npm-cache-dir`、`--npm-lockfile`、`--npm-registry`、`--npm-offline`、`--npm-auto-fetch`（`disabled`/`prompt`/`allowed`，默认 `disabled`）配置，工作区 `.doro.json` 严禁提权开启自动拉取或注入私有 Registry 凭据。
   - **旧 `preset` 迁移说明**：旧 CLI 参数 `--preset`（如 `--preset coding` / `--preset readonly`）与 JSON 字段 `"presets"` 已移除，继续传入会以退出码 `2` 报错并给出明确迁移指引（`--preset coding` → `--cap fs,exec`，`--preset readonly` → `--cap fs:read`，`"presets"` → `"host_caps"`）。窗口内 `require("coding")` 与 `require("readonly")` 同样已移除。
4. **第一阶段默认 YOLO，多工作区与敏感目标护栏（[#93](https://github.com/klarkxy/doro/issues/93)）默认生效。** 在细粒度原位审批（[#17](https://github.com/klarkxy/doro/issues/17)）与进程隔离（[#5](https://github.com/klarkxy/doro/issues/5)、[#7](https://github.com/klarkxy/doro/issues/7)）到来前，v0.1 CLI 默认启用信任模式（`--trust-mode=true`）；Agent 入口保留 `--confirm` 按次确认。传入 `--trust-mode=false` 时显式拒绝在进程内运行模型生成代码（`doro` 含模型、`-p`、`acp`）、`doro mcp`、任何需信任的主机能力（`fs` 写、`exec`、`env`）或下游 `--mcp-server`（无论是显式 `--cap` 还是用户级配置 `host_caps` 请求需信任能力，均直接以退出码 `2` 拒绝，绝不静默降级；若用户级配置为该入口显式指定 `fs:read` 则保留 `fs:read`；仅当纯无模型 `doro`/`repl` 或 `doro run` 未显式传 `--cap` 且用户级配置也未为该入口指定任何 `host_caps` 时，`--trust-mode=false` 才退回零可选能力，其中 `doro run` 仍保留不含 `process.env` 的基础脚本 `process` 接口，且仅 `none` 与 `fs:read` 可在 `--trust-mode=false` 下显式挂载）。支持一次性配置多个工作区（重复传 `--workdir` 或用户级配置 `workdirs` 数组），`fs.*` 默认随每窗口 `cwd` 自由移动，按需通过 `--confine-workdir` 将 `fs.*`、`glob`、`cd` 与受控 `cwd` 约束在已配置工作区集合内（含符号链接 / NTFS Junction 越界拦截）。无论是否开启目录约束，默认保护 `.git/` 与关键系统目录禁写/禁删，默认读写保护 `.env` / `.env.*`（`.env.example` 等模板除外）、`.doro.json`（模板除外）、用户级 doro 配置文件（含 `~/.doro/config.json`、`<UserConfigDir>/doro/config.json` 与显式 `--config`/`DORO_CONFIG` 解析路径）、冷归档目录（默认 `~/.doro/sessions/`）以及 `~/.ssh/`、`~/.aws/`、`~/.gnupg/`、`*.pem`、`*.key`、`.netrc` 等凭据路径，并支持通过用户级配置或 CLI 参数扩展保护/放行规则（工作区 `.doro.json` 不可放宽默认护栏或扩大工作区集合）。**诚实边界说明**：`PathGuard` 属于宿主进程内路径护栏，**不是操作系统沙箱**；一旦启用 `exec`（包括 `fs:read,exec`），窗口绝非只读模式，子进程内部的文件和网络访问不受 OS 沙箱约束，本护栏用于防无意泄露与误操作，并作为 #17 审批预分类的直接底座。
5. **Secrets 原则（API key 不进窗口，v0.1 见 [#81](https://github.com/klarkxy/doro/issues/81)）。** 模型网关与 API key 只能通过用户级配置文件或环境变量提供（首次运行引导以不回显方式写入用户级配置，不经过 JS 窗口）；在读取模型配置的入口中，工作区 `.doro.json` 含 `api_key` 或 `base_url`（含空字符串）时启动报错并提示改用用户级配置或环境变量（`doro mcp` 等不读取模型配置的入口不受影响），`doro.set({ model })` 只允许在已配置模型中切换。v0.1 已将 doro 自身模型 key（`DORO_API_KEY`、`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`OPENAI_API_KEY`、`GEMINI_API_KEY` 及当前生效配置的模型 key）从 `process.env` 与 `$`/`exec` 子进程环境中剔除，并在宿主返回给窗口及出口结果/日志/错误前将原值打码为 `***`（其他无关环境变量在 v0.1 保持原样）。在进程隔离到来前，建议通过个人网关接入、仅向 doro 提供低价值本地令牌；会话内容中的敏感信息过滤交给个人网关，doro 不处理。
6. **防止递归、多 Agent 与 Subagent 边界（`#455`–`#457`）。** 开启命令能力后，子进程自动继承 `DORO_NESTED` 与嵌套深度标记，默认深度 1 拒绝嵌套启动子 `doro` Agent（`doro` 含模型、`-p`、`acp`），仅在显式 `--allow-nested` 时放行；无模型纯 JS 窗口（无模型 `doro` 与 `doro repl`）不含 Agent，不受嵌套 Agent 拒绝规则限制。同窗多参与者（`.invite` / `.participants` / `.to` / `.leave` / `@<name>` / `doro.new`，共享活 VM、独立私有模型上下文与显式入场披露）及独立 Subagent（`require("subagent")`、`.tasks` / `.task` / `.approvals`，独立 Session/VM、默认只读、受限写入需宿主独立跨任务审批、严格绑定前置条件并带同文件写冲突保护）限定为 **TUI / GUI 专属特化能力**；**`doro mcp` 与 `doro acp` 严格保持单一 `run_code` 契约，不开放多参与者或 subagent 编排能力**（编排权归上游 Harness）。

## 前端策略差异

窗口运行时本身不内置默认超时，也不决定展示长度；执行期限、出口预算与归档交互由各客户端前端按场景设定（详见 [API.md](API.md)）：

| 策略项 | `doro`（TUI / 无模型与 `repl`） | `doro run` | `doro -p` / 内置 Agent | `doro mcp` | `doro acp` |
| --- | --- | --- | --- | --- | --- |
| 默认能力 | `fs,exec`（自动含 `env`） | `fs,exec`（自动含 `env`） | 零模块（须显式 `--cap` 或用户配置 `host_caps`） | 零模块（须显式 `--cap` / MCP 配置挂载） | 零模块（须显式 `--cap` 或用户配置 `host_caps`） |
| 默认执行期限 | 人提交：无超时（Ctrl+C 软中断）；内置 Agent 单次 `run_code`：30s（支持 `--timeout 0`） | 无超时（支持 `--timeout`） | 单次 `run_code` 30s（支持 `--timeout 0`） | 单次 `run_code` **120s**（支持 `timeout_ms` 覆盖与 `--timeout 0`） | 单次 `run_code` 30s（复用 Agent 循环策略，支持 `--timeout 0`） |
| 出口展示预算 | 按终端高度折叠，完整值留在当前活 VM 的 `_n` | 流式直接打印 | 按事件流与上下文策略折叠 | 结果默认 `64 KiB` / 日志 `32 KiB`，完整值留在当前活 VM 的 `_n` | 按 ACP 事件流转发 |
| `Archived` 会话续接 | 打开/attach 直接挂新 VM 并显示归档横幅，不拦截首行输入 | 匿名一次性，结束即 `Closed` | 整次任务绑定持久会话并在结束后关闭；若接入已归档命名会话，模型首拍走 `session_archived` 两拍唤醒 | **两拍唤醒**：首次不执行代码，就绪新 VM 并返回 `session_archived`，下轮续跑 | 模型首拍走 `session_archived` 两拍唤醒并同步会话事件通知客户端 |
| `user.ask()` | 嵌套位置出现提示符（注释返字符串，表达式返回值） | 无人值守抛可捕获异常 | 无人值守抛可捕获异常（`--json` 先发 `type="ask_prompt"` 的 `WindowEvent` JSON 行——含 `timestamp`、`actor`、`floor_depth`、`ask_prompt`——再报错） | 不适用（调用方为外部 Agent） | 映射为 ACP 客户端提问（见 [#54](https://github.com/klarkxy/doro/issues/54)） |

`doro mcp` 与其他入口共用 Host 热 VM 池（默认 `MaxHotVMs = 64`、`IdleTTL = 30m`，均可配置及设 `0` 关闭），不限制逻辑 Session 总数，并支持 Host 分配全局唯一会话 ID，避免多 subagent 并发撞名。

### 调用前的能力摘要

`doro mcp --cap fs,exec --max-summary-bytes 256` 把每份启动摘要限制在 256 个 UTF-8 字节内。MCP 配置文件可写 `"max_summary_bytes": 256`，显式命令行参数优先。省略时沿用 **1024 字节**，只接受 **64–16384** 的整数，显式传 0 会报错。用 `--show-config` 查看生效的 `max_summary_bytes`。内嵌 MCP 服务的 `Config.MaxSummaryBytes` 零值沿用默认值。

- MCP 把同一份摘要放在唯一工具 `run_code` 的描述和 Server Instructions 开头。只读取工具描述的宿主也能按“小说”“章节”等词检索。两处都进入上下文时，摘要开销按两份计。预算包含搜索提示和省略标记，其他固定说明、挂载列表和系统提示单独计算。
- 内置 Agent、`-p` 和固定工作区的 ACP 使用默认系统提示时会附带摘要。替换系统提示会移除默认摘要，追加提示会保留它。按会话选择工作区的 ACP 和使用模块工厂的 MCP 只提示在当前窗口搜索。空目录不添加任务条目。
- 小目录列出名称和用途，同一来源的操作合并展示。超过 16 个来源时，先展示宿主在 [CLI 声明](integrations/CLI_DISCOVERY.md) 或 [MCP 提示](integrations/MCP_HINTS.md) 中标为正 `priority` 的重点项，再用 `topics` 概括其余可见领域。优先级越高越靠前，同级按来源名排序。放不下的标识符整项省略。下游说明只提取固定词表中的任务词。
- `partial` 表示目录不全或展示有省略。`N omitted` 只统计因空间不足而整组未列出的可见来源，组内省略的词或操作、上游未提供的条目不计入 N。用 `help.search(query)` 和 `help(match.id)` 查看当前窗口。调整摘要不改变可搜索范围、权限、执行期限、输入、结果或日志预算。
- 摘要在启动时生成。下游工具变化后可用 `await require("mcp/svc_a").tools()` 刷新窗口内目录。更新启动摘要需重启服务或 Agent，外层客户端还需重连或刷新工具描述缓存。

默认的 1 KiB 能完整展示以下两个常见小目录，也能限制大目录首次占用的上下文。数据只计一份摘要的 UTF-8 字节数，未换算模型 token。

| 离线样例 | 完整摘要 | 限额与实测输出 |
| --- | ---: | --- |
| #153 同款 `fs,exec` 挂载，真实 stdio | 189 | 64 → 62 |
| #162 库存和价格两个回环服务 | 167 | 64 → 62 |
| 40 个来源、80 个操作，中英文混合 | 2338 | 128 → 123（省略 39 个来源），256 → 252（38 个），1024 → 1013（20 个），16384 → 2338（0 个） |

可用 `go test -count=1 -v ./internal/catalog ./verify ./verify/eval -run 'TestSummarySizesAndPriority|TestMCPStartupSummaryBudget|TestLocalMCPJoin'` 复测。

### MCP 窗口与诊断

`doro mcp --cap fs:read --workdir . --confine-workdir --approval readonly` 适合只读检查。使用标准 `import fs from "node:fs/promises"; import { grep } from "doro/grep";` 获取受控文件和检索能力，用 `help("doro/grep")` 查看参数；需要写文件、精准编辑或运行命令时可选 `--cap fs` 或 `--cap fs,exec`（其中 `exec` 自动包含 `env`，并挂载 `doro/edit` 与 `session.diff()`/`session.undo()`；旧脚本可加 `--compat-legacy-fs`）。工作区路径约束（`PathGuard`）只覆盖受控的文件操作，不为外部命令提供操作系统沙箱；启用 `exec`（包括 `fs:read,exec`）后窗口绝非只读模式。

在 JS 与宿主间传递参数或返回值时，`doro mcp` 按结构估算每次传递的数据量，上限为 68 MiB，嵌套深度上限为 128 层。`node:fs` 单文件读写硬上限为 32 MiB（超限返回 `EFBIG`，绝不静默截断）。回执顶层的 `truncated` 只描述 JS 结果预览。参见[大结果回读与分批示例](integrations/large-results.md)与 [Node.js & npm 兼容矩阵](docs/node-npm-compatibility.md)。

同名窗口的 `cd()` 和显式环境变更会跨轮保留。重置或归档唤醒后，逻辑轮次延续，旧的 `_n` 随 VM 释放。返回 `session_archived` 时该轮代码尚未执行，可先查看 `await session.archive()` 再决定恢复哪些绑定。归档包含历史、目录和过滤后的变量变更，请将其放在私有目录。

**归档作用域升级说明**：物理归档作用域按「逻辑 `namespace` + 规范化能力与资源边界指纹（主工作区与规范化工作区集合、`HostCaps`、`confine_workdir`、护栏规则、`modules_dir` 与下游 MCP 目标身份）」严格隔离。不同能力配置（例如 `--cap fs:read` 与 `--cap fs,exec`）即使共享同一工作目录和会话名也不会互相命中或串台，且不再自动回退读取缺少边界指纹的旧版工作区归档。用 `--show-config` 或 `doro doctor` 可核对生效的逻辑命名空间与归档作用域摘要。

使用 `-tags debug` 构建并将 `DORO_DEBUG_LOG` 指向私有 JSONL 文件或目录，可在 MCP 执行记录中查看 `profile`。常规构建不启用这项记录。

| 字段 | 含义 |
| --- | --- |
| `duration_ms` | 本次调用的总耗时，单位毫秒 |
| `profile.lookup_us` | 命名会话查找时间，单位微秒，零值可省略 |
| `profile.active_us` | 已计时的宿主操作占用的时间，重叠区间只计一次，单位微秒 |
| `profile.operations` | 按操作名汇总调用数 `calls`、错误数 `errors`、记录时仍在执行的数量 `pending`，以及已完成调用的累计和最长耗时 `total_us`、`max_us` |

并发时各操作累计耗时之和可能超过总耗时。未计入 `active_us` 的时间还可能包括排队、VM 初始化和数据转换，不能直接视为 JS 运行时间。计时字段不记录路径和参数。`doro mcp` 不把 `run_code.inputs` 交给调试记录器，因此这条入口的记录省略 `input_keys`、`inputs_bytes` 和 `inputs_preview`。虚拟机拒绝输入时，调试记录还会省略校验错误中的属性路径和数值，调用方仍收到详细错误。会话名与代码先按登记的密钥脱敏，日志仍可包含代码、结果预览、错误信息和工作目录。其他入口和旧日志可能包含输入摘要。只在私有路径记录，分享前务必检查并脱敏。

## 事件流与 Headless CLI 契约

行模式、`--json`、TUI 和 ACP 消费同一份 ACP 形状的事件流：发起者身份（人 / Agent）、模型文本与推理增量、代码提交、执行结果、`background_logs`、`user.ask()` 与权限请求/答复、`context_pruned`、`limit_reminder`、`loop_guard`、`stream_retry`、`output_validation_failed`、用量和本轮结束（`turn_end`）。循环、能力边界和审批逻辑不放进任何界面层，因此各入口的结果、权限和副作用保持一致。

面向脚本、CI、调度器与 benchmark harness 的 Headless CLI 参数（覆盖 `-p` / TUI Agent / `doro acp`，不触碰无模型的 `doro mcp`）：

- **System Prompt 控制**：
  - `--system-prompt <text>` / `--system-prompt-file <path>`：完整替换内置基础 System Prompt（二者互斥）；仅替换模型指令文本，绝不改变 `run_code` 工具能力、`host_caps`、权限、执行期限或运行时护栏。
  - `--append-system-prompt <text>` / `--append-system-prompt-file <path>`：可重复传参，按命令行出现顺序追加到基础 Prompt 之后；保留 `--system <text>` 作为 `--append-system-prompt` 兼容别名。
  - 所有 Prompt 文件读取与 UTF-8 编码校验均在发起任何模型请求前前置失败（退出码 `2`）。
- **最终结果原子落盘（`-o` / `--output-last-message <path>`，仅 `-p`）**：
  - 仅在模型正常完成（`completed`）且最终正文满足输出契约（含 `--output-schema` 本地校验通过）后，通过目标同目录临时文件 + 原子替换写入 UTF-8 文件（含 Windows 覆盖已有目标文件）。
  - 失败时保留既有目标文件、清理临时产物并明确报错；stdout 普通模式、`--json` NDJSON、stderr 诊断与 `-o` 文件四通道完全解耦。
- **通用结构化输出（`--output-schema <path>`，仅 `-p`）**：
  - 启动期前置读取并校验本地 JSON Schema（支持 Draft 2020-12 与 Draft-07）；默认禁止外部 `$ref`/`$dynamicRef` 加载，明确拒绝不支持方言、`$vocabulary`、未强制校验的 `format`/content 关键字及未知关键字，失败返回 `config_error`（退出码 `2`）且不发起模型请求。
  - 采用两层保障且绝不阻断中间 `run_code` 调用：第一层按模型 `capabilities.structured_output` 下发原生约束（OpenAI Chat `response_format`、OpenAI Responses `text.format`、Anthropic `output_config.format`），不支持或未知能力时回退为 Prompt 级 Schema 指令；第二层始终以本地权威 JSON Schema 校验为准（最终回答必须为单个合法且符合 Schema 的 JSON 值，不含多余说明或 Markdown 代码围栏）。
  - 本地校验失败时发出 `output_validation_failed` 事件；在剩余步数/时间/Token/上下文预算允许时触发**最多一次禁用工具的纠偏请求**（仅修正输出格式，绝不重跑脚本）。纠偏仍失败或预算不允许时，不覆写 `-o` 文件，发出 `outcome="output_invalid"` 的终态 `turn_end` 并返回退出码 `1`。
- **预算与模型参数**：
  - `--effort <default|off|minimal|low|medium|high|xhigh>`（或 `DORO_EFFORT`）、`--context-window <int>`（或 `DORO_CONTEXT_WINDOW`；未设置表示容量未知）、`--max-steps <n>`（默认 32，`0` 为不限）、`--max-tool-calls <n>`、`--max-duration <duration>`（整轮墙钟上限，`0` 为不限）、`--max-tokens-budget <int64>`（整轮累计 Token 上限，`0` 为不限，独立于单步 `--max-tokens` 与 `--context-window`）。
- **`--json` 结束事件与机器可读结果类别**：
  - 每次 `RunTurn` / `-p --json` 仅发出一条权威 `turn_end` 事件，包含 `outcome`、`duration_ms`、非 `completed` 结果时的独立 `error_category`（以及已执行 `RunTurn` 时的 `stop_reason`、`usage_coverage` 与完整可空 `usage`：`input_tokens`、`output_tokens`、`reasoning_tokens`、`cache_read_tokens`、`cache_write_tokens`、`total_tokens`；前置 CLI `config_error` 未进入 `RunTurn`，省略 `stop_reason` 与 `usage_coverage`）。
  - 机器可读结果类别覆盖 `completed`（退出码 `0`）、`config_error`（退出码 `2`）、`canceled`（退出码 `124`），以及 `stream_error` / `budget_exhausted` / `context_limit` / `output_invalid` / `output_write_error` / `permission_denied` / `pending_verification`（退出码 `1`）。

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

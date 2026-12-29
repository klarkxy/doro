<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/brand/doro-Lockup-Dark.svg">
    <img src="assets/brand/doro-Lockup.svg" width="254" alt="doro 粉色双调鲸鱼标志">
  </picture>
</h1>

人、Agent 和普通程序共用的常驻 JavaScript 终端窗口（Session）：输入一段代码，立刻看到结果，变量、模块和执行历史一直留着，下一轮接着算，无需重传数据。

灵感来自 Python 的 `>>>` 与程序化工具调用（Programmatic Tool Calling，项目原名 go-ptc、jsmode）。**窗口才是产品**，人、模型和宿主程序都是它的平等参与者。项目包括以下入口。

- [**doro 桌面端**](desktop/README.md) 是独立的 MyGo + CrychicUI 图形客户端，提供带原地提示符的常驻 JS 窗口。
- 运行时 **doro mode**（`github.com/klarkxy/doro/mode`）：独立的纯 Go 嵌入式 JS 窗口运行时，不包含模型 SDK、MCP、ACP 或界面依赖。
- **`doro` 命令**：建在运行时之上的三个核心前端——**MCP**（`doro mcp`）、**TUI**（IPython 式滚动终端窗口 `doro`）和 **ACP**（`doro acp`），另有 `doro run` 与 `doro -p` 等轻量 CLI 变体。直接运行 `doro` 就打开窗口：未配置模型时是纯 JS REPL；配置模型后人与 `doro` 共用同一个窗口，写注释即向 Agent 下指令，写代码直接执行。无论哪个入口，**始终只给模型一个工具 `run_code`**。见[命令行设计](CLI.md)。

> **v0.1.0 开发版里程碑。** 当前主干已落地 [窗口优先总单 #72](https://github.com/klarkxy/doro/issues/72) 与完整四端编程闭环：进程内窗口运行时与内置工具（`_`/`_n`/`_error`/`help`/`dir`/`sleep`/`exit`）、软中断与发言权栈（[#74](https://github.com/klarkxy/doro/issues/74)、[#75](https://github.com/klarkxy/doro/issues/75)）、`$`/`exec` 与后台进程管理（`exec.start`/`status`/`logs`/`waitReady`/`waitExit`/`stop`/`restart`/`list`，退出零孤儿进程，[#413](https://github.com/klarkxy/doro/issues/413)）、版本化原子文件编辑与变更追踪（`fs.write`/`fs.edit` 的 `expectedVersion`/`dryRun`/多处 `edits`、`fs.diff` 与冲突检测 `session.undo`，[#410](https://github.com/klarkxy/doro/issues/410)）、派发期按操作确认（`--approval <yolo|mutating|all|readonly>` / `--confirm`，[#411](https://github.com/klarkxy/doro/issues/411)）、每窗口 Secret Vault 与无回显秘密输入（`--secret-env`、`extra_secret_env_vars`、`user.ask(q, {secret:true})` 不透明句柄，[#412](https://github.com/klarkxy/doro/issues/412)）、行动回执与 `DevCompactor` / 磁盘对账恢复（`receipts`、`doro.compact()`、`ReconcileReport`，[#416](https://github.com/klarkxy/doro/issues/416)/[#419](https://github.com/klarkxy/doro/issues/419)）、只读项目 `AGENTS.md` 上下文（[#409](https://github.com/klarkxy/doro/issues/409)）、Host 热 VM 池与按边界指纹隔离的冷归档两拍唤醒、IPython 式滚动 TUI、Windows 原生桌面端、ACP 与 MCP。CLI 默认 `--approval yolo`（桌面端默认 `mutating`），进程级 OS 沙箱与 npm 留待后续版本。本文与 [CLI.md](CLI.md)、[API.md](API.md) 描述现行 v0.1 契约。

## 四端快速开始

按你的使用场景直接进入对应指南（统一单一工具 `run_code`，不再另设 `doro code` 子命令）：

- **MCP 接入**（Codex / Antigravity / Claude Code / Cursor）：[MCP 快速开始](docs/quickstart-mcp.md)
- **ACP 编辑器接入**（Zed / VS Code Insiders）：[ACP 快速开始](docs/quickstart-acp.md)
- **终端滚动窗口 TUI**（`doro` / `doro repl`）：[TUI 快速开始](docs/quickstart-tui.md)
- **Windows 原生桌面端**（`doro Desktop` 便携包）：[桌面端快速开始](docs/quickstart-gui.md)
- **升级、停用与回退**：[升级与回退指南](docs/upgrade-and-rollback.md) · [故障排查（`doro doctor`）](DOCTOR.md)

## 在同一个窗口里分析两次

宿主传入一批测试记录，例如 `{"rows":[{"name":"parser","ok":false},{"name":"queue","ok":true}]}`。第一轮只看失败数量：

~~~js
const failures = inputs.rows.filter(row => !row.ok)
failures.length
~~~

第二轮直接取出名称，无需再次传入整批记录；也可以用 `_` / `_n` 读取先前轮次保留在窗口里的完整结果：

~~~js
failures.map(row => row.name)
~~~

结果依次为 `1` 和 `["parser"]`。如果测试数据来自宿主提供的包，也可以用 `await require("tests").list()` 取得。示例中的 `tests` 由宿主登记。

从源码第一次运行，可以按[离线示例](examples/README.md)先算平均值，再用两个本地测试服务体验[命名 MCP 窗口](examples/README.md#用命名-mcp-窗口组合服务)。全程无需模型或账号。

## 核心设计与使用边界

- **五层模型与 `Session ≠ VM`**：架构自顶向下分为**参与者（Participant）→ 客户端（Client）→ 宿主管理器（Host）→ 会话/窗口（Session）→ 虚拟机（VM）**。Session 是长期存在的逻辑工作台（`Hot ⇄ Archived → Closed`），VM 是按需分配、闲时可回收的计算实例（`1 : 0..1`）。Host 通过热 VM 池调度活跃实例（不限制逻辑会话总数），空闲自动冷归档并在续接时唤醒，支持多 Agent / Swarm 并发。
- **所有输入保持合法 JS**：支持熟悉的 JS 表达式、顶层 `await`、`return`、`throw`、CommonJS 与不经过 shell 的跨平台 `$` 命令模板；底层都是 JS 函数。仅提供 ESM 的包不在支持范围内，也不追求完整 Node.js 兼容。
- **前端策略与软中断**：窗口只管执行、打断和销毁，不内置默认超时；执行期限、确认交互与出口折叠/截断预算由各客户端前端决定，底层只保留防宿主崩溃（OOM / 栈溢出 / 挂死）的安全阀。打断统一先走**软中断**（窗口和变量保留），仅在宽限期满停不下来或二次强制中止时才销毁 VM。
- **按入口配置能力、派发期确认与多工作区护栏**：主机能力通过可组合的 `--cap` / `host_caps`（`none`、`fs:read`、`fs`、`exec`、`env`；其中 `exec` 自动包含 `env`，`fs` 覆盖 `fs:read`）统一控制。本机直接使用的 `doro`（含无模型纯窗口 / `doro repl`）与 `doro run` 默认启用 `fs,exec`，`doro -p`、`doro acp` 与 `doro mcp` 保持默认零模块、须显式配置挂载能力。派发期按操作确认通过 `--approval <yolo|mutating|all|readonly>`（及 `--confirm`）控制（CLI 默认 `yolo`，Desktop GUI 默认 `mutating`，无交互审批通道的 `doro mcp` 在 `mutating`/`all` 下返回结构化 `approval_required` 且 0 副作用）。支持一次性配置多个工作区，`fs.*` 默认随每窗口 `cwd` 移动，需要目录边界约束时可开启 `--confine-workdir`；默认保护 `.git/` 禁写以及 `.env`、用户级配置与归档目录、凭据密钥等敏感路径（**`PathGuard` 是宿主内路径护栏而非操作系统沙箱，开启 `exec`/`$` 含 `fs:read,exec` 后绝非只读模式，子进程内部文件与网络访问不受 OS 沙箱约束**）。旧版 `--preset` / `"presets"` 已移除，详见[命令行设计](CLI.md)与[升级与回退指南](docs/upgrade-and-rollback.md)。
- **Secrets 原则与每窗口 Vault**：doro 自身模型 API key（`DORO_API_KEY`、`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN`、`OPENAI_API_KEY`、`GEMINI_API_KEY` 及当前生效配置的模型 key）绝不进入窗口、会话记录、`process.env` 或子进程环境，仅通过用户级配置文件或环境变量提供，输出与确认卡片中若出现原值自动打码为 `***`。额外开发凭据可通过 `--secret-env <VAR>`、用户级 `extra_secret_env_vars`（工作区 `.doro.json` 严禁声明）或 `user.ask(prompt, { secret: true })`（TUI 无回显 TTY、GUI 掩码密码框、ACP 默认安全失败）存入当前窗口私有 Vault，以不透明 `SecretHandle` 定向传给 `exec.run` / `exec.start` / `` $ `` 的 `secretEnv`（禁止传入模型 key）；业务内容过滤交给个人网关。
- **项目上下文与安全恢复**：自动只读发现项目根目录与级联 `AGENTS.md`（仅作开发规范提示，绝不扩大权限；MCP 仅提供紧凑摘要而不重复灌入全文）；`doro.compact()` 执行开发任务检查点压缩，冷归档唤醒提供磁盘对账报告（`ReconcileReport`），行动回执（`receipts`）记录每次变更且禁止盲目重放不确定写入。
- **Subagent 客户端边界**：多 Agent / 子 Agent 协作能力限定在 TUI / GUI 客户端演进；`doro mcp` 与 `doro acp` 不开放 subagent 能力，编排权归上游 Harness。

## 安装与校验

`doro` CLI 以纯 Go（`CGO_ENABLED=0`）单文件二进制分发，无 Node.js / Python / npm 等外部运行时依赖；同时随同一 Release 提供免安装的 Windows x64 桌面便携包。从 [GitHub Releases](https://github.com/klarkxy/doro/releases) 下载对应平台产物、`SHA256SUMS.txt`、`LICENSE` 与 `NOTICES.md`：

- **Windows CLI**：`doro-windows-amd64.exe`、`doro-windows-arm64.exe`
- **Windows 桌面便携包**：`doro-desktop-windows-amd64-<tag>.zip` 及 `doro-desktop-windows-amd64-<tag>.zip.sha256`（见 [桌面端快速开始](docs/quickstart-gui.md)）
- **macOS CLI**：`doro-darwin-arm64`、`doro-darwin-amd64`
- **Linux CLI**：`doro-linux-amd64`、`doro-linux-arm64`

~~~sh
# Linux / macOS 校验并安装
sha256sum -c --ignore-missing SHA256SUMS.txt   # macOS 可用 shasum -a 256 -c --ignore-missing SHA256SUMS.txt
chmod +x doro-linux-amd64 && mv doro-linux-amd64 /usr/local/bin/doro
doro version
~~~

~~~powershell
# Windows (PowerShell) 校验并运行
Get-FileHash .\doro-windows-amd64.exe -Algorithm SHA256
.\doro-windows-amd64.exe version
~~~

> 发布遵循双 module 独立打标：CLI 二进制发布标签为 `vX.Y.Z`，运行时库模块标签为 `mode/vX.Y.Z`。

## 多 Harness 快速接入（`doro mcp`）

任意支持 MCP stdio 的 Agent Harness（Claude Code、Cursor、Codex、Antigravity、DeepSeek Harness 等）均可零代码接入单一工具 `run_code`；仓库在 [`integrations/`](integrations/README.md) 中提供现成模板与 Skill：

- 通用 MCP 配置模板：[`integrations/.mcp.json`](integrations/.mcp.json)、开发档 [`integrations/doro.mcp.example.json`](integrations/doro.mcp.example.json) 与只读档 [`integrations/doro.mcp.readonly.example.json`](integrations/doro.mcp.readonly.example.json)
- 通用 [doro mode Skill](integrations/doro-mode/SKILL.md)、[多宿主配置详表](integrations/HOSTS.md) 与 [旧安装迁移指南](integrations/MIGRATION.md)
- ACP 编辑器注册模板：[Zed](integrations/acp/zed.settings.example.json) · [VS Code Insiders (`acp-client`)](integrations/acp/vscode-acp.settings.example.json)（用法见 [ACP 快速开始](docs/quickstart-acp.md)）
- 通用 Agent Plugin（符合 Agent Plugins 1.1.0 标准，兼容 Antigravity 等多宿主）：[`integrations/doro-plugin/`](integrations/doro-plugin/README.md)（打包 `plugin.json`、`mcp.json`、精简路由规则与按需 Skill）
- 各 Harness 分步接入指引：[`integrations/README.md`](integrations/README.md) · [MCP 快速开始](docs/quickstart-mcp.md)

~~~sh
# 使用配置文件启动 doro mcp（默认零模块；v0.1 默认启用 --trust-mode=true）
doro mcp --config integrations/doro.mcp.example.json

# 或直接通过 --cap 显式挂载主机能力（完整能力 fs,exec，只读文件 fs:read；ACP 集成可用 doro acp）
doro mcp --cap fs,exec --workdir .
~~~

## 构建与运行

根模块需要 Go >= 1.27（独立的 `mode/` 运行时模块仍支持 Go >= 1.26），纯 Go（`CGO_ENABLED=0`），仓库包含两个 module：

- 根目录 `github.com/klarkxy/doro`：`doro` CLI、MCP、ACP 与 TUI 前端（仅根模块引入外部协议/界面依赖，如 `github.com/modelcontextprotocol/go-sdk`，MIT）
- `mode/` `github.com/klarkxy/doro/mode`：运行时核心（仅直接依赖 `github.com/MoeForge/moejs`，纯 Go 解释器；0.x 阶段不承诺公开 Go SDK 稳定性）

~~~sh
# 离线运行全部测试（双 module）
go test -count=1 ./... && (cd mode && go test -count=1 ./...)

# 构建并运行离线两轮样例
CGO_ENABLED=0 go build -o doro .
./doro smoke

# 直接打开 IPython 式滚动窗口（未配置模型时即为纯 JS REPL；配置模型后人与 doro 共用同一窗口，默认启用 fs,exec）
./doro
./doro repl

# 一次性 Headless 任务：输出 NDJSON 事件流、按 JSON Schema 校验结构化结果并原子落盘
./doro -p "检查当前仓库测试状态" --cap fs:read --json -o result.json \
  --output-schema ./result.schema.json \
  --effort medium --max-duration 2m --max-tokens-budget 50000 \
  --append-system-prompt "仅输出关键结论"

# 不经模型直接运行脚本（默认 fs,exec，支持 fs、workspace、exec/$、process；--cap none 可关闭全部可选主机能力）
./doro run script.js

# 启动 MCP run_code 服务（stdio，不读取模型配置，默认零模块；--modules-dir 须指向已存在目录）
./doro mcp --cap fs,exec
./doro mcp --modules-dir ./modules

# 需要写文件或运行命令前人工确认时开启 --approval mutating（或 --confirm）；隐藏额外开发密钥可传 --secret-env
./doro --cap fs,exec --approval mutating --secret-env GITHUB_TOKEN
~~~

### 模型能力快照（models.dev）与依赖跟进

`doro` 在构建时通过 `//go:embed` 内嵌精简的离线模型能力快照 [`internal/llm/models_snapshot.json`](internal/llm/models_snapshot.json)，仅从官方供应商提取 `limit.context`、`limit.output`、`reasoning`、`tool_call`、`structured_output` 五个实际消费字段，并按官方供应商 ID + 模型 ID 稳定排序。普通构建、测试、启动与推理零联网依赖；目录仅用于补齐缺失能力信息，不会改写协议、地址、密钥、模型可用性或计费。生效优先级始终为：`CLI > 环境变量 > model_options > 全局配置 > 有效供应商信息 > models.dev 快照 > 未知模型旧默认`（缺失字段保持未知，`reasoning` 布尔值不推导 effort 档位，`limit.output` 不作为默认请求 `max_tokens`）。

- **生成 / 刷新命令**（纯 Go 标准库实现，同一输入字节级一致；遇到无效或空输入拒绝写入，不会覆盖已有有效快照）：
  ~~~sh
  # 联机拉取最新 https://models.dev/api.json 并刷新内嵌快照
  go generate ./internal/llm
  # 或在仓库根目录显式执行：
  go run ./internal/llm/cmd/genmodels -out internal/llm/models_snapshot.json

  # 从本地样例离线可重复生成
  go run ./internal/llm/cmd/genmodels -in ./models_dev_api.json -out internal/llm/models_snapshot.json
  ~~~
- **刷新时机**：官方模型新增、上下文窗口或输出上限变更、或配合根模块依赖升级时按需手工刷新，审阅快照 diff 并运行离线测试验证：
  ~~~sh
  go test -count=1 ./internal/llm/... ./internal/cli/...
  ~~~
- **回退方法**：若刷新快照引发异常，按是否已提交选择对应命令还原快照文件，重新运行离线测试并重新构建二进制使内嵌快照生效；无需重编时也可通过配置文件（`context_window` / `capabilities` / `model_options`）、环境变量（如 `DORO_CONTEXT_WINDOW`）或 CLI 参数显式覆盖单个模型参数：
  ~~~sh
  # 尚未提交的本地刷新：恢复到当前 HEAD
  git checkout HEAD -- internal/llm/models_snapshot.json

  # 已经提交的异常刷新：恢复到指定的正常提交（如异常刷新提交的父提交 <good-commit>）
  git checkout <good-commit> -- internal/llm/models_snapshot.json

  # 验证并重新构建内嵌快照
  go test -count=1 ./internal/llm/... ./internal/cli/...
  CGO_ENABLED=0 go build -o doro .
  ~~~
- **Fantasy 依赖跟进**：[`.github/dependabot.yml`](.github/dependabot.yml) 每日仅检查根模块（`directory: "/"`）的 `charm.land/fantasy` 发布版并走现有 CI 验证，不触碰独立运行时模块 `mode/`，构建时亦不自动拉取最新版本。

## 查阅

- **四端快速开始与迁移**：[MCP](docs/quickstart-mcp.md) · [ACP](docs/quickstart-acp.md) · [TUI](docs/quickstart-tui.md) · [Windows 桌面端](docs/quickstart-gui.md) · [升级与回退指南](docs/upgrade-and-rollback.md) · [故障排查（`doro doctor`）](DOCTOR.md)
- [双色鲸鱼标志与应用图标](assets/brand/README.md) 提供横排和竖排标志、桌面图标和 favicon。支持 MCP 图标的客户端可以直接从 `doro mcp` 读取内嵌图标。
- [API 参考草案](API.md) 描述五层模型、会话生命周期、求值、软中断、窗口对象与安全边界。
- [命令行设计](CLI.md) 描述 `doro` 各前端入口、边界、IPython 式滚动窗口、事件流与版本顺序。
- [会议纪要与讨论原文](history/README.md) 记录全部设计演进与历史取舍。
- [窗口优先总单](https://github.com/klarkxy/doro/issues/72)、[设计总单](https://github.com/klarkxy/doro/issues/1) 和 [版本里程碑](https://github.com/klarkxy/doro/milestones) 跟踪实施与验收。
- [Pull requests](https://github.com/klarkxy/doro/pulls) 记录具体变更和验证证据。

以 [Apache-2.0](LICENSE) 许可发布。

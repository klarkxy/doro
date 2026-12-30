# 2026-12-22 · go-ptc 功能讨论纪要

**艾薇娜 × Astra**　[逐字稿](2026-12-22-go-ptc.md) · [设计总单](https://github.com/klarkxy/go-ptc/issues/1) · [版本里程碑](https://github.com/klarkxy/go-ptc/milestones)

> 我们的核心就是在我们的虚拟nodejs里执行大模型（甚至可能不是大模型）发来的一段nodejs脚本。
>
> —— 艾薇娜，第 13 轮，节选

原文保留 44 轮讨论的发言、示例、笔误及后来撤回的提议。省略工具过程和整理归档的指令。下表链接到各段原文的起始行。读到早期方案时，可以对照后面做决定的那一轮。

| 轮次 | 讨论焦点 | 结论 |
| --- | --- | --- |
| [1–6](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L1) | 为什么选 JS | 让模型先写程序，按需探索、报错和纠错。保留 go-ptc 的定位，等 Margo 收尾后再核对基础设施。 |
| [7–10](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L1306) | 像终端一样离开和回来 | 等待多久由调用者决定。可查状态、等待一个或多个窗口，顺带收到状态变化。宿主决定是否主动唤醒模型。 |
| [11–13](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L2145) | 谁保存程序 | 文件系统、程序存储和模块来源交给宿主。核心运行收到的代码，不判断脚本的业务用途。 |
| [14–20](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L2458) | 同一窗口连续试验 | 支持末尾表达式、顶层 await 和 return。跨轮允许重新声明，最新成功绑定生效。In 保存输入，Out 保留结果引用，展示截断不改原值。 |
| [21–27](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L3279) | 每个窗口只有一个前台队列 | Session 独立于 Agent Loop。FIFO 执行，可等待特定输出。排除 Ctrl+C。一次性执行就是用完即关的 Session。 |
| [28–31](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L4040) | 给程序传数据和能力 | 每次提交独立绑定 inputs，支持宿主函数，默认异步。Go SDK 和反射映射推迟讨论。 |
| [32–36](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L4566) | 何时审批 | 已开放 API 可正常发现和引用。运行时预分类、拦截实际操作，宿主解释“始终允许”、保存并撤销授权。 |
| [37–42](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L5158) | 怎样找包和换版本 | 显式热重载。已知包名直接 require，陌生包通过 npm 搜索和安装。支持指定版本，缓存共享，运行实例隔离。 |
| [43–44](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L5796) | 兼容到哪里 | 只支持 CommonJS。放弃 ESM 和完整 Node.js 兼容目标，保留熟悉的 JS 写法。 |

## 留给后续验证的问题

- 第 1 轮约定先等 Margo。迁入时记录可复用的测试、隔离、预算和回执，实测引擎对跨轮绑定、事件循环及 CommonJS 的支持。
- 第 31 轮暂缓 Go SDK。先通过脚本和宿主交互样例验证需求，再判断是否需要公开 Go 接口。
- 第 39–44 轮明确了 npm 的作用。兼容包清单、安装策略和具体权限默认值要靠样例验证。讨论里的包名和版本号都不能当成已验证支持的声明。

后续实现进度以 [Issues](https://github.com/klarkxy/go-ptc/issues) 和 [Pull requests](https://github.com/klarkxy/go-ptc/pulls) 为准。这里保留当时的讨论依据。

## 会后补录 · 2026-12-22

上表记录最初 44 轮讨论。原文末尾另附艾薇娜随后 6 条补充，包括归档范围、署名和开发顺序的调整。

**开发顺序已变更。** go-ptc 从[独立实现](https://github.com/klarkxy/go-ptc/issues/2)开始，不再等待或整体迁入 Margo。两边在执行窗口、模块和审批上的需求已经分化。待 go-ptc 运行稳定后再安排 [Margo 侧接入](https://github.com/klarkxy/go-ptc/issues/6)。第 1 轮及上文关于等待 Margo 的记录保留作历史依据。

## 会后补录 · 2026-12-22 晚

以下决定来自艾薇娜与 Claude Opus 5.5 的后续对话，原文未归档。

**仓库改名为 jsmode。** 定位为指定语言的 Code Mode，并保留会话常驻的特点。[L1234](https://github.com/klarkxy/jsmode/blob/main/history/2026-12-22-go-ptc.md?plain=1#L1234) 中“不改名到 gojs 之类”的记录保留作历史依据：当时否定的是按执行环境命名，新名字保留的是 Code Mode 这一范式。上文的旧仓库链接由 GitHub 自动跳转。

**引擎与求值规则。** [预研 #42](https://github.com/klarkxy/jsmode/issues/42) 选定 goja 和 AST 改写。跨轮 `const` 仍只读，需要重新声明才能覆盖；执行超时销毁整个窗口；末尾赋值不自动返回结果。

**v0.1 收缩为最小形态。** 进程内、可信输入下的同步窗口，附带一个 MCP `run_code` 入口。会话先做状态保留，离开再回来、排队、等待和重连等 v0.1 运行稳定后再规划。移出 v0.1 的任务暂不排期。

## 后续讨论原文

- [2026-12-22　jsmode 规划与 v0.1 收缩](2026-12-22-jsmode-planning.md)　艾薇娜 × Claude Opus 5.5。上文“会后补录 · 2026-12-22 晚”各项决定的原文，另含许可证、合并流程和预研代码复用的取舍。
- [2026-12-22　jsmode 命令行与最小 Agent](2026-12-22-jsmode-cli-agent.md)　艾薇娜 × Claude Opus 5.5。决定把原计划放在 Dorothy 的最小 harness 移到本仓库，结论见下文“会后补录 · 2026-12-22 深夜”。

## 会后补录 · 2026-12-22 深夜

以下决定来自上面这场讨论。

**最小 Agent 移入本仓库，命令就叫 jsmode。** Dorothy 原计划自建的 Doro CLI（[dorothy#121](https://github.com/klarkxy/dorothy/issues/121)）改由本仓库提供。只给模型一个执行代码的工具，人格、记忆、Life Loop 等留在 Dorothy。设计见 [CLI.md](../CLI.md)，任务见 [#46](https://github.com/klarkxy/jsmode/issues/46)。

**一个命令，几条边界。** `cmd/jsmode` 是独立 module，版本与运行时各自独立；`mcp` 不碰模型配置；所有模式默认零模块；审批前 Agent 与 `mcp` 须显式开启信任模式；防止递归拉起自身。原 `jsmode serve` 改称 `jsmode mcp`。

**版本顺序。** 第一版是行模式（含 `-p`/`--json`、`run`、`repl`），第二版是 ACP（等审批），第三版是 TUI，GUI 以后再说。事件从第一版起按 ACP 的形状定义，各界面只消费事件流。

**中断语义。** Ctrl+C 在模型输出时取消本轮；在 JS 执行中等同超时，销毁窗口。API 草案相应改为“没有保留窗口的中断操作”。

## 会后补录 · 2026-12-22 深夜（改名）

同一场讨论的后半段，原文续在 [2026-12-22-jsmode-cli-agent.md](2026-12-22-jsmode-cli-agent.md) 末尾。上一节中“命令就叫 jsmode”以本节为准。

**仓库改名为 doro。** `jsmode` 容易被读成 JS 的模块模式（ESM，而本项目恰好不支持），也和编辑器里的 `js-mode` 混淆。命令行叫 `doro`，以后的 `doro code` 等形态也挂在它下面。运行时叫 doro mode，是单独的 module `github.com/klarkxy/doro/mode`，嵌入方不会引入模型依赖。旧仓库名自动跳转，不走 npm 分发。

**Dorothy 改为接入方。** Dorothy 通过 ACP 或原生嵌入接入 doro。它现有的 `doro` 命令让出名字，改为 `dorothy`。`doro code` 先只做按会话运行的编程形态；长期驻留项目的部分仍是 Dorothy 的项目形态，doro 不依赖 Life Loop。

## 后续讨论原文 · 2026-12-23

- [2026-12-23　窗口优先与 TUI](2026-12-23-doro-window-and-tui.md)　艾薇娜 × Claude Opus 5.5。code mode 不再是 Agent 的附属品，人和 Agent 共用同一个 JS 窗口（讨论中提及的临时梳理文档 `doro-window-exploration.md` 未入库，核心结论见下文补录与 [#72](https://github.com/klarkxy/doro/issues/72)）。

## 会后补录 · 2026-12-23

以下决定来自上面这场讨论，任务总单见 [#72](https://github.com/klarkxy/doro/issues/72)。上文"会后补录 · 2026-12-22 深夜"中的中断语义、"所有模式默认零模块"、显式开启信任模式与原版本顺序/第三版全屏 TUI，以本节及 v0.1 默认 YOLO 调整为准。

**窗口优先。** 灵感来自 Python 的 `>>>`。窗口（Session）才是产品，人、模型、普通程序都是它的用户。doro 运行时有三个前端：MCP、TUI、ACP，本批改动进入 doro v0.1.0。直接运行 `doro` 就打开窗口，没有配置模型时是纯 REPL。

**窗口不管输入端是谁。** 窗口只提供执行、打断、销毁；超时、确认、渲染是前端的策略。打断只有一种语义：先软中断，变量保留，停不下来才销毁窗口。

**所有输入保持合法 JS。** 语法糖只借已有约定（`$`、`_`、`help`、`cd`、`glob`、极简 `process`），底层都是 JS 函数。`$` 不经过 shell，跨平台行为一致，差异只在 Go 宿主函数里处理。

**IPython 式 TUI。** 留在终端里滚动，没有固定的输入框和状态栏。提示符 `user ›` / `doro ›`，输出前面什么都不加。只有注释的输入就是给 doro 的指令，即 `doro.ask()` 的语法糖。设置也用 JS：`session.*` 管窗口和界面，`doro.*` 管 Agent。

**参与者平等。** `user`、`doro` 和以后的子 Agent 实现同一接口，唯一的原语是 `ask`，窗口的锁改为发言权栈。上了屏幕的就是公共记录，Agent 的推理私有，AI 看到的和人看到的一致。

**secrets。** API key 不经过窗口。完整设计是只进不出的 `secrets` 与不透明句柄，env 中像 secret 的变量同样以句柄出现；v0.1 只处理 doro 自己的 key。会话中的敏感内容过滤交给个人网关。

## 后续讨论原文 · 2026-12-23（会话与 VM 解耦及限制重划）

- [2026-12-23　会话与 VM 解耦及限制重划](2026-12-23-session-vm-limits.md)　艾薇娜 × Gemini 4 Neon。自顶向下拆分五层模型与 `Session ≠ VM`，用 Host 热 VM 池与两拍归档唤醒解决多 Agent/Swarm 并发爆限与跨天续接，重划窗内安全阀、多工作区与敏感路径保护，以及 subagent 客户端边界。结论见下文“会后补录 · 2026-12-23（会话与 VM 解耦及限制重划）”。

## 会后补录 · 2026-12-23（会话与 VM 解耦及限制重划）

以下决定来自上面这场讨论，任务拆解见 [#90](https://github.com/klarkxy/doro/issues/90)–[#93](https://github.com/klarkxy/doro/issues/93)（归入总单 [#72](https://github.com/klarkxy/doro/issues/72)，并同步更新 [#73](https://github.com/klarkxy/doro/issues/73)、[#78](https://github.com/klarkxy/doro/issues/78)、[#79](https://github.com/klarkxy/doro/issues/79)、[#83](https://github.com/klarkxy/doro/issues/83)、[#86](https://github.com/klarkxy/doro/issues/86)、[#87](https://github.com/klarkxy/doro/issues/87)）。

**五层模型与 `Session ≠ VM`。** 参与者 → 客户端（TUI / CLI / MCP / ACP / 未来 GUI）→ Host（管理器）→ Session（逻辑窗口）→ VM（物理运行时）。`Client ↔ Session` 为 M:N，`Session ↔ Participant` 为 1:N，`Session ↔ VM` 为 1:0..1；Session 状态机为 `Hot ⇄ Archived → Closed`，释放 VM 不再等于销毁 Session。

**Host 热 VM 池与两拍归档唤醒。** 不再限制逻辑 Session 总数（移除 16 个硬拒绝），改为 Host 调度热 VM 池（默认 `MaxHotVMs = 64`、`IdleTTL = 30m`，均可配置及设 0 关闭；满载时仅按 LRU 降级空闲 VM 为 `Archived`，绝不杀 `busy` VM）。冷归档默认落 `~/.doro/sessions/`（保留 7 天，按作用域隔离），存元数据、`cwd`/`env`、公共历史、顶层绑定清单及可选轻量 JSON 快照。针对无时间感的模型客户端（MCP），首次命中 `Archived` Session 时不执行代码，在同一 Session 下挂好新空 VM 并返回轻量 `session_archived` warning，下一次直接续跑；窗内通过 `session.archive()` / `session.restore()` / `session.close()` / `session.reset()` 统一操作。

**限制重划与敏感目标护栏。** 机制层只保留防宿主崩溃（OOM / 栈溢出 / 挂死）的安全阀：跨边界 `InputLimits` 放宽至 32 MiB / 深度 128、调用栈 1024、取消 `exec` 5 分钟硬顶、大幅放宽 `fs.*` / `exec` / 下游 MCP 进窗数据上限，与客户端出口展示预算（如 MCP 结果 64 KiB / 日志 32 KiB、默认超时 120s 且支持单次 `timeout_ms` 覆盖与 `--timeout 0`）彻底解耦。支持一次性配置多个工作区，`fs.*` 默认随每窗口 `cwd` 自由移动，原目录锁死改为可选 `--confine-workdir`；同时保留 `.git/` 禁写并默认扩展保护 `.env` / `.env.*`（模板除外）及凭据密钥路径。

**Subagent 客户端边界。** `DORO_NESTED` 维持默认深度 1 拒绝嵌套启动子 `doro` Agent；多 Agent / subagent（`doro.new` / `doro.fork` / `@`，[#83](https://github.com/klarkxy/doro/issues/83)）明确限定为 TUI / GUI 专属特化能力，MCP 与 ACP 不开放 subagent 能力。

## 后续讨论原文 · 2026-12-27（移除 preset，统一为宿主能力模型）

- [2026-12-27　移除 preset，统一为宿主能力模型](2026-12-27-remove-preset-host-caps.md)　艾薇娜 × Gemini 4 Neon × GPT-6.3 Astra。重新审视 `preset` 的历史由来与现状耦合，与 Codex（GPT-6.3 Astra）进行两轮只读架构对抗与收敛，决定在 v0.1.0 发布前彻底移除 `preset` 概念与 `coding`/`readonly` 聚合模块（讨论中提及的临时整理文档 `doro_remove_preset_design.md` 未入库，核心结论见下文补录与 [#321](https://github.com/klarkxy/doro/issues/321)）。

## 会后补录 · 2026-12-27（移除 preset，统一为宿主能力模型）

以下决定来自上面这场讨论，任务拆解见 [#321](https://github.com/klarkxy/doro/issues/321)（子单 [#322](https://github.com/klarkxy/doro/issues/322)–[#327](https://github.com/klarkxy/doro/issues/327)，归入 `doro v0.1.0` 里程碑并同步标注 [#72](https://github.com/klarkxy/doro/issues/72)、[#57](https://github.com/klarkxy/doro/issues/57)）。

**彻底移除 `preset`，回归三层模型。** v0.1.0 发布前删除 `Preset` / `Registry` / `ConflictProvider` / `GlobalsProvider` / `PromptProvider`、`--preset` / `"presets"` 及 `require("coding")` / `require("readonly")`。空 JS 窗口只保留三个概念：窗口自身机制（`Builtins`）、宿主挂载模块（内置宿主能力 `host_caps` 与外部挂载）和宿主执行策略（`TrustMode`、`PathGuard`、`secrets` 及后续 `#8`/`#17`/`#5`/`#7`）。旧 `--preset` 与 `"presets"` 给出明确迁移报错，严禁静默忽略。

**命名与宿主能力契约（`--cap` / `host_caps`）。** CLI 使用 `--cap`，JSON 配置、`--show-config` 与 `session.status()` 统一使用 `host_caps`（保留 `Builtins` 指代窗口原语、`capabilities` 指代模型能力）。v0.1 提供 `fs:read`、`fs`、`exec`、`env` 四项可选声明及 `none` 清空语义：`fs` 包含读写删，`exec` 单向包含窗口 `env`，暂不引入 `all`，共 9 种规范化有效组合。本机 `doro` / `repl` / `run` 默认 `fs,exec,env`；`doro -p`、`doro mcp`、`doro acp` 默认 `[]`；用户级 `config.json` 支持按入口配置 `host_caps`（不扩散到 `mcp`），工作区 `.doro.json` 禁止声明 `host_caps`。

**中性 JS 模块与运行时解耦。** 模块固定为 `fs`（含 `fs.glob`）、`workspace`（仅 `{ cd, pwd }`，移除 `workdir`）、`exec`、`$` 与 `process`（仅在 `run` 或启用 `env`/`exec` 时挂载，未启用成员遵循标准 `undefined` 语义并由 `help()` 说明启用方式），全局快捷方式从实际导出直接生成。流式 `console` 下沉至 `mode.Options` 使 `doro run --cap none` 同样具备实时输出；`exec.run` 与 `$` 新增单次命令临时环境覆盖（`{ env }` / `.env(...)`）；`session.save()` 改按 `FSReadWrite` 判定，原 `internal/preset/` 按职责拆分为 `hostcap`、`pathguard`、`secrets`、`mcpbridge`、`catalog`。

**归档作用域绑定能力与资源边界。** 无论默认工作区 namespace 还是显式 `--namespace`，物理归档作用域一律由逻辑 namespace 与 `ArchiveBoundary`（工作区集合、`PrimaryWorkDir`、规范化 `host_caps`、`confine_workdir`、`guardrails`、`modules_dir`、下游 MCP 完整目标不透明摘要、作用域版本）共同派生，并由 `mcpserver`、`doctor`、`--show-config` 与 `session_id` 查找路径共用同一函数；恢复时按当前宿主配置重建能力并重新校验 `CWD` 与环境。


## 讨论补录 · 2026-12-26 至 2026-12-29

艾薇娜 × Astra

- [2026-12-26　模型使用 doro 的意愿与实际障碍](2026-12-26-doro-mode-usage.md)
- [2026-12-26　doro mode 更名、能力发现与首版规划](2026-12-26-doro-mode-and-discovery.md)
- [2026-12-28　TUI 与桌面端设计，原地输入、插件和图表](2026-12-28-tui-and-gui-design.md)
- [2026-12-29　首版范围与 MCP、ACP、TUI、GUI 四端使用体验](2026-12-29-v01-product-scope.md)
- [2026-12-29　从文件编辑到 npm、ESM 与 Node.js 兼容](2026-12-29-npm-esm-and-nodejs.md)（末尾从“挂个新的总issue，然后拆单吧”起为分叉会话，对应 [#428](https://github.com/klarkxy/doro/issues/428)）
- [2026-12-30　窗口重构、Deep View、APP 与多 Agent 协作](2026-12-30-window-refactor-and-agents.md)

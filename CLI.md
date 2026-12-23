# doro 命令行

[首页](README.md) · [API 参考草案](API.md) · [讨论记录](history/README.md) · [命令行总单](https://github.com/klarkxy/doro/issues/46)

本文描述 `doro` 命令的设计与当前实现状态。项目分两部分：运行时 doro mode 给宿主嵌入；`doro` 命令是建在运行时之上的最小 Agent，同时提供 MCP 和 ACP 入口，以后的 `doro code` 等形态也挂在它下面。命令本身也是一个宿主，与 Dorothy 等嵌入方地位相同。

## 命令

| 命令 | 用途 | 状态 / 计划 |
| --- | --- | --- |
| `doro` | 交互式 Agent（行模式已实现，特色 TUI 纳入 v0.1）。需要模型配置 | v0.1（行模式已实现，TUI 待实现） |
| `doro -p "..."` | 一次性任务。`--json` 逐行输出事件 | v0.1（已实现） |
| `doro run task.js` | 在临时窗口执行脚本，不调用模型 | v0.1（已实现） |
| `doro repl` | 人逐段提交代码到一个常驻窗口 | v0.1（已实现） |
| `doro mcp` | MCP stdio 服务，暴露 `run_code`，可挂载预设与下游 `--mcp-server` | v0.1（已实现，通用 Harness 插件/配置增强待补齐） |
| `doro acp` | ACP 服务端（v0.1 默认 YOLO，复用同一事件流） | v0.1（待实现，[#54](https://github.com/klarkxy/doro/issues/54)） |
| `doro code` | 按会话运行的编程形态 | 待排期（[#57](https://github.com/klarkxy/doro/issues/57)） |

`run` 和 `repl` 不经模型就能验证跨轮绑定、末尾表达式和报错形态。内部 Worker 入口不列入用户命令。

## 只给模型一个工具

Agent 只向模型提供一个执行代码的工具。读写文件、执行命令等能力是窗口里的模块，由预设登记，循环本身不认识它们。一行代码也是一个程序：`read("go.mod")` 和几十行的批处理走同一个入口。

循环提供上下文管理的机制，保留什么由宿主决定。`doro` 命令用一套简单默认值；Dorothy 嵌入时由它自己的 Segment 决定。

## 边界

1. **独立 module。** 仓库根目录 `github.com/klarkxy/doro` 是 CLI。运行时在 `mode/` 下单独一个 module（`github.com/klarkxy/doro/mode`），模型 SDK、MCP、ACP 和 TUI 依赖都不进它的 `go.mod`。CLI 打 `vX.Y.Z` 标签，运行时打 `mode/vX.Y.Z`，版本各自独立。
2. **`mcp` 不碰模型。** 不读取模型配置，没有模型配置也能启动。stdout 只写协议，诊断写 stderr。
3. **默认零模块。** 所有模式都一样，文件和命令能力只经显式预设开启，如 `--preset coding`。MCP 的调用方是另一个 Agent，它能拿到什么必须由启动配置写明。
4. **第一阶段默认 YOLO，权限后续补齐。** 在审批（[#17](https://github.com/klarkxy/doro/issues/17)）与进程隔离（[#5](https://github.com/klarkxy/doro/issues/5)、[#7](https://github.com/klarkxy/doro/issues/7)）到来前，v0.1 默认启用信任模式（`--trust-mode` 默认 `true`，即 YOLO），降低开箱接入任意 Harness、ACP 与 TUI 的摩擦。Agent 模式下仍保留 `--confirm` 用于按次 `y/n` 确认，以及 `--trust-mode=false` 用于显式拒绝非信任执行；`coding` 预设的工作区边界与防递归守卫持续生效。
5. **防止递归。** 开启命令预设后，模型可能调用 `doro` 拉起自身。检测到嵌套时默认拒绝启动 Agent，显式允许才放行。

## 事件流

行模式、`--json`、ACP 和 TUI 消费同一份事件流：模型文本增量、代码提交、执行结果、`background_logs`、权限请求与答复、用量和本轮结束。循环和审批逻辑不放进任何界面，因此几个入口的结果、权限和副作用一致。

事件从第一版起按 ACP 的会话更新、工具调用、权限请求和取消的形状定义。接入 ACP 时只是多一个消费者。

## 中断

| 正在发生 | Ctrl+C 的效果 |
| --- | --- |
| 模型流式输出 | 取消本轮模型请求，窗口和变量保留 |
| JS 执行中 | 等同执行超时：销毁整个窗口，提示变量已丢失 |

不提供“中断后窗口仍存活”的状态，与 API 草案的超时语义一致。

## 版本顺序

| 阶段 | 内容 | 前置 |
| --- | --- | --- |
| **`doro` v0.1.0（默认 YOLO）** | 行模式交互、`-p`/`--json`、`run`、`repl`、`coding` 预设、任意 Harness 可接入的 MCP/插件增强、`doro acp` 与特色 TUI（保留行模式为回退，中文输入法与 CJK 宽度纳入验收） | 运行时 `mode/v0.1.0` |
| 后续版本（权限与运行时增强） | 细粒度运行时审批（[#17](https://github.com/klarkxy/doro/issues/17)）映射至 ACP/TUI、进程隔离、异步交互窗口、npm 包加载 | 运行时 `mode/v0.2+` / `v0.3+` |
| 待排期 | `doro code` | `doro` v0.1.0 稳定 |
| 以后 | GUI | 优先由 ACP 客户端代替 |

第一阶段先以默认 YOLO 交付完整可用的 MCP/插件、ACP 与特色 TUI 体验，具体版本号发布时按版本规则确定，不走 npm 分发；权限审批与隔离在后续版本渐进补齐，不重写事件模型。

## 与 Dorothy 的关系

Dorothy 是 doro 的接入方：可以通过 ACP 连接 `doro acp`，也可以把运行时和循环嵌入为原生底座。人格、记忆、Life Loop、Segment、反射和授权策略留在 Dorothy。Dorothy 原有的 `doro` 命令改名为 `dorothy`（[klarkxy/dorothy#136](https://github.com/klarkxy/dorothy/issues/134)）。

`doro code` 只做按会话运行的编程形态，doro 不依赖 Life Loop。长期驻留项目、跟进 CI 和 Review 的部分属于 Dorothy 的项目形态。原 [klarkxy/dorothy#121](https://github.com/klarkxy/dorothy/issues/121) 中 Doro CLI 的部分迁至本仓库，对应关系见[命令行总单](https://github.com/klarkxy/doro/issues/46)。

# jsmode 命令行

[首页](README.md) · [API 参考草案](API.md) · [讨论记录](history/README.md) · [命令行总单](https://github.com/klarkxy/jsmode/issues/46)

本文描述 `jsmode` 命令的目标形态，尚无可运行版本。jsmode 分两部分：Go 运行时给宿主嵌入；`jsmode` 命令是建在运行时之上的最小 Agent，同时提供 MCP 和 ACP 入口。命令本身也是一个宿主，与 Dorothy 等嵌入方地位相同。

## 命令

| 命令 | 用途 | 计划 |
| --- | --- | --- |
| `jsmode` | 交互式 Agent，行模式。需要模型配置 | 第一版 |
| `jsmode -p "..."` | 一次性任务。`--json` 逐行输出事件 | 第一版 |
| `jsmode run task.js` | 在临时窗口执行脚本，不调用模型 | 第一版 |
| `jsmode repl` | 人逐段提交代码到一个常驻窗口 | 第一版 |
| `jsmode mcp` | MCP stdio 服务，暴露 `run_code` | 运行时 v0.1.0（[#43](https://github.com/klarkxy/jsmode/issues/43)），完整配置见 [#24](https://github.com/klarkxy/jsmode/issues/24) |
| `jsmode acp` | ACP 服务端 | 第二版 |

`run` 和 `repl` 不经模型就能验证跨轮绑定、末尾表达式和报错形态。内部 Worker 入口不列入用户命令。

## 只给模型一个工具

Agent 只向模型提供一个执行代码的工具。读写文件、执行命令等能力是窗口里的模块，由预设登记，循环本身不认识它们。一行代码也是一个程序：`read("go.mod")` 和几十行的批处理走同一个入口。

循环提供上下文管理的机制，保留什么由宿主决定。`jsmode` 命令用一套简单默认值；Dorothy 嵌入时由它自己的 Segment 决定。

## 边界

1. **独立 module。** 根目录 `github.com/klarkxy/jsmode` 只放运行时。`cmd/jsmode` 单独一个 `go.mod`，模型 SDK、MCP、ACP 和 TUI 依赖只进这里。CLI 打 `cmd/jsmode/vX.Y.Z` 标签，版本与运行时各自独立。
2. **`mcp` 不碰模型。** 不读取模型配置，没有模型配置也能启动。stdout 只写协议，诊断写 stderr。
3. **默认零模块。** 所有模式都一样，文件和命令能力只经显式预设开启，如 `--preset coding`。MCP 的调用方是另一个 Agent，它能拿到什么必须由启动配置写明。
4. **信任模式按命令声明。** 审批（[#17](https://github.com/klarkxy/jsmode/issues/17)）到来前，交互式 Agent、`-p` 和 `mcp` 运行模型写的代码，须显式开启信任模式。模型代码和读入的文件内容都可能带注入，进程内运行没有隔离。`run` 和 `repl` 的输入来自人，默认放行。
5. **防止递归。** 开启命令预设后，模型可能调用 `jsmode` 拉起自身。检测到嵌套时默认拒绝启动 Agent，显式允许才放行。

## 事件流

行模式、`--json`、ACP 和 TUI 消费同一份事件流：模型文本增量、代码提交、执行结果、`background_logs`、权限请求与答复、用量和本轮结束。循环和审批逻辑不放进任何界面，因此几个入口的结果、权限和副作用一致。

事件从第一版起按 ACP 的会话更新、工具调用、权限请求和取消的形状定义。第二版加 ACP 时只是多一个消费者。

## 中断

| 正在发生 | Ctrl+C 的效果 |
| --- | --- |
| 模型流式输出 | 取消本轮模型请求，窗口和变量保留 |
| JS 执行中 | 等同执行超时：销毁整个窗口，提示变量已丢失 |

不提供“中断后窗口仍存活”的状态，与 API 草案的超时语义一致。

## 版本顺序

| 阶段 | 内容 | 前置 |
| --- | --- | --- |
| [第一版 · 行模式](https://github.com/klarkxy/jsmode/milestone/7) | 单工具循环、行模式交互、`-p`/`--json`、`run`、`repl`、coding 预设、默认配置对照 | 运行时 v0.1.0 |
| [第二版 · ACP](https://github.com/klarkxy/jsmode/milestone/8) | `jsmode acp` | 审批（v0.3.0） |
| [第三版 · TUI](https://github.com/klarkxy/jsmode/milestone/9) | 全屏 TUI，行模式保留为回退。中文输入法与 CJK 宽度纳入验收 | 事件模型经 ACP 验证 |
| 以后 | GUI | 优先由 ACP 客户端代替 |

ACP 排在 TUI 之前：它的价值依赖权限请求，必须等审批；它没有渲染和输入法问题，又有现成客户端帮助验证事件模型。两者可以对调，代价是 TUI 更早面对事件模型返工。具体版本号发布时按版本规则确定。

## 与 Dorothy 的关系

Dorothy 把运行时和循环嵌入为原生底座，自己负责人格、记忆、Life Loop、Segment、反射和授权策略。`doro` 命令继续负责 Core 管理，不新增独立 Agent 子命令；独立使用走 `jsmode`。原 [klarkxy/dorothy#121](https://github.com/klarkxy/dorothy/issues/121) 中 Doro CLI 的部分迁至本仓库，对应关系见[命令行总单](https://github.com/klarkxy/jsmode/issues/46)。

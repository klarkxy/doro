<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/doro-Lockup-Dark.svg">
    <img src="docs/brand/doro-Lockup.svg" width="235" alt="doro">
  </picture>
</h1>

只给模型一个工具的最小 Agent，以及它背后的会话常驻 JS Code Mode：用一段 JavaScript 组合多次工具调用，只把需要的结果交回调用者。

模型、普通程序或宿主都可以提交代码。一个 Session 像一个持续打开的终端窗口，保留变量、模块和执行历史，下一次调用可以接着上次的结果继续算，无需重传数据。项目原名 go-ptc、jsmode，面向程序化工具调用（Programmatic Tool Calling）。

项目包含两部分：运行时 doro mode（`github.com/klarkxy/doro/mode`）给宿主嵌入；`doro` 命令是建在它之上的最小 Agent，只给模型一个执行代码的工具，同时提供 MCP 和 ACP 入口。见[命令行设计](CLI.md)。

> **独立开发中。** 运行时 `doro mode` 的 [v0.1 最小形态](https://github.com/klarkxy/doro/milestone/1)（进程内同步窗口、多轮 JS、`inputs`、宿主函数、宿主登记 CommonJS、`doro mcp`）与 `doro` 行模式 Agent（`doro`、`-p/--json`、`run`、`repl`、`--preset coding`、`--mcp-server`）均已实现。**第一阶段（v0.1）默认 YOLO 运行**，细粒度审批、进程隔离、异步观察与 npm 留待后续版本补齐；`doro` v0.1.0 目标还将纳入任意 Harness 接入增强、`doro acp` 与特色 TUI。下例展示目标用法。

## 在同一个窗口里分析两次

宿主传入一批测试记录，例如 `{"rows":[{"name":"parser","ok":false},{"name":"queue","ok":true}]}`。第一轮只看失败数量。

~~~js
const failures = inputs.rows.filter(row => !row.ok)
failures.length
~~~

第二轮取出名称。调用者无需再次传入整批记录。

~~~js
failures.map(row => row.name)
~~~

结果依次为 `1` 和 `["parser"]`。如果测试数据来自宿主提供的包，也可以用 `await require("tests").list()` 取得。示例中的 `tests` 由宿主登记。

## 使用边界

- 使用熟悉的 JS 表达式、顶层 `await`、`return`、`throw` 和 CommonJS。仅提供 ESM 的包不在支持范围内，也不追求完整的 Node.js 兼容。
- 每个窗口一次只运行一段代码。执行超时会销毁整个窗口，变量随之丢失；一次性任务用临时窗口完成。
- 宿主按实际操作授权。下载包、读取文件和发送网络请求分别判断。脚本持有函数引用不会获得长期权限。
- 文件系统、脚本保存位置、授权范围与模型调度由宿主决定。没有提供的能力会明确报错。

## 构建与运行

需要 Go >= 1.26，纯 Go（`CGO_ENABLED=0`），仓库包含两个 module：

- 根目录 `github.com/klarkxy/doro`：`doro` CLI 与 MCP 入口（仅根模块依赖 `github.com/modelcontextprotocol/go-sdk`，MIT）
- `mode/` `github.com/klarkxy/doro/mode`：运行时核心（仅直接依赖 `github.com/dop251/goja`，MIT；0.x 阶段不承诺 Go SDK 稳定性）

~~~sh
# 离线运行全部测试（双 module）
go test -count=1 ./... && (cd mode && go test -count=1 ./...)

# 构建并运行离线两轮样例
CGO_ENABLED=0 go build -o doro .
./doro smoke

# 启动交互式 Agent（行模式，第一阶段默认 YOLO；需配置模型 API）
./doro --preset coding

# 一次性任务并以 NDJSON 输出事件流
./doro -p "检查当前仓库测试状态" --preset coding --json

# 不经模型直接运行脚本或进入交互式 REPL
./doro run script.js
./doro repl

# 启动 MCP run_code 服务（stdio，不读取模型配置；--modules-dir 须指向已存在目录）
./doro mcp --preset coding
./doro mcp --modules-dir ./modules

# 需要每次执行前人工确认时可开启 --confirm；如需显式关闭 YOLO 可传 --trust-mode=false
./doro --preset coding --confirm
~~~

## 查阅

- [鲸尾标志与应用图标](docs/brand/README.md) 提供字标、快捷方式图标和 favicon。支持 MCP 图标的客户端可以直接从 `doro mcp` 读取内嵌图标。
- [API 参考草案](API.md) 描述调用方式、结果和失败语义。
- [命令行设计](CLI.md) 描述 `doro` 命令、事件流和版本顺序。
- [会议纪要与讨论原文](history/README.md) 记录取舍及其上下文。
- [设计总单](https://github.com/klarkxy/doro/issues/1) 和 [版本里程碑](https://github.com/klarkxy/doro/milestones) 跟踪实施与验收。
- [Pull requests](https://github.com/klarkxy/doro/pulls) 记录具体变更和验证证据。

以 [Apache-2.0](LICENSE) 许可发布。

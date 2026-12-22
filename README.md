# jsmode

给 Agent 用的会话常驻 JS Code Mode：用一段 JavaScript 组合多次工具调用，只把需要的结果交回调用者。

模型、普通程序或宿主都可以提交代码。一个 Session 像一个持续打开的终端窗口，保留变量、模块和执行历史，下一次调用可以接着上次的结果继续算，无需重传数据。项目原名 go-ptc，面向程序化工具调用（Programmatic Tool Calling）。

> **独立开发中，先做 [v0.1 最小形态](https://github.com/klarkxy/jsmode/milestone/1)。** 进程内、可信输入下的同步窗口：多轮 JS、inputs、宿主函数、宿主登记的 CommonJS 和一个 MCP `run_code` 入口。隔离、审批、异步观察和 npm 等 v0.1 稳定后再规划。下例展示目标用法。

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

## 构建与依赖

- 要求 Go >= 1.26.0。离线验证测试与样例：`go test ./...`、`go run ./cmd/jsmode smoke`。
- 核心运行时依赖为 `github.com/dop251/goja`（MIT），使用内置极简单协程事件循环，不引入 `goja_nodejs`。
- MCP 入口层计划于 `#43` 引入 `github.com/modelcontextprotocol/go-sdk`（MIT），不进入核心执行包。

## 查阅

- [API 参考草案](API.md) 描述调用方式、结果和失败语义。
- [会议纪要与讨论原文](history/README.md) 记录取舍及其上下文。
- [设计总单](https://github.com/klarkxy/jsmode/issues/1) 和 [版本里程碑](https://github.com/klarkxy/jsmode/milestones) 跟踪实施与验收。
- [Pull requests](https://github.com/klarkxy/jsmode/pulls) 记录具体变更和验证证据。

以 [Apache-2.0](LICENSE) 许可发布。

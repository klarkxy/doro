# go-ptc

用一段 JavaScript 组合多次工具调用，只把需要的结果交回调用者。

go-ptc 面向程序化工具调用（Programmatic Tool Calling）。模型、普通程序或宿主都可以提交代码。一个 Session 像一个持续打开的终端窗口，保留变量、模块和执行历史。调用者可以离开，稍后继续计算。

> **独立开发中。** 从[最小宿主和离线样例](https://github.com/klarkxy/go-ptc/issues/2)开始。待 go-ptc 运行稳定后，再安排 [Margo 侧接入](https://github.com/klarkxy/go-ptc/issues/6)。下例展示目标用法。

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

- 使用熟悉的 JS 表达式、顶层 `await`、`return`、`throw` 和 CommonJS。仅提供 ESM 的包不在支持范围内。
- 每个窗口按提交顺序执行。等待到期后程序可继续运行，一次性任务用临时窗口完成。
- 宿主按实际操作授权。下载包、读取文件和发送网络请求分别判断。脚本持有函数引用不会获得长期权限。
- 文件系统、脚本保存位置、授权范围与模型调度由宿主决定。没有提供的能力会明确报错。

## 查阅

- [API 参考草案](API.md) 描述调用方式、结果和失败语义。
- [会议纪要与讨论原文](history/README.md) 记录取舍及其上下文。
- [设计总单](https://github.com/klarkxy/go-ptc/issues/1) 和 [版本里程碑](https://github.com/klarkxy/go-ptc/milestones) 跟踪实施与验收。
- [Pull requests](https://github.com/klarkxy/go-ptc/pulls) 记录具体变更和验证证据。

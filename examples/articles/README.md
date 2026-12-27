# 参数化文章分析（#14）

在仓库根目录使用 Go 1.27+（根模块；独立的 `mode/` 模块仍支持 Go 1.26）和已缓存的依赖。设置 `GOPROXY=off` 可验证无网络依赖。

```sh
go run ./examples/articles
go test -v ./examples/articles
go test -v ./examples/articles -run TestExplicitReload
```

`sample/analyze.js` 按空白分词，统计词表中的词出现在多少对相邻段落中。
同一段的重复词只计一次，零分省略。按次数降序、同分按词升序排列。
`sample/sample.go` 中的两个四段样本及手算答案也供 `../discovery` 使用。

| 输入 | 手算排名 | 换用另一篇词表后的排名 | 正常结果字节 |
| --- | --- | --- | ---: |
| forest | pine 3、brook 1、mist 1 | moon 1 | 57 |
| shore | sand 2、boat 1、moon 1 | mist 1 | 56 |

默认命令给出 8 行实测 JSON。每行提交一次、分析一次，`OutputBytes` 只统计
`Result` 的紧凑 JSON，含累计调用数和排名。两次临时 `mode.Run` 的轮次与
`calls` 均为 1、1。常驻窗口两次 `Submit` 为 1、2。`SourceRequests` 只数宿主
收到的目标 JS 文件请求，忽略解析器对其他文件名的探测。内联始终为 0；
CommonJS 临时窗口为 1、1，常驻窗口为 1、0。

宿主固定来源和虚拟文件，参数只传段落和词表。没有文件、安装或网络工具。
脚本只返回计数和排名，驱动拒绝预览、截断及附带日志的结果。回归测试检查两窗口
共享注册表时的变量与实例隔离、同名来源缺失、初始化失败及无隐式重试。

`TestExplicitReload` 通过 `reload.js` 在第一个窗口调用 `require.reload("adjacent")`，
不重传原文，验证旧引用、新实例及第二个窗口的缓存和数据。缺少 #157 来源接口的
旧基线仅跳过这一项，支持该接口的版本必须实际通过重载测试。

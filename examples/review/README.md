# 只读审查对照（#13）

在仓库根目录使用 Go 1.27+（根模块；独立的 `mode/` 模块仍支持 Go 1.26）和已缓存的依赖。可设置 `GOPROXY=off` 验证离线运行。

```sh
go run ./examples/review
go run ./examples/review -native
go test ./examples/review
```

`-native` 不创建窗口，单次搜索返回 `["a.go","a.go","b.go"]`。默认入口分别用 Go 和
一个受控 Session 执行同一查询，逐行输出两份实测 JSON。Go 使用并发读取，JS 使用
`Promise.allSettled`。每条路径都先搜索 TODO，按路径去重，再各读 a.go、b.go
的第 1、2 页。b.go 的字符串字面量不满足行首 `// TODO:`，c.go 没有命中。

| a.go:2 情况 | 匹配页 | 缺口 | 交付次数 | 派生 JSON 字节 |
| --- | --- | --- | ---: | ---: |
| 正常 | a.go:1、a.go:2 | 无 | 4 | 41 |
| 截断 | a.go:1 | a.go:2 truncated | 4 | 50 |
| 缺页 | a.go:1 | a.go:2 missing | 3 | 48 |
| 宿主读取失败 | a.go:1 | a.go:2 failed | 3 | 47 |

两条路径均调用 5 次宿主工具。`Calls` 按字典序列出实际调用，消除并发完成顺序的影响。
`Turns` 分别是 0 和 1，`OutputBytes` 只计 `Derived` 的紧凑 JSON。宿主只开放
搜索及当前快照内的按页读取。每位 Reviewer、每个快照和每条路径独立持有交付记录。
截断只登记实际返回的前缀。缺页、失败、拒绝请求和脚本产生的内容均不能增加原文证据。
测试还检查跨快照读取、窗口变量隔离、拒绝写入，以及关闭窗口后的原生查询。

这里使用合成代码和模拟宿主，结果不能作为真实审查结论。未改变 Margo 的依赖或行为。
原生回退策略、功能开关、版本选择和真实 PR 评测由 Margo 决定。
真实 Worker 故障见 #5，完整观测见 #12。

# 一个窗口内发现、分析与复查（#22）

在仓库根目录使用 Go 1.27+（根模块；独立的 `mode/` 模块仍支持 Go 1.26）和已缓存的依赖，可设置 `GOPROXY=off`。
只需公共 `mode.Session.Submit`，不需要模型、账号、外部服务或 npm。

```sh
go run ./examples/discovery
go test -v ./examples/discovery
```

每行 JSON 对应一个独立窗口。前两行分别用宿主 CommonJS 包和同源内联程序跑完四轮。
文章、词表和计分函数均来自 `../articles/sample`。每对相邻段落中的同一词只计一次。

| 轮次 | 窗口内操作 | 预期结果 | 宿主读取 | 结果字节 |
| --- | --- | --- | ---: | ---: |
| 1 | `discover.js` 先看 `help()`、`require.available()`，用 `help.search("article")` 找到模块并复核 `help(match.id)` | 发现 adjacent、library 和 read | 0 | 102 |
| 2 | `analyze.js` 按段读 forest，用第一组词表分析 | pine 3、brook 1、mist 1 | 4 | 60 |
| 3 | `recheck.js` 从 `_2` 取第一名，用 `first` 中的段落重算 | pine 3 | 0 | 37 |
| 4 | `summarize(collect(inputs), inputs.words)` 换用 shore 和第二组词表 | sand 2、boat 1、moon 1 | 4 | 59 |

`DeclarationBytes` 为第一轮 `help("library")` 原始声明的 UTF-8 字节数（当前 97）。
`OutputBytes` 统计各轮结果的紧凑 JSON，第一轮包含字符串引号和转义，摘要只记录体积。
`SourceRequests` 只计目标 JS 源码请求，模块路径为 0、1、0、0，内联全为 0。
`Reads` 包括未交付的读取尝试。复查时宿主已收回当前文章的读取授权。

后三行模拟第一篇的不同缺口。段号从 1 开始，两端均包含。第 2 段不可读时继续检查
第 3、4 段，缺口为 2–2。交付一段后撤权，缺口为 2–4。只允许交付两段时，
缺口为 3–4。撤权或额度用尽立即停止。任一缺口都返回 `ranking: null` 和
`missing`，防止跨缺口计分。第一篇不完整时结束该窗口的流程。

测试用独立 Go 计算和手算结果核对两条路径，还检查第二篇额度用尽、越权访问及更换同名
包后缺失的依赖。宿主不提供安装能力或后备源。样例程序把原文保留在窗口内，常规输出
只含指标、排名和缺口，驱动拒绝带日志的结果。撤权只约束后续读取，已交付的数据仍可复查。

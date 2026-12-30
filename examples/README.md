# doro 离线示例

## 第一次运行

从仓库根目录执行。源码方式需要 Go 1.27+（仅根模块；独立的 `mode/` 模块仍支持 Go 1.26）和已缓存的依赖。已有本地二进制时，
脚本命令中的 `go run .` 可以换成 `doro`。全程无需模型、账号或外部服务。

```sh
go run . run --trust-mode=false examples/basic/average.js
```

应看到 `{"averageMs":25,"samples":4}`。脚本最后的表达式就是返回值。
`--trust-mode=false` 关闭默认本机能力，纯 JavaScript 和 `inputs` 仍可用（也可用 `--cap none` 显式清空可选主机能力）。
每次 `doro run` 都创建一个新窗口，退出时关闭。三个基础例子均不写文件，无需清理。

继续试 [JSONL 汇总](#统计目录与-jsonl) 或 [批量命令](#并行运行三条命令)。
想跨轮保留结果，直接看[命名 MCP 窗口](#用命名-mcp-窗口组合服务)。
[离线回归](#离线回归)可以一次跑完上述例子。

### 给同一个程序换参数

```sh
go run . run --trust-mode=false --inputs '@examples/basic/timings.json' examples/basic/slow.js
go run . run --trust-mode=false --inputs '{"ms":[4,9,20],"limit":9}' examples/basic/slow.js
```

[slow.js](basic/slow.js) 选出达到阈值的耗时，依次返回 `[35,41]` 和 `[9,20]`。
`--inputs` 放在文件名之前，接受 JSON 对象或 `@文件`。传 `[]` 时 CLI 拒绝运行，
传 `{}` 时脚本报告缺少有效的 `ms` 或 `limit`。命令中的引号适用于 Bash 和 PowerShell 7.3+。

### 加载本地 CommonJS

```sh
go run . run --cap fs:read --modules-dir examples/basic/modules --inputs '@examples/basic/timings.json' examples/basic/report.js
```

[report.js](basic/report.js) 用 `require("latency")` 加载本地的
[latency.js](basic/modules/latency.js)，输出 `{"medianMs":26.5}`。
这里只挂载 `fs:read` 只读文件能力与指定模块目录，无需 npm。去掉 `--modules-dir` 后无法加载模块。

## 统计目录与 JSONL

用 `--cap fs` 生成合成请求，成功后用 `--cap fs:read` 逐层统计。每次都要创建独占的空临时目录，
并行运行时每个生成进程各用一个目录。脚本只能防止串行重跑时覆盖已有的 `logs`，
`fs.write` 不支持原子独占创建。生成失败或中断后，丢弃该目录，从创建新目录开始重试。

从仓库根目录执行，`--workdir` 和 `--confine-workdir` 把文件操作限制在临时目录中。
`--workdir` 用逗号分隔多个目录，请选用路径不含逗号的临时位置。

PowerShell 7.3+

```powershell
$dir = [System.IO.Directory]::CreateTempSubdirectory("doro-data-").FullName
go run . run --cap fs --workdir $dir --confine-workdir examples/analysis/generate.js &&
  go run . run --cap fs:read --workdir $dir --confine-workdir examples/analysis/summarize.js
```

Bash

```sh
dir="$(mktemp -d)" &&
  go run . run --cap fs --workdir "$dir" --confine-workdir examples/analysis/generate.js &&
  go run . run --cap fs:read --workdir "$dir" --confine-workdir examples/analysis/summarize.js
```

[生成器](analysis/generate.js) 写完两批数据后写入 `logs/manifest.json`，返回
`{"generated":2}`。[汇总程序](analysis/summarize.js) 会拒绝缺少完整清单或清单所列
文件的样本。清单也计入文件数，所有可见 `.jsonl` 中的非空行计入请求数，5xx 计入失败数。

```json
{"directories":2,"files":3,"jsonl":2,"requests":5,"failures":2}
```

请在统计期间保持目录不变。列出可见子目录失败、全树超过 100 个可见条目、单文件
读取截断（8 KiB）、坏行或状态码错误都会停止统计。统计范围限于 `fs.list` 返回的条目，
隐藏或受保护的路径及宿主无法取得元数据的条目可能被跳过。用完后删除本次新建的临时目录。

## 并行运行三条命令

[batch.js](automation/batch.js) 用 `--cap fs,exec` 提供的 `$` 和 `Promise.all` 并行运行
三次 [slow.js](basic/slow.js)。最后一个参数指定可信的本地 doro 二进制。
若二进制所在的**绝对目录**已加入 `PATH`，可直接执行以下命令。

```sh
doro run --cap fs,exec --workdir . --confine-workdir --inputs '@examples/basic/timings.json' examples/automation/batch.js doro
```

`$` 查找裸命令名时跳过 `PATH` 中的相对目录。若只配置了相对目录，请把上面命令开头
和末尾的 `doro` 都换成可信的显式路径，例如 `./bin/doro` 或 `./bin/doro.exe`。

若从源码开始，先在 Bash 中执行 `dir="$(mktemp -d)"`，或在 PowerShell 7.3+ 中执行上一步
创建临时目录的第一行。确认目录已创建，再运行以下两行。为兼容 Windows，示例统一使用
`doro.exe`。在 Linux 或 macOS 上也可以把两处文件名都换成 `doro`。

```sh
go build -o "$dir/doro.exe" .
go run . run --cap fs,exec --workdir . --confine-workdir --inputs '@examples/basic/timings.json' examples/automation/batch.js "$dir/doro.exe"
```

参数插值不会经过 shell。`--confine-workdir` 只约束受控工作目录，无法隔离子进程。
第二条故意传错阈值，`.quiet().nothrow()` 让父程序收集退出码，其余结果仍按输入顺序返回。

```json
[{"limit":15,"count":3},{"limit":"typo","exit":1},{"limit":30,"count":2}]
```

换用大数组时，每个阈值按每批最多 1000 个耗时依次执行，避免超出系统命令行长度。
父程序检查子进程的 `--json` 结果，只有各批都返回完整数组才给出计数。启动失败、输出截断、
预览或解析失败时，该阈值返回 `error`。非零退出时返回 `exit`。其他阈值继续运行。

命令本身不写文件。自行构建的临时二进制用完即可随临时目录删除。

## 用命名 MCP 窗口组合服务

从仓库根目录启动[本地测试宿主](../verify/examples_mcp_test.go)。它启动两个只监听回环地址的
模拟 MCP 服务，再通过 stdio 驱动 `doro mcp --cap fs:read --no-archive`。
宿主为两个 `--mcp-server` 参数填入临时地址，不需要自己启动服务或登记配置。

```sh
go test -count=1 -v ./verify -run '^TestExamplesMCP$'
```

先读宿主打印的 `run_code` 工具摘要。别名 `b2` 和 `q7` 都提供 `lookup`，
仅凭名字无法分清用途。宿主依次把下列文件内容作为 `code` 发送给同一个
`session: "basket-example"`。表中调用数只统计两个服务收到的 `tools/call`。

| 轮次与脚本 | 本轮 `inputs` | 预期结果 | 新增业务调用 |
| --- | --- | --- | ---: |
| 1 · [发现](mcp/discover.js) | `{"stockQuery":"库存","priceQuery":"单价"}` | 库存用 `mcp/q7`，单价用 `mcp/b2` | 0 |
| 2 · [组合](mcp/quote.js) | `{"sku":"tea"}` | 库存 4 件，单价 325 分 | 2 |
| 3 · [换预算](mcp/budget.js) | `{"budgetCents":1000}` | 3 件，975 分 | 0 |
| 4 · [复查](mcp/budget.js) | `{"budgetCents":2000}` | 库存限制为 4 件，1300 分 | 0 |

第一轮分别调用 `help.search("库存")` 和 `help.search("单价")`，从 `source === "mcp"` 的结果中
选择唯一的已列出操作。`help(match.id)` 显示调用方式和参数，再用对应模块的 `tools()` 核对
当前工具确实存在并接受字符串 `sku`。此例要求目录完整且能在一页内查完，发现 `partial` 或
`truncated` 即停止。第二轮才并行调用服务，之后直接复用窗口里的 `quote`。

将第一轮的 `stockQuery` 改成 `快递` 会得到 `0 matches`，改成 `lookup` 会得到
`2 matches`。两种情况都停止。`--cap fs:read` 无法加载 `exec`，下游服务由宿主单独挂载。
省略 `session` 会创建一次性窗口，读不到原窗口的 `quote`。宿主会验证这些分支，
最后调用 `await session.close()`，关闭本地进程和服务并删除临时目录。

启动时的摘要会同时出现在 `run_code` 描述与 MCP Instructions 中。可以单独复现服务离线的情形。

```sh
go test -count=1 -v ./verify -run '^TestExamplesMCPOffline$'
```

宿主在生成摘要后关闭库存服务。脚本在 `tools()` 核对参数时停止，后续搜索返回
`partial: true`，旧操作不再标为 `listed`。业务调用仍为零，测试结束自动清理。

**继续开小票。** [组合示例](mcp/README.md)在同一组服务上增加本地 CommonJS 模块和显式登记的
`shopctl`，先按用途搜索，再点名命令复算。运行 `go test -count=1 -v ./verify -run '^TestExamplesMCPShop$'`，
应看到 `9.75` 和 `13.00`，另有未登记、只读和工作区隔离对照。

## 由宿主驱动的其他示例

前四例由 Go 宿主直接提供能力，无需 CLI `--cap` 参数。回执测试会自行启用 `--cap fs,exec`。
在仓库根目录运行表内的回归命令，测试结束自动清理。

| 场景 | 回归命令 | 观察重点 |
| --- | --- | --- |
| [只读审查对照](review/README.md) | `go test -count=1 ./examples/review` | 比较 Go 与窗口结果，区分截断、缺页和读取失败 |
| [换参复用](articles/README.md) | `go test -count=1 ./examples/articles` | 同一程序换文章和词表，首名从 pine 3 换为 sand 2 |
| [显式热重载](articles/README.md) | `go test -count=1 -v ./examples/articles -run '^TestExplicitReload$'` | 支持 #157 时检查 `require.reload("adjacent")` 只替换本窗口的模块实例。缺少来源接口时显示 `SKIP` |
| [文章分析与复查](discovery/README.md) | `go test -count=1 ./examples/discovery` | 发现模块后读取文章，下一轮复查无需重读 |
| [回执处理和归档恢复](../integrations/README.md#run-the-receipt-examples) | `go test -count=1 -v ./verify -run '^TestDoroModeReceipts$'` | 重启后先收到 `session_archived`，恢复并重算得 32 |

## 离线回归

```sh
go test -count=1 -v ./verify -run '^TestExamples'
# 12/12 真实无修改 npm 包兼容性 + 无 Node.js 多窗口验收套件（#429 / #440）：
DORO_NPMCOMPAT_OFFLINE=1 go test -count=1 -v ./verify/npmcompat/...
```

此命令覆盖基础脚本、目录统计、批量命令、命名 MCP 窗口以及无本机 Node.js 环境下的真实 npm ESM/CJS 兼容验收（完整支持矩阵见 [docs/node-npm-compatibility.md](../docs/node-npm-compatibility.md)，从旧版 `fs.*` 迁移与 `--compat-legacy-fs` 回滚说明见 [docs/upgrade-and-rollback.md](../docs/upgrade-and-rollback.md)）。其他宿主示例见上表。
回归入口会构建本地二进制，把示例复制到空的临时工作区，隔离用户目录与 doro 环境变量，
示例进程的 `PATH` 只指向空目录或仅含 `shopctl` 的临时目录。测试检查实际输出和失败分支，结束后自动清理。
要强制 Go 离线解析依赖，可在当前进程设置 `GOPROXY=off`。

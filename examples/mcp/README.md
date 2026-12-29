# 从业务用途找到命令，给购物篮开小票

“查茶叶库存和单价，预算 10 元，尽量多买并格式化金额。”接着问“改成 20 元，用 shopctl 打小票。”
两个任务共用[只读示例](../README.md#用命名-mcp-窗口组合服务)的报价和预算脚本。

## 离线运行

在仓库根目录用 Go 1.27+（根模块；独立的 `mode/` 模块仍支持 Go 1.26）和已缓存的依赖执行。第一条跑组合示例和权限对照，第二条还覆盖同名操作和服务离线。

```sh
go test -count=1 -v ./verify -run '^TestExamplesMCPShop$'
go test -count=1 -v ./verify -run '^TestExamplesMCP'
```

[测试宿主](../../verify/examples_mcp_shop_test.go)构建 doro 和 [shopctl 测试程序](../../verify/eval/discovery_test.go)，
只把后者所在的临时目录放进 doro 子进程的 `PATH`。Windows 对含分号的目录加双引号。
Unix 目录含冒号时，测试在系统临时目录下创建指向原目录的符号链接。如果 `TMPDIR` 也含冒号，则把链接放在 `/tmp` 下。可执行文件留在原目录，因此链接所在的文件系统可以挂载为 `noexec`。
启动前核对 `PATH` 能还原为唯一的绝对目录。宿主用两个回环地址填入 `--mcp-server`，
通过 stdio 驱动 `doro mcp --no-archive --workdir . --confine-workdir`。组合时额外传入
`--cap fs,exec --modules-dir examples/mcp/modules --cli "shopctl=金额格式化 format currency"`。
无需模型、外部服务或手动安装。测试结束自动关闭窗口、进程和服务，移除临时目录。

## 跟着输出核对

第一次 `run_code` 前，工具描述与 MCP Instructions 都包含 `mcp/q7` 的库存、`mcp/b2` 的单价、
`cli/shopctl` 的金额格式化和本地包 `receipt`。宿主随后把脚本依次发到同一命名窗口。
下表只统计下游 `tools/call` 和 shopctl 进程启动，查询目录不算业务调用。

| 轮次 | 脚本和输入 | 预期结果 | 本轮新增业务调用 |
| --- | --- | --- | --- |
| 1 | [发现](discover.js) · 库存、单价 | 用 `help.search` 和 `help(id)` 区分两个 `lookup`，核对 `sku` | 0 |
| 2 | [找命令](formatter.js) · `{"query":"金额格式化"}` | `cli:exec:shopctl` 和 `package:receipt:receipt` | 0 |
| 3 | [报价](quote.js) · `{"sku":"tea"}` | 库存 4 件，每件 325 分 | 两个 MCP 各 1 次 |
| 4、5 | [预算](budget.js) · `{"budgetCents":1000}`，紧接着[开票](checkout.js) | 3 件，金额 `"9.75"` | `shopctl cents 975` |
| 6 | [点名命令](formatter.js) · `{"query":"shopctl"}` | 命中同一入口 | 0 |
| 7、8 | 预算改成 2000 分，再开票 | 复用 `quote`，受库存限制买 4 件，金额 `"13.00"` | `shopctl cents 1300` |

[本地 CommonJS 模块](modules/receipt.js)只接受本例选定的命令和参数格式，先核对 `exec.run`，
开票时再读取上一轮结果 `_` 并传递字符串参数数组。不要把帮助文本当作代码执行。
`on_path` 仅表示启动时找到了程序。执行能力来自宿主挂载的 `exec` 能力（`--cap fs,exec`），`--cli` 只提供发现信息。
工作目录边界（`PathGuard`）无法隔离子进程，示例只运行可信的本地夹具。

## 失败与隔离

- 只搜 `lookup` 有两项，脚本停止。来源离线时重新核对参数失败，后续搜索显示目录不完整。
- 程序在 `PATH` 上但未登记，搜索不到。`--cap fs:read` 或零能力窗口即使传入声明也找不到命令，直接加载 `exec` 失败。
- 已登记但缺少程序时，调用前摘要不推荐它，详细帮助显示 `not_found`。重复登记 `shopctl` 和 `SHOPCTL` 会以退出码 2 拒绝启动。
- 找命令和小票包时，`formatter.js` 会沿 `nextOffset` 翻页。跨页出现多个候选命令时停止。目录标为 `partial` 时报告 `search incomplete`。
- 仅登记命令、未挂载模块目录时，搜 `format currency` 仍能找到 `shopctl`，但脚本报告 `missing receipt package`，不会启动命令。
- 当前目录的 `.doro.json` 不能自动挂载命令、本地包或退款服务。显式把含 CLI 登记的该文件传给 `--config` 也会以退出码 2 拒绝。
- 同一宿主的一次性窗口仍可用 `require("receipt")`，但不会继承报价、小票或模块实例。加载前，`require.available()` 包含 `receipt`，`require.list()` 没有 `/node_modules/receipt.js`。加载后该路径出现。验收还会分别标记两个窗口的模块导出对象，回到命名窗口时应保留原标记。
- 另一个临时工作区即使用同一窗口名也看不到原来的挂载和结果。

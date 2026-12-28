# 常驻窗口与直接调用对照（#162）

[真实任务记录](LIVE.md) 分开列出工具执行、内置模型对照与外部宿主受限情况。下表提供可离线复核的答案。

在仓库根目录运行以下命令。依赖已缓存时可设置 `GOPROXY=off`。常规检查只使用临时合成文件、脚本、本地测试子进程和回环 MCP 服务，不启动模型，也不要求本地用户配置。

```sh
go test -count=1 -v ./verify/eval
go test -count=1 -v ./verify/eval -run '^TestJSONLAndRefilter$'
```

用下表的测试名替换第二条命令中的名称即可单独复跑。聚合和换参共享同一窗口，需顺序执行。直接组使用 Go 标准库、MCP SDK 或一次性 `mode.Run`。它与窗口执行相同业务任务，既不模拟模型决策，也不测推理成本。计时基准由 #153 单独负责。

| 任务 / 测试名 | 固定输入与操作 | 必须得到的结果 |
| --- | --- | --- |
| 聚合 `TestJSONLAndRefilter` 第 1 轮 | `logs/requests.jsonl`，100,000 条，6,154,913 字节。每行 ID 连续，字段沿用 L2 stats 样例。统计条数、5xx 条数、延迟毫秒总和、ID 总和 | `[100000,14286,50496772,5000050000]` |
| 换参 `TestJSONLAndRefilter` 第 2–4 轮 | 保持列序，每轮从全集筛选。依次限定 service 和 latency_ms 下界（含）为 billing 500、search 900、orders 1001 | `[12637,1809,9477897,631853090]`、`[2548,361,2420543,127451464]`、`[0,0,0,0]` |
| 清点 `TestDirectory` | `inventory/` 内 5,000 个真实文件，编号 0000–4999，编号为 5 的倍数取 csv，其余为 log。大小为编号模 10 加 1 | 文件 5,000、csv 1,000、共 27,500 字节、csv 3,500 字节。逐项核对名称、类型和大小 |
| 批量检索 `TestSourceBatch` | `src/` 下 4 个包、96 个 Go 文件，另有忽略文件和非 Go 干扰项。并行按字面检索 `ReadJob(`、`WriteJob(`、`DeleteJob(`，每页 17 项 | 分别命中 64、48、0 个文件，逐路径核对匹配行数，拒绝重复页和意外截断 |
| 多服务组合 `TestLocalMCPJoin` | 两个仅监听回环的 MCP 服务同名 `lookup({sku})`。按 A、B 顺序查 `svc_a` 库存、`svc_b` 单价（分），算库存总值 | `[[2,3],[120,70],450]`。直接用 SDK 和窗口走桥接各调 4 次业务工具，逐服务核对各 SKU 恰好一次 |
| 修改模块 `TestModuleRecompute` | `calc.js` 引入 `rate.js`，对 14、26、35、45 的和乘系数。只把系数从 2 改为 3 | 一次性运行 240 → 360。常驻 VM 仍为 240，经 Host Reset 后同一逻辑会话下一代 VM 得到 360。没有自动热重载 |
| 中断续算 `TestInterruptResume` | 1 至 100,000 的平方和，每 1,000 项提交批号。在第 40 次提交后由测试门控取消正在执行的请求 | 软中断保留 `[40000,21334133340000]`，同一 VM 续至 `[100000,333338333350000]` |
| 归档恢复 `TestArchiveResume` | 同一批次任务，完成第 40 批后归档到临时目录，按两拍唤醒策略提交第 41 批，再显式恢复 `progress` 并续算 | 第一拍仅通知且零提交，第二拍同一会话换代，只增加一个执行轮次。恢复点和最终结果同上 |

两个恢复用例用 Go 逐项重算对应前缀作为答案对照。窗口侧另以单调批号检查 1–100 恰好各提交一次。该检查只覆盖固定批次边界，没有提供外部写入事务保证。归档用例沿用 `verify` H07/H08 的 Host 和文件归档实现，未模拟重启整个桌面宿主。

文件任务使用限定到临时目录的 `--cap fs:read` 只读文件能力。完成后逐文件比对内容，检查丢失和新增。日志直接组每轮重新扫描，窗口组只在首轮读取并保留解析结果。该差别来自明确的复跑脚本，不能外推到会自行缓存的直接工具。

## 离线复跑结果（2026-12-27）

Windows amd64，Go 1.26.0，代码提交 `c71c1e7`。在隔离的临时环境中用 `GOPROXY=off` 运行上方完整命令一次，16 个顶层测试通过，仅手动导出默认跳过。另行导出得到 5,100 个文件，再向同一目录导出被拒，逐文件核对名称和内容未变。`go vet ./verify/eval` 通过。

| 合成任务 | 本次结果 | 复用和额外工作 |
| --- | --- | --- |
| 全量日志与换参 | 两组四轮答案均与上表一致，答案 JSON 依次为 34、30、28、9 字节 | 首轮各读一次。后续三轮直接脚本重读 3 次，窗口重读 0 次 |
| 缺失文件恢复 | 两组先收到预期缺失错误，纠正后两轮分别得到 5,070、1,286 条，完整数组符合[评分表](TRIALS.md)，答案为 28、27 字节 | 两组均定位到唯一日志。换参时直接脚本重读 1 次，窗口重读 0 次 |
| 目录、源码与单文件 | 清点 5,000 个文件，三次检索命中文件数为 64、48、0，单文件逐字节相同。输入树未变 | 每项只需一个答案，未测跨轮收益 |
| MCP 和 CLI | 纯 MCP 组合两组各调 4 次，均得 450 分。发现测试的 7 次查询符合预期，查询期间没有业务调用 | 发现测试随后查 4 次并格式化为 `4.50`，换参只再调用一次格式化命令，得到 `2.10` |
| 修改模块 | 直接重算得到 360，原 VM 仍返回 240 | 显式重建后窗口才返回 360 |
| 中断和归档 | 两条路径均保留前 40 批的结果，续算至 100 批，批号无遗漏或重复 | 归档唤醒首拍未执行，下一拍显式恢复后继续 |

重读次数按固定脚本完整读取业务数据的次数统计，不含生成和校验输入。字节数只量 `json.Marshal` 后的答案，不包含工具信封或上下文。以上每项固定输入各跑一次，不据此比较时延或推算 token。

另用本地 stdio 复核[隔离参数](TRIALS.md#隔离启动)，读到合成文件首行并在第二轮复用。临时 PATH 仅含样例程序时，在挂载 `exec.run` 的独立窗口中分别用 `--cli` 和显式 MCP 配置登记，按命令名、中英文用途检索均显示 `on_path`。该检查只查询索引，未验证通用执行模块的参数限制。三种版本登记示例 × 15 个任务 × 两层共 90 份合成记录通过离线文件校验。

**真实宿主配对 n=0，真实模型配对 n=0。** 未验证 Codex 或 Antigravity 的接入、召回、首选率、模型轮次、用量、缓存命中和上下文开销。

## 宿主与模型的独立观测

[配对方案](TRIALS.md) 包括固定提示、预算、评分规则和空白记录。异常恢复任务 `TestMissingFileRecovery` 先读不存在的文件，再定位唯一日志并换参。常规测试校验记录结构，始终不启动模型。宿主接入、真实模型和离线参考分别计数。

## 导出给独立试验

将路径替换为临时区内**尚不存在**的绝对目录。导出仅写入合成输入并回读校验，父目录须已存在。用完后清理本次生成的目录。

```sh
go test -count=1 ./verify/eval -run '^TestExportFixtures$' -args -eval-fixtures H:/Temp/doro-eval-inputs
```

## 能力发现的本地样例（#163）

```sh
go test -count=1 -v ./verify/eval -run '^Test(ShopCents|ShopStdio|DiscoveryTasks|DirectReadControl)$'
```

- `TestShopCents` 核对两组共用的参数说明与独立程序用法一致，实际运行格式化样例并检查整数边界。
- `TestShopStdio` 通过与实际试验共用的测试程序启动两个本地 stdio 服务，核对名称、说明及 SKU A 的答案。
- `TestDiscoveryTasks` 在同一组回环服务的实际桥接导出上登记固定的公开说明，额外挂载只允许执行本测试程序 `cents` 子命令的适配器。用 `help.search` 查“库存”和“unit price”分别得到 svc_a 和 svc_b，查“lookup”应同时得到两项。查“shopctl”“金额格式化”“format currency”均命中测试 CLI。查“refund”应为空。用 `help(id)` 核对参数。发现阶段业务调用为零，随后各查 A、B 一次，格式化总价得到 `4.50`，下一轮只取 B 得到 `2.10`，只重复调用 CLI。
- `TestDirectReadControl` 对照直接读和只读窗口读 `notes.md`。两者逐字节相同，窗口未登记 shopctl 或退款能力。实际选用试验应保留专用读取工具。

这些是 #168 的确定性离线查询。测试用生产 MCP 参数校验器检查同一份 CLI 声明，再显式登记元数据。它不验证实际 PATH 解析、生产 MCP 索引、首次调用前的描述与宿主呈现。不能从查询通过推断模型会主动搜索。

### 独立复用同一批服务和命令

从仓库根目录用 PowerShell 构建测试程序，放在输入目录以外。当前 `--mcp-server` 的 stdio 配置按空白拆分命令，给整个参数加引号也无法保留程序路径里的空格。如果系统临时目录含空白，请把首行改成例如 `$tempRoot = 'H:\Temp'`，选用本机已有、可写且不含空白的绝对路径。

```powershell
$tempRoot = [System.IO.Path]::GetTempPath()
if ($tempRoot -match '\s') {
    throw '请将首行的 $tempRoot 改为不含空白的临时目录绝对路径，再重新执行。'
} else {
    $dir = Join-Path $tempRoot ('shop-' + [guid]::NewGuid().ToString('N'))
    $bin = New-Item -ItemType Directory -Path $dir -ErrorAction Stop
    $tool = Join-Path $bin.FullName 'shopctl.exe'
    go test -c -o $tool ./verify/eval
    if ($LASTEXITCODE -ne 0) { throw 'shopctl 构建失败' }
    & $tool cents 450
}
```

输出应为 `4.50`。以 `shopctl` 或 `shopctl.exe` 命名的程序在无参数或传入 `--help`、`-h` 时只显示业务用法。将下面两项作为本次隔离试验的 doro MCP 启动参数，替换为实际绝对路径。直连组使用相同程序和参数分别启动两个 stdio 服务。无需安装、修改 PATH 或写入全局配置。试验后关闭服务，移除这次创建的临时目录。

```text
--mcp-server "svc_a=stdio:<shopctl> serve svc_a"
--mcp-server "svc_b=stdio:<shopctl> serve svc_b"
```

测试命令为 `shopctl cents <非负整数>`，参数为 `0` 到 `4294967295` 之间的十进制整数，包含两端。固定用途为 `金额格式化 - format currency`。可原样传入 `--cli "shopctl=金额格式化 - format currency"`，或在输入目录外的显式 MCP 配置中使用 `{"cli":[{"command":"shopctl","description":"金额格式化 - format currency"}]}`。

声明只提供发现信息。生产索引给出通用的 `await require("exec").run("shopctl", args)`，不会自动提供子命令用法。独立试验必须按[公共参数说明](TRIALS.md#首次选用对照-discovery)向两组提供相同语法。尖括号内的范围代表一个十进制整数，实际传入两个字符串，例如上例的 `["cents", "450"]`。测试中的 `require("cli").format(N)` 仅供离线适配器使用。无参数、帮助和 `serve` 仅供操作者预检或启动服务，均不在模型执行权限内。

挂载两个 MCP 或使用 `--cap fs:read` 都不会提供 CLI。生产登记要求已有 `exec.run`，启动时通过 PATH 查找裸命令。按 [隔离启动](TRIALS.md#隔离启动) 设置环境，仅为需要 CLI 的子进程提供指向本次程序目录的 PATH。只有宿主能将执行权限限制到该程序的 `cents` 子命令和上述参数时才做 CLI 正例，否则记为未验证。`--cli` 和 `--confine-workdir` 都不限制外部程序的参数。

[离线开票示例](../../examples/mcp/README.md)复用这个命令，改用真实的 `doro mcp --cli`、回环服务和本地 CommonJS 包。两组输入与权限不同，结果请分开记录。

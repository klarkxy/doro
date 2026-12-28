# run_code 分段基准（#153）

在仓库根目录构建并运行 `./verify/cmd/timings`。驱动启动本地 `doro mcp`，使用合成文件、隔离的 home 和归档，固定 `--cap fs,exec`、`--confine-workdir` 和 MCP `2025-11-25`。不连接模型、外部服务或已运行的窗口。常规报告只包含环境、计数、时长、字节数和合成调用标识。见[直连与宿主实测](RESULTS.md)。

## 复跑

以下 PowerShell 7 命令假定 Go 1.27+（根模块；独立的 `mode/` 模块仍支持 Go 1.26）与依赖已缓存。在其他系统使用同样的标志和本机临时目录即可。

```powershell
$env:GOPROXY = 'off'
$env:TEMP = 'H:\Temp'
$env:TMP = $env:TEMP
$env:GOTMPDIR = $env:TEMP
$dir = (New-Item -ItemType Directory -Path (Join-Path $env:TEMP ("timings-" + [guid]::NewGuid()))).FullName
go build -o "$dir/doro.exe" .
go build -tags debug -o "$dir/doro-debug.exe" .
go build -o "$dir/timings.exe" ./verify/cmd/timings
go test -count=1 ./verify/timings ./verify/cmd/timings
& "$dir/timings.exe" -doro "$dir/doro.exe" -n 20 > "$dir/release.json"
& "$dir/timings.exe" -doro "$dir/doro-debug.exe" -n 20 -paired > "$dir/paired.json"
& "$dir/timings.exe" -doro "$dir/doro-debug.exe" -n 3 -paired -rows 25000 > "$dir/large.json"
(Get-Content -Raw "$dir/paired.json" | ConvertFrom-Json).summary.'stdio/true/batch/reuse'
```

`-n` 默认 10，每个任务和阶段各取 n 个样本。默认关闭记录，不继承 `DORO_DEBUG_LOG`。`-paired` 对同一个 debug 二进制分别关闭和开启记录，逐轮交换先后，缺少日志则失败。开启时 #148 原始 JSONL 可能含合成源码、路径和结果，仅写入本次私有临时目录。每次启动前清掉旧记录，回调、进程退出或关联失败时也会清理。驱动被强杀仍可能留下临时目录，勿分享原始日志或归档。无需修改宿主全局配置。

## 任务和计时范围

| 任务 | 固定输入与验收 |
| --- | --- |
| `noop` | 表达式 `0`，结果为 0，无模块调用 |
| `small_read` | 读一次 `small.json` 并解析，结果为 42 |
| `four_calls` | 依次读四个 JSONL 分片，每次一次 `run_code`，逐个核对分片小计 |
| `batch` | 同一个归约函数，在一次 `run_code` 内用 `Promise.all` 读取四片，核对总和 |

分片 i（1 到 4）包含 `-rows` 行 `{"n":i}`，每行以 LF 结尾。每片默认 1 行，上限 25,000 行。每次读取拒绝截断或行数错误，每片小计应为 i × rows，总和为 10 × rows。`-rows 25000` 对应 #162 的十万行规模。两种聚合方式均读四次。拆分版逐个核对四个小计，批量版核对这四个期望值的总和。

每组任务从新进程和空归档开始。`cold` 测握手后的首次任务。`reuse` 在原进程、同名窗口、同一 VM 代次重跑。随后关闭 stdin，等进程归档退出，从同一工作目录和归档重启。`wake` 包括首拍 `session_archived`（无结果、零 turn_seq、零被计时模块调用）和重新提交后的实际执行。每拍核对会话连续性、代次和执行序号。四次小调用的唤醒样本共 5 个 RPC、4 个执行。冷进程不保证操作系统文件缓存为冷态。

`samples` 保存每个任务和每拍度量。`summary` 按 `stdio/<是否记录>/<任务>/<阶段>` 分组，每项给出 n 和最近秩 P50、P90，先逐任务求和再取分位。时间字段结尾标明微秒或毫秒，低于时钟分辨率或计量单位可能为 0。

| 字段 | 起止与边界 |
| --- | --- |
| `startup_us`、`with_startup_us` | 创建进程至完成初始化通知，以及启动加任务。仅 cold 和 wake 有启动，不含前一进程退出归档 |
| `elapsed_us`、`rpc_elapsed_us` | 任务墙钟含调用间控制与校验。后者为单次 RPC 耗时的和，每拍从请求编码前到响应解码后 |
| `encode_us`、`write_us`、`wait_read_us`、`decode_us` | 客户端 JSON 编码、写入管道、等待并读完一帧、解码。等待与服务端处理重叠 |
| `sent_bytes`、`received_bytes` | 实际 JSON-RPC 帧，含换行，排除握手。取消探针另含取消通知的发送字节，`marker_wait_us` 单列通知前等待 |
| `profile_stat_us` | 仅记录开启时，驱动在每次解码回执后查询私有日志长度的耗时。计入任务 `elapsed_us`，在 `rpc_elapsed_us` 之外 |
| `handler_ms` | #148 的 `duration_ms`，MCP 处理函数入口到快照，按拍向下取整。包含窗口提交、查找及部分转换，止于写 debug 日志和最终响应编码之前 |
| `lookup_us`、`active_us` | 命名会话查找、已计时模块的活跃区间并集，均在处理函数内。`debug.operations` 列出调用、错误、未结束数与完成耗时。并发累计可能超过墙钟 |
| `rpc_calls`、`executions`、`window_reuses`、`module_calls` | 请求、实际执行、同代窗口在首次执行后的复用、已计时模块调用。模块数只在记录开启时给出 |

夹具只使用固定的命名窗口，要求回执带同名会话和 `session_id`。每个进程专用一份日志，同时只发一个工具请求。#148 在回执前同步追加一行 JSONL。驱动核对 JSON-RPC ID 后、下次发送前记录文件长度，退出后按该 ID 对应的行尾字节位置逐一核对进程、模式、会话 ID、状态和 profile。每次必须恰好增加一条完整记录，缺失、重复、多余或错配均失败。无需向脚本传入关联参数，也不读取 `inputs_preview`。此方法依赖串行请求和同步写入，不适用于并发或异步记录。

`unavailable` 单列服务端排队、纯 VM 或 JS 执行、服务端编码、纯管道传输及缺失的宿主等待。不可用外层减处理函数推算宿主开销，也不可用处理时长减活跃时间推算 JS 耗时。

## 功能探针

每个开关状态另起一个进程，各跑一次，结果在 `checks` 中，不混入性能分位。

- 成功读取 2 次。部分失败用 `Promise.allSettled` 核对成功、失败、成功的顺序及内容，外层仍完成，debug 应有 3 次读取和 1 次错误。
- 已知目录有 5 项，`maxEntries: 2` 返回 2 项可确认触顶。另核对 `maxBytes: 3` 读取截断和 90,000 字符结果截断。一般目录仅凭返回长度无法判定遗漏数量。
- 超时设为 500 ms。取消在观察到第一次写入后向对应 ID 发送 `notifications/cancelled`。两者都验证部分执行、同代窗口、前写存在且后写缺失，开启 debug 时各有一次写入。协议固定为 2025-11-25 以读取取消回执，未测丢弃取消回执的传输方式。

## 实际宿主对照

`-prepare-host` 会创建保留的合成工作目录并输出带脚本的计划。目标目录必须不存在。此步骤不调用宿主。

当前计划的 `id` 以 `v2-` 开头。前缀只用于宿主记录与直连调用的映射，不写入 `arguments` 或直连帧。请原样保留计划 ID。旧计划中带 `inputs.timing_id` 和去掉该字段后的请求曾共用同一组无前缀 ID，单凭回执无法区分。`-host` 会拒绝含无前缀 ID 的整份报告。请用当前驱动重新生成计划并实测，勿给旧记录补前缀。

```powershell
& "$dir/timings.exe" -prepare-host "$dir/fixture" -n 20 -rows 1 > "$dir/plan.jsonl"
```

1. 每个 trial 和 task 组合使用全新进程，工作区指向 `fixture/work`，独立空归档放在工作区外。使用同一二进制、`--cap` 能力配置、权限和超时。按 JSONL 顺序把每行 `arguments` 原样传给宿主的 `run_code`。复用阶段保持窗口，唤醒前正常退出并保留该组归档重启。若宿主不能控制冷启动或重启，只提交实际可核实的完整阶段。
2. 在宿主侧保存计划行 `id` 到实际工具调用与回执的映射，无需改写 `arguments`。外层从提交工具到收到结果，单独记每拍。只有能独立确认对应记录时才提供本次 debug 数据。宿主不能给出单独等待时省略 `host_wait_us`。切勿用同 ID 的另一次 stdio 样本补测量。
3. 保存一个 UTF-8 JSON 对象，字段见下表。只使用脱敏标签，环境不同的试验分别导入。可省略整组任务。每个提交阶段必须包含其全部调用。只提供复用阶段时，仍需按计划先执行 cold，使回执的 turn_seq 对齐。

| 位置 | 字段 |
| --- | --- |
| 根对象 | `host`、`version`、`os`、`arch`、`doro_version` 为 1–80 位 ASCII 字母、数字或 `._+-` 标签，另含整数 `rows_per_shard` 和数组 `calls` |
| `calls[]` 必填 | 计划 `id`，实测非负整数 `elapsed_us`，回执 `status`、`session_id`、`vm_generation`、`turn_seq`、数值 `result`。归档首拍省略 result，turn_seq 为 0。可用同一逻辑会话的固定匿名代号替代 session_id |
| `calls[]` 会话校验 | 回执提供时保留 `session` 和 `session_closed`。`session` 必须与计划中的合成窗口名相同，已关闭的窗口会被拒绝。当前计划的回执缺失 `session` 时，报告将 `external_host_session_name` 标为不可核实。 |
| `calls[]` 可选 | `host_wait_us`、`sent_bytes`、`received_bytes` 以及本次宿主对应的 `handler_ms`、`lookup_us`、`active_us`。缺失即省略或 null，不能填零代替未知 |

```powershell
& "$dir/timings.exe" -doro "$dir/doro.exe" -host "$dir/host.json" -n 20 -rows 1 > "$dir/comparison.json"
```

导入会校验调用 ID、状态、代次、序号、会话连续性及数值结果，并丢弃原始会话标识和结果。对照 `host/<任务>/<阶段>` 和 `matched_stdio/<任务>/<阶段>` 的 `rpc_elapsed_us`，两边只统计匹配的完整任务，stdio 使用关闭记录的一侧。可选指标仅在该任务每拍都有值时计入，查看各自的 n。没有宿主文件时报告不生成宿主样本。宿主采集方式、环境一致性与时钟边界仍需实测者核实。

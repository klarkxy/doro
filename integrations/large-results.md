# 大结果留在窗口，按需回读

先用[两轮接入示例](README.md#read-once-and-inspect-later)把明细保存在命名窗口的 `rows`，只返回统计和样本。需要追查某一条时，用同一 `session_id` 继续执行。第二轮不再读取源文件。

## 先判断哪一层缺了数据

| 位置 | 证据 | 处理 |
| --- | --- | --- |
| 源数据进入窗口 | `fs.read` 的 `page.truncated`、检索的限制标志、命令的 `stdoutTruncated` / `stderrTruncated` 或宿主记录的源数据警告 | 检查后再解析、累计。部分输入即使只返回一个数字也需要追查缺口。 |
| JS 结果离开窗口 | MCP 回执顶层的 `preview` 和 `truncated` | `preview` 表示展示值，例如 Map 的描述。只有 `truncated` 才表示展示内容又被裁减。优先按 `notice` 回读。 |
| 日志 | `logs_truncated`、`logs_dropped`，后台对应 `background_logs_truncated`、`background_logs_dropped` | 分别核对。单条过长可只留前缀，此时丢弃条数可以是零。 |
| 外层客户端 | 客户端提示转存、折叠或要求读取附件 | 即使顶层 `truncated` 缺省或为假也可能发生。按实测调小回包，或直接在原窗口内重新聚合。 |

结果对象自己的 `result.truncated` 和顶层 `truncated` 分属两个位置。脚本可以自行构造同名字段，不能据此证明宿主读取成功。保留的 JS 值只代表该轮实际得到的数据。源数据是否齐全以宿主和对应操作的证据为准。Go 宿主通过 `mode.HostResult.SourceWarning` 标记缺口时，`mode.Result.SourceWarnings` 在读取当轮保留该证据，即使脚本只返回一个数字。下一轮直接访问 `_n` 不会重新生成警告。需要跨轮追踪缺口时，请同时保存该轮回执或源数据的范围标志。`has_result: false`、`is_null`、`is_undefined`、空字符串、空数组和数字零各有原义。

## 回执里的范围如何使用

`doro mcp` 仍使用 `notice`、`preview`、`truncated` 和 `turn_seq`。范围从零开始，右端不含。当前能确定的总量和范围只针对顶层 JS 值。示例假定回执指向 `_7`。

| JS 类型 | 样本与回读 |
| --- | --- |
| 字符串 | 回执以 UTF-16 码元给出 `.length` 与首尾范围。可用 `_7.slice(start, end)`，自行选点时避开代理对中间。字节预算按 UTF-8 JSON 计算。脱敏可能改变下标时只报告总量。 |
| 数组 | `Array.prototype.slice.call(_7, 20, 25)` 可避开实例上同名的 `slice` 属性。数组子类可能通过 `Symbol.species` 自定义构造方式，此时按下标回读，如 `[_7[20], _7[21]]`。范围表示取样的数组位置，样本内的字段仍可能缩短。例如，省略中间 20 项会插入 `{"omitted":20}`。 |
| 普通对象 | `Object.keys(_7).slice(0, 10)` 后再选字段。按可枚举自有字符串键计数。宽对象优先保留 `id`、`path` 和首尾键，例如 `{"omitted":20,"sample":{"id":7}}`。 |
| Map、Set、BigInt 等 | 使用回执中的引用和原类型的 API，例如 `_7.get(key)` 或 `_7.size`。不要假定它们支持 `.slice()`。 |

超过预算的数组和普通对象尽可能返回可解析的 JSON 样本字符串。预算包括 JSON 外层引号、转义、遗漏标记。单层最多抽样 100 项，最多展开 8 层，字段内长文本最多分配 512 字节。过深、循环、访问器、空槽或无法容纳的子项可显示为 `…`。极小预算可能只容纳 `[]`、`{}`，或省略空预览字段，此时仍有 `has_result: true` 与截断标志。样本标记可能恰好与业务值相同，不能用来复原缺失数据。如果原值通过预检，直到脱敏或 JSON 转义后才超限，预览会沿用首次编码的快照片段，可能无法单独解析。需要计算时直接用窗口原值。

## 引用的有效期

- 在同一个 `session_id` 和 `vm_generation` 内，优先使用回执确认登记成功的 `_n`。引用指向当时的 JS 值，对象之后的修改也会被看到。要跨多轮使用，及时另存为有意义的变量。
- 只有成功产生结果的轮次才会登记。用户可接管 `_`，也可以保护未来的 `_n`。若只能登记 `_`，下一轮先执行 `const saved = _`。若两者都不可用，检查已有变量，确认可安全重算后再执行。
- `dir()` 和 `help()` 只索引最近 64 个已登记的编号。索引淘汰不会主动删除旧全局变量。变量被删除或覆盖后，先检查会话、代次、类型与 `await session.history()`。历史只有摘要，不能还原原值。
- 未传 `session` 的一次性窗口在返回时已关闭。重置、关闭或销毁都会释放旧 VM 的引用。重新使用同名窗口时务必核对身份。
- 收到 `session_archived` 的这一轮没有执行代码。新 VM 没有旧的自动编号变量。检查 `await session.archive()`，只恢复列为可恢复的命名绑定，例如 `await session.restore("rows")`。若变量未保留，评估重算是否安全以及是否仍有授权。

## 按已知行范围安全分批

下面的例子假定文件稳定，需要处理第 1 至 2048 行。行号从 1 开始，首尾都包括。每次按行读取都会从文件开头扫描，最多扫描 64 MiB。若返回空内容且 `truncated: true`，起始行可能已超出扫描范围。此时立即停止，把当前起始行到请求末尾都标为未核实，避免逐行重扫。提前到达文件末尾时同样记录剩余缺口。

非空但截断的页会被丢弃，按行号二分后先读左半段。单行仍过长时只记下这一行，再尝试后续行。`batch.parts` 保留已核实的页，`batch.reads` 记录读取次数。只把成功页数和缺失范围返回给客户端。

```js results-batch
async function readBatch(path, first, last) {
  const parts = []
  const missing = []
  const read = require("fs").read
  const pending = [[first, last]]
  let reads = 0
  while (pending.length) {
    const [lo, hi] = pending.pop()
    const page = await read(path, { startLine: lo, endLine: hi, maxBytes: 24576 })
    reads++
    if (!page.truncated) {
      const text = page.content
      const count = (text.match(/\n/g) || []).length +
        Number(text.length > 0 && !text.endsWith("\n"))
      if (count) parts.push({ first: lo, last: lo + count - 1, text })
      if (lo + count <= hi) {
        missing.push({ first: lo + count, last })
        break
      }
    } else if (page.content === "") {
      missing.push({ first: lo, last })
      break
    } else if (lo === hi) {
      missing.push({ first: lo, last: hi })
    } else {
      const mid = Math.floor((lo + hi) / 2)
      pending.push([mid + 1, hi], [lo, mid])
    }
  }
  return { parts, missing, reads }
}
const batch = await readBatch("events.jsonl", 1, 2048)
return { accepted: batch.parts.length, missing: batch.missing }
```

`page.truncated === false` 只覆盖该次请求，仍要核对实际行数。缺失范围可能包含文件末尾以外的行，不能按空记录或零分计入。扫描范围不足时，可在授权范围内先把源文件按完整行分成较小文件，保留原始行号映射。权限错误会中止本例。若文件在读取期间发生变化，应丢弃该批。已有可用窗口值时，直接在该值上分批。多文件可分成有限批次，用 `Promise.allSettled` 分别记录失败项，先校验每项再合并。

## 预算与调整

| 层次 | 默认边界与超限行为 |
| --- | --- |
| 工具读取 | `fs.read` 每次默认 4 MiB，上限 32 MiB，行范围最多扫描 64 MiB。检索默认最多 500 条，单文件扫描 16 MiB。命令的两个输出流分别默认 4 MiB，上限各 32 MiB。下游 MCP 结果默认每次 16 MiB。 |
| 进入和离开 JS 的宿主参数 | `InputLimits` 每次跨边界按结构估算 32 MiB、深度 128。同一容器内累计计算大小，超限会拒绝该输入或该次宿主返回。多次成功返回可在 JS 中聚合。 |
| 活 VM 与归档 | 进程内可信窗口。调用栈默认 1024。没有独立 JS 堆字节硬限，长期持有大值会占用进程内存。冷归档 JSON 单绑定默认 1 MiB、每会话累计 8 MiB。超限只保留未归档原因。 |
| MCP 结果 | 单次 `result` 默认 65,536 字节。预算内的普通 JSON 保持结构，仍受脱敏和深度限制。显式设置 `--max-result-bytes` 或 JSON 的 `max_result_bytes`。其他嵌入端可通过 `mode.Options.SamplePreviews` 选择首尾策略，默认仍用原格式。 |
| MCP 日志 | 前台每轮与后台两次收取之间各有独立的 32,768 字节缓冲。每条估算为级别字节数加消息字节数再加 2。设置 `--max-log-bytes` 或 `max_log_bytes`。独立 mode 默认各 16 KiB。 |
| 终端与诊断 | 终端按行折叠，改变展示行数不改变程序输入和 MCP 结果。宿主历史每轮结果摘要最多 256 字节。普通构建不写调试 JSONL。调试构建可能记录输入、代码、结果预览（最多 512 字节）、错误和操作统计。 |

两个 MCP 设置都取正整数，显式命令行参数优先于配置文件。接入小展示区的宿主可从 `--max-result-bytes 8192 --max-log-bytes 4096` 起测。外层回执、提示、日志、SDK 的文本与结构化表示以及 JSON-RPC 封装另计。仅凭 `result` 大小无法预测宿主是否转存。

## 离线实测

在仓库根目录运行以下命令。测试数据由用例生成，无需模型或外部服务。

```sh
go test -C mode -count=1 ./...
go test -count=1 -run '^TestDoroModeLargeResults$' ./verify
go test -count=1 -v ./internal/mcpserver -run 'TestMCP(Output|ArrayReadOnce|TextPreview|SourcePreview|Result)'
go test -count=1 -tags debug ./internal/mcpserver ./internal/debuglog
```

`TestMCPOutputBudgetMatrix` 将同一组有序记录分别表示为 JSONL 文本和数组。每行的 `id` 从 0 开始，`path` 为 `文😀/` 加编号，`score` 为编号对 7 取余。Go 独立核对行数、分数总和及首尾 ID。下表单位均为字节，使用默认预算和本仓库的 Go MCP SDK。

| 类型与行数 | 直接 result | 直接回执 | 直接响应帧 | 顶层截断 | 再复算共两帧 | 首轮聚合 result | 首轮聚合响应帧 |
| --- | ---: | ---: | ---: | --- | ---: | ---: | ---: |
| 文本 8 | 376 | 512 | 4,794 | 否 | 8,775 | 35 | 3,981 |
| 数组 8 | 305 | 441 | 4,579 | 否 | 8,560 | 35 | 3,981 |
| 文本 512 | 25,892 | 26,028 | 64,394 | 否 | 68,387 | 41 | 3,993 |
| 数组 512 | 21,285 | 21,421 | 50,571 | 否 | 54,564 | 41 | 3,993 |
| 文本 2048 | 65,536 | 65,908 | 156,959 | 是 | 160,956 | 43 | 3,999 |
| 数组 2048 | 5,002 | 5,406 | 16,059 | 是 | 20,058 | 43 | 3,999 |

`result` 和回执分别按该字段和结构化回执重新编码后的 JSON 计量。响应帧统计本机管道实际收到的服务端字节。六组都由离线客户端内联接收，转存后额外读文件均为 0 次。直接取值后另发一次 `summarize(_1)` 共两次调用，首轮直接聚合只用一次。额外复算是该对照主动请求的步骤。真实宿主的展示、转存与往返需单独观测，14–42 KiB 仅为现场样本区间。

另用 `TestMCPSourcePreviewAndLogBoundaries` 模拟一个按结构化回执大小决定是否转存的客户端。用例自行设定 16 KiB 的内联上限。同一批已校验数据取前 4,096 行，本次直接返回文本时回执为 28,813 字节，转存后多读一次附件。在窗口内统计行数时回执为 143 字节，直接展示。回执和响应帧的字节数会随 `session_id` 等字段的长度略有变化。两次顶层 `truncated` 均为假。这个上限只用于离线对照。

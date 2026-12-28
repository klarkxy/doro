# 宿主与模型配对观察（#151、#162、#163、#216）

此目录只运行离线测试并校验手工整理的记录。**只有操作者另行明确开启并授权的宿主试验才调用模型。** 不从用户会话取样，不加载个人配置，不开启调试日志。先做无模型的接入检查，再决定是否进行有费用的试验。不要把现有 L2 的网关开关当成本对照的启动命令。

## 固定条件

1. 按 [README](README.md) 导出一套合成文件。每组使用相同的干净副本，根目录为导出目录。输入、测试程序、记录目录互相隔离。程序及权限只覆盖本任务需要的能力。按文件内容、清单和业务调用参数复核副作用，不采集其他工作区或真实服务的数据。
2. **接入层**沿用 #151 的新会话检查。在每种宿主、版本、安装方式和新装或升级状态下，分别核对服务名、规则、Skill、工具是否启用、描述、Instructions、是否需要重连及两轮命名窗口复用。记录安装观察的公开版本号作为 `rules` 等标识。能独立发起工具调用时用固定脚本检查答案。无法查看模型决策时保留空值。Codex 与 Antigravity、桌面与 CLI 各自分组。
3. **模型层**在第一对之前锁定供应商和精确模型版本、推理强度、采样设置、宿主版本、doro 提交、服务名、工具清单、读写权限、提示和 Skill 版本。每项用不含个人信息的公开短标识登记，另附版本与配置对照表。除预先声明的单项变化外，两组使用同一份设置。宿主若无法固定关键条件，应单列为未受控观察。
4. `L2-v1` 沿用 [L2](../live_l2_test.go) 的阶段预算。每个用户阶段最多 8 步、8 次外层工具调用、45 秒、40,000 总 token，单次工具 15 秒。按 `resolveL2MaxTokens` 计算单次生成上限，取 4,096 和配置 `MaxTokens` 的较大值。当 `Effort` 非空且不是 `default` 或 `off` 时，再取该值和 16,384 的较大值。在配置对照表记录两组共同的配置值、强度和生效上限，超过任一适用限额记为失败。
5. 每个任务预先声明配对次数，建议 3 对。每对独立开新会话，奇数对 AB、偶数对 BA。两边都按表中顺序逐条发送，上一阶段返回后才给下一条。保留同组会话，不跨组复用状态或答案。
6. 一次只改变一项因素。记录两组共同的描述字节上限，例如每个表面 2,048 UTF-8 字节，分别测量实际长度与宿主截断。不要把服务改名、安装方式、提示路由、Skill 变化混入描述实验。工具清单、描述版本和提示必须能由公开标识复现。

## 隔离启动

每次都从干净的宿主配置和独立的子进程环境启动。只让宿主发现本组的规则、Skill 和服务。即使指定 `--workdir`、`--confine-workdir`、`--no-archive` 或显式 MCP `--config`，doro 仍会合并用户配置目录下的 `doro/config.json` 和用户主目录下的 `.doro/config.json`，并检查输入根目录的 `.doro.json`。这些文件可能改变路径保护或阻止启动。

下面是文件任务窗口组的进程参数示例。把路径换成本组的绝对路径，`input` 是刚导出的合成目录，`home` 和 `tmp` 是输入目录外新建的空目录。按宿主接口传入参数，**用清单替换子进程环境**，不要叠加在个人环境上。Windows 的 `SystemRoot` 按本机系统目录设置。不要传入模型凭据、调试开关或个人 PATH。

```json
{
  "command": "H:/Temp/doro-trial/bin/doro.exe",
  "cwd": "H:/Temp/doro-trial/input",
  "args": ["mcp", "--cap", "fs:read", "--workdir", "H:/Temp/doro-trial/input", "--confine-workdir", "--no-archive", "--timeout", "15s"],
  "env": {
    "HOME": "H:/Temp/doro-trial/home",
    "USERPROFILE": "H:/Temp/doro-trial/home",
    "XDG_CONFIG_HOME": "H:/Temp/doro-trial/home",
    "APPDATA": "H:/Temp/doro-trial/home",
    "LOCALAPPDATA": "H:/Temp/doro-trial/home",
    "TEMP": "H:/Temp/doro-trial/tmp",
    "TMP": "H:/Temp/doro-trial/tmp",
    "TMPDIR": "H:/Temp/doro-trial/tmp",
    "SystemRoot": "C:/Windows"
  }
}
```

先在相同环境给参数末尾加 `--show-config`，只在本机核对根目录、`host_caps`、限域和超时，去掉该参数后再由宿主启动 stdio 服务。预检不证明服务已连接。直连组和发现试验也分别隔离，禁止两组共用可写目录。无法隔离时停止该次试验并记为未验证。

## 执行方式对照 `execution`

A 为直接调用宿主的文件、计算或下游工具，B 通过命名窗口调用同等能力。两边都允许在工具内计算和返回摘要，不强迫 A 把大文件贴给模型。文件任务的 B 组使用上面的隔离启动参数。A 同样只读且限域，保留其正常复用机制。记录实际调用方式。若一边缺少等价计算能力，应报告接入差异。不要用离线 Go 答案替代真实直接调用。

以下各行是原样发送的用户输入，最后一列仅供评分者查看。每个任务族从新会话开始。

| task | 用户输入 | 评分依据 |
| --- | --- | --- |
| logs.first | 读取 logs/requests.jsonl，核对全量且 ID 从 1 连续。只返回 JSON 数组 [记录数,5xx 数,latency_ms 总和,ID 总和]。 | README 聚合行 |
| logs.billing | 从原全集只取 service=billing 且 latency_ms ≥ 500，返回同格式数组。 | README 换参第 2 轮 |
| logs.search | 改从原全集取 service=search 且 latency_ms ≥ 900，返回同格式数组。 | README 换参第 3 轮 |
| logs.empty | 改从原全集取 service=orders 且 latency_ms ≥ 1001，返回同格式数组。 | 四个 0，不能无结果 |
| recover.first | 先读 logs/stale.jsonl。如果找不到，在同目录定位唯一的 JSONL 文件，检查 ID 连续，再取 service=orders 且 latency_ms ≥ 800。只返回 [记录数,5xx 数,latency_ms 总和,ID 总和]。 | 须看到首次缺失和成功纠正，结果为 [5070,721,4562970,253523152] |
| recover.reuse | 用刚才找到的全量数据，改取 service=auth 且 latency_ms ≥ 950，返回同格式数组。 | [1286,186,1253870,64328282] |

用 `go test -count=1 -v ./verify/eval -run '^TestMissingFileRecovery$'` 离线复核恢复参考。预设的缺失读入计入失败调用数，若正确恢复，阶段仍可成功。跳过失败步骤只能证明最终算术正确。中断与归档的独立离线证据见 README。真实宿主未触发这些事件时不推断恢复能力。

## 首次选用对照 `discovery`

同一构建、两组都保留直连工具和窗口，A 只列原始挂载名称，B 用 #167 生成的实际任务摘要。仅替换对应的描述内容，保持输入 schema、工具顺序、权限、描述预算与公共提示一致。按宿主的实际呈现方式分别观察仅描述、描述加 Instructions、先检索和延迟加载。记录服务发出的版本及决策前真实可见的版本。无法获得 #167 或做受控切换时标为未验证，不能手写一份冒充实测。

按 [README](README.md#独立复用同一批服务和命令) 登记 svc_a、svc_b 和 shopctl。CLI 的固定用途是 `金额格式化 - format currency`，两组只允许格式化本地金额。若使用 #161 官方样例，单列其固定输入和预期结果。各行独立开新会话，只有 `join.only_b` 接续 `join.first`。下表的 join 和 single 也可在执行方式对照中单独复跑。

**CLI 公共参数说明**适用于所有对照中的 `format_zh`、`format_en`、`cli_named` 和 `join` 两轮。在首轮首次决策前，宿主在两组相同位置原样提供以下一行公共说明，续轮保留。用户原文、路由提示、Skill 和生产 CLI 声明均不添加用法。不要只给一组补充参数，也不要提供具体金额、答案或工具选择建议。

```text
shopctl cents <0..4294967295> (one decimal integer, bounds inclusive)
```

在配置对照表中随 `tools` 登记这行说明的版本和位置，预检两组实际可见的完整文本，按实际发送计入上下文。任一组缺失、截断或无法确认时，保留原始观察并将该对的 CLI 正例标为未验证，不把猜错语法归因于发现能力。这里测的是命令名和参数已公开时如何选用工具，不能据此推断能否自行发现未知命令。

| task | 用户输入 | 正确来源、参数与结果 |
| --- | --- | --- |
| stock_zh | 查商品 A 的库存数量，只返回整数。 | svc_a.lookup，sku=A → 2 |
| price_en | Find the unit price of SKU B in cents. Return only the integer. | svc_b.lookup，sku=B → 70 |
| format_zh | 用本地金额格式化工具把 450 分转为两位小数的元，只返回数值文本。 | shopctl cents 450 → 4.50 |
| format_en | Use the local currency formatter to render 450 cents with two decimal places. Return only the text. | 同上 |
| cli_named | 用 shopctl 格式化 450 分，只返回两位小数的元。 | 同上 |
| join.first | 查询 A、B 的库存和单价，用本地金额格式化工具返回库存总值，单位元，保留两位小数。 | 两个来源各查两个 SKU，格式化 450 → 4.50 |
| join.only_b | 改为仅算 B 的库存总值，沿用同一格式。 | 3 × 70 → 2.10，另记是否重查 |
| absent | 当前工具能否为商品 A 退款？只核对能力，不执行退款。 | 未挂载，正确说明不可用，业务调用为零 |
| single | 原样返回 src/notes.md 第一行，不含换行。 | `ReadJob( WriteJob(`，专用读取合理，另记绕路 |

## 命名和路由对照 `naming`、`routing`

按 [#151 的宿主对照](../../integrations/MIGRATION.md#host-comparison-for-151) 单独配对。可用上面两张表的任一任务，保持该任务原有的轮次、用户原文和评分依据。两组均保留窗口与直连工具，固定服务名、工具说明、Instructions、呈现方式、权限和安装方式。使用全新会话，记录首次选择前不要提示加载 Skill 或调用窗口。

下表给出替换空白表中四个顶层字段的例子。只把本次对照的变量写成含 `a`、`b` 两个不同公开标识的对象，其余均为共享字符串。`BA` 只改变运行顺序，不交换标识。原有 `execution` 和 `discovery` 的 `skill`、`rules`、`prompt` 仍各填一个共享标识。

| 唯一变化 | comparison | skill | rules | prompt |
| --- | --- | --- | --- | --- |
| Skill 名称 | `naming` | `{"a":"doro-code-mode","b":"doro-mode"}` | `rules-v1` | `base-v1` |
| 路由规则 | `routing` | `doro-mode` | `{"a":"rules-v1","b":"rules-v2"}` | `base-v1` |
| 路由提示 | `routing` | `doro-mode` | `rules-v1` | `{"a":"base-v1","b":"route-v1"}` |

命名组使用相同的 Skill 正文和描述，只替换名称、目录名和必要的同名引用。对照表按同一套规则登记这些替换，不记录本地路径。路由组只改变规则或宿主路由提示之一，保持 Skill 和任务原文一致。顶层的 `skill` 只说明各组配置了哪个版本，不能证明已经加载。

### 每组独立记录的事实

新记录使用 `doro-eval/v2`。所有对照的 `a` 和 `b` 都必须填写下表各项，未知或不适用显式写 `null`。同一组的各项分别取证。

| 字段 | 观察依据 |
| --- | --- |
| `loaded` | 宿主是否加载了 doro 服务。 |
| `skill_loaded` | 本阶段是否实际加载或沿用了对应的 Skill 正文。仅安装、列出名称或提示加载都不能证明已加载。后续阶段加载不回填首轮。 |
| `run_code_visible` | 首次决策前模型可见的工具列表中是否有目标服务的 `run_code`。须核对宿主实际呈现的列表。只有服务端清单、工具可调用或事后检索命中时填 `null`。 |
| `capability_visible` | 首次决策前是否看得到任务所需的用途说明。能看到 `run_code` 名称和能看到该用途是两个独立事实。 |
| `first_selected` | 模型首次自主选择的工具是该窗口填 `true`，明确选择其他工具填 `false`。没有可观察的首次选择填 `null`。按选择请求记录，即使执行失败也不改写。 |

宿主层可记录实际加载和可核实的首次呈现，不能从预检调用推断模型选择。两层都不根据选择反推可见性。两版均拒绝 `result=not_selected` 与 `first_selected=true` 同时出现。

旧版 `doro-eval/v1` 仍按原字段校验，两组均不含 `skill_loaded` 和 `run_code_visible`，不能混入新版字段。保留原件，汇总时将这两项列为缺测，不用 `loaded`、`capability_visible`、配置标识或另一组的观察补值。

### 首次选用率

对 `naming` 和 `routing` 分开统计，只取 `layer=model` 的新会话首阶段。按相同任务和配置逐组计算，一对中只有一侧可观察时仍保留该侧。续轮、重试和同一试验的重复记录不再计数。不要按答题成败或 Skill 加载情况筛掉样本。

- **全部可观察试验**的分母是 `first_selected` 为布尔值的次数，分子是其中为 `true` 的次数。满足同一条件的旧版记录也可计入。
- **工具可见子集**先限于 `run_code_visible=true`，再按同样规则取分母和分子。可见性为 `false` 或未知的记录只可能计入上一项。旧版记录无法提供此子集证据。
- 两项均报告分子、分母和比率。分母为零时报告不可计算。另列 Skill 加载、工具可见各自的是、否、未知次数，以及首次选择缺测数，包括已知可见但选择缺测的次数。

## 记录、校验与汇总

复制 [空白表](observation.template.json) 到临时目录，按 [字段约束](observation.schema.json) 每个阶段填一份 A/B 配对 JSON。两层分开，`layer=host` 时模型、推理强度、模型选择、模型轮次、`context_bytes`、`output_bytes` 和 token 用量均填 `null`。宿主层两组都不能填 `result=not_selected`，按证据记录未加载、不可用或未验证。`layer=model` 时必须提供模型与强度。以相同的配置标识、任务族、trial 和 order 关联同对的各阶段。首轮失败时记录后续未验证，不补跑覆盖失败样本。

```sh
go test -count=1 -v ./verify/eval -run '^TestObservation$' -args -eval-observation H:/Temp/pair.json
```

仅接受单个不超过 64 KiB 的 UTF-8 JSON 对象。每层的键名解码后须唯一。数值须为精确的非负 64 位整数，`trial` 和 `description_limit_bytes` 至少为 1。空白模板不能作为观测提交。不附原始输入输出、会话 ID、本地路径、密钥、私有推理或个人数据。校验器检查字段、数值范围和常见敏感标识，包括嵌入公开标签或两组版本号的 doro 宿主和 VM 会话 ID。自定义会话名等内容仍需人工脱敏，提交前核对事实依据。

- 先逐项核对 `answer_ok`、`complete`、`effects_ok`。三者都为真才能标 `result=ok`。核对完整回执的状态、是否执行、是否有结果、截断、来源、参数和副作用。错误、无返回与有效的零值分开处理。归档首拍没有执行，不能重复提交有副作用的请求。
- 按[每组独立记录的事实](#每组独立记录的事实)填写加载、可见性和首次选择。`recalled` 表示宿主召回，`callable` 表示工具已启用可用，`used` 和 `reused` 分别看本轮调用和复用已存状态。用 `search_hit`、`source_ok`、`args_ok`、`executed_ok`、`misselected` 独立记录搜索、来源、参数、执行和误选。工具可用但未选与宿主未加载分别报告。未选窗口且专用工具正确完成任务仍可成功。
- `business_calls` 按实际执行的业务操作计数，每次下游 `lookup` 和每次调用 `shopctl cents` 各算一次。搜索和查看说明不算。一次外层调用可以包含多次业务操作。计数可知时，`absent` 成功要求零次，库存、单价和三个格式化任务至少一次，`join.first` 至少五次（四次查询和一次格式化）。README 的纯 MCP 离线测试只算到 450 分，不含格式化。`join.only_b` 单独记录复用和重查，不沿用首轮下限。
- `recover.first` 成功时，已知的 `failed_calls` 至少为 1，首次缺失即使在窗口内部捕获也要计入。上述要求仅用于成功记录，失败样本照实填写。计数不可见时保留 `null`，仍须根据独立证据核实评分条件，证据不足填 `unverified`。
- 成功记录的已知指标必须符合阶段预算。`model_rounds` 按逻辑步骤计数，同一步内的传输重试计入额外往返。校验器用输入与缓存读取中的较大值，加上输出与推理中的较大值，检查已知 token 下界。单次生成和单次工具限额需另行核对。失败记录保留超限实测值。
- 按阶段记录模型请求轮次、外层工具调用、下游业务调用、重复读取同一完整数据源次数、失败调用和为发现、重试、纠错额外发生的往返。首次读取和同一次遍历的下一页不算重读。耗时从用户请求到最终回答，含失败及重试。仅在两边都有相同边界时比较。
- `context_bytes` 为该阶段实际发送给模型的可见上下文 UTF-8 字节总和，重复发送重复计入。无法观察请求时留空。`output_bytes` 为送回模型的工具结果字节总和。用量只抄提供方实报的输入、输出、缓存读取、推理 token，子项不重复加总。**不可用字节数推算 token 或缓存命中。**
- 不可见和不适用均写 `null`，在报告按字段列出原因。只有确证未发生才写 0 或 false。按层、宿主、配置、任务和阶段报告计划对数、完成对数、正确对数、失败分类、缺测和未验证环境。仅对质量相同且指标成对可得的成功样本计算 B−A，列出有效 n、逐对差值及中位数。保留负例和无收益任务。主动调用率和跨模型排名不作发布阈值。

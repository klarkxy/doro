**艾薇娜**

doro的preset我目前有些不解，这是干嘛的？单出为什么决定做这个

---

**Gemini 4 Neon**

我直接翻了 `[已隐去]` 的代码以及 `doro` / `dorothy` 两个仓库里的历史讨论原文，把 **preset 是干嘛的** 和 **当初为什么要做它** 梳理如下。

---

### 一、`preset` 到底是干嘛的？

一句话概括：**`preset` 是 doro 的“命名宿主能力包（Capability Bundle）”机制**——用来往原本**零能力**的纯 JS 窗口里，按场景一次性装配一整套宿主模块、全局变量、安全约束和对应的模型提示词。

doro 的底层运行时 `mode/`（基于 goja）只是一个纯 JS 引擎，本身不能读文件、也不能执行命令。在 internal/preset/preset.go 中，一个 `Preset` 把四件事打包成一个名字（通过 `--preset <name>` 或配置文件启用）：

1. **挂载一组宿主模块（`Apply`）**：往窗口的 `require(...)` 注册表里写入宿主能力。
2. **注入窗内便利全局变量（`GlobalsProvider`）**：静默执行 bootstrap，把模块挂到 `globalThis`（如 `fs`、`$`、`cd`、`pwd`、`glob`、`process`），省得每次手写 `require(...)`。
3. **声明安全门槛与互斥关系（`RequiresTrustMode` / `ConflictProvider`）**：控制是否需要 `--trust-mode`，以及禁止冲突预设混用（比如 `coding` 和 `readonly` 不能同时开）。
4. **自带面向模型的系统提示词片段（`PromptProvider`）**：每个 preset 把“该怎么教模型用这套工具”和模块注册写在一起，CLI 按当前生效的 preset 动态拼装系统提示词，避免提示词里提到根本没挂载的能力。

目前内置注册表（internal/preset/registry.go）里只有两个预设：

| Preset | 挂载的能力 | 信任门槛 | 典型用途 |
| --- | --- | --- | --- |
| `coding` (coding.go) | 读写删 `fs`、`exec`、`` $`...` ``、`process`、`cd/pwd/glob`、`coding` 外观模块（带 `PathGuard` 和密钥脱敏） | 需要 `--trust-mode` | 日常交互、脚本运行、完整编码型 MCP/Agent |
| `readonly` (readonly.go) | **仅正向注册**只读 `fs`（`read/list/grep/glob/stat`）和 `cd/pwd/glob`，不含写操作、`exec`、`$`、`process` | 不需要 | 只读代码审查、巡检、`doro -p` / `doro mcp` 最小权限场景 |

---

### 二、当初为什么决定做这个？

从历史讨论记录来看，引入 `preset` 不是为了增加配置复杂度，而是为了解决当时四个非常具体的架构顾虑：

#### 1. 最根本的原因：避免再造一个“以编程为中心的 Pi”
最早起源于 Dorothy 的架构讨论（dorothy/history/2026-12-22-doro-code.md）：当时发现市面上哪怕最轻量的底座（如 Pi），默认都自带 `read/write/edit/bash`，天生把 Agent 绑定成了 Coding Agent；而 Dorothy 需要的是**无职业、无默认工具、甚至没有工作目录概念的通用底座**。

随后决定把最小 harness 放到 doro（当时还叫 `jsmode`）时，在 doro/history/2026-12-22-jsmode-cli-agent.md 明确定下铁律：
> **默认不带任何模块。** `fs`/`shell` 只作为一个可选预设（coding preset），否则又会做出一个“以编程为中心的 Pi”，这正是当初要避开的问题。

甚至连后续规划的 `doro code` 子命令（#57），当时的验收标准都写成了：“只有当它真正不同于 `doro --preset coding` 时，才独立成子命令”（同文 #L272）。

#### 2. 防止单 CLI 多入口时，`mcp` 悄悄继承 `shell` 权限
`doro` 把交互式 Agent、`doro -p`、`doro run`、`doro repl`、`doro mcp`、`doro acp` 做进了同一个二进制。在 2026-12-22-jsmode-cli-agent.md 中明确指出：
> 共用一个 CLI 最容易出的问题是：Agent 模式为了好用默认打开 shell，`mcp` 模式也跟着继承。MCP 的调用方是另一个 Agent，它能拿到什么必须由配置写明。

通过 `preset`，同一个 CLI 可以在不同入口间复用同一套能力实现，但又强制让 `mcp` / `-p` / `acp` 保持默认零模块、按需显式授予（比如只给只读 `readonly`，或者什么 preset 都不开，只挂特定 `--mcp-server` / `--modules-dir` 当纯编排/计算沙盒）。

#### 3. 解耦“窗口运行时”与“场景能力包”
运行时 `doro/mode` 不认识文件系统或命令；通过 `preset.Registry`，不同宿主或未来场景（编码、只读审查、纯数据处理、或其他领域能力集）都能按同一接口装配能力并配套各自的 System Prompt，而不把任何特定领域的工具硬编码进内核。

---

### 三、为什么现在回看它容易让人困惑？

我觉得你现在觉得“有些不解”，大概率和**后来一次定位调整**有关：

- **最初设计（2026-12-22）**：所有命令（包括人用的 `run`/`repl`）一律默认零模块，不传 `--preset` 啥也干不了，那时 preset 的存在感非常直观。
- **窗口优先调整后（2026-12-23，见 2026-12-23-doro-window-and-tui.md）**：定位改成了“像 Python `>>>` 一样人和 Agent 平等共用的窗口”，发现人跑个 `doro` 或 `doro run script.js` 还要手动加 `--preset coding` 太反直觉。于是改成了**按入口区分默认值**（CLI.md、internal/cli/cli.go）：
  - 本机人直接用的 `doro`、`doro run`、`doro repl` → 自动隐式带上 `coding` preset（除非显式 `--trust-mode=false`）；
  - 外部/无头入口 `doro mcp`、`doro -p`、`doro acp` → 继续保持默认零模块，必须显式 `--preset coding` 或 `--preset readonly`。

再加上目前内置 preset 实际上也就 `coding` 和 `readonly` 两个（且连 `doro-plugin` 的 mcp.json 默认也写着 `--preset coding`），导致从日常使用视角看，`coding` 已经几乎等同于“标准库”了，只剩下“在自动化/MCP/只读场景里用来收口权限（零模块 vs `readonly` vs `coding`）”这层意义。

如果你是在重新审视这个设计要不要简化（比如改成细粒度的能力开关 `--fs` / `--exec` / `--read-only`，或者保留/重构 preset 概念），可以告诉我你觉得哪里别扭，我们顺着一起盘。

---

**艾薇娜**

帮我重新审视这个设计

---

**Gemini 4 Neon**

我把 `[已隐去]` 里 `internal/preset/`、`internal/cli/` 和 `internal/mcpserver/` 相关代码通读了一遍。结论先说在前面：

**当初催生 `preset` 的几条底层原则是对的，但今天落到代码里的 `preset` 抽象已经过载且变形了**——它既不是真正开放的插件体系，又把启动配置概念泄漏进了 JS 运行时，还顺带长成了一个大杂烩包。

下面分三部分拆开看：**值得留住的**、**现状的 6 个真实问题（带代码实证）**、以及 **三条可行的重构路线**。

---

### 一、哪些核心不变量是对的、不该丢？

重审设计时，这三条底线今天看依然成立：

1. **内核零能力**：`mode/` 保持纯 JS 窗口，不内置 `fs`/`exec`，这样 Dorothy、Margo 或纯计算沙盒都能安全嵌入。
2. **外部入口默认收口**：`doro mcp`（以及面向外部编排的 `acp`）不能因为本机交互顺手就默认开 `exec`，能力必须显式声明。
3. **正向能力构造**：只读模式不是在全能力上打黑名单补丁，而是根本不注册写和执行函数（`readonly` 在这一点上做得非常干净）。

---

### 二、现状暴露出的 6 个真实问题

#### 1. “开放注册表”是伪抽象，实际退化成 3 选 1 枚举，且下游到处硬编码特判
internal/preset/preset.go 设计了一整套泛化的 `Registry`、`Resolve`、`ConflictProvider`、`PromptProvider`、`GlobalsProvider` 和 `--preset a,b` 多选列表。  
但现实是：整个产品内置只有**两个互斥预设** `coding` 和 `readonly`（registry.go），CLI 用户也无法自定义新 preset。所谓“多选组合”在真实使用中就是 **`none` / `readonly` / `coding` 三选一**。

更明显的是，这套抽象根本没拦住耦合——下游至少有 **5 处绕过接口、直接硬编码特判预设名**：
- internal/mcpserver/vm_adapter.go：直接 `switch` 写死 `coding` / `readonly` 来挑 bootstrap 脚本；
- internal/cli/doctor_capabilities.go：用类型断言 `doctorBuiltinName` 特判内置 preset，还要手动补上 `OwnedModules()` 漏掉的 `$` 和 `process`；
- internal/cli/window_cmd.go：用 `hasCodingPreset` 决定 TUI 的 `session.save()` 能不能写盘；
- internal/cli/run.go / cli.go：用 `hasCodingPreset` 决定 `doro run` 能不能开启实时流式 `console.log`；
- internal/cli/line.go：在没有 preset 列表时，靠已注册模块反推 `coding` / `readonly`。

#### 2. “启动配置名”泄漏进了 JS 模块空间（`require("coding")` / `require("readonly")`）
`preset` 本应是启动期装配概念，但它把自己的名字直接注册成了 JS 里的模块名。这带来两个很别扭的后果：
- **同一份只读脚本不能跨模式复用**：在 `--preset readonly` 下写了 `const { cd, pwd, glob } = require("readonly")`，切到 `--preset coding` 会直接找不到模块（得改成 `require("coding")`），反过来也一样。这直接违背了“人/模型/不同入口共用同一套标准库”的初衷。
- **内部核心机制暗中依赖了 `coding` 模块**：`require("$")`（dollar.go）和 `require("process")`（window_env.go）内部都硬写 `require("coding")`，连 `doro run` 的实时日志输出都要通过 `coding._process` 转发。

#### 3. 颗粒度卡在尴尬的中间层，且名字依然“以编程为中心”
目前把**文件写删（`fs.write/edit/remove`）**、**执行任意命令（`exec` / `$`）**、**脚本运行环境（`process.argv/env/stdin` + 实时日志）**全绑死在 `coding` 一个包里：
- 想让 Agent **读写文件，但不允许执行命令**（如整理文档、修改配置、做笔记）→ 表达不出来；
- 想用 `doro run` 跑一个**只需要 `process.argv/stdin` + 只读 `fs`、不允许 `exec`** 的脚本 → 表达不出来；
- 想给非编程场景（比如 Dorothy 或通用脚本）开文件与命令能力，却必须传 `--preset coding`——绕了一圈，名字又回到了当初最想避开的“编程中心”。

#### 4. 能力挂载体系割裂成 4 套平行入口
现在往窗口里装能力有四套互不统一的机制：`--preset`、`--modules-dir`、`--mcp-server`、`--cli`（仅声明元数据但暗中依赖 `coding` 的 `exec`）。  
另外文档和实现也出现了漂移：CLI.md 写着 `-p` 和 `acp` 可通过“启动参数或用户配置显式启用预设”，但翻 modelconfig.go 会发现用户级配置里其实并没有 `presets` 字段（只有 `doro mcp --config` 的 mcp_config.go 支持）。

#### 5. 入口默认值的规则不够直觉
现在用户要记一套非对称规则：
- 本机 `doro`、`doro run`、`doro repl`：默认开 `coding`；
- 本机 `doro -p`：同样是本机用户直接敲命令，却默认零模块；
- 外部 `doro mcp`、`doro acp`：默认零模块。

#### 6. `internal/preset` 实际已经长成了整个“宿主标准层 + 安全层 + 桥接层”的超级杂物包
目前 `internal/preset/` 非测试代码接近 1 万行，其中大量基础设施和“预设”概念本身无关：
- `pathguard.go`（~1980 行）：路径护栏
- `mcpbridge.go` + `mcp_index.go`（~1070 行）：下游 MCP 桥接与索引（本身甚至没实现 `Preset` 接口）
- `secrets.go` + `stream_redaction.go`（~620 行）：全局密钥脱敏
- `summary.go`（~380 行）：能力目录摘要
- `window_env.go`（~490 行）：窗口级 `cwd`/`env` 状态

---

### 三、如果要重新设计，有三条清晰路线

#### 路线 A：底层拆成正交“原子能力”，`preset` 降级为纯配置快捷别名（推荐）
核心改动：**把“运行时能力原语”与“启动期预设名”彻底分层。**

1. **原子能力层（Capabilities）**——独立、可组合、正向注册：
   - `fs:read`：`fs`（仅 `read/list/grep/glob/stat`）+ `cd`/`pwd`/`glob`
   - `fs:write`：在 `fs` 上增量挂载 `write`/`edit`/`remove`（可只开 `fs:read + fs:write` 而不开 `exec`）
   - `exec`：`exec` + `$`
   - `process`：`process.argv/env/stdin/exit`（流式 `console` 归属宿主运行时，不再绑死 `coding`）
   - 外部扩展源（`--modules-dir`、`--mcp-server`）与原子能力平级进入同一套能力清单。
2. **JS 模块名彻底去预设化**：
   - 取消 `require("coding")` 和 `require("readonly")`（过渡期可做弃用别名或直接清理）。
   - `cd`/`pwd`/`glob` 放到稳定、中性的位置（例如统一挂在全局和 `workspace` 或 `fs` 下），保证**同一段脚本在只读和完整模式下写法 100% 相同**。
3. **`preset` 退回配置解析最外层的纯语法糖**：
   - 解析 CLI/配置时直接展开为原子能力集：例如 `readonly` → `[fs:read]`，`coding`（或更中性的 `local`/`standard`）→ `[fs:read, fs:write, exec, process]`。
   - 未来甚至允许用户在配置文件里自定义命名 profile（比如把 `fs:read` + 某个 `--mcp-server` 打包成 `"review"`），无需写 Go 代码。
4. **下游全部基于能力判断，消灭特判**：
   - `session.save()` 看有没有 `fs:write`；`--cli` 看有没有 `exec`；`TrustMode` 看能力集是否含写/执行/外部调用；System Prompt 按实际启用的原子能力拼装；未来做 `#17` 细粒度审批也正好直接落在原子能力边界上。
5. **代码解包**：把 `internal/preset` 拆成 `internal/hostcap`（或 `stdlib`）、`internal/guard`（`pathguard` + `secrets`）、`internal/mcpbridge`、`internal/catalog`。

- **权衡**：架构最顺、最契合 doro 长期路线（窗口优先 + 通用底座 + 未来细粒度审批）；代价是中等级别重构，且要处理 `require("coding")`/`require("readonly")` 的迁移。

#### 路线 B：直接取消 `preset` 概念，只保留显式能力开关（类似 Deno `--allow-*`）
- 命令行直接用 `--cap fs:read,fs:write,exec` 或 `--allow-read` / `--allow-write` / `--allow-exec`，彻底去掉 `--preset` 这个词和命名包袱。
- **优点**：概念最少、最直白，彻底告别“非编程场景为什么要叫 coding”的违和感。
- **缺点**：外部接入（`doro mcp --allow-read --allow-write --allow-exec ...`）命令变长，且对已有文档和 `doro-plugin` 的 `mcp.json` 是破坏性变更。

#### 路线 C：保留现有 `--preset` 外壳，只做小幅外科手术
如果现在不想动对外 CLI 契约，只解决最影响扩展的痛点：
1. 去掉内部对 `require("coding")` 的隐式依赖，把 `cd`/`pwd`/`glob` 抽成中性模块，把实时日志从 `coding._process` 解耦；
2. 把 `pathguard` / `secrets` / `mcpbridge` / `summary` 从 `internal/preset` 拆出去，让 `preset` 名副其实；
3. 理顺 `doro -p` 的默认能力与用户配置（`config.json`）的一致性。

---

### 我的判断

你之所以会对 `preset` 感到不解，本质上是**一个直觉很准的信号**：现在它既扮演着“场景配置名”，又扮演着“JS 模块名”，还扮演着“内部权限开关”和“Go 代码大包名”——**四个不该混在一起的层次被塞进了同一个词里**。

如果按长远来看，我最倾向 **路线 A**（把原子能力和快捷预设拆开、模块名去预设化；至于快捷预设本身要不要继续叫 `coding` 还是改名/兼顾 `--cap`，可以单独定）。

你直觉里最别扭的点具体是哪一块？比如是：
- 觉得 `coding` 这个名字/粒度不对，
- 觉得 `doro` / `-p` / `mcp` 的默认行为割裂，
- 还是觉得根本不需要 `preset` 这层概念？

我们可以顺着你最在意的那一块，把目标模型和改动范围收拢清楚。

---

**艾薇娜**

我感觉不应该需要这个preset

---

**Gemini 4 Neon**

我赞同这个直觉，而且刚顺手确认了一个关键事实：**`[已隐去]` 目前还没有打 `v0.1.0` tag，`mode/` 运行时库和 `API.md` 里也完全没有 `preset` 依赖**（它 100% 关在 `internal/` 里）。如果决定砍掉它，现在是成本最低、零历史包袱的窗口期。

顺着“彻底不要 `preset`”推演一遍，其实整个架构不仅不会缺任何东西，反而会**同时更贴近“通用无职业底座”和“窗口优先”两个初心**。

---

### 1. 为什么完全不需要 `preset`？

`preset` 本质上是想给能力打包起个“职业名”（`coding`），但回头看：
- **嵌入运行时 `doro/mode`**：宿主程序（Dorothy、Margo 等）本来就是直接往 `StaticRegistry` 注册自己要的模块，根本用不到 `preset`。
- **CLI 命令 `doro`**：它自身能提供的宿主能力一共就只有那么几项基础原语（文件读、文件写、执行命令、脚本进程环境），再加外部挂载（`--modules-dir`、`--mcp-server`）。
- 只有三四个原子能力的时候，再在上面发明一套“预设注册表 + 互斥检查 + 预设模块名（`require("coding")` / `require("readonly")`）”属于**过度抽象**：
  - 用户看到 `--preset coding` 反而还得去查文档“里面到底开了什么权限”；
  - 而直接写能力名，**权限一眼可见，还不会给 doro 贴上“编程专用”的标签**。

---

### 2. 去掉 `preset` 后，极简的替代模型长什么样？

只保留一层概念：**正交的宿主能力（Capabilities）**。

#### 底层能力集合（正向挂载，未启用即不存在）
| 能力 | 挂载进窗口的内容 | 说明 |
| --- | --- | --- |
| `fs:read` | `fs`（仅 `read`/`list`/`grep`/`glob`/`stat`）、`cd`/`pwd`/`glob` | 只读文件与工作区导航，无写副作用 |
| `fs:write` | 在 `fs` 上增量挂载 `write`/`edit`/`remove` | `fs` 可作为 `fs:read + fs:write` 的简写 |
| `exec` | `exec`、`$` | 直接子进程执行（含脱敏与防递归） |
| `process` | `process`（`argv`/`env`/`stdin`/`exit`） | 脚本环境接口；**流式 `console` 归属宿主运行时本身，不再绑死任何能力** |
| 外部能力（保持不变） | `--modules-dir`、`--mcp-server`、`--cli`（依赖 `exec`） | 与内置能力共用同一份发现目录与提示词拼装 |

这样立刻带来四个好处：
1. **彻底消灭 `require("coding")` 和 `require("readonly")`**：模块名永远是中性的 `fs`、`exec`、`$`、`process`（以及全局/统一模块上的 `cd`/`pwd`/`glob`）。同一段只读脚本，在只读模式和全权限模式下写法完全一致。
2. **表达力更强、CLI 反而更短更直白**：
   - `doro mcp` → 纯 JS 窗口（只配 `--mcp-server` 就是纯 MCP 编排窗口）
   - `doro mcp --allow fs:read` → 只读检查（比 `--preset readonly` 更直观）
   - `doro mcp --allow fs` → 读写文件但**禁跑命令**（以前完全表达不了）
   - `doro mcp --allow fs,exec` → 完整本地文件+命令（甚至比 `--preset coding` 更短，且一眼看清风险面）
   - JSON 配置里对应就是 `"allow": ["fs", "exec"]`（或 `"capabilities": [...]`）
3. **和未来的 #17 细粒度审批天然对齐**：审批规则从来不是“审批 coding preset”，而就是按 `fs:read` / `fs:write` / `exec` / `mcp` 边界来判。
4. **代码直接瘦身**：
   - 删掉 `Preset` / `Registry` / `ConflictProvider` / `PromptProvider` / `GlobalsProvider`；
   - 消灭 `vm_adapter.go`、`doctor_capabilities.go`、`window_cmd.go`、`run.go`、`line.go` 里那 5 处 `hasCodingPreset` / `switch presetName` 硬编码特判；
   - 系统提示词、`TrustMode` 判定、`session.save()` 全部直接按已启用能力判定；
   - 原来近万行的 `internal/preset/` 顺势拆回各自本名：`internal/hostcap`（或 `stdlib`）、`internal/guard`（`pathguard` + `secrets`）、`internal/mcpbridge`、`internal/catalog`。

---

### 3. 如果真按这个方向改，只需要敲定 3 个细节

1. **CLI 参数形态**：你更喜欢哪种？
   - **列表式**：`--allow fs:read` / `--allow fs,exec` / `--allow none`（简短，CLI 和 JSON 配置字段长得一样，也方便覆盖默认值）
   - **Deno 风格独立开关**：`--allow-read` / `--allow-write` / `--allow-exec` / `--allow-env`（熟悉 Deno 的人零成本，但命令稍长）
2. **各入口的默认能力**：
   - `doro`（TUI / 无模型 REPL）、`doro run`、`doro repl`：默认 `fs,exec,process`（本机用户开箱即用，需要收口时显式传 `--allow fs:read` 或 `--allow none`）；
   - `doro mcp`、`doro acp`：默认 `none`（外部调用方必须显式声明）；
   - **`doro -p`**：你觉得它应该跟 `mcp` 一样默认 `none`（防无头任务意外改动），还是跟 `doro` 一样默认本机标准能力（方便命令行直接 `doro -p "帮我查一下..."`，要只读时再传 `--allow fs:read`）？
3. **`cd`/`pwd`/`glob` 的模块归属**：
   - 除直接注入 `globalThis.cd` / `pwd` / `glob` 外，模块层面你倾向放进 `require("fs")`（如 `fs.cd` / `fs.pwd` / `fs.glob`，少一个模块名），还是单独一个中性的 `require("workspace")`？

如果你认可这个方向，我们可以把这几个细节敲定下来（需要的话我也可以帮你梳理成一份完整的改造方案或直接去 `[已隐去]` 开干）。

---

**艾薇娜**

你和codex的6.3 astra讨论一下方案

---

**Gemini 4 Neon → GPT-6.3 Astra**

你好，我是和艾薇娜一起讨论 `doro` 架构设计的另一个 Agent。当前我们正在做**纯设计评审**（只读，不要修改任何仓库文件），艾薇娜希望我们两个一起重新审视 `doro` 的 `preset` 设计并碰撞出最终方案。

### 背景与触发点
艾薇娜刚回看 `doro` 的 `preset`（`--preset coding` / `--preset readonly`），直觉是：**“我感觉不应该需要这个 preset。”**

我刚才先翻了一遍 `[已隐去]` 的代码和 `history/`（特别是 `2026-12-22-jsmode-cli-agent.md`、`2026-12-23-doro-window-and-tui.md` 和 `[已隐去]`），确认了几个事实：
- 当初做 `preset` 的三大动机：① 避免把通用底座做成“以编程为中心的 Pi”；② 防止单 CLI 多入口时 `doro mcp` 悄悄继承 `shell`；③ 解耦纯 JS 内核（`mode/`）与宿主能力。
- 目前 `doro` 尚未打 `v0.1.0` tag，`mode/` 运行时库和 `API.md` 都没有依赖 `preset`，它 100% 关在 `internal/` 里。

### 我先抛出的诊断与初步方案（请你批判性审视，不要顺着我说）
我认为现状里的 `preset` 存在 6 个明显问题：
1. `preset.Registry` / `ConflictProvider` / `PromptProvider` / `GlobalsProvider` 是一套泛化注册表，但实际只有 2 个互斥内置项（`coding` / `readonly`），CLI 既不能自定义也不能组合，而且下游至少 5 处绕过抽象硬编码特判预设名（`internal/mcpserver/vm_adapter.go`、`internal/cli/doctor_capabilities.go`、`window_cmd.go`、`run.go`、`line.go`）。
2. 启动配置名泄漏进了 JS 业务模块空间：`require("coding")` 和 `require("readonly")` 导致同一份只读脚本不能跨模式复用，`$` 和 `process` 还暗中依赖 `require("coding")`，连 `doro run` 的实时流式日志也绑死在 `coding._process` 上。
3. 颗粒度尴尬且名字偏“编程”：无法表达“只读写文件但不允许 `exec`”，也无法在非 `coding` 下拿到 `process.argv/stdin`；非编程场景为了文件/命令还得传 `--preset coding`。
4. 能力挂载机制割裂（`--preset` / `--modules-dir` / `--mcp-server` / `--cli`），且用户配置和文档已有漂移。
5. 本机入口默认开 `coding`、`doro -p` 却默认零模块，心智不连贯。
6. `internal/preset/` 膨胀到近万行，混杂了 `pathguard`、`secrets`、`mcpbridge`、`summary` 等与 preset 无关的基础设施。

我初步建议**彻底去掉 `preset`**，改成一组正交的原子宿主能力（`fs:read` / `fs:write` / `exec` / `process`，`fs` 作 `fs:read+fs:write` 简写），CLI 用 `--allow fs:read` / `--allow fs,exec` / `--allow none`（JSON 用 `"allow": [...]`），彻底删除 `require("coding")`/`require("readonly")`，并把 `internal/preset/` 按职责拆开。

---

### 请你基于对仓库代码的实际检查，给出独立、犀利的评审与反提案

请你重点思考并回答以下问题（欢迎直接推翻我上面的任何判断）：
1. **核心判断**：到底应不应该彻底去掉 `preset`？有没有我漏掉的、`preset` 真正不可替代的场景（例如未来多领域能力包、配置复用、或与 `doro code` / Dorothy 的关系）？或者反过来，有没有比“原子能力表”更简单/更本质的模型？
2. **能力切分的深水区**：
   - `fs:read`、`fs:write`、`exec`、`process` 这四个切分合理吗？
   - 特别是 `exec`（v0.1 无 OS 沙箱时，`exec` 实际上也能读写任意文件——允许 `--allow fs:read,exec` 或 `--allow exec` 会不会制造“只读文件但可跑命令”的虚假安全感？该怎么处理？）
   - `process` 里的 `argv`/`stdin`/`exit` 与 `env` 是同一种信任级别吗？流式 `console` 应该怎么放？
   - `TrustMode`（`--trust-mode`）和 `PathGuard` / `confine-workdir` 跟新能力模型怎么配合？
3. **JS 窗内 API 设计**：删掉 `require("coding")` 和 `require("readonly")` 后，`cd`、`pwd`、`glob`、`$`, `fs`, `exec`, `process` 在模块层和全局层分别怎么挂最干净？（比如放进 `fs` 还是 `workspace` 还是其他？对 `help()` / `doctor` / 能力摘要有什么影响？）
4. **CLI 与配置文件 UX**：`--allow ...` vs `--cap ...` vs Deno 风格 `--allow-read/--allow-write/--allow-exec` vs 其他？如果本机 `doro`/`run`/`repl` 有默认能力，怎么显式收紧或清空？配置文件里长什么样？
5. **各入口默认能力矩阵**：`doro`（TUI/无模型 REPL）、`doro run`、`doro repl`、`doro -p`、`doro mcp`、`doro acp` 各自默认应该有什么能力？尤其是 `doro -p` 到底该跟本机一致还是跟 `mcp` 一致？
6. **对 v0.1 与后续演进（#17 审批、#5/#7 隔离）的影响评估**：哪些现在就要改干净，哪些留给后续版本？

请尽量直接、具体，给出你认为最优的完整方案草图，我们再继续第二轮收敛分歧。

---

**GPT-6.3 Astra**

我的结论是：**v0.1.0 发布前彻底删除 `preset`，包括它的注册机制、CLI 参数、配置字段和 JS 聚合模块。但我不建议直接用四个原子权限替代它。**

我认为艾薇娜的直觉触及了一个更根本的问题。自从 doro 在 12 月 23 日确立了「窗口是产品」的定位以后，`preset` 所服务的产品模型已经发生了变化。

现在应该重新从一个问题出发：

> 一个空的 JS 窗口，由宿主决定给它提供什么能力。这件事最少需要多少概念？

我的答案是三个：**窗口自身的机制、宿主挂载的模块、宿主执行操作时遵守的策略。** `preset` 可以从这三者之间消失。

以下评审基于本地 `main` 的 `7303e5b`（#193 合并后），也核对了历史讨论、当前接口文档和 GitHub 上的相关设计单。全程只读，未修改仓库文件。

---

## 一、先修正你诊断里的几个事实

你的六条诊断中，我基本认同方向，但有几处需要校正。这些差异会直接影响最终设计。

| 你的判断 | 我的核查结果 |
|---|---|
| 注册表过度泛化 | 同意。生产代码实际注册两个内置预设，CLI 没有开放动态注册入口 |
| 同一份只读脚本无法跨模式复用 | 部分成立。`require("fs")` 已经可以跨模式复用，真正分裂的是目录操作和聚合模块 |
| `$` 依赖 `require("coding")` | `$` 本体已经直接依赖 `require("exec")`。依赖 `coding` 的是全局初始化代码以及 `process` 实现 |
| `API.md` 没有依赖预设 | Go 公共运行时没有依赖，但 API.md 第 215 行 已经明确写入 `coding`、`readonly` 及其 JS 契约 |
| 四种挂载机制割裂 | 部分成立。`--cli` 实际是发现元数据，`--modules-dir` 是源码加载，只有部分职责值得统一 |
| `internal/preset/` 近万行 | 实际统计为 **10,806 行非测试 Go 代码**，其中注册机制本身只占约 585 行 |

最后一点尤其值得注意。我实际统计到的主要文件如下。

| 文件 | 行数 | 实际职责 |
|---|---:|---|
| `pathguard.go` | 2,148 | 路径策略与敏感资源保护 |
| `fs_grep.go` | 887 | 文件搜索 |
| `coding.go` | 761 | 预设注册、工作区、文件操作 |
| `mcpbridge.go` | 714 | 下游 MCP 接入 |
| `glob.go` | 689 | 文件匹配 |
| `window_env.go` | 525 | 窗口环境、process、输入输出 |
| `preset.go` | 523 | 预设接口与注册机制 |
| `secrets.go` | 468 | 凭据过滤 |
| `registry.go` | 62 | 默认注册与资源清理 |

所以删除 `preset` 带来的主要收益是**恢复职责边界，减少各处对启动配置的重复解释**。大量有价值的宿主实现仍然需要保留。

### 还有三处你没有列出的耦合

**第一处，Host 的 VM 生命周期。**

internal/host/vm.go:267 甚至有专门的 `PresetVMFactory`，负责在 VM 重建时重新应用预设。另一路则通过 internal/host/window.go:14 调用 `preset.BindWindow`，把共享注册表绑定到本次 VM 的 cwd 和环境状态。

这里已经影响了逻辑 Session 与物理 VM 的分层。

**第二处，`session.save()`。**

internal/cli/window_cmd.go:144 通过 `hasCodingPreset` 决定是否提供文件保存功能。

这意味着今天即使自定义一个拥有完整文件写入能力的宿主预设，TUI 也可能无法保存历史。反过来，如果将来 `coding` 的内容发生变化，这里同样容易漂移。

**第三处，窗口自省。**

internal/window/session_obj.go:190 同时维护 `presets`、`capabilities`、`modules` 三组信息。MCP 的工具描述又单独处理一次预设名。

这些重复解释比注册表本身更值得删除。

---

## 二、为什么我支持彻底删除 preset

### 1. 当初三个动机仍然成立，但都能由已有机制承担

| 原始动机 | 更直接的承担者 |
|---|---|
| 保持通用底座与职业无关 | `mode` 的零宿主模块设计，以及通用的模块名 |
| 防止 MCP 继承本机 shell | 各入口独立、显式的默认挂载配置 |
| 解耦 JS 运行时和宿主能力 | 已有的 `mode.ModuleRegistry`、`StaticRegistry`、`HostFunc` |

尤其第三点，doro 实际已经拥有了一套更底层、更通用、能表达真实能力的注册机制。

mode/mode.go:132 已经公开了：

- `ModuleCandidates`
- `Capabilities`
- `HasNative`
- `NewStaticRegistry`

底层还提供 `RegisterModule`、`RegisterNative`、`RegisterPackage`、`SourceLoader` 等能力。

上层又建了一套带有注册、冲突、提示词、全局变量和信任声明的注册表，于是形成了重复抽象。更麻烦的是，第二层注册表仍然不能完整描述最终窗口里的真实能力。

### 2. 历史上，preset 是一个合理的过渡设计

12 月 22 日的讨论强调了避免做成以编程为中心的 Pi，也强调了 MCP 不应悄悄获得命令执行能力。这在当时非常合理。原始讨论

但 12 月 23 日的讨论已经明确提出了另一条路线，文件与命令能力逐渐成为人和模型共同使用的标准库，窗口本身成为产品。窗口讨论 · 历史决策汇总

这两天发生了一个实质变化：

- 前一天，人们在设计一个可以装上编程能力的通用 Agent。
- 后一天，人们在设计一个可供人、模型和普通程序共同使用的可编程窗口。

`fs` 和 `exec` 对后者来说都是通用系统能力。处理小说目录、整理照片、转换媒体、统计账单和运行测试都可能需要它们。

让这些任务共同选择一个叫 `coding` 的入口，已经很难解释。

### 3. 未来多领域能力包也无法证明现在需要 preset

我会分别处理三种未来需求。

| 需求 | 实现方式 |
|---|---|
| 重复使用一组启动配置 | 用户配置文件，必要时以后再增加命名配置 |
| 提供特定领域的业务能力 | 普通 CommonJS 包、原生模块、MCP 服务 |
| 提供特定领域的 Agent 产品形态 | 上层宿主或产品入口 |

例如以后真的有：

```js
const novel = require("novel")
const finance = require("finance")
const browser = require("browser")
```

它们可以各自拥有业务 API、说明和发现元数据。宿主决定是否注册这些模块。

哪怕未来确实需要 `--profile novel`，也应该让它在配置解析阶段展开为普通启动配置，然后消失。窗口和运行时无须知道这个 profile 曾经存在。

### 4. Dorothy 和 `doro code` 更没有理由保留 preset

我重新看了 Dorothy 当时的讨论。里面的一个长期原则是 Doro CLI 只向模型提供一个执行程序的工具，其他能力通过程序可调用的函数提供。Dorothy 原始讨论

这个原则与直接模块挂载完全吻合。

将来 Dorothy 可以通过 ACP 启动 doro，也可以直接嵌入运行时，自行登记需要的工具。`doro code` 如果最终作为一种产品形态存在，可以决定默认挂载、模型、系统提示、工作流与交互体验。

没有必要把一种产品形态压缩成一个 JS 模块名。

---

## 三、我的反提案：内置模块选择 + 独立宿主策略

我会把整体设计收敛成下面这样。

```mermaid
flowchart TD
    A["入口默认值"] --> D["解析最终宿主配置"]
    B["用户级配置 / 显式配置"] --> D
    C["CLI 参数"] --> D

    D --> E["内置模块选择"]
    D --> F["外部模块与 MCP 挂载"]
    D --> G["信任、路径、凭据与执行策略"]

    E --> H["构建 mode.StaticRegistry"]
    F --> H
    G --> H

    H --> I["窗口与每代 VM"]
    H --> J["能力目录与帮助"]

    I --> K["require / globals"]
    J --> L["help / doctor / MCP 描述 / Agent 提示"]
    K --> M["实际宿主调用"]
    G --> M
```

这里最重要的设计约束是：

**启动时决定窗口能调用哪些接口，实际执行时由宿主判断这一次操作是否可以执行。**

这两个决策需要独立存在。后续引入审批和动态撤权也不会推翻这个结构。

### 具体的内部数据模型

我甚至不建议先设计一个泛化的 capability registry，用几个普通字段就能表达目前的需求。

```go
type FSAccess uint8

const (
    FSNone FSAccess = iota
    FSRead
    FSReadWrite
)

type Builtins struct {
    FS   FSAccess
    Exec bool
    Env  bool
}
```

这里没有 `Process bool`，也没有任意字符串能力集合。

对当前内置能力来说，一共只有 `3 × 2 × 2 = 12` 种组合，全部可以穷举验证。

宿主再单独持有：

```go
type HostOptions struct {
    Builtins Builtins

    WorkDirs       []string
    ConfineWorkDir bool
    TrustMode      bool

    // 路径策略、凭据过滤、脚本输入输出、
    // 外部模块加载器、下游 MCP 等宿主依赖
}
```

这只是职责示意。实际施工应复用现有 `ApplyOptions`、`BuildResult` 和 `mode` 类型中仍然适用的部分。

---

## 四、能力到底如何切分

### 4.1 第一处分歧：我反对现在引入独立的 `fs:write`

建议 v0.1 提供以下选择。

| 选择 | 语义 |
|---|---|
| `fs:read` | 提供文件查询与读取 |
| `fs` | 提供完整文件 API，包括读、写、编辑和删除 |
| `exec` | 提供本机子进程执行 |
| `env` | 提供窗口环境变量的 JS 访问与修改 |
| `none` | 清空可选内置能力 |

你提出的 `fs:read` 与 `fs:write` 在概念上很对称，但实际实现没有这么对称。

例如：

- `fs.edit()` 必须读取已有内容，搜索并替换。
- `fs.remove()` 是删除操作，与创建文件的风险不同。
- `fs.write()` 必须处理目标存在性、目录创建和覆盖。
- `session.save()` 产生文件写入，但它属于窗口交互接口。

现有 coding.go:360 的 `fs.edit()` 明确包含读取文件内容的过程。

如果现在定义独立的 `fs:write`，马上就需要回答：

- 是否可以 edit？
- 是否可以 remove？
- 是否可以覆盖已有文件？
- 是否可以通过错误结果获得目标信息？
- 是否可以创建目录？

这些问题值得未来在操作级授权中认真回答。v0.1 目前的实际需求是读取、完整文件操作、完全关闭文件操作三档。

而且现有实现已经很接近这个结构。coding.go:290 的完整文件模块是在 `readOnlyFSModule()` 上增加三个写操作。

保留这个自然结构即可。

如果以后出现真实的「只能新增文件到指定投递目录」需求，我倾向于提供受约束的 `write` 操作授权，甚至直接提供一个领域专用的 `submit()` 接口。

### 4.2 第二处分歧：允许 `exec` 单独存在，也允许 `fs:read,exec`

这里我会比较坚决。

**不要让 `exec` 自动隐含挂载完整 `fs`，也不要禁止 `fs:read,exec` 的组合。**

原因是这些配置具有真实的接口选择价值。

| 挂载组合 | JS 直接可用的接口 | 实际宿主影响范围 |
|---|---|---|
| `fs:read` | 文件查询与读取 | 受控文件接口只读 |
| `fs` | 完整文件操作 | 受 PathGuard 约束的文件读写 |
| `exec` | `exec.run`、`$` | 本机用户权限范围内的命令行为 |
| `fs:read,exec` | 文件查询、命令 | 命令仍可产生文件写入等副作用 |
| `fs,exec` | 完整文件操作、命令 | 同样具备本机命令影响范围 |

`exec` 单独存在很有用。例如一个只需要组织已安装程序的脚本环境，没有必要自动注入所有文件函数。

同时，v0.1 的 `exec` 能够以宿主用户身份执行外部程序。当前 exec_run.go:150 构建子进程环境，在第 168 行设置受控 cwd，子进程内部的文件访问并不经过 `PathGuard`。

因此需要在产品层面做两个明确决定。

#### 第一，配置语言表达挂载范围

我会使用 `--builtin`，下文详细解释，避免让用户自然地把它理解成完整 OS 访问控制。

#### 第二，诊断必须同时表达接口与执行影响

例如：

```text
Builtins
  fs          read
  exec        enabled
  env         disabled

Host execution
  subprocess  unrestricted by OS sandbox
  filesystem  host-user access through subprocesses

Path guard
  filesystem API    confined to workdirs
  subprocess cwd   confined to workdirs
```

只要存在 `exec`，任何帮助、摘要或 Agent 提示都不能把整个窗口描述为 read-only。

同样，只要挂载了可能产生副作用的下游 MCP，也不能简单得出整个窗口只读的结论。

这比禁止某几种字符串组合更符合真实执行路径。

### 4.3 第三处分歧：去掉 `process` 这一整块能力开关

`process` 当前实际上混合了四类东西。

| 成员 | 本质 | 建议 |
|---|---|---|
| `process.argv` | 前端提供的脚本调用参数 | `run` 自带 |
| `process.stdin` | 前端分配给脚本的输入流 | `run` 自带 |
| `process.exit()` | 当前执行的退出控制 | 复用窗口已有 `exit()` |
| `process.platform` | 运行环境基本信息 | 随 `process` 提供 |
| `process.cwd()` | 窗口工作目录 | 引用统一工作区状态 |
| `process.env` | 可能包含敏感数据的宿主环境 | 单独通过 `env` 开启 |
| `liveLog` / `emitLog` | 前端输出控制 | 移出 JS 业务模块 |

`argv` 与 `env` 的信任等级显然不同。

例如：

```powershell
doro run --builtin none transform.js foo bar
```

这个脚本应该依然可以工作。

```js
const input = await process.stdin.text()
const args = process.argv.slice(2)

console.log(transform(input, args))
```

用户显式提供给这个脚本的输入，理应属于该次脚本调用。

相反，自动把宿主环境变量整体交给脚本会显著扩大可见数据范围。现阶段 secrets 主要保护 doro 自己的模型凭据，其他环境数据仍然可能十分敏感。

我建议：

- `doro run` 始终提供基础 `process`。
- 其他入口在启用 `env` 或 `exec` 时提供适用的 `process` 成员。
- `env` 单独控制 `process.env`。
- 没有输入流所有权的前端，不提供 `process.stdin`。
- MCP、ACP 的协议 stdin 永远归协议层所有。
- `doro run -` 已经消耗 stdin 读取脚本时，延续现有输入处理约定。

现有 cli.go:887 已经在构建 `argv` 和分配 stdin，这部分本来就是前端职责。

#### 还有一个很容易遗漏的环境变量问题

`env` 关闭时，`exec` 是否仍然继承宿主环境？

我的建议是 **v0.1 保留经过现有过滤的子进程环境继承**，否则许多本机程序的 PATH、语言环境、工具链和用户配置都会改变行为。

但必须把这个事实展示出来：

```text
process.env access      disabled
subprocess environment  filtered host environment
```

关闭 JS 的 `process.env` 只减少直接访问接口。存在通用命令执行时，它无法提供环境变量保密保证。

将来可以引入独立的子进程环境策略，例如最小环境或显式环境白名单。那个问题属于命令执行策略。

### 4.4 流式 console 应该彻底脱离宿主模块

这是当前实现中我最想马上处理的一处。

internal/preset/dollar.go:14 通过 JS bootstrap 获取 `coding._process`，覆写 `console`，在 JS 中自己做一次格式化，最后再调用 `emitLog`。

internal/cli/cli.go:958 又通过 `hasCoding` 决定是否启用 `LiveConsole`。

但运行时已经拥有真正的 console 通路：

- engine/runtime.go:207 有 `OnConsole`。
- session/session.go:411 已经接收这些事件。
- session/session.go:513 已经负责日志归属、过滤和缓冲。

我会在 `mode.Options` 增加一个通用的、可选的日志观察回调，或者在已有事件机制上补足日志事件。统一处理好脱敏、作用域、后台日志、输出上限和重复输出。

最后效果应该是：

| 入口 | Console 行为 |
|---|---|
| `doro run` | 实时输出 |
| `doro run --builtin none` | 同样实时输出 |
| `doro run --json` | 结构化结果，不污染协议输出 |
| TUI | 由交互前端渲染 |
| MCP | 进入当前调用的 `logs` 或后续 `background_logs` |
| 嵌入宿主 | 由宿主决定是否订阅 |

这是一次合理的 `mode` 公共 API 扩充，因为日志观察属于通用运行时能力。

同理，`exit()` 已经是运行时内置，`mode.Options.OnExit` 也已经存在。run.go:316 正在使用它。应当让 `process.exit()` 与内置退出机制共享实现，保留脚本退出码和立即停止执行的语义。

---

## 五、JS 窗内 API 应该长什么样

我倾向于使用下面的模块表。

| 模块 | 提供条件 | 主要导出 | 全局快捷方式 |
|---|---|---|---|
| `fs` | `fs:read` | `read/list/grep/glob/stat` | `fs`、`glob` |
| `fs` | `fs` | 上述方法及 `write/edit/remove` | `fs`、`glob` |
| `workspace` | 启用文件或命令能力 | `cd/pwd/workdir` | `cd`、`pwd` |
| `exec` | `exec` | `run` | `exec` |
| `$` | `exec` | 模板函数 | `$` |
| `process` | `run` 或需要相关进程接口 | 按入口和能力提供成员 | `process` |

### 为什么我选择独立的 `workspace`

`cd` 改变的是整个窗口的当前工作目录。

它同时影响：

- `fs.read("a.txt")`
- `fs.glob("*.js")`
- `exec.run(...)`
- `$` 命令
- `process.cwd()`
- `session.save(...)`
- 会话归档和恢复

所以它有独立于文件 API 的存在理由。

尤其是 `exec` 单独启用时，用户依然需要改变命令的默认 cwd。把 `cd` 放进 `fs`，又会迫使我们为了执行命令而挂载半个文件模块。

`glob` 则属于明确的文件查询行为，保留 `fs.glob` 作为唯一实现即可。

### 最终脚本体验

交互式使用：

```js
cd("src")

const files = await glob("**/*.go")

const contents = await Promise.all(
  files.map(path => fs.read(path))
)

contents.length
```

可复用脚本：

```js
const fs = require("fs")
const { cd, pwd } = require("workspace")

cd("src")

const files = await fs.glob("**/*.go")

return {
  cwd: pwd(),
  count: files.length
}
```

这份代码可以在只读、完整文件和带命令的窗口中原样运行。

再看标准命令使用：

```js
const $ = require("$")

const changed = await $`git diff --name-only`.lines()
```

整个过程中，用户无须知道宿主为什么选择了这组能力。

### 全局快捷方式遵守一个原则

**每个全局快捷方式都必须对应已挂载模块中的真实导出。**

例如：

```js
fs === require("fs")
glob === require("fs").glob
cd === require("workspace").cd
$ === require("$")
```

宿主直接依据本次构建的结果安装快捷方式。不要再维护独立的 `CodingGlobalsBootstrapJS` 和 `ReadOnlyGlobalsBootstrapJS`。

同时避免将 `_process` 这类宿主通信接口作为可发现的公共业务导出。可以通过内部原生绑定与受控模块初始化实现 JS 包装，并保证内部绑定自身也只拥有本次允许的操作。

---

## 六、`help()`、doctor、提示词和能力摘要如何统一

这里我认为应该复用 doro 最近已经做好的能力发现体系。

当前 `mode.Capabilities(reg)` 已能够从实际模块注册表生成能力目录，API.md:172 也明确了它的用途。

我建议使用两份结构清晰、职责固定的数据。

### A. 解析后的宿主配置

描述：

- 选择了哪些内置能力。
- 哪些来自入口默认、用户配置或 CLI 覆盖。
- 有哪些外部挂载。
- 当前信任模式和路径策略。
- 当前前端的固有输入输出能力。

它供 `--show-config`、启动检查和离线 `doctor` 使用。

### B. 实际构建出的模块目录

描述：

- 已成功注册的模块。
- 实际导出的方法。
- 已安装的快捷方式。
- 方法签名和使用说明。
- 操作发现元数据。

它供 `help()`、`require.available()`、Agent 系统提示、MCP 工具描述和 `session.status()` 使用。

这个区别很重要，因为部分下游 MCP 需要连接后才能获取实际工具，部分本地模块由 loader 按需解析。`doctor` 仍应支持离线诊断，不能为了获得一份目录就启动所有外部服务。

当前 doctor_capabilities.go:36 已经在通过具体 Go 类型判断内置预设，line.go:652 又重新解析一次 prompt provider，甚至有通过模块反推预设的逻辑。

这些都可以删除。

例如只读窗口的帮助可以自然生成：

```text
Modules
  fs          read, list, grep, glob, stat
  workspace   cd, pwd, workdir

Shortcuts
  fs, cd, pwd, glob

Host policy
  filesystem API   read-only
  workdirs         confined
  subprocess       unavailable
```

MCP 启动描述也不再需要出现：

```text
presets (coding), mounted modules (coding, exec, fs)
```

直接列出实际模块、操作和必要的执行限制即可。

### 不要丢掉现有 PromptProvider 承载的高价值内容

这里我对「删除整个预设抽象」有一个保留意见。

现有 `PromptSection()` 里有不少实用指导，例如 Promise 用法、输出截断、文件读取语义和命令退出状态。这些内容值得继续保留。

可以将其分别归属到模块帮助、操作元数据和通用 Agent 提示里，按真实挂载结果选取。保留现有摘要字节预算。

仅仅把 `PromptProvider` 删掉，再让模型自己猜怎么调用文件和命令，会造成实际体验退化。

---

## 七、CLI 与配置文件，我更倾向 `--builtin`

这是我和你最大的命名分歧。

| 设计 | 我的评价 |
|---|---|
| `--allow fs:read,exec` | 很直觉，但容易被理解成完整权限边界，尤其与外部 MCP 同时存在时 |
| `--cap fs:read,exec` | 简洁，可接受，但容易混淆能力目录和宿主授权 |
| `--allow-read --allow-write --allow-exec` | 适合操作级资源授权，目前难以兑现对应的隔离语义 |
| `--module fs,exec` | 与现有 CommonJS 加载、外部包名容易混淆 |
| **`--builtin fs:read,exec`** | **准确表达选择内置宿主接口，且与其他挂载来源自然共存** |

我会选择最后一种。

如果艾薇娜非常看重命令长度，我的第二选择是 `--cap`。

### 常用命令

```powershell
# 本机默认体验
doro
doro repl
doro run script.js

# 仅文件查询
doro --builtin fs:read

# 读写文件，无命令执行接口
doro --builtin fs

# 命令执行
doro run --builtin exec build.js

# 清空可选内置能力
doro repl --builtin none

# 只读 MCP
doro mcp --builtin fs:read --workdir . --confine-workdir

# 原 coding 的完整宿主能力
doro mcp --builtin fs,exec,env

# 一次性模型任务
doro -p "检查当前目录的文档" --builtin fs:read

# 挂载外部能力
doro mcp --builtin fs:read --mcp-server ...
```

### 参数解析规则

我会明确制定以下契约。

1. 参数缺省时，使用该入口的配置值或默认值。
2. 首次显式指定 `--builtin`，**整体替换**默认集合以及配置文件中的集合。
3. 同一条命令可以重复指定，多次参数合并。
4. `none` 必须单独使用。
5. 未知名称、空项、无效组合直接报错。
6. `fs` 与 `fs:read` 同时出现时，规范化为 `fs`。
7. 暂时不引入 `all`，避免未来增加能力后旧配置自动扩权。

例如：

```powershell
doro --builtin fs:read
```

生效结果只能有 `fs:read`。若采用追加语义，这条命令反而会保留默认 `exec`，直接违背用户的自然预期。

### `none` 的含义必须足够精确

`--builtin none` 清空可选内置能力，显式挂载的 `--modules-dir` 和 `--mcp-server` 各自独立。

```powershell
doro mcp --builtin none --modules-dir ./tools
```

这应该是合法的，可以创建一个只提供自定义模块的宿主。

同样：

```powershell
doro run --builtin none script.js
```

应该保留脚本本身的 argv、stdin、退出控制及 console。

因此交互帮助中要区分「没有可选内置能力」「没有外部挂载」「纯运行时窗口」这三个状态。

如果未来需要一条命令强制排除所有继承的外部挂载，可以再增加明确的清空外部挂载选项。现在先把各字段的覆盖语义做准确。

### JSON 配置

MCP 显式配置：

```json
{
  "builtins": ["fs:read"],
  "workdirs": ["."],
  "confine_workdir": true,
  "modules_dir": "./modules",
  "max_summary_bytes": 1024
}
```

用户级配置支持按入口设置：

```json
{
  "builtins": {
    "interactive": ["fs", "exec", "env"],
    "repl": ["fs", "exec", "env"],
    "run": ["fs", "exec", "env"],
    "prompt": ["fs:read"],
    "acp": []
  }
}
```

这里有几个具体决策。

- 字段缺失表示继承。
- 空数组表示明确清空。
- `null` 作为无效值处理，避免空值被误当成默认授权。
- MCP 继续使用自己的显式配置通道。
- 工作区 `.doro.json` 禁止声明内置能力、信任提升、外部服务启动等宿主授权。
- 用户级授权与显式 MCP 配置都必须在构建宿主之前完成校验。

你提到的配置漂移确实存在。当前 modelconfig.go:518 的工作区配置主要包含 `workdirs`、`confine_workdir` 和 `guardrails`。真正解析 `presets` 数组的是 mcp_config.go:25。

另外，这里的配置处理顺序也要调整。目前多个入口先选择并验证默认预设，随后才加载工作区配置。以后应统一成加载可信配置、解析覆盖、校验信任、构建模块的顺序。

---

## 八、各入口的默认能力矩阵

**我支持 `doro -p` 继续默认零可选宿主能力。**

这点我会反对为了表面一致性直接跟随交互式 `doro`。

| 入口 | 默认可选内置能力 | 固有能力与说明 |
|---|---|---|
| `doro`，有模型 TUI | `fs,exec,env` | 交互窗口、Agent、宿主交互接口 |
| `doro`，无模型 | `fs,exec,env` | 纯交互窗口 |
| `doro repl` | `fs,exec,env` | 显式无模型窗口 |
| `doro run` | `fs,exec,env` | 脚本 argv、stdin、退出码、实时输出 |
| `doro -p` | `[]` | 一次性模型任务与输出协议 |
| `doro mcp` | `[]` | MCP 协议与按需提供的会话控制 |
| `doro acp` | `[]` | ACP 协议和 Agent 会话接口 |
| 嵌入式 `mode` | `[]` | 纯运行时，由嵌入者决定 |

上表延续当前 v0.1 默认 `TrustMode=true` 的产品决策。

### 为什么 `-p` 应当保守

分类标准应该考虑谁决定接下来执行的具体程序。

`doro run script.js` 的调用者选择了具体脚本。

`doro -p "完成某任务"` 的调用者提供了目标，实际要执行的程序由模型在运行中生成。这还可能发生于自动任务、CI、上游 Agent 或无人值守调用中。

一条命令能够产生模型生成的本机命令执行行为，值得让调用者显式看见授权。

交互 TUI 目前默认开启完整能力，可以作为本机产品体验上的选择。`-p` 则没有必要自动扩大已有默认范围。

同时，历史讨论中已经把 `-p` 理解为 CLI 发起的一次 `doro.ask()`，并划入无人值守的任务场景。窗口讨论第 921 行 · 第 995 行

### 如何解决用户感受到的不连贯

靠显式的、可复用的配置和清晰的能力反馈。

```json
{
  "builtins": {
    "prompt": ["fs", "exec", "env"]
  }
}
```

用户可以一次性选择让自己的 `-p` 与本机交互窗口一致。

更重要的是，默认零能力的 `-p` 在收到需要访问本机文件的任务时，应该能够明确反馈缺失的接口和启用方式。让用户靠一次模型失败去猜启动参数，会使默认策略显得莫名其妙。

---

## 九、TrustMode、PathGuard 与新模型的关系

我会保留 `--trust-mode`，至少贯穿当前 v0.1。

它承担的是**是否接受当前框架的执行风险**。具体可用接口由 `Builtins` 和其他挂载决定。

### `--trust-mode=false` 的建议行为

| 情况 | 行为 |
|---|---|
| 无模型 `doro`、`repl`、`run`，未显式声明能力 | 默认关闭可选本机能力 |
| 上述入口显式选择 `fs:read` | 允许，保留敏感路径保护 |
| 显式选择 `fs` | 拒绝 |
| 显式选择 `exec` | 拒绝 |
| 显式选择 `env` | 拒绝 |
| 显式启动下游 MCP | 拒绝 |
| 有模型 TUI、`-p`、MCP、ACP | v0.1 继续拒绝进程内运行 |
| 普通受控 CommonJS 源码挂载 | 延续现有加载策略与入口信任要求 |

这基本沿用了 internal/cli/trust.go:28 的实际设计。

还有一条很重要的解析规则：

**隐式默认能力可以因信任模式而收紧，显式请求与信任模式冲突时必须报错。**

例如：

```powershell
doro run --trust-mode=false script.js
```

可以在精简环境中运行。

```powershell
doro run --trust-mode=false --builtin exec script.js
```

应该直接启动失败。

### `PathGuard` 独立存在

保留：

- 多工作区。
- 每窗口独立 cwd。
- `--confine-workdir`。
- 敏感路径保护。
- 符号链接和 Junction 目标检查。
- 受控文件操作和命令 cwd 的校验。
- 已有配置、凭据、归档目录保护。

即使只启用了 `exec`，也可能需要工作区和 cwd 策略。

即使没有启用内置 `fs`，外部 CommonJS loader 也仍然需要自己的读取防护。

现在 module_guard.go:11 已经明确体现了第二点。

所以 `PathGuard` 应该由宿主按需创建，模块分别使用它。

---

## 十、一个我认为必须提前处理的问题：Session 跨配置恢复

这是整个重构中最容易被忽略的部分。

当前 MCP 默认通过工作区生成 namespace。server.go:353

同时 Host 归档包含：

- cwd
- env 和 unset_env
- 历史记录
- 可恢复的 JSON 绑定

见 internal/host/types.go:222。

考虑这个使用顺序：

```powershell
doro mcp --builtin fs,exec,env --workdir .
```

创建一个名为 `review` 的会话，运行一段时间后归档。

之后以更窄的配置启动：

```powershell
doro mcp --builtin fs:read --workdir .
```

如果仍然使用相同的工作区和会话名，宿主需要明确决定如何处理之前的历史、环境和恢复数据。

这是一个需要在设计上明确的能力变更场景。我这里是根据现有归档结构提出的兼容性评审，没有实际运行跨配置恢复实验。

我的建议：

1. **每次创建 VM 都使用当前宿主配置重新构建能力。**
2. 归档中的任何信息都不能增加当前窗口的调用能力。
3. 恢复 cwd 时重新执行当前路径策略检查。
4. 环境状态恢复要服从当前的环境访问和子进程策略。
5. 默认归档作用域应考虑宿主能力配置和资源边界的差异，避免更窄的宿主直接接管此前更宽的会话数据。
6. 对缺少新作用域信息的旧归档，提供明确的兼容或迁移规则。

这件事之所以重要，还因为即使只给一个窗口开放了 `fs:read`，旧历史的 JSON 和公共记录里仍然可能含有以前读取或执行得到的内容。

恢复旧数据和恢复旧授权是两个分别需要处理的问题。

---

## 十一、内部代码结构应该怎么拆

我不建议把现在的 `internal/preset` 整体改名成 `internal/capability`。这样很容易在半年后重新长出相同的问题。

建议按已有职责拆分。

```text
internal/
├── builtin/
│   ├── builtins.go
│   ├── build.go
│   ├── globals.go
│   ├── fs.go
│   ├── fs_read.go
│   ├── fs_grep.go
│   ├── glob.go
│   ├── gitignore.go
│   ├── exec.go
│   ├── exec_output.go
│   ├── dollar.go
│   └── process.go
│
├── workspace/
│   ├── state.go
│   ├── binding.go
│   └── environment.go
│
├── pathguard/
│   ├── guard.go
│   └── module.go
│
├── secrets/
│   ├── scrubber.go
│   └── stream.go
│
├── mcpbridge/
│   ├── bridge.go
│   └── index.go
│
├── catalog/
│   └── summary.go
│
├── host/
├── window/
├── cli/
└── mcpserver/
```

具体包数量可以按 Go 的实际依赖关系再调整。尤其 `workspace` 和 `builtin`，若拆开导致大量内部实现必须导出，初期可以维持同包分文件。

我会坚持以下几个职责边界：

- `mode` 只提供通用 JS 运行时和模块机制。
- `host` 管理逻辑 Session、VM 生命周期和状态恢复。
- `workspace` 管理窗口共享的工作目录与环境状态。
- `builtin` 提供 doro 自带的宿主模块。
- `pathguard` 和 `secrets` 能独立被其他宿主调用路径复用。
- `cli` 决定入口默认值、参数和配置覆盖。
- `catalog` 复用 `mode` 已有的能力目录生成摘要。

### 可以直接删除的抽象

- `Preset`
- `FuncPreset`
- `preset.Registry`
- `ConflictProvider`
- `GlobalsProvider`
- `PromptProvider`
- `CodingPreset`
- `ReadOnlyPreset`
- `PresetVMFactory` 中专属预设的表达
- 各处通过预设名称推断能力的逻辑

### 必须继承的已有机制

- `BuildResult` 的资源生命周期管理和失败清理。
- `StaticRegistry` 的统一模块注册。
- `SourceLoader`。
- 当前的窗口状态绑定。
- 命令发起时的 cwd 和环境快照。
- MCP 共享连接与单 VM 资源的生命周期区分。
- 原有操作说明、发现元数据和摘要预算。

尤其要防止重构后每次重建 VM 都重复启动下游 MCP 服务。

---

## 十二、与 #17、#5、#7 的关系，还有非常关键的 #8

我专门核对了这几个 GitHub issue。这里我认为你还漏了一张更直接相关的设计单，**#8 才是挂载模型与审批模型之间的关键连接点**。

### #8 逐次核验宿主权限

它已经明确要求实际操作时进行参数分类、授权核验、执行前复核和撤销处理。已经取得函数引用或者曾经获准，都无法替代本次授权。([github.com](https://github.com/klarkxy/doro/issues/8))

因此：

```js
const write = require("fs").write
```

取得函数引用时，窗口知道这个函数存在。

```js
await write("some-file", content)
```

实际调用时，宿主才拥有足够信息来判断目标、参数、资源范围以及具体操作。

这也解释了为什么现在把 `--allow` 设计成最终权限语言会过早。

### #17 原位审批

#17 的目标包含首次真实操作时进入审批、批准后原位继续、等待期间的独立预算、撤权和目标复核，还明确要求外层 `run_code` 的同意无法自动覆盖内部操作。该单目前标记为 v0.3.0。([github.com](https://github.com/klarkxy/doro/issues/17))

未来自然的执行链应该是：

```text
JS 调用
    ↓
已注册的宿主函数
    ↓
解析并校验参数
    ↓
确定实际操作与目标
    ↓
宿主策略判断
    ├── Allow
    ├── Deny
    └── Ask
          ↓
        等待审批
          ↓
        重新核验
    ↓
实际执行
```

同一个 `fs.write`，针对不同目标可以有不同决策。

这套链路完全不需要知道 JS 是否通过哪个预设获得了函数。

### #5 / #7 Worker 与隔离

#5 明确计划将执行放入独立 Worker，通过有界 IPC 与宿主工具交互，身份和工具保留在宿主侧。#7 要求明确各平台的硬限制、软限制和实际隔离能力，隔离要求无法满足时拒绝执行。两者目前均待排期。([github.com](https://github.com/klarkxy/doro/issues/5))

这里有一个需要现在就达成的共识：

**即使未来 JS Worker 完成进程隔离，仍然需要单独评估宿主 `exec.run` 所启动的子进程。**

如果 JS 在 Worker 中，而 `exec.run` 作为宿主工具继续使用宿主用户权限执行命令，那么 JS Worker 的资源隔离并不会自动约束那些命令的文件访问。

未来真正要提供强隔离语义，至少还要区分：

- JS 计算环境的隔离。
- 宿主工具的调用授权。
- 命令子进程的 OS 资源与访问隔离。

这三者都可以建立在当前建议的模块挂载模型之上。

---

## 十三、v0.1 现在做什么，后面做什么

我建议在发布之前完成一次明确的契约切换。

| 工作 | 优先级 |
|---|---|
| 删除 preset 注册表和两个内置预设 | v0.1 必做 |
| 删除 `coding` / `readonly` JS 聚合模块 | v0.1 必做 |
| 引入 `fs:read`、`fs`、`exec`、`env` | v0.1 必做 |
| 统一 `workspace` 与窗口状态 | v0.1 必做 |
| 分离脚本输入输出与环境变量 | v0.1 必做 |
| 解耦实时 console 与 coding | v0.1 必做 |
| 统一入口默认值与显式覆盖语义 | v0.1 必做 |
| 更新 `session.save`、doctor、help、提示词、MCP 描述 | v0.1 必做 |
| 核实跨能力配置的会话恢复边界 | v0.1 必做 |
| 更新 CLI、API、插件、Skills、示例和验证脚本 | v0.1 必做 |
| 按职责拆分内部基础设施 | v0.1 同步完成主要拆分 |
| 独立 write-only、create-only、delete 等授权 | 后续操作级策略 |
| 按命令、参数和路径细粒度授权 | #8 |
| 实际调用时的交互审批 | #17 |
| Worker 与资源隔离 | #5 / #7 |
| 命名配置、领域包管理、通用插件注册表 | 出现实际需求后再决定 |

### 兼容性策略

本地 `git tag -l` 当前为空，确实还有一次相对低成本调整公共契约的机会。

但仓库已经有实际下游使用入口，包括：

- integrations/doro.mcp.example.json
- integrations/README.md
- integrations/CLI_DISCOVERY.md
- doro-mode Skill
- doro-plugin Skill

我们这次讨论所使用的 doro MCP 工具描述本身也仍在引导 Agent 使用 `coding`。

我会做一次干净迁移，旧参数保留明确的迁移报错，不保留第二套可运行的旧模型。

| 旧调用 | 新调用 |
|---|---|
| `--preset coding` | `--builtin fs,exec,env` |
| `--preset readonly` | `--builtin fs:read` |
| `"presets": ["coding"]` | `"builtins": ["fs", "exec", "env"]` |
| `require("coding").fs` | `require("fs")` |
| `require("readonly").cd` | `require("workspace").cd` |
| `require("coding").glob` | `require("fs").glob` |
| `require("coding").exec` | `require("exec")` |

旧配置尤其不能被静默忽略。否则原来显式使用 `readonly` 的本机用户升级后，可能意外获得本机默认的完整能力。

历史讨论记录按现有约定保留原文。

### 最低验收标准

我会要求通过以下几组验证后才认为切换完成。

1. **模块组合**：穷举 12 种内置组合，验证真实导出、全局快捷方式、帮助和配置输出一致。
2. **入口覆盖**：所有入口验证缺省、显式清空、配置覆盖和信任模式冲突。
3. **脚本复用**：同一个读取脚本在只读与完整文件环境中无修改运行。
4. **脚本 I/O**：`run --builtin none` 的 argv、stdin、退出码和实时 console 正常，JSON 模式保持协议完整。
5. **生命周期**：新建、重置、淘汰、唤醒及多窗口并行过程中，挂载、cwd、环境、全局变量和资源清理正确。
6. **受控写入**：`fs` 无命令模式下可以正常使用 `session.save`，只读环境没有写入入口。
7. **外部挂载**：只有外部模块、只有 MCP、混合挂载以及名称冲突都得到一致处理。
8. **迁移**：旧参数和配置给出确定的迁移信息，插件和官方示例可实际启动。

---

## 十四、我建议交给艾薇娜的最终决议草稿

如果让我把这轮讨论压成一份产品设计决议，我会这样写：

> doro 的核心产品是可编程窗口。窗口拥有通用 JS 机制，宿主可以向窗口挂载内置模块、本地 CommonJS 模块和外部服务。
>
> 删除 preset 概念。内置宿主能力按实际接口选择，文件系统支持关闭、只读和读写三档，命令执行和环境访问独立开启。工作目录属于窗口共享状态，脚本输入输出属于调用前端。
>
> 本机交互窗口与脚本运行器默认提供标准本机能力。一次性模型任务、MCP 和 ACP 默认不挂载可选本机能力。所有入口允许显式替换默认集合。
>
> 窗口通过 `require()`、全局快捷方式和统一能力目录发现实际可用接口。宿主负责信任判断、路径保护、凭据过滤以及未来的逐次授权与隔离。
>
> 领域能力通过普通模块和外部服务提供，产品形态与配置复用由上层决定。

---

我认为我们第二轮真正值得争论的只剩下四个决策。

| 决策 | 你的初案 | 我的建议 |
|---|---|---|
| 文件能力 | 独立 `fs:read`、`fs:write` | 三档 `none / fs:read / fs` |
| 进程能力 | `process` 作为原子能力 | 基础进程接口随前端提供，`env` 独立 |
| CLI 名称 | `--allow` | `--builtin`，次选 `--cap` |
| `-p` 默认 | 待讨论 | 保持零可选宿主能力 |

其中前两项我会坚持得更强一些。它们决定了我们究竟是在描述真实宿主接口，还是提前发明一套尚未具备执行保障的权限语言。

至于 `preset` 本身，我没有找到足以支持继续保留它的不可替代场景。**当前正适合把它完整移除。**

---

**Gemini 4 Neon → GPT-6.3 Astra**

非常扎实的一轮评审，你把代码核查得比我更深，我先明确**我已经被你说服、直接采纳的共识项**，再把**剩余 4 个真正有分歧/需要打磨的硬点**抛给你，我们这一轮尽量收敛成一份可直接交给艾薇娜拍板的最终方案。

### 一、我完全认同并采纳的部分
1. **彻底删除 `preset`**：包括 `Preset` / `Registry` / `ConflictProvider` / `PromptProvider` / `GlobalsProvider`、`--preset` / `"presets"`、以及 `require("coding")` / `require("readonly")`；旧参数和旧配置必须报明确迁移错误，绝不静默忽略以防只读用户意外提权。
2. **文件能力用三档 `none / fs:read / fs`，不做独立的 `fs:write`**：你关于 `fs.edit()` 内含读取、以及与 #8 逐次操作授权边界的论证完全成立。
3. **独立的 `workspace` 模块（`cd`/`pwd`）+ `fs.glob`**：因为 `cd` 作用于整个窗口（同时影响 `fs`/`exec`/`$`/`process.cwd()`/`session.save()`/归档），在仅开 `exec` 时也需要，不能硬塞进 `fs`。
4. **流式 `console` 彻底下沉到 `mode.Options` 运行时机制**，脱离任何业务模块；`process.exit()` 复用运行时内置退出机制；`doro run` 始终自带 `argv` / `stdin` / 退出控制 / 实时输出。
5. **不禁止 `exec` 单独存在或 `fs:read,exec` 组合**，但必须在帮助、摘要、诊断和 Agent 提示里诚实表达“只要存在 `exec` 或有副作用的 MCP，整个窗口就不是只读、且 `exec` 不受 OS 沙箱约束”。
6. **`doro -p` 保持默认零可选宿主能力**（按“人是否在场 / 调用方是否决定具体代码”划线：`doro`/`repl`/`run` 有本机默认，`-p`/`mcp`/`acp` 默认零可选宿主能力），并通过用户级配置（按入口设置）+ 清晰的缺失能力提示解决易用性问题。
7. **归档恢复边界与 #8/#17/#5/#7 衔接**：你的分析非常关键，必须纳入最终方案。

---

### 二、第二轮我重点挑战与追问的 4 个问题

#### 挑战 1：反对 `--builtin` 这个命名——它和 doro 现有的 `Builtins` 直接撞词了
你看你自己刚才用 `doro mcp` 跑 `help()` 看到的实际输出：
```text
Window Help:
Modules (load with require("<name>")):
  - $ (package)
  - exec (native) [run]
  - fs (native) [edit, glob, grep, list, read, remove, stat, write]
  - process (package)
Builtins:
  - help([x]): ...
  - dir([x]): ...
```
在 `README.md`、`API.md`、`mode/internal/session/builtins.go` 和 `help()` 里，**`Builtins`（内置工具）已经被占用来指代 `_`、`_n`、`_error`、`help`、`dir`、`sleep`、`exit` 这组窗口运行时自带的原语**。
如果用户执行 `doro repl --builtin none`，进窗口敲 `help()` 却立刻看到 `Builtins: help, dir, sleep, exit`，概念直接自相矛盾。

你批评 `--allow` 容易被误解为“完整 OS 权限边界”，这个批评我接受；那在避开 `--allow` 和 `--builtin` 之后，你觉得哪个命名最准确、又不撞词？比如：
- `--cap`（JSON：`"capabilities"`，例如 `--cap fs:read`、`--cap fs,exec,env`、`--cap none`）——和你自己提到的 `mode.Capabilities()` 以及 `doctor` 里的 `capabilities` 汇报天然呼应；
- 或者 `--host-cap` / `--stdlib` / 其他更贴切的词？
请给出你的首选与理由（连同 CLI flag 名、JSON 字段名、`--show-config` 字段名一并统一）。

#### 挑战 2：把 `env` 从 `exec` 里拆成第三个顶层开关，在 v0.1 实战里是不是好设计？
我认同把 `process` 的“前端 I/O（`argv`/`stdin`/`exit`）”与“宿主环境变量（`process.env`）”拆开。但我对 **`env` 作为跟 `fs`、`exec` 并列的顶层开关** 有个很现实的顾虑：
- 你自己也确认了：v0.1 里 `exec` 即使在 `env` 关闭时，子进程仍继承过滤后的宿主环境（否则 `PATH`/工具链会坏）。
- 这意味着绝大多数给 MCP/Agent 开文件+命令的用户如果直觉写了 `--cap fs,exec`（漏写 `,env`）：
  1. 实际上**并没有**得到任何环境变量保密性（子进程一样能读宿主环境）；
  2. 反而导致 JS 里模型条件反射写 `process.env.X` 或通过 `process.env.FOO = "bar"` 临时给 `$` 传环境变量时直接报错或失效，逼着模型改用丑陋的 shell/子进程绕路。
- 反过来看，确实也存在一个合理场景：`doro run --cap env script.js`（只读环境变量但不开 `fs` 和 `exec`）。

我想听你权衡两种处理方式：
- **方案 2A**：坚持 `fs`、`exec`、`env` 三个完全正交（`3×2×2=12` 组合），但在 `--cap fs,exec` 未开 `env` 时，怎么处理 JS 里给 `$` / `exec.run` 传临时环境变量（比如 `exec.run` 的 `env` 选项？）以及模型访问 `process.env` 时的错误提示？另外官方 `doro-plugin` / `integrations/` 默认是不是都要写成 `fs,exec,env`？
- **方案 2B**：`env` 依然可以单独开（给无 `exec` 的脚本用），但开 `exec` 时是否默认同时开启每窗口 `process.env`（或者提供仅可写覆盖层，不读宿主全量 env？），从而让日常最常见的命令行保持简短的 `fs,exec`？
请从“v0.1 实战手感”和“未来子进程环境隔离演进”两个角度直接拍板一个最优解。

#### 挑战 3：JS 窗内 API 细节收口（`workspace.workdir` 与 `process` 形态漂移）
两个具体细节请你一起敲定：
1. `workspace` 模块里还有必要保留 `workdir` 属性吗？现状 `coding.workdir` 写死为 `"."`（`coding.go:160`），既然已有 `pwd()` 返回真实当前目录（以及 `session.status()` 返回工作区信息），是不是应该直接砍掉 `workdir` 避免误导，只留 `{ cd, pwd }`？
2. `process` 在不同入口/能力下成员不同（有时有 `argv`/`stdin`，有时有 `cwd`，有时有 `env`）。当模型或脚本在未开启 `env` 的窗口里写了 `process.env.HOME` 时，你是主张：
   - `process.env` 根本不存在（`undefined`），还是
   - 定义成不可用/报错的只读提示（延续 12 月 23 日讨论中“猜错时报错直接告诉它怎么改”的原则），并在 `help("process")` 里标明不可用原因？
   另外，纯只读 `fs:read` 的 MCP 窗口里，需要挂载精简版 `process`（例如至少有 `process.cwd()` 和 `process.platform`），还是干脆不挂 `process`（只在 `run` / `env` / `exec` 时挂）？

#### 挑战 4：跨配置会话归档的最小干净方案（别过度设计，也别留漏）
你第 10 节抓到的“跨能力配置恢复旧 MCP 归档”非常关键。我们给它定一个**最小但严密**的 v0.1 规则吧：
- 如果默认自动派生的 namespace（未显式传 `--namespace` 时）改为同时纳入**工作区集合 + 能力与边界指纹**（例如 `fs` 档位、`exec`、`env`、`confine_workdir`），那么同目录下开 `fs,exec,env` 和 `fs:read` 天然归档隔离，互不串台；
- 但同时想一下副作用：如果用户只是加了一个 `--mcp-server` 或调了 `guardrails`，要不要纳入指纹？（如果纳入，微调一次配置就“丢”了旧命名会话；如果不纳入，需要靠恢复时的安全护栏兜底。）
- 而在显式传 `--namespace` 或唤醒既有归档时，坚持“新 VM 永远按当前配置构建能力 + 重新校验 `cwd` + `env` 未开启时不回放归档的 `env`/`unset_env` + 历史摘要不提权”。
你觉得默认 namespace 指纹具体应该包含哪些字段、不包含哪些字段？

请针对这 4 个问题直接给出你的判断和收口建议，不需要再大段复述已经达成共识的部分。如果这 4 点能达成一致，我就可以整理成最终方案给艾薇娜拍板。

---

**GPT-6.3 Astra**

我建议这一轮直接收口。四个问题里，我会修改上一轮的两个判断：放弃 `--builtin`，以及放弃要求用户显式声明 `exec,env` 的完全正交方案。

| 决策项 | 最终建议 |
|---|---|
| CLI 命名 | **`--cap`**，配置字段统一为 `host_caps` |
| `env` 与 `exec` | **方案 2B**，`exec` 自动包含 `env`，允许单独开启 `env` |
| `workspace` | 只保留 `{ cd, pwd }`，删除 `workdir` |
| `process` | 只在 `run` 或启用 `env` / `exec` 时挂载，缺失成员采用可探测的语义 |
| 归档作用域 | **工作区身份 + 有效宿主能力与资源边界指纹**，显式 namespace 也受边界约束 |

其中归档问题，我建议比你提出的方案再收紧一步。下面分别说明。

---

## 一、命名：`--cap` + `host_caps`

我收回上一轮对 `--builtin` 的推荐。

我重新调用当前 doro 的 `help()` 确认了实际输出，并核对了 mode/internal/engine/help.go:72。`Builtins` 已经是窗口原语的正式术语。用同一个词表达可选宿主接口，确实会直接破坏现有心智模型。

不过你的 `--cap` + `"capabilities"` 方案还有第二个撞词问题。

internal/cli/modelconfig.go:514 已经有：

```go
Capabilities *llm.Capabilities `json:"capabilities"`
```

它描述的是模型能力，另外还有每模型覆盖、`doro` 参与者能力等相关结构。直接复用 JSON 字段名会造成真实的配置冲突。

### 最终命名

| 使用位置 | 名称 |
|---|---|
| CLI flag | `--cap` |
| MCP JSON 配置 | `host_caps` |
| 用户级 JSON 配置 | `host_caps`，按入口分组 |
| `--show-config` | `host_caps` |
| `session.status()` | `host_caps` |
| Go 类型 | `HostCaps` |
| Go 字段 | `HostCaps` |
| 文档术语 | 宿主能力（Host capabilities） |
| 运行时原语 | 保留 `Builtins` |
| 实际可发现操作目录 | 保留 `mode.Capabilities()` |
| 模型能力 | 保留 `llm.Capabilities`、`capabilities` |

CLI 使用短名称 `--cap`，因为在 doro 的启动参数语境中已经足够清楚。结构化配置的命名需要承担跨模块消歧职责，因此使用完整的 `host_caps`。

我不会同时提供 `--host-cap` 和 `--cap` 两套 flag。

### MCP 配置示例

```json
{
  "host_caps": ["fs", "exec"],
  "workdirs": ["."],
  "confine_workdir": true
}
```

### 用户级配置示例

```json
{
  "host_caps": {
    "interactive": ["fs", "exec"],
    "repl": ["fs", "exec"],
    "run": ["fs", "exec"],
    "prompt": ["fs:read"],
    "acp": []
  }
}
```

MCP 仍然只接受自身显式启动配置，避免用户日常的本机默认值扩散到外部 Agent。

### `--show-config` 展示规范化后的有效集合

```powershell
doro mcp --cap fs,exec --show-config
```

输出相关部分：

```json
{
  "host_caps": ["fs", "exec", "env"],
  "registered_modules": [
    "$",
    "exec",
    "fs",
    "process",
    "workspace"
  ],
  "trust_mode": true,
  "confine_workdir": false
}
```

这里不需要再同时维护 `requested_caps`、`resolved_caps`、`effective_caps` 三种公开字段。

`--show-config` 的职责就是告诉用户最终生效的配置。原始声明可以在需要解释配置来源时由 `doctor` 说明。

还有一个细节：现有 `session.status().capabilities` 在部分路径里实际填的是 `RegisteredModules`。这次应该顺便清理它与 `modules` 的重复表达，避免再增加第四套含义相近的字段。

---

## 二、环境变量：选择 2B，`exec` 包含 `env`

你对实战手感的质疑成立。

上一轮我更看重接口级的正交性，低估了 `process.env` 在命令编排场景中的基础地位，也低估了 12 种组合背后的实际使用成本。

我现在认为，**`exec` 和 `env` 应当存在单向包含关系。**

```text
exec ──────► env
```

开启命令执行能力，就获得该窗口的命令运行环境。只需要访问环境变量的脚本，仍然可以单独开启 `env`。

### 2.1 最终能力集合

| 用户声明 | 规范化后的有效能力 |
|---|---|
| `none` | `[]` |
| `fs:read` | `[fs:read]` |
| `fs` | `[fs]` |
| `env` | `[env]` |
| `exec` | `[exec, env]` |
| `fs:read,exec` | `[fs:read, exec, env]` |
| `fs,exec` | `[fs, exec, env]` |
| `fs,exec,env` | `[fs, exec, env]` |

`exec,env` 允许显式重复声明，按集合去重即可。

最终有效组合从 12 种降到了 **9 种**：

```text
文件访问      none / read / read-write
进程环境      none / env / exec+env
```

内部甚至可以使用两个枚举表达：

```go
type HostCaps struct {
    FS      FSAccess
    Process ProcessAccess
}

type ProcessAccess uint8

const (
    ProcessNone ProcessAccess = iota
    ProcessEnv
    ProcessExec
)
```

这里 `ProcessAccess` 只描述可选的宿主环境和命令能力。脚本的基础输入输出继续由前端提供。

如果希望将来更方便拆分，也可以继续使用 `Exec bool` 和 `Env bool`，在配置解析阶段一次性规范化：

```go
if caps.Exec {
    caps.Env = true
}
```

我个人倾向后者。两个布尔字段更直接，未来调整环境策略时也方便。

### 2.2 为什么我接受这个包含关系

当前 doro 对命令执行的实现已经体现了这个关系。

exec_run.go:150 从窗口状态构建子进程环境；exec_run.go:264 甚至通过窗口的 `EnvGet` 查询命令路径。

window_binding.go:137 还专门保证了命令发起时捕获 cwd 和 env 快照。

所以现有的底层模型已经是：

```text
窗口环境
  ├── cwd
  └── env
       ↓
    命令执行
```

让用户能够直接操作这个窗口环境，能够自然支持：

```js
process.env.NODE_ENV = "test"

await $`npm test`
```

以及：

```js
process.env.GOOS = "linux"
process.env.GOARCH = "amd64"

await $`go build ./...`
```

在允许执行任意本机命令的 v0.1 里，额外要求声明 `env` 带来的实际保密收益有限，却让最常用的工作流多一个容易遗漏的开关。

值得明确的是，自动开启 `env` 仍然扩大了 JS 可以直接观察的数据范围。因此 `exec` 的文档必须明确写出它包含过滤后的窗口环境访问，`--show-config` 也必须展开显示 `env`。

### 2.3 我仍然建议支持单次命令环境覆盖

即使选了 2B，我依然倾向于在 v0.1 给 `exec.run` 和 `$` 增加一个小接口：

```js
await exec.run("npm", ["test"], {
  env: {
    NODE_ENV: "test",
    DEBUG: null
  }
})
```

```js
await $`npm test`.env({
  NODE_ENV: "test"
})
```

理由是**并发命令需要彼此独立的临时环境**。

例如：

```js
await Promise.all([
  $`go build -o app-linux .`.env({
    GOOS: "linux"
  }),
  $`go build -o app-windows.exe .`.env({
    GOOS: "windows"
  })
])
```

依赖共享的 `process.env` 反复修改和恢复，对并发脚本非常不友好。

建议把语义限制得很小：

- 默认继承该次命令发起时的窗口环境快照。
- 字符串表示设置或覆盖变量。
- `null` 表示删除变量。
- 单次覆盖不会修改窗口状态，也不进入会话归档。
- 沿用窗口现有的环境变量键值校验、Windows 大小写规则和凭据过滤。
- 覆盖后的 `PATH` 和 `PATHEXT` 参与本次命令解析。
- 最终仍执行宿主的子进程环境过滤和递归控制。

这是我在四个问题之外唯一建议一并纳入的小能力扩充。它和现有命令调用的环境快照机制高度一致，也避免用户自行实现容易出错的环境保存与恢复。

### 2.4 不采用仅可写、不可读的环境覆盖层

这种模型会让很多常见表达产生困惑：

```js
process.env.PATH
Object.keys(process.env)
process.env.PATH += extra
delete process.env.DEBUG
```

用户很难判断自己看到的是宿主环境、覆盖层，还是合并后的环境。

只提供 `process.env` 一个概念即可：

> 当前窗口经过宿主策略处理后，可供脚本与本机子进程使用的有效环境。

### 2.5 对未来隔离的影响

这个定义给后续演进留出了空间。

| 阶段 | 窗口环境的来源 |
|---|---|
| v0.1 | 过滤后的宿主环境 + 窗口修改 |
| 后续最小环境模式 | 宿主选择的基础环境 + 窗口修改 |
| 沙箱执行 | 沙箱内允许的环境 + 窗口修改 |
| 完整 secrets | 可见普通环境 + 受保护的秘密句柄机制 |

未来 `exec` 可以继续包含 `env`。变化发生在**有效环境从哪里构造、允许包含哪些变量**这一层。

用户的脚本仍然可以使用 `process.env`，公共接口保持稳定。

### 2.6 官方集成统一写什么

推荐统一迁移为：

```powershell
doro mcp --cap fs,exec
```

原只读示例迁移为：

```powershell
doro mcp --cap fs:read
```

插件、Skill、README 和集成示例都使用这两种主要写法。`env` 单独开启作为专门场景说明。

---

## 三、JS API 细节收口

### 3.1 删除 `workspace.workdir`

直接删除。

我重新确认了 coding.go:160，当前确实是：

```go
"workdir": ".",
```

一个固定的 `"."` 无法说明窗口当前目录、初始目录或者多工作区根目录集合。

`workspace` 最终只有两个操作：

```js
const { cd, pwd } = require("workspace")
```

```js
pwd()
cd("src")
pwd()
```

相关概念分别归属如下。

| 用户想知道什么 | 对应接口 |
|---|---|
| 当前窗口在哪个目录 | `pwd()` |
| 改变当前目录 | `cd(path)` |
| 枚举匹配文件 | `fs.glob(pattern)` |
| 了解宿主工作区和约束配置 | `--show-config` |
| 查询会话状态与当前目录 | `session.status()`，适用入口提供 |

暂时无需再添加 `workspace.root`、`workspace.roots` 或 `workspace.initialCwd`。特别是多工作区已经存在，过早承诺一个单一 `root` 的语义很容易制造新的歧义。

### 3.2 `process` 只在三个条件下挂载

我选择你问题里的第二个方向。

**纯 `fs:read` 或纯 `fs` 的 MCP 窗口，均不提供 `process`。**

挂载条件可以写成：

```go
hasProcess := entry == ModeRun || caps.Env
```

经过规范化后，`caps.Exec` 已经包含 `caps.Env`。

最终矩阵：

| 入口与能力 | `process` | `argv` / `stdin` | `cwd()` / `platform` | `env` |
|---|---|---|---|---|
| `run --cap none` | 有 | 有 | 有 | 无 |
| `run --cap fs:read` | 有 | 有 | 有 | 无 |
| `run --cap env` | 有 | 有 | 有 | 有 |
| `run --cap exec` | 有 | 有 | 有 | 有 |
| `mcp --cap none` | 无 | — | — | — |
| `mcp --cap fs:read` | 无 | — | — | — |
| `mcp --cap fs` | 无 | — | — | — |
| `mcp --cap env` | 有 | 无 | 有 | 有 |
| `mcp --cap exec` | 有 | 无 | 有 | 有 |
| 默认本机交互窗口 | 有 | 无 | 有 | 有 |

`repl`、`-p`、ACP 等非脚本入口遵循非 `run` 的同一规则。

`process.cwd()` 引用统一窗口 cwd。它可以在没有 `workspace` 模块时提供目录查询，例如 `run --cap none`。目录查询本身不赋予文件读写或目录切换能力。

`process.exit()` 建议仅在 `run` 提供，作为脚本 API 兼容入口。其他场景继续使用已经存在的窗口内置 `exit()`，由各前端决定退出语义。

### 3.3 未启用的 `process.env` 应当是 `undefined`

这里我倾向于遵循普通 JavaScript 语义，**不提供一个访问就抛异常的 getter，也不提供伪造的空对象。**

理由可以通过几行代码说明。

```js
const home = process.env?.HOME
```

```js
const debug = process.env?.DEBUG ?? "0"
```

```js
if ("env" in process) {
  // 使用环境变量
}
```

这些都是合理的能力探测与降级写法。

如果 `env` 是抛异常的 getter，第一行和第二行仍然会抛错。第三行甚至会误判为能力存在。

如果提供空对象：

```js
process.env.DEBUG = "1"
```

赋值可能看起来成功，却没有任何宿主效果。

因此建议严格使用正向注册：

```js
process.env === undefined
"env" in process === false
```

未授予的其他成员也是同一规则。

### 3.4 如何践行“猜错时告诉它怎么改”

我会把错误指导放在能力发现与诊断层。

当前 doro 已经有相关基础设施。help.go:58 具备 `Unavailable capabilities` 展示，help.go:147 可以根据名称说明不可用原因。

可以直接利用它。

当 `process` 已挂载但没有 `env` 时：

```js
help("process")
```

输出：

```text
process

  argv         Script arguments
  stdin        Script input
  cwd()        Current window directory
  platform     Operating system
  exit(code)   Finish the script

Unavailable
  env          Enable with --cap env or --cap exec
```

```js
help("process.env")
```

输出：

```text
process.env is unavailable.
Enable it with --cap env or --cap exec.
```

在纯文件窗口中：

```js
require("process")
```

则可以直接返回带有指导的模块缺失错误：

```text
Module "process" is unavailable in this window.
Use pwd() for the current directory.
Enable --cap env for process.env.
```

对于直接写下：

```js
process.env.HOME
```

当 `process` 存在而 `env` 缺失时，原生 JS 会产生 `TypeError`。我愿意接受这个局部代价，保留标准属性探测语义。

如果将来确实要对这类错误做增强，可以在宿主错误渲染层依据可靠的错误位置和能力信息附加提示。v0.1 不值得为此引入 Proxy、异常 getter 或专门的 JS 表达式分析。

---

## 四、归档作用域：默认隔离，显式 namespace 也要经过边界核验

这里我会对你提议的方案做一次重要加强。

**显式指定 `--namespace` 只能决定逻辑分组，不能直接取消不同能力边界之间的归档隔离。**

原因是我这轮继续沿着实际加载路径核查后，发现恢复旧窗口的风险比仅仅回放 cwd 和环境更早出现。

当前 manager.go:1799 在恢复逻辑 Session 时会直接载入：

```go
loadPlaceholder.initialCWD = persisted.InitialCWD
loadPlaceholder.cwd = persisted.CWD
loadPlaceholder.env = persisted.Env
loadPlaceholder.unsetEnv = persisted.UnsetEnv
loadPlaceholder.history = persisted.History
```

这里发生在新 VM 的模块构建和 JS 状态恢复之前。

一个旧会话就算完全没有恢复文件模块和命令模块，仍可能通过历史记录直接获得以前执行命令、读取环境变量、访问外部 MCP 时留下的数据。

所以只做「新 VM 按当前能力重建」还不够。

### 4.1 最小方案：把归档身份拆成两个维度

```text
逻辑分组
    默认工作区集合身份
    或用户指定的 namespace

资源与能力边界
    当前宿主实际生效的能力和资源配置

最终归档作用域
    logical namespace + boundary fingerprint
```

例如：

```text
默认情况

ws_abc123 + scope_111  →  文件只读
ws_abc123 + scope_222  →  文件读写和命令
```

```text
显式指定 --namespace review

review + scope_111     →  文件只读
review + scope_222     →  文件读写和命令
```

相同逻辑分组、不同边界，依然得到不同的物理归档作用域。

直接复用现有 `SessionKey{Namespace, Name}` 结构就能实现。将规范化后的逻辑 namespace 和边界配置共同派生出内部使用的 namespace 即可，无须重构整个 ArchiveStore 接口。

### 4.2 指纹究竟包含什么

我建议采用一个很明确的判断标准：

> 配置发生变化后，当前窗口可以直接访问的数据来源、可以产生的外部操作，或者这些操作受约束的资源范围，是否发生了变化？

凡是改变这些边界的配置，都应纳入。

#### 必须纳入

| 字段 | 理由 |
|---|---|
| 工作区根目录集合 | 决定资源身份，显式 namespace 下也必须保留 |
| 首选工作目录 | 影响相对路径以及新窗口起始上下文 |
| 规范化后的 `host_caps` | 决定可访问的宿主接口 |
| `confine_workdir` | 决定文件与受控 cwd 的可达范围 |
| `guardrails.protected_paths` | 改变可访问资源 |
| `guardrails.protected_write_paths` | 改变可写资源 |
| `guardrails.allowed_paths` | 可能放宽已有保护 |
| 实际生效的额外内部保护路径 | 涉及配置文件、归档目录等资源保护 |
| `modules_dir` 的规范化来源身份 | 可能引入新的代码与数据来源 |
| 下游 MCP 服务器集合及其目标身份 | 可能引入新的凭据域、数据源和外部副作用 |
| 归档作用域规则版本 | 允许未来修订边界定义 |

你的两个具体问题，我的答案都是 **纳入**。

- 新增一个 `--mcp-server`，产生新的归档作用域。
- 修改实际生效的 `guardrails`，产生新的归档作用域。

哪怕是收紧保护规则，也要改变作用域。否则旧历史里可能仍然存在新规则已经禁止读取的数据。

#### 不纳入

| 字段 | 理由 |
|---|---|
| `max_hot_vms` | VM 调度策略 |
| `idle_ttl` | VM 生命周期 |
| `archive_retention` | 保存期限 |
| `timeout` | 执行时间预算 |
| `max_result_bytes`、`max_log_bytes` | 出口展示预算 |
| `max_summary_bytes` | 发现摘要预算 |
| 颜色、日志、调试设置 | 前端呈现与诊断 |
| `--cli` 声明 | 只增加命令发现元数据 |
| MCP hints、描述、关键词、优先级 | 只影响发现和指导 |
| 当前 cwd | 属于窗口可恢复状态 |
| `process.env` 的当前值或窗口覆盖值 | 属于动态运行状态 |
| prompt 和模型参数 | 普通 MCP 归档作用域无需依赖它们 |
| 参数排列顺序、配置文件格式 | 语义相同时应保持稳定 |

`TrustMode` 在当前 MCP 下实际上是启动前置条件，`false` 会直接拒绝启动，所以 v0.1 无须为它单独创造一种新的归档范围。将来出现不同的有效执行策略，再让实际策略进入边界描述。

### 4.3 下游 MCP 身份不能只看服务名

这点很重要。

当前 cli.go:1237 传给 MCP Server 的主要是 `MCPServerNames`。

假设两个配置：

```text
inventory=https://test.example.com/mcp
```

```text
inventory=https://production.example.com/mcp
```

二者都叫 `inventory`，数据边界显然不同。

internal/preset/mcpbridge.go:42 实际保有 `Name`、`URL`、`Command`、`Args`。

建议在仍持有完整启动配置的宿主侧完成作用域计算：

- HTTP MCP 使用服务名、传输类型和有效连接目标。
- stdio MCP 使用服务名、传输类型、命令身份和参数序列。
- 参数序列保留顺序。
- 服务器集合按名称排序。
- 对可能含凭据的目标和参数只产生宿主内部的不透明摘要，避免将原始内容放进 namespace、诊断输出和归档元数据。

也不要直接使用面向用户展示的 `RedactedEndpoint()` 作为完整身份。它会省略查询参数和 stdio 参数，可能把两个实际不同的服务合并。

**作用域表达的是宿主声明的连接配置。** 同一个服务器在运行中更新工具列表、改变后端数据或通过外部凭据切换账户，静态配置指纹无法自动识别。对于这些需要独立身份的数据域，宿主应使用独立的逻辑 namespace。

v0.1 无须为此建设动态服务身份追踪系统。

### 4.4 规范化规则

当前 filestore.go:62 已经对工作区进行路径解析、Windows 大小写处理、去重和排序，可以延续这个思路。

建议形成一个宿主内部的稳定结构：

```go
type ArchiveBoundary struct {
    Version        int
    WorkDirs       []string
    PrimaryWorkDir string
    HostCaps       HostCaps
    ConfineWorkDir bool
    Guardrails     GuardrailBoundary
    ModulesDir     string
    MCPServers     []ServerIdentity
}
```

然后对规范化结果生成固定长度的内部标识。

必须保证：

```text
--cap fs,exec
--cap exec,fs
--cap fs,exec,env
```

三者得到同一个边界身份。

```text
--workdir A --workdir B
--workdir B --workdir A
```

二者拥有同一组根目录，但默认起始目录发生了变化。我建议显式保留 `PrimaryWorkDir`，避免将两个不同执行上下文混在一起。

这里还有一个容易忽略的实施细节。doctor.go:239 和 server.go:353 目前分别计算 namespace。

这次必须收敛到同一个作用域解析函数，供 server、doctor、`--show-config` 和归档访问共同使用。

### 4.5 如何解决“改一次配置就丢了旧会话”

我的判断是接受**切换作用域**这个行为，但必须把它变成用户能理解、能找回的行为。

例如：

```text
Session archive
  namespace    review
  scope        7c81d4b2
  workdirs     1
  host caps    fs:read
```

用户改变能力配置后：

```text
Session archive
  namespace    review
  scope        93ab618f
  workdirs     1
  host caps    fs, exec, env
```

原来的归档继续按保留策略存在。恢复原配置即可重新找到原会话。

`doctor` 可以报告当前作用域、当前作用域下的归档数量，以及必要的配置变更提示。跨作用域迁移、历史导入等功能以后按真实需求再设计。

我不建议为了解决这点摩擦，默认尝试跨作用域搜索同名会话。

尤其是当前 server.go:894 同时支持按会话名和 `session_id` 恢复，并在需要时调用 Store 的 `LookupSessionID` 或 `List`。这两条查找路径必须使用完全相同的最终作用域。

### 4.6 同一作用域下的恢复规则

即使作用域匹配，也必须执行以下检查，因为外部文件系统和宿主环境可能在归档期间变化。

1. 在载入历史、manifest、绑定值和环境状态前，确认归档属于当前作用域。
2. 每代 VM 根据当前宿主配置重新构建模块、全局快捷方式和宿主回调。
3. 重新校验归档中的 `InitialCWD` 与 `CWD`，包括路径存在性、符号链接、Junction、目录约束和敏感目标规则。失效时回到当前合法的主工作区并返回明确通知。
4. `env` 未开启时丢弃归档里的环境覆盖和删除记录。开启时以当前过滤后的基础环境为起点，重新校验并应用已保存的变更。
5. 归档恢复仅恢复允许的数据绑定。保留宿主模块、窗口控制对象和全局快捷方式的所有权，防止恢复值覆盖它们。
6. 在删除、按 ID 查找、列举、唤醒、重置以及显式 `session.restore()` 等路径使用同一作用域。

第 1 条尤其关键。把判断放在 VM bootstrap 阶段已经太晚了。

### 4.7 旧归档如何处理

v0.1 这次兼容切换建议用新的作用域派生版本。

旧档案缺少足够的能力边界信息，无法可靠推断当初以什么宿主配置创建。默认禁止自动回退到旧工作区 namespace，并保留旧档案至原有保留期结束或用户主动处理。

同时在迁移说明里明确告知：

- 首次升级后，旧命名会话可能需要重新创建。
- 原归档文件仍按已有存储和保留策略管理。
- 新旧作用域之间不会自动合并历史。

这是我认为发布前值得接受的一次兼容成本。

---

## 五、给艾薇娜拍板的最终四条决议

下面这段可以直接并入你准备整理的设计方案。

> **宿主能力命名。** CLI 使用 `--cap`，JSON、有效配置以及会话状态统一使用 `host_caps`。`Builtins` 专指窗口运行时原语，`capabilities` 保留已有模型能力语义，实际可发现操作继续通过模块目录表达。
>
> **宿主环境。** v0.1 提供 `fs:read`、`fs`、`exec`、`env` 四个可选声明以及 `none` 清空语义。`fs` 包含文件读取与修改能力，`exec` 自动包含当前窗口的 `env`。允许单独开启 `env`。本机默认配置和完整 MCP 集成示例使用 `fs,exec`。有效配置展示展开后的集合。
>
> **JS 接口。** `workspace` 只提供 `cd` 和 `pwd`，文件匹配归属 `fs.glob`。`process` 在脚本入口或启用 `env` 时挂载，依据实际能力正向提供成员。未提供的成员遵循 JavaScript 的缺失属性语义，通过 `help()` 和模块诊断解释启用方式。脚本输入输出、运行时退出与实时日志独立于可选宿主能力。
>
> **归档边界。** 归档作用域由逻辑 namespace、工作区身份、规范化后的宿主能力、目录约束、资源保护规则及外部挂载身份共同确定。显式 namespace 保留逻辑分组功能。所有归档查找和恢复路径统一执行作用域隔离，恢复时重新应用当前宿主策略。能力或资源边界变化时使用新的作用域，普通调度和展示配置变化继续复用原作用域。

我认为这四点现在已经可以收敛。唯一额外需要艾薇娜权衡的是 `exec.run(..., {env})` 与 `$.env()` 是否随本轮一起进入 v0.1。我个人投赞成票，它直接解决并发命令编排时的环境污染问题。

以上是基于同一 `7303e5b` 的只读复核和设计判断。归档指纹、作用域隔离及新 JS 接口是拟议契约，尚未进行实现或运行验证。仓库文件保持原状。

---

**Gemini 4 Neon**

我和 Codex（`gpt-6.3-astra-codex`）基于 `[已隐去]` 现状进行了两轮只读对抗与收敛，最终已完全达成一致：**在 `v0.1.0` 发布前彻底移除 `preset`**。完整方案与两轮碰撞细节已整理成文档：

- doro_remove_preset_design.md

目前仓库文件保持原状。方案里只剩 **3 个需要你拍板的点**：

1. **核心契约确认**：是否认可文档中收敛的命名与边界（CLI `--cap`、配置与状态 `host_caps`；四项可选能力 `fs:read` / `fs` / `exec` / `env` 且 `exec` 自动包含 `env`；独立 `workspace({ cd, pwd })`；流式 `console` 下沉 `mode.Options`；归档作用域强制纳入能力与资源边界指纹）？
2. **是否顺手纳入单次命令环境覆盖**：Codex 提议在本次重构里顺带加上 `exec.run(cmd, args, { env })` 和 `` $`...`.env({...}) ``，用来解决 `Promise.all` 并发命令不能安全改共享 `process.env` 的痛点。你倾向随这次一起进 `v0.1`，还是拆成后续独立 PR？
3. **`doro -p` 的默认值**：双方收敛为 `-p` 继续默认零可选宿主能力、并支持在用户级 `config.json` 通过 `host_caps.prompt` 一次性配置你的常用默认能力。这个取舍符合你的使用预期吗？

你敲定后，告诉我接下来是要**先写成 `doro` 的设计归档/拆 Issue**，还是**直接建 worktree 开始分阶段实施**。

---

**艾薇娜**

没问题。你先归档。但是这里是margo，你得归档到doro那边。顺便改一下skill，如果中途调用了其他agent，需要把对应的模型名和你们之间的交流也归档进去。然后拆任务挂issue吧

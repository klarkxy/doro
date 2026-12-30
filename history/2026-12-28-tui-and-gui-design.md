**艾薇娜**

接下去我想让doro的TUI可用，并且准备做一个类似于IPython这种感觉的GUI，你感觉应该怎么干合适？

---

**Astra**

我觉得 doro 接下来非常适合往 **IPython + Jupyter QtConsole + AI Agent** 这个方向发展。

而且我看了一下现在的代码，doro 已经有了相当不错的基础。真正值得投入的地方是把现有的持久化 JS 窗口变成一个人愿意长时间使用的交互式工作环境。

我会把它定义为一个 **人与 AI 共同操作的交互式编程环境**。

TUI 和 GUI 是这个环境的两种前端。

---

# 一、先确定产品形态

我认为有几个产品值得参考，分别吸收它们不同的特点。

| 产品 | 值得借鉴的地方 |
|---|---|
| IPython | 交互式执行、历史记录、自动补全、对象探索、结果复用 |
| Jupyter QtConsole | 滚动式交互、富文本结果、内联图片、多行代码编辑 |
| Jupyter Notebook | 独立的执行单元、重新执行、结果保留 |
| Chrome DevTools Console | JS 对象展开、属性探索、实时补全 |
| RStudio | 变量浏览器、环境管理、数据查看 |
| Claude Code / Codex CLI | Agent 执行过程、工具调用、流式输出、中断 |

其中，我认为 **Jupyter QtConsole 是最接近 doro GUI 应该呈现的形态的产品**。它保留了终端连续执行的感觉，同时提供 GUI 才能方便实现的多行编辑、语法高亮、内联图形和参数提示。([qtconsole.readthedocs.io](https://qtconsole.readthedocs.io/en/4.5.3/))

但 doro 有一个非常独特的地方。

**人和 AI 都是这个编程环境的使用者，而且双方共享变量、执行结果、模块和历史。**

例如：

```javascript
user [JS] › const files = await glob("**/*.go")

user [JS] › files.length
326

user [AI] › 帮我分析一下这些文件里代码复杂度最高的几个

doro [JS] › const stats = await Promise.all(
          ·   files.map(async file => {
          ·     // ...
          ·   })
          · )

doro [JS] › stats.sort((a, b) => b.complexity - a.complexity).slice(0, 10)

              File                   Complexity
              internal/window.go          128
              internal/agent.go            96
              internal/editor.go           83

doro › window.go 的复杂度最高，主要集中在……

user [JS] › stats.filter(x => x.complexity > 50)

user [AI] › 把这些文件的分析结果画成图
```

人可以随时接管 AI 的工作，AI 也可以直接使用人刚刚计算出来的数据。

这个体验应该成为 doro 的核心。

---

# 二、TUI 应该怎么做

## 1. 保留目前的滚动终端设计

我非常赞成目前 `CLI.md` 里确定的方向。

- 使用终端原生滚动历史。
- 输入和输出自然向下增长。
- 已经输出的历史不再回写。
- 不接管整个终端屏幕。
- 不使用永久固定在底部的聊天输入框。
- JS 和 AI 共享同一个窗口。
- 没有配置模型时依然是完整的 JS REPL。

这意味着我暂时不会把现有 TUI 全部重写成 Bubble Tea 全屏应用。

现在的 `go-readline-ny` 编辑器已经有不少针对粘贴、宽字符、窗口缩放、中断和历史搜索的处理，值得先保留。

## 2. 真正需要补齐的是交互能力

我检查了目前的 internal/tui 和 输入模式说明，发现现在已经比 `CLI.md` 描述的更进一步了。

| 能力 | 当前情况 | 我的建议 |
|---|---|---|
| JS 执行 | 已有 | 保留 |
| AI 独立输入模式 | 已有 | 保留 |
| Ctrl+/ 切换模式 | 已有 | 优化可发现性 |
| 纯注释提问 | 已有 | 保留 |
| 多行输入 | 已有 | 升级为整块编辑 |
| 历史搜索 | 已有 | 增加持久历史和前缀搜索 |
| 多行粘贴 | 已有 | 补真实终端验收 |
| 语法高亮 | 已有 | 提高准确性 |
| 软中断 | 已有 | 完善状态反馈 |
| 中文输入法 | 有相关处理 | Windows 真人验收仍待完成 |
| JS 智能补全 | 未看到完整实现 | **最高优先级** |
| 对象检查 | 已有 `help()`、`dir()` | 增加交互式检查 |
| 参数提示 | 未看到完整实现 | 高优先级 |
| 结构化结果展示 | 有基础渲染 | 增加表格和对象展示 |

目前我最关心的有下面几项。

### P0：真正好用的自动补全

这是一个交互式编程环境最重要的能力之一。

```javascript
user [JS] › fs.
```

按 Tab 后：

```text
  read       Read a file
  write      Write a file
  edit       Edit a file
  list       List directory entries
  grep       Search file contents
  glob       Match file paths
  remove     Remove a file
```

输入：

```javascript
user [JS] › fs.read(
```

能够看到：

```text
fs.read(path, options?)
```

同时要支持用户自己定义的变量。

```javascript
const users = [
  { name: "Alice", age: 20 },
  { name: "Bob", age: 25 }
]

users[0].
```

```text
  name       string
  age        number
```

还有：

```javascript
require("       // 模块补全
session.        // 会话 API 补全
doro.           // Agent API 补全
Math.           // JS 内置对象补全
stats.          // 用户变量补全
```

这里 doro 其实拥有很大的优势，现有的 `help()`、`dir()`、模块元数据和持久 VM 已经可以提供不少信息。

我建议专门做一个共享的 Completion Service，让 TUI、GUI 都使用它。

有一个重要原则：**补全和检查不能为了获得结果而执行用户代码。**

例如不能通过偷偷执行 `getData().xxx` 来猜测属性，也不能因为展开对象就触发 getter。无法安全判断时，宁可少提供一些候选。

### P0：整块多行编辑

我希望最终可以像 IPython 一样编辑完整的代码块。

```javascript
user [JS] › const result = files
          ·   .filter(x => x.endsWith(".go"))
          ·   .map(x => ({
          ·     name: x,
          ·     length: x.length
          ·   }))
```

在提交之前，可以随时：

- 上下移动光标。
- 修改前面已经输入的行。
- 自动缩进。
- 删除或合并行。
- 粘贴整段代码。
- 从历史中恢复完整代码块。
- 撤销和重做。

目前从代码结构看，编辑器仍然有比较强的逐行读取特征。这个地方值得单独做一次技术验证，判断现有 readline 能否低成本支持完整多行缓冲区。

如果不能，我愿意在这里投入一次编辑器重构，这是值得的。

### P0：可靠的 Ctrl+C

我希望形成非常稳定的肌肉记忆。

| 当前状态 | Ctrl+C 行为 |
|---|---|
| 正在输入 | 清空草稿 |
| 正在选择补全 | 关闭补全 |
| 正在执行 JS | 软中断 |
| AI 正在思考 | 停止生成 |
| AI 正在调用工具 | 取消当前执行并停止这一轮 |
| 等待用户回答 | 取消当前交互 |
| 已经请求中断但仍未停止 | 再次按下升级为强制中断 |

尤其是中断之后，应该非常明确地告诉用户 VM 是否还活着。

```text
Interrupted after 3.2s
Window preserved · state may have changed
```

或者：

```text
Execution forcibly stopped
Window reset · previous variables are unavailable
```

这些信息关系到用户能否相信当前环境的状态。

### P1：结果的可读性

例如：

```javascript
user [JS] › users
```

可以直接显示：

```text
  #   name       age
 ────────────────────
  0   Alice       20
  1   Bob         25

  2 rows · _12
```

对于大对象：

```javascript
user [JS] › result
```

```text
{
  files: Array(326),
  statistics: Object(12),
  errors: Array(3),
  duration: 1823
}

_13 · session.show(13)
```

对于长文本、JSON、错误堆栈、Agent 的代码、命令输出，都应该有各自适合的显示方式。

特别是 `_n`，我建议让它在交互界面中拥有更高的存在感。

这是 doro 很重要的结果复用机制。

---

# 三、GUI 我希望它长什么样

我脑子里的第一版大概是这样的。

```text
┌───────────────────────────────────────────────────────────────────────────────┐
│  doro     File   Edit   Window   View                            ─   □   ×   │
├───────────────────────────────────────────────────────────────────────────────┤
│  ● project-a    │  ○ analysis    │  +                         ⚙             │
├───────────────────────────────────────────────────────┬───────────────────────┤
│                                                       │  Environment          │
│  doro                                                 │                       │
│  [已隐去]                                         │  Variables        ⌕   │
│                                                       │  ───────────────────  │
│  JS  1 › const files = await glob("**/*.go")          │  ▸ files    Array 326 │
│                                                       │  ▸ stats    Array 326 │
│  JS  2 › files.length                                 │  ▸ config   Object    │
│                                                       │  ▸ total    326       │
│     _2   326                                          │                       │
│                                                       │  Results              │
│  AI  3 › 帮我分析这些文件的代码行数                     │  ───────────────────  │
│                                                       │  ▸ _2       326       │
│  doro › 我先读取文件并统计有效代码行。                   │  ▸ _4       Array 10  │
│                                                       │  ▸ _5       Object    │
│  JS  4 › const stats = await Promise.all(             │                       │
│            files.map(async file => {                  │  Modules              │
│              ...                                      │  ───────────────────  │
│            })                                         │  ▸ fs                 │
│          )                                            │  ▸ exec               │
│                                                       │  ▸ coding             │
│     _4   ┌──────────────────────┬──────────┐          │  ▸ process            │
│          │ File                 │ Lines    │          │                       │
│          ├──────────────────────┼──────────┤          │                       │
│          │ window.go            │ 862      │          │                       │
│          │ editor.go            │ 715      │          │                       │
│          │ agent.go             │ 622      │          │                       │
│          └──────────────────────┴──────────┘          │                       │
│          326 rows · Expand · Copy · Export            │                       │
│                                                       │                       │
│  JS  5 › stats.filter(x => x.lines > 500)▏           │                       │
│                                                       │                       │
├───────────────────────────────────────────────────────┴───────────────────────┤
│  ● Ready    JS   │   [已隐去]   │   Model: …   │   Window 1   │   UTF-8 │
└───────────────────────────────────────────────────────────────────────────────┘
```

这里的数字和内容只是交互示意。

整体上我希望它非常克制，打开以后绝大部分面积都是正在工作的窗口。

## 1. 主区域是连续的交互记录

每一次提交形成一个独立的执行单元。

一个单元包含：

- 谁提交的，人还是 AI。
- 输入的是 JS 还是自然语言。
- 执行的代码。
- 执行过程中产生的日志。
- 执行结果。
- 执行时间。
- 错误或中断状态。
- 可复用的结果编号。

鼠标移动到一个单元上时，出现操作：

```text
Copy    Edit & Run    Run Again    Collapse    Export
```

**历史执行记录默认不可修改。**

点击 `Edit & Run`，把原来的代码复制到当前输入区，修改后产生一次新的执行记录。

这样既有 Notebook 的便利性，又符合 doro 现有的追加式执行历史和有状态 VM 语义。

不需要在第一版就引入任意位置修改 Cell、重新计算依赖、Notebook 文档保存等复杂问题。

## 2. 右侧是可关闭的 Environment 面板

我认为这是 GUI 相对于 TUI 最值得提供的能力之一。

它可以包含几个标签页。

| 标签页 | 内容 |
|---|---|
| Variables | 当前窗口中的变量 |
| Results | `_1`、`_2`、`_3` 等历史结果 |
| Modules | 已挂载和已加载的模块 |
| History | 可搜索的执行历史 |
| Inspector | 当前选择的对象详情 |
| Session | 会话、运行状态、模型和资源信息 |

例如点击 `files`：

```text
▾ files                       Array(326)
    0     "main.go"
    1     "internal/agent/agent.go"
    2     "internal/tui/editor.go"
    3     "internal/window/window.go"
    …
    ▸ Load next 100
```

右键变量：

```text
Insert into input
Copy expression
View as table
View as JSON
Ask doro about this
Export
```

特别是 **Ask doro about this**。

用户选中了一个变量，可以直接在 AI 输入模式里引用它。

AI 已经能访问这个变量，通常不需要再把整个对象序列化塞进模型上下文。

## 3. 富结果展示

GUI 里面，JS 的返回值可以拥有更加自然的表现形式。

| 返回值 | 默认展示 |
|---|---|
| `string` | 文本 |
| `number` / `boolean` | 标量 |
| `Object` | 可展开对象树 |
| `Array<Object>` | 分页表格 |
| `Error` | 错误信息、堆栈和源码定位 |
| 图片 | 内联图片 |
| Markdown | 格式化文本 |
| 图表数据 | 交互图表 |
| 二进制数据 | 类型、大小、预览及导出 |
| 文件引用 | 文件信息和打开操作 |

例如：

```javascript
user [JS] › stats
```

直接得到表格。

```javascript
user [JS] › display.chart(stats, {
          ·   type: "bar",
          ·   x: "name",
          ·   y: "lines"
          · })
```

直接在交互历史中生成图表。

这里的 `display` 是我建议未来增加的宿主能力。

我会让它在 TUI 下也有合理的文本回退，保证同一段代码尽量可以在不同前端中使用。

## 4. 多窗口

顶部可以采用类似浏览器的标签页。

```text
[ ● doro ] [ 数据分析 ] [ 临时实验 ] [ + ]
```

每个标签页对应一个独立的逻辑窗口，可以有独立的：

- JS VM。
- 工作目录。
- 变量和历史。
- Agent 上下文。
- 模块配置。
- 执行状态。

以后再增加分屏、跨窗口复制数据等能力。

---

# 四、最重要的是架构怎么改

这是我检查了现有代码后，觉得应该优先考虑的事情。

目前仓库里已经有：

- internal/tui/tui.go
- internal/tui/events.go
- internal/cli/window_cmd.go
- internal/window
- mode

而且已经设计了类似这样的接口：

```go
type WindowBackend interface {
    Submit(
        ctx context.Context,
        req SubmitRequest,
        emit func(WindowEvent) error,
    ) (SubmitOutcome, error)

    HardInterrupt() error
}
```

这个方向很好。

不过现在有一个明显的架构问题，`WindowBackend`、`WindowEvent` 等公共交互概念仍然定义在 `tui` 包里，而且 CLI 对 Window 的组装还直接引用了 TUI 的 Renderer 和输入处理。

如果现在直接开始写 GUI，很可能不得不重复实现大量逻辑，或者让 GUI 依赖 `internal/tui`。

我建议趁这次机会，把公共交互能力抽出来。

## 目标架构

```mermaid
flowchart TB
    TUI["TUI<br/>滚动终端"]
    GUI["GUI<br/>Rich Console"]
    CLI["CLI<br/>Headless"]

    TUI --> Console
    GUI --> Console
    CLI --> Console

    subgraph Console["Console 公共交互层"]
        Submit["输入分类与提交"]
        Events["结构化事件"]
        Complete["自动补全"]
        Inspect["对象检查"]
        Display["结果描述"]
        Interrupt["中断与交互请求"]
    end

    Console --> Window["Window<br/>窗口与会话管理"]

    Window --> Agent["Agent<br/>模型与工具循环"]
    Window --> Host["Host<br/>能力与授权"]

    Agent --> Runtime
    Host --> Runtime

    Runtime["doro mode<br/>持久 JavaScript VM"]
```

目录上可以逐步演进为：

```text
doro/
├── mode/                     # 独立 JS 运行时
│
├── internal/
│   ├── agent/
│   ├── host/
│   ├── window/
│   │
│   ├── console/              # 公共交互语义
│   │   ├── backend.go
│   │   ├── events.go
│   │   ├── input.go
│   │   ├── completion.go
│   │   ├── inspect.go
│   │   ├── display.go
│   │   └── interaction.go
│   │
│   ├── tui/                  # 终端编辑与渲染
│   ├── gui/                  # 桌面端 Go 适配
│   ├── cli/
│   ├── mcpserver/
│   └── acp/
│
└── desktop/                  # GUI 前端工程
```

这里只是建议的职责划分，具体文件不需要一次性全部创建。

尤其要继续保持现在 `mode` 独立 Go module 的设计，GUI 和 TUI 的依赖都不应该进入这个运行时。

---

## 五、为两个前端设计统一的交互接口

除了现有的执行接口，我认为还需要补充几类能力。

下面是概念性的接口草案。

```go
type Console interface {
    Submit(ctx context.Context, req SubmitRequest) error

    Complete(ctx context.Context, req CompletionRequest) (
        CompletionResult, error,
    )

    Inspect(ctx context.Context, req InspectRequest) (
        InspectResult, error,
    )

    IsComplete(ctx context.Context, code string) (
        InputStatus, error,
    )

    Variables(ctx context.Context, req VariablesRequest) (
        VariablesResult, error,
    )

    History(ctx context.Context, req HistoryRequest) (
        HistoryResult, error,
    )

    Interrupt(ctx context.Context, force bool) error

    Respond(ctx context.Context, response Response) error
}
```

再配合事件流。

```text
InputSubmitted
ExecutionStarted
CodeStarted
Log
Stdout
Stderr
Result
Display
AgentTextDelta
ToolCallStarted
ToolCallFinished
UserInputRequested
PermissionRequested
ExecutionInterrupted
ExecutionFinished
WindowReset
```

GUI 和 TUI 都消费这些结构化事件。

例如同一个结果事件：

```json
{
  "type": "result",
  "turn": 12,
  "binding": "_12",
  "value": {
    "kind": "array",
    "length": 326,
    "preview": [
      "main.go",
      "internal/window/window.go"
    ]
  }
}
```

TUI 把它打印成文本。

GUI 把它渲染成可以展开的对象。

以后还可以做 Web 前端、VS Code 插件，甚至其他编辑器集成。

### 有几个边界应该在一开始就想清楚

**第一，结果预览和真实对象分离。**

不能每次 GUI 刷新变量面板，就把 VM 里的所有对象全部转换成 JSON。

应该支持：

- 有界预览。
- 按需展开。
- 分页读取。
- 循环引用。
- 对象引用失效。
- VM 重置后清理引用。
- 区分执行时的结果快照与当前对象的实时状态。

**第二，检查操作不能干扰执行。**

当 Agent 正在执行一段长时间的 JS 时，GUI 不能直接从另一个 goroutine 操作同一个 VM。

变量面板可以显示上一次安全获取的状态，并标明当前正在执行，等 VM 空闲之后再刷新。

**第三，GUI 不能依赖解析终端输出。**

不要让 GUI 启动一个普通的 `doro` 进程，然后去解析 ANSI 颜色、提示符和打印出来的文本。

结构化数据应该直接来自公共交互层。

**第四，交互记录和模型上下文应该继续保持独立。**

用户可以折叠、搜索、筛选、查看历史记录，这些操作无须改变模型上下文，也无须重新执行代码。

---

# 六、GUI 技术选型

结合目前 doro 使用 Go 的情况，我会优先选择：

**Wails + TypeScript + React + CodeMirror 6。**

| 层级 | 技术选择 |
|---|---|
| 桌面应用 | Wails |
| 后端 | Go，复用现有 doro |
| 前端 | React + TypeScript |
| 代码编辑 | CodeMirror 6 |
| 状态管理 | 先用 React 自身能力，复杂后再引入专门的库 |
| 表格 | TanStack Table |
| 图表 | Apache ECharts |
| Markdown | 支持安全渲染的 Markdown 组件 |
| 通信 | Go 方法绑定和结构化事件 |

Wails 可以直接将 Go 方法暴露给前端，并支持 Go 和 JavaScript 之间的事件通信，和 doro 目前的技术结构很契合。CodeMirror 6 则支持自定义补全来源、语法分析和可扩展的编辑行为。([v2.wails.io](https://v2.wails.io/docs/v2.15.0/howdoesitwork/))

## 为什么倾向 Wails

| 方案 | 我的判断 |
|---|---|
| **Wails** | 首选，能直接复用 Go 后端，方便制作富交互界面 |
| Electron | 生态成熟，但需要额外处理 Go 后端进程及通信 |
| Tauri | 可以考虑，但会额外引入 Rust 层 |
| Fyne | Go 技术栈统一，复杂代码编辑和富结果展示成本较高 |
| Gio | 布局控制能力强，基础组件需要投入较多 |
| 浏览器 Web UI | 适合后续远程场景，第一版需要额外处理本地服务授权与连接安全 |

编辑器方面，我更倾向 CodeMirror 而不是 Monaco。

doro 的 GUI 主体是一个连续的交互窗口，页面中会存在大量已执行代码块以及一个正在编辑的代码块。CodeMirror 比较适合这种灵活嵌入的需求。

历史代码块甚至可以只做静态高亮，当前活动输入区才挂载完整编辑器，从而减少长会话的资源开销。

另外，因为 doro 可以操作本地文件和执行命令，GUI 第一版就应该限制主动 HTML、外部脚本和不受信任的富内容，避免展示一段 Agent 输出时意外获得宿主调用能力。

---

# 七、是否需要像 Jupyter 一样做独立 Kernel？

我的建议是，**在逻辑上采用 Kernel 与前端分离的设计，第一阶段先保持进程内调用。**

```text
第一阶段

doro
 ├── TUI
 └── Window / Runtime


doro-desktop
 ├── GUI
 └── Window / Runtime
```

两者复用相同的 Go 实现，各自管理自己的窗口。

后续演进：

```text
第二阶段

doro TUI ──────────┐
                   │
doro GUI ──────────┼── doro kernel
                   │       ├── Window A
VS Code ───────────┘       ├── Window B
                           └── Window C
```

届时可以实现：

- 在终端里启动窗口。
- 从 GUI 附加到这个窗口。
- 在 GUI 中浏览刚才产生的数据。
- 返回终端继续工作。
- 关闭 GUI 后保留执行状态。
- 从另一个客户端重新连接。
- 后台持续执行任务。

这会是一个非常强的能力。

但如果第一阶段直接做独立 Kernel，就会同时引入进程管理、客户端鉴权、连接恢复、事件重放、输入权归属、多客户端并发等一系列问题。

我觉得现阶段先把公共接口设计正确，保留后续独立进程的可能性，就足够了。

也暂时没有必要为了参考 IPython 而完整实现 Jupyter Kernel Protocol。

---

# 八、我建议的开发顺序

## 第一阶段：TUI 可以作为日常工具使用

目标是我自己愿意每天打开 doro，在里面持续工作几个小时。

重点任务：

- [ ] 对当前 TUI 进行真实终端体验验收。
- [ ] 更新已经落后于实现的 CLI 交互文档。
- [ ] 修复中文输入、粘贴、光标、换行和缩放问题。
- [ ] 实现整块多行编辑。
- [ ] 实现 JS 自动补全。
- [ ] 实现函数签名与参数提示。
- [ ] 完善历史记录搜索与恢复。
- [ ] 完善 Ctrl+C 及退出行为。
- [ ] 改善对象、表格、错误和 Agent 输出展示。
- [ ] 提高 `_n` 的可发现性与可复用性。
- [ ] 验证长时间交互中的响应速度和资源占用。

这一阶段同时逐步抽取公共 Console 接口，不需要先做一次大规模的架构重写。

## 第二阶段：公共交互层稳定

- [ ] 解除 Window 对 TUI 渲染和输入接口的直接依赖。
- [ ] 统一执行与交互事件。
- [ ] 实现可复用的补全与检查服务。
- [ ] 实现结构化结果预览。
- [ ] 实现对象引用和分页检查。
- [ ] 统一追问、确认、中断的生命周期。
- [ ] 建立无需真实终端的交互契约测试。

做到这里，GUI 的开发就会顺畅很多。

## 第三阶段：GUI 第一版

- [ ] 独立桌面启动入口。
- [ ] 滚动式 Rich Console。
- [ ] JS / AI 双模式输入。
- [ ] 多行代码编辑与补全。
- [ ] Agent 流式输出。
- [ ] 代码折叠与重新执行。
- [ ] 对象展开与表格查看。
- [ ] Variables / Results 面板。
- [ ] 历史搜索。
- [ ] 多标签页。
- [ ] 中断、重置、追问与授权确认。
- [ ] Windows 安装包和实际桌面验收。

## 第四阶段：发挥 GUI 的优势

- [ ] 内联图片。
- [ ] 数据可视化。
- [ ] 独立数据查看器。
- [ ] 文件预览与 Diff。
- [ ] 会话导出。
- [ ] 可保存的交互式工作记录。
- [ ] 多窗口分屏。
- [ ] 独立 Kernel 与跨前端连接。
- [ ] 多 Agent 协作界面。

---

# 九、我认为 doro 最值得坚持的产品原则

如果由我来确定接下来这部分的产品哲学，我会写下这几条：

1. **没有 AI，doro 也应该是一个非常好用的交互式 JavaScript 环境。**
2. **有了 AI，人依然拥有完整的编程能力和控制权。**
3. **人和 AI 共享同一个真实的执行环境。**
4. **任何一次计算的结果都应该能够被继续利用。**
5. **用户可以随时检查、接管、中断和继续 AI 的工作。**
6. **TUI 和 GUI 共享执行语义，各自发挥自己的交互优势。**
7. **界面保持克制，复杂能力按需出现。**
8. **用户始终能够知道发生了什么，以及当前环境还保留了什么。**

我尤其希望未来能够出现这样的使用习惯：

```javascript
// 人先做一点
const data = await fs.read("data.json")
```

```text
// 交给 AI
帮我分析一下这份数据，找出异常记录
```

```javascript
// 人接着探索 AI 留下的变量
abnormalRecords.filter(x => x.score > 90)
```

```text
// 再交给 AI
把这些记录和昨天的结果对比一下
```

整个过程没有复制粘贴数据，没有手动传递工具结果，也没有重新向 AI 解释上一步到底做了什么。

**我觉得这才是 doro 相对于传统 AI 编程工具最有潜力的地方。**

所以我的建议是，下一步先集中把 TUI 做到一个优秀的 IPython 式 JavaScript REPL 的水平，同时把 GUI 要使用的交互接口自然地抽出来。等 TUI 的交互语义稳定，就可以直接在上面建设一个 QtConsole 风格的桌面应用。

本次我检查了仓库代码、现有设计文档和相关技术资料，尚未修改代码或进行真实终端操作。尤其是 Windows 中文输入法体验，目前仓库自己的验收记录也仍标记为待实测。这个应该是正式动工时最先确认的事情之一。

---

**艾薇娜**

TUI可以不考虑，但是GUI以后肯定要考虑做侧边栏的来着。有个agent plugins协议的

---

**Astra**

那我觉得 GUI 的架构就应该从一开始考虑**可扩展的侧边栏（Sidebar）和插件系统**。TUI 可以继续保持纯粹的滚动终端，不需要承担这些 UI 能力。

你说的应该是 **Agent Plugins（agent-plugins.org）**。我查了一下，目前官方规范是 v1.1.0，已经包含 Skills、MCP Servers、Hooks，并且专门预留了客户端自定义扩展机制。([agent-plugins.org](https://agent-plugins.org/specification?utm_source=openai))

这个非常适合 doro。

## 一、GUI 整体形态

我现在更倾向于参考 **VS Code 的可扩展布局 + IPython 的交互方式**。

```text
┌──────────────────────────────────────────────────────────────────────────────┐
│  doro     File   Edit   View   Window   Help                    ─   □   ×  │
├────┬──────────────────┬────────────────────────────────────┬────────────────┤
│    │                  │                                    │                │
│ ⊞  │  Workspace       │  ● Window 1   Window 2    +        │  Inspector     │
│    │                  ├────────────────────────────────────┤                │
│ ◫  │  ▾ doro          │                                    │  Variables     │
│    │    ▸ internal    │  JS › const files = await glob(…)  │                │
│ ⧉  │    ▸ mode        │                                    │  ▸ files       │
│    │    ▸ examples    │  JS › files.length                 │  ▸ stats       │
│ ⎇  │      main.go     │                                    │  ▸ result      │
│    │      go.mod      │       326                          │                │
│ ◈  │                  │                                    │  Results       │
│    │                  │  AI › 帮我统计一下代码行数           │                │
│ ▤  │                  │                                    │  ▸ _1          │
│    │                  │  doro › 我来分析一下……              │  ▸ _2          │
│ ⌘  │                  │                                    │                │
│    │                  │  JS › const stats = ...            │  Modules       │
│ +  │                  │                                    │                │
│    │                  │       ┌──────────────┬──────┐      │  ▸ fs          │
│    │                  │       │ File         │ LOC  │      │  ▸ exec        │
│    │                  │       └──────────────┴──────┘      │                │
│    │                  │                                    │                │
│    │                  │  JS › ▏                            │                │
│ ⚙  │                  │                                    │                │
├────┴──────────────────┴────────────────────────────────────┴────────────────┤
│  ● Ready     [已隐去]      JS      Model: …                   Plugins  │
└──────────────────────────────────────────────────────────────────────────────┘
```

我会把 GUI 分成以下几个区域。

| 区域 | 职责 | 可扩展 |
|---|---|---|
| Activity Bar | 功能入口、插件图标 | 是 |
| Primary Sidebar | 文件、会话、插件功能 | 是 |
| Main Area | IPython 式交互窗口 | 有限开放 |
| Secondary Sidebar | 变量、对象检查、辅助信息 | 是 |
| Bottom Panel | 日志、任务、终端、诊断 | 是 |
| Status Bar | 当前状态、模型、资源使用 | 是 |
| Command Palette | 命令搜索与执行 | 是 |

左右侧边栏都可以隐藏、调整宽度。

全部隐藏之后，就是一个干净的 IPython 式交互窗口。

---

## 二、Agent Plugins 协议可以直接拿来作为基础

目前 Agent Plugins 的标准目录大致如下。

```text
my-plugin/
├── plugin.json
├── assets/
│   └── icon.svg
├── skills/
│   └── analyze/
│       └── SKILL.md
├── mcp.json
└── hooks.json
```

它已经解决了几个重要问题。

- 插件元数据。
- Skill 分发。
- MCP Server 配置。
- 生命周期 Hooks。
- 插件资源。
- 客户端专属扩展。

但目前规范没有统一定义 GUI 侧边栏、面板、按钮等 UI 组件。它专门提供了 `extensions` 字段和反向域名命名空间，允许客户端自行定义这些能力，不认识该命名空间的客户端会忽略它。([agent-plugins.org](https://agent-plugins.org/specification))

**这意味着 doro 完全可以兼容 Agent Plugins，同时发展自己的 GUI 扩展规范。**

例如，假设我们使用 `io.github.klarkxy.doro` 作为扩展命名空间。

```text
git-plugin/
├── plugin.json
├── assets/
│   └── icon.svg
├── skills/
│   └── git-review/
│       └── SKILL.md
├── mcp.json
├── hooks.json
└── io.github.klarkxy.doro/
    ├── sidebar/
    │   └── index.html
    ├── commands/
    │   └── refresh.js
    └── modules/
        └── git.js
```

`plugin.json` 可以这样设计。

```json
{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "git-tools",
  "displayName": "Git Tools",
  "version": "1.0.0",
  "description": "Git integration for doro",
  "extensions": {
    "io.github.klarkxy.doro": {
      "contributes": {
        "views": [
          {
            "id": "git.changes",
            "title": "Source Control",
            "location": "sidebar",
            "entry": "./io.github.klarkxy.doro/sidebar/index.html"
          }
        ],
        "commands": [
          {
            "id": "git.refresh",
            "title": "Refresh Git Changes"
          }
        ],
        "modules": [
          {
            "name": "git",
            "entry": "./io.github.klarkxy.doro/modules/git.js"
          }
        ]
      }
    }
  }
}
```

这里的 `contributes` 及其内部字段是我建议设计的 **doro 专属扩展草案**，并非 Agent Plugins 已经定义的标准字段。

这样一个插件安装到其他兼容客户端，仍然可以使用它的 Skill、MCP 等通用能力。安装到 doro，则可以额外获得侧边栏和 JS 模块。

---

## 三、我觉得 doro 可以比其他 Agent Plugins 客户端多做一件事

**允许插件同时扩展人和 AI 所使用的工作环境。**

一个插件可以具有三类能力。

```mermaid
flowchart TD
    P["Agent Plugin"]

    P --> A["Agent 能力"]
    P --> J["JavaScript 能力"]
    P --> U["GUI 能力"]

    A --> S["Skills"]
    A --> M["MCP Servers"]
    A --> H["Hooks"]

    J --> R["require 模块"]
    J --> D["帮助与补全"]

    U --> V["Sidebar"]
    U --> C["Commands"]
    U --> W["Views"]
    U --> F["Rich Display"]
```

举几个例子。

### Git 插件

**GUI 中的人可以使用**

- 查看 Git Changes。
- 查看 Diff。
- 选择文件。
- 查看分支和提交历史。

**JS 中可以使用**

```javascript
const git = require("git")

await git.status()
await git.diff()
await git.log()
```

**AI 可以使用**

- Git Review Skill。
- 同样的 `git` 模块。
- 用户在侧边栏中选中的文件。

### 数据库插件

左侧边栏：

```text
Database
 ├── Local
 │   ├── users
 │   ├── orders
 │   └── products
 └── Analytics
     ├── events
     └── sessions
```

JS：

```javascript
const db = require("database")

const users = await db.query(
  "SELECT * FROM users LIMIT 100"
)
```

GUI 直接展示交互式表格。

AI：

```text
分析一下 users 表最近一个月的注册趋势
```

### 浏览器插件

- 右侧边栏提供浏览器预览。
- JS 提供浏览器操作接口。
- AI 可以调用相同的浏览器能力。
- 用户可以接管浏览器进行手动操作。

这就形成了一个很有意思的产品特点。

**同一个插件，同时拥有面向人的图形界面、面向程序的 JavaScript API、面向 AI 的技能与工具。**

---

# 四、侧边栏本身最好也按照插件机制设计

我甚至建议，未来 doro 自己的一部分内置功能也采用相同的视图注册机制。

例如：

```text
Built-in Views
├── Sessions
├── Explorer
├── Variables
├── Results
├── Modules
├── History
├── Tasks
├── Plugins
└── Settings
```

内部可以统一注册：

```typescript
registerView({
  id: "doro.variables",
  title: "Variables",
  location: "secondarySidebar",
  component: VariablesView
})
```

第三方插件则通过声明式配置注册。

这样以后增加侧边栏功能，无须频繁修改主窗口的布局代码。

不过内置组件与第三方插件需要区分信任等级。内置组件可以直接使用 React 组件，第三方插件则通过受控接口和隔离的视图运行。

---

# 五、GUI 插件最需要提前考虑的技术问题

我会特别关注插件 UI 的三种形式。

| 形式 | 能力 | 建议 |
|---|---|---|
| 声明式视图 | Tree、List、Table、Button、Form | 优先实现 |
| 隔离 Webview | 插件自定义 HTML、CSS、JS | 第二阶段 |
| 直接加载前端组件 | 完整 React 组件能力 | 仅限可信内置插件 |

例如普通的 Git 文件树、数据库表列表、任务列表，其实都可以用声明式视图解决。

```json
{
  "id": "git.changes",
  "title": "Changes",
  "type": "tree",
  "provider": "git.listChanges",
  "actions": [
    {
      "command": "git.refresh",
      "icon": "refresh"
    }
  ]
}
```

doro 负责渲染，插件负责提供数据。

对于更加复杂的图表、浏览器、文档编辑器，再开放隔离的 Webview。

由于 doro 本身具有文件读写和命令执行能力，第三方插件页面不应该直接获得 Wails 的全部 Go 方法绑定，也不应该默认获得当前 JS VM 中的全部变量。

插件应该通过明确授权的 API 与宿主交互。

---

# 六、这会改变我对 GUI 的架构建议

之前是考虑做一个 Rich Console，现在我觉得应该明确增加一层 **Workbench**。

```mermaid
flowchart TB
    subgraph GUI["doro GUI"]
        WB["Workbench"]
        WB --> AB["Activity Bar"]
        WB --> SB["Sidebar"]
        WB --> RC["Rich Console"]
        WB --> IN["Inspector"]
        WB --> CP["Command Palette"]
    end

    PM["Plugin Manager"]
    PH["Plugin Host"]

    PM --> PH
    PH --> WB
    PH --> HOST

    RC --> WIN["Window"]
    TUI["TUI"] --> WIN

    WIN --> AG["Agent"]
    WIN --> HOST["Host"]

    AG --> VM["doro mode"]
    HOST --> VM
```

职责划分上：

| 层 | 职责 |
|---|---|
| Workbench | 布局、面板、标签页、命令、快捷键 |
| Rich Console | 人与 AI 的交互和执行记录 |
| Plugin Manager | 发现、安装、启停、版本、配置 |
| Plugin Host | 插件生命周期、能力注册、权限与隔离 |
| Window | 当前会话和执行管理 |
| Host | 实际能力挂载 |
| doro mode | JavaScript 运行时 |

TUI 不需要依赖 Workbench，也不需要实现图形插件的任何展示逻辑。

未来如果 TUI 想支持某个插件的 Skill 或 JS 模块，可以单独使用公共的插件加载能力。

---

# 七、现在需要预留到什么程度？

我不建议第一版就实现完整的 VS Code 式插件 SDK，但下面这些设计应该从第一天就确定。

**第一版 GUI 就应该具有：**

- 可折叠、可调整宽度的左右侧边栏。
- 可注册的 Activity Bar。
- 统一的 View Registry。
- 统一的 Command Registry。
- 统一的快捷键管理。
- 窗口和布局状态保存。
- 内置面板通过注册机制加载。
- Agent Plugins 格式的兼容性设计。

**后续逐步加入：**

- Agent Plugins 插件管理器。
- Skill、MCP、Hooks 集成。
- doro JS Module 扩展。
- 声明式侧边栏扩展。
- 自定义 Webview。
- 自定义结果渲染器。
- 插件市场。

---

我现在对 doro 的整体定位会调整成这样：

> **doro mode 是可嵌入的 JavaScript 执行环境。**
>
> **doro TUI 是人与 AI 共用的交互式终端。**
>
> **doro GUI 是以交互式编程窗口为中心、支持 Agent Plugins 扩展的图形工作台。**

而且我觉得还有一个值得深入讨论的问题。

未来 doro 的文件管理器、Git 管理器、浏览器、数据库查看器、Markdown 预览器，甚至代码编辑器，究竟有多少需要成为核心内置功能？

我个人倾向于让核心保持相当克制，只负责窗口、运行时、Agent、交互控制、基础布局和插件宿主。其他领域功能尽量通过插件实现。

甚至完全可以让 **AI 自己为用户编写一个 doro 插件，安装后立刻在侧边栏中得到一个专属于这个项目的图形工具**。

这和 doro 现在以 JavaScript 作为统一能力入口的设计非常契合。

---

**艾薇娜**

应该还是更像主流的agent一点吧，比如codex这样。虽然我们中间窗口的体验肯定和别的不一样

---

**Astra**

对，我之前的方案有点往 VS Code 的方向走了。重新考虑一下，**doro GUI 的整体产品形态应该更接近 Codex、Claude Desktop 这样的 Agent 客户端，中间的工作窗口则是 doro 自己的特色。**

用户打开 doro，首先感受到的是一个 AI 工作环境。即使完全不会写 JavaScript，也应该能够自然地使用它。

而会写代码的人，可以随时深入到 AI 正在使用的执行环境中。

## 一、整体布局

我现在倾向于这样的设计。

```text
┌──────────────────────────────────────────────────────────────────────────────┐
│  ◫  doro                 分析项目中的代码复杂度                 ◧   ─  □  × │
├──────────────────────┬───────────────────────────────────────────────────────┤
│                      │                                                       │
│  ＋ 新建窗口          │                                                       │
│  ⌕  搜索             │             帮我分析一下这个项目的代码复杂度。          │
│  ◇  自动化           │                                                       │
│  ⧉  插件             │  ✦ doro                                               │
│                      │                                                       │
│  ──────────────────  │  我先查看一下项目结构，然后统计各个模块的代码量。       │
│                      │                                                       │
│  项目                │  ▾ JavaScript                                  0.3s  │
│                      │  ┌─────────────────────────────────────────────────┐  │
│  ▾ 📁 doro           │  │ const files = await glob("**/*.go")             │  │
│    分析代码复杂度     │  │ files.length                                    │  │
│    优化 TUI          │  └─────────────────────────────────────────────────┘  │
│    设计插件系统       │                                                       │
│                      │  _1   326                                             │
│  ▸ 📁 dorothy        │                                                       │
│  ▸ 📁 go-ptc         │  ▸ JavaScript · 统计各模块代码行数               1.2s  │
│  ▸ 📁 novel-net      │                                                       │
│                      │  _2   ┌───────────────┬─────────┬──────────────┐      │
│  ──────────────────  │       │ 模块          │ 文件数  │ 代码行数     │      │
│                      │       ├───────────────┼─────────┼──────────────┤      │
│  最近                │       │ internal      │  186    │  32,561      │      │
│                      │       │ mode          │   82    │  12,365      │      │
│    数据分析           │       └───────────────┴─────────┴──────────────┘      │
│    临时测试           │                                                       │
│    阅读文档           │  从统计结果来看，主要的复杂度集中在……                  │
│                      │                                                       │
│                      │                                                       │
│                      │  ┌─────────────────────────────────────────────────┐  │
│                      │  │ 继续提问，或者执行 JavaScript…                   │  │
│                      │  │                                                 │  │
│  ⚙ 设置              │  │ ＋  [AI ▾]    模型 ▾                   Ctrl+/  ↑ │  │
│  ● 用户              │  └─────────────────────────────────────────────────┘  │
└──────────────────────┴───────────────────────────────────────────────────────┘
```

这里最重要的变化有三个。

- 左侧是以项目和会话为中心的导航。
- 中间是人与 AI 共同工作的连续记录。
- 右侧辅助面板默认关闭，需要的时候才出现。

不需要默认展示文件树、变量树、模块列表，也不需要一排密密麻麻的工具按钮。

## 二、左侧边栏应该是 Agent 的导航中心

我会把左侧边栏分成三个部分。

### 全局功能

```text
＋  新建窗口
⌕  搜索
◷  自动化
⧉  插件
```

以后还可以加入其他功能，例如：

```text
◇  Skills
↗  连接器
▤  文件库
```

### 项目与会话

```text
项目                              ＋

▾  doro
   ● 优化 TUI 交互体验
     设计 GUI 插件协议
     分析项目代码复杂度
     查看更多

▾  dorothy
     调整 Agent 架构
     讨论持久化记忆

▸  go-ptc
▸  novel-net
```

一个项目下面可以有多个窗口。

在 doro 里面，这个窗口比普通 Agent 的会话多了一层含义，它拥有自己的执行环境。

```text
Project
 ├── Window A
 │   ├── Conversation
 │   ├── JavaScript VM
 │   ├── Variables
 │   ├── Execution History
 │   └── Agent Context
 │
 └── Window B
     ├── Conversation
     ├── JavaScript VM
     ├── Variables
     ├── Execution History
     └── Agent Context
```

这里可以直接结合 doro 已有的窗口、休眠、归档和恢复机制。

需要注意的是，重新打开历史会话时，要让用户知道原来的 VM 是否还在、哪些变量可以恢复，避免造成所有执行状态都会永久保存的错觉。

### 插件提供的导航入口

```text
扩展

  ◈  GitHub
  ◉  浏览器
  ▤  知识库
  ◫  数据库
```

插件可以注册自己的入口，但只有用户启用或者固定以后才展示。

我不希望装了 30 个插件，侧边栏就自动多出 30 行。

---

## 三、中间窗口才是 doro 真正的差异化

我觉得这里可以借鉴主流 Agent 的视觉语言，同时保留 IPython 的执行语义。

普通 Agent 客户端的交互大致是：

```text
用户消息
    ↓
AI 思考
    ↓
工具调用
    ↓
AI 回答
    ↓
用户消息
```

而 doro 的交互应该允许：

```text
用户消息
    ↓
AI 回答
    ↓
AI 执行 JavaScript
    ↓
执行结果
    ↓
用户执行 JavaScript
    ↓
执行结果
    ↓
用户消息
    ↓
AI 继续执行 JavaScript
```

这意味着中间窗口需要统一表示四种基本内容。

| 内容 | 表现形式 |
|---|---|
| 用户自然语言 | 用户消息 |
| AI 自然语言 | Markdown 回答 |
| 用户 JavaScript | 可重新执行的代码块 |
| AI JavaScript | 可折叠、可检查的代码块 |

再加上各种执行结果、图片、表格、授权请求等。

### 普通用户看到的界面

```text
                              帮我分析这份 Excel 的销售情况

✦ doro

  我先读取文件并检查数据结构。

  ▸ 读取销售数据                                      0.4s
  ▸ 统计各地区销售额                                  0.2s
  ▸ 生成销售趋势图                                    0.3s

  今年的销售额主要集中在华东地区……

  ┌───────────────────────────────────────────────┐
  │                                               │
  │                 销售趋势图                     │
  │                                               │
  └───────────────────────────────────────────────┘
```

代码默认折叠，用户可以像使用普通 Agent 一样工作。

### 开发者展开之后看到的界面

```javascript
▾ 读取销售数据                                0.4s

const xlsx = require("xlsx")
const sales = await xlsx.read("sales.xlsx")

sales.length
```

```text
_12   18236

      Copy   Edit & Run   Inspect
```

然后用户直接切换到 JS 输入：

```javascript
sales.filter(x => x.amount > 10000)
```

就能接着操作 AI 创建的数据。

这个例子中的 `xlsx` 是假设已安装的模块。

**我希望 doro 既可以让用户完全忽略底层代码，也可以让用户随时进入代码层面接管工作。**

这两种使用方式应该能够在同一个窗口里自由切换。

---

## 四、GUI 可以和 TUI 使用不同的默认输入体验

这一点我觉得很重要。

目前 TUI 的默认模式是 JS，通过 `Ctrl+/` 切换到 AI。我觉得这个设计适合终端。

GUI 则可以反过来。

| 行为 | TUI | GUI |
|---|---|---|
| 有模型时默认模式 | JS | AI |
| 无模型时默认模式 | JS | JS |
| 模式切换 | Ctrl+/ | Ctrl+/ 或点击 |
| 输入位置 | 终端当前光标 | 底部输入框 |
| 历史展示 | 原生滚动记录 | 富交互记录 |
| Agent 代码 | 文本及折叠 | 可展开执行块 |
| 结果查看 | `_n`、`session.show()` | 点击检查、展开、引用 |
| 辅助功能 | JS API、快捷键 | 侧边栏、菜单、面板 |

GUI 的输入框可以有两种形态。

**AI 模式**

```text
┌─────────────────────────────────────────────────────────────┐
│ 有什么可以帮你的？                                           │
│                                                             │
│ ＋   ◉ AI ▾      Model ▾       权限 ▾                     ↑ │
└─────────────────────────────────────────────────────────────┘
```

**JS 模式**

```text
┌─────────────────────────────────────────────────────────────┐
│  1  const result = sales                                   │
│  2    .filter(x => x.amount > 10000)                       │
│  3    .sort((a, b) => b.amount - a.amount)                 │
│  4                                                         │
│  5  result                                                 │
│                                                             │
│ ＋   JS ▾                              Ctrl+Enter 运行    ▶ │
└─────────────────────────────────────────────────────────────┘
```

JS 模式下自动启用代码编辑器、语法高亮、补全和参数提示。

两种模式分别保留自己的草稿，切换时不丢失输入。

---

## 五、右侧面板是按需打开的工作区域

这个地方我觉得可以做得非常有价值。

默认情况下：

```text
┌─────────────┬─────────────────────────────────┐
│             │                                 │
│  Sidebar    │          Conversation           │
│             │                                 │
│             │                                 │
└─────────────┴─────────────────────────────────┘
```

打开一个文件、变量、网页、Diff 或插件以后：

```text
┌─────────────┬─────────────────────┬────────────────────┐
│             │                     │                    │
│  Sidebar    │    Conversation     │      Preview       │
│             │                     │                    │
│             │                     │                    │
└─────────────┴─────────────────────┴────────────────────┘
```

右侧可以承载：

- 文件预览。
- 代码编辑。
- Git Diff。
- 网页浏览器。
- Markdown 文档。
- 图片。
- 表格。
- 图表。
- 变量检查。
- 执行历史。
- 插件自定义界面。

比如 AI 生成了一份文档，用户点击文档，就在右侧打开。人在左边继续和 AI 对话，右边直接查看内容。

比如 AI 生成了一个 `sales` 变量，点击它，右侧就变成一个数据浏览器。

也可以把某一个执行结果固定在右侧，继续在中间操作它。

我觉得这个能力比常驻的 Variables 面板更自然。

---

## 六、Agent Plugins 在这种布局下应该怎么融入

我会考虑让插件能够贡献以下几个位置。

```text
┌───────────────────────────────────────────────────────────────┐
│                        Header Actions                         │
├───────────────┬──────────────────────────┬────────────────────┤
│               │                          │                    │
│ Sidebar       │  Inline Display          │  Side Panel        │
│ Navigation    │  内联结果展示             │  右侧工作区域       │
│               │                          │                    │
│               │                          │                    │
│               ├──────────────────────────┤                    │
│               │  Composer Actions        │                    │
│               │  输入框扩展               │                    │
└───────────────┴──────────────────────────┴────────────────────┘
```

| 扩展位置 | 示例 |
|---|---|
| Sidebar Navigation | GitHub、知识库、数据库入口 |
| Main View | 插件管理页、自动化页面、独立功能页面 |
| Side Panel | 浏览器、文件预览、数据查看器 |
| Inline Display | 图表、地图、交互式组件 |
| Composer Actions | 添加附件、引用数据、选择外部资源 |
| Commands | 可搜索的插件命令 |
| Context Menu | 对消息、变量、文件进行操作 |
| Settings | 插件自己的配置页面 |

这里甚至不需要先设计一个特别复杂的 IDE 式插件系统。

最开始只要有几个稳定的扩展位置，就可以支撑很多功能。

### 比如一个浏览器插件

安装以后：

- 左侧边栏可以多出一个浏览器入口。
- 输入框的 `＋` 可以选择当前网页。
- 右侧可以打开浏览器。
- AI 可以获得浏览器相关 Skill 和工具。
- JS 可以通过 `require()` 操作浏览器。
- 执行结果中可以直接显示网页截图。

这些功能共同组成一个插件。

---

## 七、我觉得可以重新明确一下 GUI 的核心概念

整个 GUI 其实只需要围绕几个核心对象设计。

| 概念 | 含义 |
|---|---|
| Project | 项目、工作目录以及相关配置 |
| Window | 一次持续的人机协作环境 |
| Timeline | 人、AI 和程序产生的连续交互记录 |
| Composer | AI 和 JS 共用的输入区域 |
| Panel | 按需打开的辅助工作区域 |
| Plugin | 扩展 Agent、运行时和界面的能力 |

其中 Timeline 是我觉得最值得认真设计的部分。

它能够容纳：

```text
Timeline
 ├── UserMessage
 ├── AgentMessage
 ├── CodeExecution
 │   ├── Source
 │   ├── Logs
 │   ├── Result
 │   └── Error
 ├── PermissionRequest
 ├── UserQuestion
 ├── FileChange
 ├── RichDisplay
 └── PluginView
```

无论代码是人执行的还是 AI 执行的，都可以复用同一种执行组件，只需要标明执行者。

这样整个产品就能够自然地融合 Agent 和 IPython 两种体验。

---

## 八、最终的产品定位

我现在觉得有三个方向可以明确区分开。

| | 主流 Agent 客户端 | IPython | doro GUI |
|---|---|---|---|
| 自然语言交互 | 核心 | 辅助 | 核心 |
| 直接执行代码 | 部分支持 | 核心 | 核心 |
| 持久变量 | 视产品而定 | 支持 | 支持 |
| 人和 AI 共用执行环境 | 视产品而定 | 非核心 | 核心 |
| 项目与会话管理 | 核心 | 较弱 | 核心 |
| 富结果展示 | 支持 | 支持 | 支持 |
| Agent Plugins | 逐步普及 | 非核心 | 计划支持 |
| 用户接管 AI 的中间计算 | 通常有限 | — | 核心 |

所以如果让我用一句话描述这个产品，我会说：

> **doro 是一个拥有可交互编程环境的通用 AI Agent 客户端。**

打开时像 Codex，工作过程中可以像 IPython 一样探索数据、检查结果、执行代码，再随时把工作交还给 AI。

至于 GUI 的视觉设计，我会坚持三个原则：

- **外观像一个现代 Agent 客户端。**
- **中间窗口拥有 IPython 级别的可编程性。**
- **复杂功能通过按需展开和插件逐步呈现。**

这样即使一个用户永远都没有切换过 JS 模式，他也应该能够完整、舒适地使用 doro。而对于愿意深入的人，JS 窗口就是 doro 最有价值的能力。

---

**艾薇娜**

不，我们应该不会有底下的那个输入框了

---

**Astra**

明白了。**GUI 也应该延续 TUI 的滚动式交互设计。** 我之前把主流 Agent 客户端的布局和它们的输入方式一起带进来了。

我们可以借鉴 Codex 的整体框架、项目管理、会话管理、插件系统，但中间的窗口依然是一个真正的 IPython 式交互窗口。

## 一、整体形态

```text
┌──────────────────────────────────────────────────────────────────────────────┐
│  ◫  doro                 分析项目中的代码复杂度                 ◧   ─  □  × │
├──────────────────────┬───────────────────────────────────────────────────────┤
│                      │                                                       │
│  ＋ 新建窗口          │  user [AI] › 帮我分析一下这个项目的代码复杂度           │
│  ⌕  搜索             │                                                       │
│  ◇  自动化           │  doro › 我先看一下项目结构，统计各模块的代码量。        │
│  ⧉  插件             │                                                       │
│                      │  doro [JS] › const files = await glob("**/*.go")      │
│  ──────────────────  │           · files.length                             │
│                      │                                                       │
│  项目                │  _1   326                                             │
│                      │                                                       │
│  ▾ 📁 doro           │  doro [JS] › const stats = await Promise.all(        │
│    分析代码复杂度     │           ·   files.map(async file => {              │
│    优化 TUI          │           ·     ...                                   │
│    设计插件系统       │           ·   })                                     │
│                      │           · )                                         │
│  ▸ 📁 dorothy        │           · stats                                     │
│  ▸ 📁 go-ptc         │                                                       │
│  ▸ 📁 novel-net      │  _2   ┌───────────────┬─────────┬──────────────┐      │
│                      │       │ 模块          │ 文件数  │ 代码行数     │      │
│  ──────────────────  │       ├───────────────┼─────────┼──────────────┤      │
│                      │       │ internal      │  186    │  32,561      │      │
│  最近                │       │ mode          │   82    │  12,365      │      │
│                      │       └───────────────┴─────────┴──────────────┘      │
│    数据分析           │                                                       │
│    临时测试           │  doro › 主要的复杂度集中在 internal/window 中……         │
│    阅读文档           │                                                       │
│                      │  user [JS] › stats.filter(x => x.lines > 500)▏       │
│                      │                                                       │
│                      │                                                       │
│                      │                                                       │
│  ⚙ 设置              │                                                       │
│  ● 用户              │                                                       │
└──────────────────────┴───────────────────────────────────────────────────────┘
```

输入位置始终紧跟上一轮输出。

整个窗口就是一份正在生长的交互记录。

## 二、输入本身就是交互记录的一部分

这个设计其实会带来一个很自然的交互过程。

刚刚新建一个窗口：

```text
user [AI] › ▏
```

用户输入：

```text
user [AI] › 帮我读取一下当前目录下的所有 Go 文件
```

按下 Enter，原地提交，AI 接管窗口：

```text
user [AI] › 帮我读取一下当前目录下的所有 Go 文件

doro › 好的，我来查看一下。

doro [JS] › const files = await glob("**/*.go")
          · files.length

_1   326

doro › 当前目录下一共有 326 个 Go 文件，已经保存在 files 变量中。

user [AI] › ▏
```

按下 `Ctrl+/`：

```text
user [JS] › ▏
```

直接写代码：

```javascript
user [JS] › files.filter(x => x.includes("test")).length

_2   128

user [JS] › ▏
```

整个过程没有任何输入框移动、消息气泡转换或者页面布局切换。

**当前提示符就是编辑器所在的位置。**

---

## 三、GUI 可以把这种交互做得比终端更舒服

虽然整体逻辑与 TUI 一致，但 GUI 不需要受到真实终端的限制。

### 多行代码编辑

```javascript
user [JS] › const result = files
          ·   .filter(x => x.endsWith(".go"))
          ·   .map(x => ({
          ·     name: x,
          ·     length: x.length
          ·   }))
          · ▏
```

这一块实际上是一个完整的 CodeMirror 编辑器，可以拥有：

- 多行自由编辑。
- 语法高亮。
- 自动缩进。
- 自动补全。
- 函数签名提示。
- 多光标编辑。
- 撤销与重做。
- 鼠标选择。

只是在视觉上去掉编辑器边框、背景卡片和额外的工具栏，使其自然融入整个窗口。

### 自然语言编辑

```text
user [AI] › 请帮我分析一下这个项目。
          ·
          · 我比较关心下面几个问题：
          · 1. 目前的架构是否合理
          · 2. 哪些模块存在重复实现
          · 3. 哪些地方可以进一步简化
          · ▏
```

AI 模式也支持完整的多行编辑、附件引用、图片粘贴、Skill 选择等。

例如输入 `@` 时，在光标旁边弹出候选菜单。

```text
user [AI] › 帮我分析一下 @▏
                         ┌──────────────────────┐
                         │ Files                │
                         │   main.go            │
                         │   README.md          │
                         │ Variables            │
                         │   files              │
                         │   stats              │
                         │ Results              │
                         │   _1                 │
                         │   _2                 │
                         └──────────────────────┘
```

这些操作都发生在光标附近。

---

## 四、发言权也应该保留

这是我觉得 doro 已有设计中非常有特色的一点。

任意时刻，窗口都有一个当前发言者。

```text
user [AI] › 帮我重构这个模块

doro › 我先查看一下相关文件。

doro [JS] › await fs.read("main.go")

...

doro › 这里有两种实现方式，你希望保留原来的 API 吗？

    user [AI] › 保留，尽量兼容现有代码。

doro › 好的。

doro [JS] › ...

...

user [AI] › ▏
```

当 AI 正在工作时，可以显示一个轻量的执行状态。

```text
doro [JS] › await runTests()

            ⠹ Running · 12.3s    [Stop]
```

当模型正在生成时：

```text
doro › 正在分析这几个模块之间的依赖关系……▏
```

AI 执行结束后，重新出现用户提示符。

初期可以沿用现有的发言权机制。以后如果需要支持 Agent 工作期间追加指令或者排队任务，也可以单独设计，不需要为了这个能力常驻一个底部输入框。

---

## 五、GUI 的优势主要体现在内容本身

我希望中间区域在视觉上仍然接近一份连续的交互文档，同时允许嵌入各种丰富的组件。

例如：

```text
user [JS] › stats

_3   Array(326)                              [Table] [JSON] [Inspect]

     ┌─────────────────────┬──────────┬────────────┐
     │ File                │ Lines    │ Complexity │
     ├─────────────────────┼──────────┼────────────┤
     │ window.go           │ 862      │ 128        │
     │ editor.go           │ 715      │  96        │
     │ agent.go            │ 622      │  83        │
     └─────────────────────┴──────────┴────────────┘
     1–3 of 326                                     ‹  ›


user [AI] › 画个图看看

doro [JS] › display.chart(...)

_4
     ┌─────────────────────────────────────────────┐
     │                                             │
     │  window.go   ████████████████████████  128  │
     │  editor.go   ██████████████████         96  │
     │  agent.go    ████████████████           83  │
     │                                             │
     └─────────────────────────────────────────────┘


user [AI] › ▏
```

表格可以直接排序、筛选，图表可以交互，对象可以点击展开，代码可以复制和重新执行。

这些组件都自然地出现在执行结果应该出现的位置。

Agent Plugins 也可以在这里贡献自己的结果渲染器。

---

## 六、这样一来，前端架构反而更清晰了

之前我考虑的是：

```text
Conversation
├── Message List
└── Composer
```

现在应该改成：

```text
Interactive Window
└── Scrollable Document
    ├── User Input
    ├── Agent Output
    ├── Code Execution
    ├── Result
    ├── Rich Display
    ├── Agent Output
    ├── User Input
    ├── Result
    └── Active Prompt
```

`Active Prompt` 是文档中的最后一个活动节点。

它根据当前状态变化：

```mermaid
stateDiagram-v2
    [*] --> UserAI
    UserAI --> UserJS: Ctrl+/
    UserJS --> UserAI: Ctrl+/
    UserAI --> Agent: 提交问题
    UserJS --> Execution: 执行代码
    Execution --> UserJS: 执行完成
    Agent --> Execution: 执行代码
    Execution --> Agent: 返回 Agent
    Agent --> Asking: 请求用户回答
    Asking --> Agent: 用户回答
    Agent --> UserAI: 完成
```

实现上只需要保证几个重要的交互细节：

- 用户主动向上滚动时，不强制拉回最新输出。
- 用户停留在末尾时，自动跟随流式输出。
- 输入多行代码时，当前光标始终保持可见。
- 历史执行记录保持稳定，重新执行时产生新的记录。
- 当前提示符下方保留适当的空白，避免光标始终贴着屏幕最底部。
- 长时间运行后，通过虚拟化渲染控制历史记录的资源占用。
- 用户查看历史时，可以通过快捷键回到当前提示符。

## 七、我现在理解的整体产品形态

```text
                    doro GUI
                       │
       ┌───────────────┼────────────────┐
       │               │                │
   左侧导航         中间交互窗口       右侧辅助面板
       │               │                │
   类似 Codex       类似 IPython       按需打开
       │               │                │
   项目管理          连续执行          文件预览
   历史会话          原地输入          变量检查
   插件入口          AI / JS           浏览器
   自动化            富结果展示        Diff
   设置              共享执行环境      插件视图
```

这样一来，TUI 和 GUI 甚至可以保持非常高的一致性。

用户在终端里学会的交互方式，到了 GUI 里面依然成立。GUI 额外提供丰富的结果展示、鼠标交互、项目管理和插件扩展。

**整个中间窗口就是输入、执行、输出三者统一的工作空间。** 这也应该成为 doro 在视觉和交互上最容易被辨认出来的特征。

---

**艾薇娜**

图表这个，chatgpt有开源过一个智能UI，我自己也有个dsh-deep-view来着

---

**Astra**

我看了你本地的 dsh-deep-view，发现这个事情比我之前预想的成熟得多。

**doro 完全有条件直接拥有一套智能 UI 系统。** 而且你已经在 Deep View 里解决了相当多的问题，我们可以认真考虑把它发展成多个项目共用的基础库。

## 一、先说 ChatGPT 的 Intelligent UI

我查了一下，OpenAI 在 2026 年 12 月 18 日发布了《How we built Intelligent UI in ChatGPT》，详细介绍了它的技术架构。目前我能确认的是官方公开了技术设计，尚未找到 OpenAI 官方完整开源其编译器和运行时的仓库。另有 Thesys 开源的 Open Intelligent UI，复现了类似的体验。([openai.com](https://openai.com/index/how-we-built-intelligent-ui/))

OpenAI 的方案有三个非常值得参考的部分：

- **Compiler** 将模型生成的响应编译为 JavaScript 程序。
- **Runtime** 负责执行、管理交互和组件状态。
- **Renderer** 将执行结果渲染为各个平台的原生界面。

它还支持流式生成期间的渐进渲染，并在后续内容到达时保留用户已经操作过的组件状态。([openai.com](https://openai.com/index/how-we-built-intelligent-ui/))

这里有一个非常有意思的地方。

**ChatGPT 为了实现智能 UI，需要专门建立 JavaScript 执行机制，而 doro 本身就拥有一个持久化 JavaScript 执行环境。**

当然，UI 的执行权限和工作窗口仍然需要隔离，但在表达方式和数据交互上，doro 有天然的优势。

---

## 二、你的 dsh-deep-view 已经具备了什么

我看了本地 `0.4.12` 版本的源码，现有能力已经包括：

| 能力 | Deep View 现状 |
|---|---|
| 原生组件 | 24 种 |
| SVG 图表 | 9 种 |
| 流式 DSL | `deepui-lang` |
| 渐进渲染 | 骨架占位、原位替换 |
| 节点关系图 | 支持 |
| 交互数学 | Mafs |
| 地图 | MapLibre |
| 表单与控件 | 支持 |
| 阻塞式交互 | `ask_view` |
| 非阻塞式展示 | `show_view` |
| 内联 HTML | `deepui-html` |
| 独立侧栏画布 | `show_canvas` |
| 元素追问 | 支持 |
| 表单答案校验 | 支持 |
| 公式计算 | 支持 |
| 局部交互状态 | 支持 |

而且你已经做了一定程度的模块拆分。

从 package.json 可以看到这些独立导出：

```text
@klarkxy/dsh-deep-view/core
@klarkxy/dsh-deep-view/contracts
@klarkxy/dsh-deep-view/widget
@klarkxy/dsh-deep-view/answers
@klarkxy/dsh-deep-view/answer-text
```

widget.tsx 里面甚至已经有了：

```typescript
type WidgetCardProps = {
  view: ViewNode
  onSubmit?: (action, values) => void
  onFillDraft?: (action, values) => void
  onAsk?: (text) => void
  onDismiss?: () => void
  // ...
}
```

这说明前端组件和宿主交互之间已经有了比较清楚的边界。

仍然存在 `@deepseek-ai/dsh-client-ui-primitives` 等 DSH 特定依赖，所以还不能断言直接安装这个包就可以在 doro 中正常运行，但独立出来的条件已经不错了。

---

## 三、我建议把 Deep View 独立出来

可以考虑将它发展成一个独立于 DSH、doro、Dorothy 的通用智能 UI 项目。

暂且叫 `deep-view`。

```mermaid
flowchart TB
    subgraph DV["Deep View"]
        Contracts["UI 数据协议"]
        Core["校验、表达式、状态管理"]
        Lang["流式 DSL / Parser"]
        React["React Renderer"]
        Canvas["HTML / SVG Canvas"]
    end

    DV --> DSH["dsh-deep-view"]
    DV --> Doro["doro GUI"]
    DV --> Dorothy["Dorothy"]
    DV --> Other["其他 Agent 客户端"]
```

例如可以拆分为：

```text
deep-view/
├── packages/
│   ├── core/
│   ├── contracts/
│   ├── lang/
│   ├── react/
│   └── canvas/
│
├── examples/
└── docs/
```

各个宿主自行负责：

- 模型提示词。
- Agent 工具注册。
- 用户交互回传。
- 文件读取。
- 权限控制。
- 主题适配。
- 会话持久化。

Deep View 专注于：

- 如何描述一个界面。
- 如何渲染一个界面。
- 如何维护交互状态。
- 如何表达用户操作。
- 如何流式生成和更新。

不过我不会为了 doro 第一版强制要求先完成整个独立仓库的迁移。可以先验证现有导出的复用程度，再决定拆分规模。

---

## 四、doro 里面可以有一个非常自然的 UI API

这是我最感兴趣的地方。

DSH 中的智能 UI 主要通过模型生成 DSL 或调用工具来驱动。

doro 则可以直接通过 JavaScript 构建 UI。

### 1. 展示数据

假设未来提供一个 `ui` 模块。

```javascript
const ui = require("ui")

ui.table(sales)
```

直接在当前执行位置显示表格。

```javascript
ui.chart({
  type: "bar",
  data: sales,
  x: "region",
  y: "amount"
})
```

直接显示柱状图。

```javascript
ui.line(temperatures, {
  x: "date",
  y: "temperature"
})
```

直接显示折线图。

模型和人都可以使用完全相同的 API。

### 2. 组合多个组件

```javascript
ui.show(
  ui.column(
    ui.heading("销售情况分析"),

    ui.row(
      ui.metric("总销售额", total),
      ui.metric("订单数量", orders.length),
      ui.metric("平均客单价", average)
    ),

    ui.chart({
      type: "line",
      data: dailySales,
      x: "date",
      y: "amount"
    }),

    ui.table(topProducts)
  )
)
```

得到的效果大概是：

```text
doro [JS] › ui.show(...)

    销售情况分析

    总销售额             订单数量           平均客单价
    ¥ 1,286,300          8,326              ¥ 154.49
    ↑ 12.6%              ↑ 8.2%             ↑ 4.1%

    ┌───────────────────────────────────────────────┐
    │                           ╭──╮                │
    │                  ╭─╮     ╭╯  ╰─────╮         │
    │        ╭────╮   ╭╯ ╰─────╯         ╰───      │
    │  ──────╯    ╰───╯                             │
    └───────────────────────────────────────────────┘

    商品名称                      销售额       数量
    ────────────────────────────────────────────
    商品 A                       236,500      1260
    商品 B                       182,300      986

user [AI] › ▏
```

这些 API 都是设计示意，底层可以直接生成 Deep View 的 `ViewNode`。

### 3. 向用户请求结构化输入

这个能力可以直接与 doro 现有的 `user.ask()` 机制结合。

```javascript
const options = await ui.ask({
  title: "请选择分析范围",
  fields: [
    {
      name: "region",
      type: "select",
      options: ["全部", "华东", "华南", "华北"]
    },
    {
      name: "includeRefunds",
      type: "checkbox",
      label: "包含退款订单"
    }
  ]
})
```

中间窗口原地出现：

```text
doro › 请选择分析范围

    地区
    [ 全部                         ▾ ]

    ☑ 包含退款订单

    [ 确认 ]   [ 取消 ]
```

用户点击确认，返回一个普通 JS 对象。

```javascript
options
```

```json
{
  "region": "华东",
  "includeRefunds": true
}
```

然后 Agent 可以继续执行。

这里不需要再让模型解析用户的自然语言回答，也不需要增加一堆独立的 Agent Tool。

仍然保持 doro 的单一 `run_code` 入口。

---

## 五、doro 还可以在 Deep View 的基础上更进一步

我觉得最大的突破点是**让界面与持久化 JS 窗口中的数据产生联系**。

例如：

```javascript
const sales = await loadSales()

const chart = ui.chart({
  type: "bar",
  data: sales,
  x: "region",
  y: "amount"
})
```

之后：

```javascript
chart.update({
  data: sales.filter(x => x.year === 2026)
})
```

原来的图表可以更新。

再例如：

```javascript
const selected = await ui.select(sales)
```

用户通过表格勾选几行，直接获得结果。

```javascript
selected.map(x => x.name)
```

进一步还可以探索：

```javascript
const panel = ui.panel({
  title: "销售分析",
  content: ui.table(sales)
})
```

把结果打开在右侧面板。

甚至：

```javascript
panel.update(ui.chart({
  type: "pie",
  data: selected,
  value: "amount",
  category: "region"
}))
```

这时候 UI 就成为 JS 编程环境中可以操作的对象了。

不过需要明确区分两类视图：

| 类型 | 行为 |
|---|---|
| 静态执行结果 | 保留当时的数据快照，历史稳定 |
| 活动交互视图 | 允许更新、选择、提交和状态变化 |

活动视图依赖 VM 时，VM 被销毁后应保留最后一次可展示的快照，并明确提示交互已经失效。这样不会破坏原有的执行历史语义。

---

## 六、是否还需要 Deep View 的 DSL？

我认为需要保留，但 doro 不必强制所有 UI 都经过 DSL。

可以支持三条路径。

| 生成方式 | 适用场景 |
|---|---|
| `deepui-lang` | AI 在自然语言回答中流式插入图表、卡片、解释性内容 |
| JavaScript UI API | 直接利用窗口内的变量、计算结果生成界面 |
| HTML / SVG Canvas | 高度定制的界面、交互原型、特殊可视化 |

最后统一到同一个渲染环境。

```mermaid
flowchart TB
    A["Agent 自然语言回复"] --> DSL["deepui-lang"]
    B["人编写的 JavaScript"] --> API["ui 模块"]
    C["Agent 执行的 JavaScript"] --> API
    D["Agent Plugins"] --> API

    DSL --> V["ViewNode"]
    API --> V

    V --> R["Deep View Renderer"]

    R --> I["内联展示"]
    R --> S["右侧面板"]
    R --> F["独立视图"]

    I --> E["交互事件"]
    S --> E
    F --> E

    E --> W["doro Window"]
```

尤其是 AI 已经通过 JS 拿到了一万个数据点的时候，它只需要写：

```javascript
ui.chart({
  type: "scatter",
  data: points,
  x: "x",
  y: "y"
})
```

不用让模型重新输出一万个数据点，也不用把所有数据重新填入上下文。

这会是 doro 非常实用的优势。

---

## 七、它和 Agent Plugins 的关系

我现在更倾向于把 Deep View 作为 GUI 的基础展示能力，插件可以使用和扩展它。

例如：

```text
doro GUI
│
├── Sidebar
├── Interactive Window
├── Side Panel
│
├── Deep View
│   ├── Chart
│   ├── Table
│   ├── Form
│   ├── Math
│   ├── Map
│   ├── Flow
│   └── Canvas
│
└── Agent Plugins
    ├── Git
    ├── Browser
    ├── Database
    └── ...
```

一个数据库插件只需要返回表格数据，就可以利用已有表格组件。

一个 Git 插件可以利用节点关系图展示提交历史。

一个金融插件可以扩展自己的 K 线图组件。

一个知识库插件可以利用现成的表格、树、卡片和侧栏。

这样可以显著降低开发 GUI 插件的门槛。

---

## 八、我现在会调整前面的技术方案

| 模块 | 建议 |
|---|---|
| 桌面框架 | Wails，仍作为优先验证对象 |
| GUI | React + TypeScript |
| JS 编辑器 | CodeMirror 6 |
| 整体布局 | Codex 风格 Agent 客户端 |
| 中间窗口 | IPython 式连续交互、原地输入 |
| 智能 UI | 复用并逐步独立 Deep View |
| 富结果展示 | Deep View + 专用 JS 对象检查器 |
| 交互请求 | `ui.ask()` 与现有窗口追问机制结合 |
| 侧栏画布 | 复用 Deep View Canvas 设计 |
| 插件系统 | Agent Plugins + doro 专属扩展 |
| UI 编程接口 | 可挂载的 `ui` 模块 |

暂时也不需要额外选定 ECharts、Recharts 等作为统一图表方案，先评估 Deep View 现有的原生图表能够覆盖多少需求。

**我觉得这里最值得坚持的是，UI 本身也应该成为 doro 的一种可编程能力。**

正如文件操作有 `fs`，子进程操作有 `$`，会话操作有 `session`，图形交互也可以有 `ui`。

人可以调用，AI 可以调用，插件同样可以调用。

这样智能 UI 就自然地融入了 doro 现有的架构和产品哲学。

---

**艾薇娜**

没必要独立出来，我现在还用dsh是因为doro没做完

---

**Astra**

明白了，DSH 对你来说是现阶段的过渡环境，**doro 才是最终你自己要长期使用的 Agent 客户端。**

那就没必要为 Deep View 额外维护一个跨项目的公共库，也不用为长期兼容 DSH 增加架构负担。

直接把 `dsh-deep-view` 当作已经经过实际使用验证的智能 UI 实现，在开发 doro GUI 时迁移过来，按照 doro 自己的需求重新整合。

### 哪些东西可以直接继承

| Deep View 现有能力 | doro 中的处理方式 |
|---|---|
| 原生组件与 SVG 图表 | 迁移复用 |
| 公式计算与数据校验 | 迁移复用 |
| 流式 DSL 与渐进渲染 | 保留，适配 Agent 输出 |
| 数学、地图、节点关系图 | 迁移复用 |
| HTML 沙箱与 Canvas | 适配 GUI 内联区域和右侧面板 |
| 表单与交互控件 | 接入窗口的交互机制 |
| 元素追问 | 接入当前活动提示符 |
| `ask_view` / `show_view` | 重新设计为 JS API |
| DSH 插件注册机制 | 无需迁移 |
| DSH 特有的宿主通信和兼容逻辑 | 无需迁移 |

### 在 doro 中的定位

我会把智能 UI 作为 GUI 原生能力，直接放在 doro 仓库里。

```text
doro/
├── mode/
├── internal/
│   ├── agent/
│   ├── host/
│   ├── window/
│   ├── tui/
│   └── gui/
│
└── desktop/
    └── src/
        ├── sidebar/
        ├── window/
        ├── editor/
        ├── views/
        │   ├── components/
        │   ├── charts/
        │   ├── math/
        │   ├── flow/
        │   ├── map/
        │   ├── canvas/
        │   └── ...
        └── plugins/
```

甚至不用专门强调 Deep View 这个品牌，它就是 doro 展示和交互数据的方式。

而且，既然最终目标是替代你现在使用的 DSH，我觉得还有一个更重要的开发思路。

**你现在开发的那些 DSH 插件，其实也可以视为 doro 的产品原型。**

哪些功能你自己每天都在用，哪些交互已经经过反复调整，哪些能力是受限于 DSH 宿主才不得不绕路实现的，这些都是非常有价值的经验。等设计 doro 对应功能时，可以直接参考实际实现，去掉原有宿主带来的限制。

目前我们讨论下来，doro GUI 的方向已经比较清晰了：

- **整体框架**像 Codex，以项目、会话和 Agent 为中心。
- **中间窗口**像 IPython，连续滚动、原地输入、没有固定底部输入框。
- **执行环境**是人与 AI 共用的持久 JavaScript VM。
- **智能界面**继承 Deep View 的已有成果，并与 JS 执行环境深度结合。
- **扩展机制**兼容 Agent Plugins，支持侧边栏和自定义视图。
- **TUI**保持独立的终端交互体验，不必追求与 GUI 的视觉能力对等。

最终，doro 要能够完整承接你现在在 DSH 中的工作，同时发挥自己在可编程性上的优势。

---

**艾薇娜**

我感觉聊的差不多了，你帮我哦拆 issue？

---

**艾薇娜**

你顺便看一下我的dsh插件那边，哪些值得我们这个v0.1阶段就吸引进来的。

---

**艾薇娜**

允许直接发送issue

---

**Astra**

已经拆完并发布到 GitHub 了。共 **1 个总 issue + 14 个子 issue**，全部建立了 GitHub 原生父子关系，并回读确认了每个 issue 的状态、关联和验收标准。

## [#365 · doro 桌面端总单 · Agent 侧栏、原地交互窗口与智能 UI](https://github.com/klarkxy/doro/issues/365)

总单里记录了这次讨论确定的产品方向，包括：

- Codex 风格的项目与会话侧边栏。
- IPython 式连续交互窗口，**没有固定底部输入框**。
- 人与 Agent 共享持久化 JavaScript 环境。
- Deep View 直接迁入 doro，无需独立发包。
- 按需打开的右侧面板。
- Agent Plugins 兼容性与 GUI 扩展能力。

## 一、Issue 拆分

### 第一阶段：基础架构与核心交互

| Issue | 内容 |
|---|---|
| [#366](https://github.com/klarkxy/doro/issues/366) | 抽取窗口交互契约，解除执行与终端渲染的耦合 |
| [#367](https://github.com/klarkxy/doro/issues/367) | 搭建桌面壳、左右侧栏和窗口布局 |
| [#368](https://github.com/klarkxy/doro/issues/368) | 实现连续记录与原地 AI / JS 多行编辑 |

### 第二阶段：日常使用能力

| Issue | 内容 |
|---|---|
| [#369](https://github.com/klarkxy/doro/issues/369) | 项目导航、窗口检索、标题与归档恢复 |
| [#370](https://github.com/klarkxy/doro/issues/370) | 配置模型、切换推理强度与无模型降级 |
| [#371](https://github.com/klarkxy/doro/issues/371) | JS 补全、对象检查与编号结果复用 |
| [#376](https://github.com/klarkxy/doro/issues/376) | 折叠执行轨迹、查看日志与定位失败步骤 |

### 第三阶段：智能 UI 与插件扩展

| Issue | 内容 |
|---|---|
| [#372](https://github.com/klarkxy/doro/issues/372) | 将 Deep View 图表、表格与流式卡片直接迁入 doro |
| [#373](https://github.com/klarkxy/doro/issues/373) | 结构化追问、表单回答与图表元素追问 |
| [#374](https://github.com/klarkxy/doro/issues/374) | 右侧文件预览与隔离的 HTML / SVG 画布 |
| [#375](https://github.com/klarkxy/doro/issues/375) | Agent Plugins 清单兼容与侧栏扩展入口 |

### 第四阶段：桌面交付与后续增强

| Issue | 内容 |
|---|---|
| [#377](https://github.com/klarkxy/doro/issues/377) | Windows 桌面端打包与真实人机协作验收 |
| [#378](https://github.com/klarkxy/doro/issues/378) | 扩展 Deep View 图形组件与可更新视图 |
| [#379](https://github.com/klarkxy/doro/issues/379) | 接入 Agent Plugins 的 Skills、MCP 与 Hooks 生命周期 |

---

## 二、DSH 插件的取舍

我检查了你本地 `[已隐去]` 的 **19 个插件包**，以当前 `224c44a` 版本为参考，把取舍也写进了总单。

### 🟢 建议 v0.1 直接吸收

这八个插件所提供的能力，我认为值得成为 doro 的原生体验。

| 插件 | 建议吸收的能力 | 对应任务 |
|---|---|---|
| `dsh-session-manager` | 跨项目会话检索、历史恢复、继续工作 | #369 |
| `dsh-current-title` | 自动标题、保护手动修改的标题 | #369 |
| `dsh-model-picker` | 模型搜索、切换、推理强度 | #370 |
| `dsh-model-route` | 统一模型选择与配置逻辑 | #370 |
| `dsh-sidebar-layout` | 侧栏布局、抽屉与文件预览 | #367、#374 |
| `dsh-font` | 界面与代码字体、字号调整 | #367 |
| `dsh-deep-view` | 图表、表格、流式 UI、结构化交互 | #372、#373 |
| `dsh-tool-graph` | 聚合执行过程、展开详情与失败定位 | #376 |

其中我尤其看好 **Session Manager、Deep View 和 Tool Graph**。

doro 的 Agent 会频繁执行 JS，未来一个窗口可能积累几百甚至几千次执行记录。如何找回以前的工作、理解 Agent 的执行过程和继续利用中间结果，会直接影响日常体验。

### 🟡 建议保留设计，分阶段实现

| 插件 | 建议 |
|---|---|
| `dsh-secret-manager` | 沿用现有 [#82](https://github.com/klarkxy/doro/issues/82)，提前考虑 GUI 密钥输入与配置隔离 |
| `dsh-quick-review` | 适合作为未来官方插件，验证只读评审与侧栏能力 |
| `dsh-git-commit` | 适合作为编程场景的官方插件 |
| `dsh-model-hub` | 随多 Agent 能力一起实现 |
| `dsh-newapi` | 作为供应商集成扩展 |
| `dsh-zhihu` | 作为垂直领域插件，验证插件生态 |

我觉得尤其是 Quick Review 和 Git Commit，将来非常适合拿来验证 doro 的插件协议是否好用。

### ⚪ 暂时无需迁移

| 插件 | 原因 |
|---|---|
| `dsh-plugin-kit` | 借鉴公共能力设计，doro 自己定义宿主接口 |
| `dsh-dev-index` | DSH 特定开发文档与插件索引 |
| `dsh-context-cleaner` | DSH 特定界面调整 |
| `dsh-prompt-override` | doro 可以直接控制自己的系统提示词 |
| `dsh-unrestricted` | 不纳入默认产品能力 |

---

## 三、建议的开发依赖关系

```mermaid
flowchart TD
    A["#366 公共交互契约"]
    B["#367 桌面壳与布局"]

    A --> C["#368 原地交互窗口"]
    B --> C

    A --> D["#369 会话管理"]
    B --> D

    A --> E["#370 模型管理"]
    B --> E

    C --> F["#371 JS 探索"]
    C --> G["#376 执行轨迹"]

    A --> H["#372 Deep View"]
    B --> H

    H --> I["#373 结构化交互"]
    C --> I

    H --> J["#374 右侧预览"]
    B --> K["#375 插件入口"]

    D --> L["#377 桌面验收"]
    E --> L
    F --> L
    G --> L
    I --> L
    J --> L
    K --> L

    I -.-> M["#378 高级智能 UI"]
    K -.-> N["#379 完整插件生命周期"]
```

## 四、我对 v0.1 的建议

我建议桌面首版以**能够让你开始从 DSH 切换到 doro 日常使用**作为验收目标。

其中：

- #366～#373、#376、#377 建议完整交付。
- #374 首版先交付只读预览，复杂可执行画布后续完善。
- #375 首版验证标准插件清单和侧栏扩展机制。
- #378、#379 作为后续增强。

这些范围已经写进总单，但我没有擅自调整仓库现有的发布里程碑，也没有提前锁定 Wails 等技术选型。

**接下来最适合并行启动的是 [#366](https://github.com/klarkxy/doro/issues/366) 和 [#367](https://github.com/klarkxy/doro/issues/367)。** 一个解决现有 Go 后端与终端的耦合，另一个开始把桌面客户端真正做出来。两者汇合到 #368，就能第一次体验我们这几轮讨论的产品形态。

---

**艾薇娜**

GUI这块你怎么考虑？我仍然考虑mygo，需不需要找一些基于mygo的其他组件？

---

**艾薇娜**

mygo是一个golang的gui库

---

**Astra**

我查了一圈 **egoist/mygo** 的现状和周边生态，发现它比我之前预想的成熟得多。尤其是 1.0 Beta 的原生 UI 能力，和 doro 的需求非常契合。

**我现在会把 MyGo 原生 UI 放在 doro GUI 技术选型的第一顺位，优先于之前考虑的 Wails + React。**

而且确实有几个基于 MyGo 的组件库值得我们关注，其中一个甚至专门提供了 Agent 相关组件。

## 一、MyGo 自己已经提供了大量我们需要的能力

MyGo 有两条技术路线，可以在同一个应用中混用。

- **Native UI**：使用 Go 编写界面，由 MyGo 自己在 GPU 上绘制。
- **WebView**：使用系统 WebView 承载 HTML、CSS、JavaScript，并通过类型化 IPC 与 Go 通信。

原生 UI 还支持在界面内部嵌入 WebView，因此两种方案可以结合使用。([github.com](https://github.com/egoist/MyGo))

我查了它的官方组件文档，发现我们之前讨论的很多东西，已经有现成的基础实现。

| doro 需要的能力 | MyGo 原生支持 | 用途 |
|---|---|---|
| 左侧项目与会话导航 | Sidebar | 项目、窗口管理 |
| 左右可拖动分栏 | Split View | 布局 |
| 超长交互历史 | Virtualized List | 按可见范围渲染变高记录 |
| 多行输入 | Text Input | AI 输入 |
| 专业代码编辑 | Code Editor | JS 输入 |
| 自动补全 | Editor Completion | 接入 doro VM 的补全服务 |
| 代码差异 | Diff Viewer | Git、变更审查 |
| Markdown | Streaming Markdown | AI 流式输出 |
| 数据表格 | Table | JS 数据展示 |
| 对象树 | Tree、Outline | 变量检查器 |
| 图表 | Charts | 基础数据可视化 |
| 表单 | Form | 结构化追问 |
| 命令面板 | Command Palette | 快捷操作 |
| 快捷键录制 | Shortcut Recorder | 用户自定义快捷键 |
| 嵌入网页 | Web View | Canvas、特殊插件 |
| 无窗口测试 | UI Testing | 自动化验收 |

这些都是官方已经提供的组件或能力。([github.com](https://github.com/egoist/mygo/blob/main/docs/ui/README.md))

特别是代码编辑器和流式 Markdown，原本我认为这两块可能会迫使我们选择 Web 技术栈。

现在看来值得先尝试原生实现。

## 二、值得关注的第三方 MyGo 组件库

我搜到了三个比较有参考价值的项目。

### 1. CrychicUI —— 最值得优先研究

**ELY-Open-Source/CrychicUI**

这个项目非常有意思，甚至名字也挺搭 MyGO 的。

它是基于 MyGo 原生 UI 的组件库，提供约 1500 个组件，分布在 39 个分类中，MIT 许可证。当前 README 声明使用 Go 1.27.3 和 MyGo v1.0.0-beta.15。([github.com](https://github.com/ELY-Open-Source/CrychicUI))

其中我比较关注的组件分类：

| 包 | 组件数量 | doro 可以利用的地方 |
|---|---:|---|
| `agent` | 40 | Agent 执行状态、交互 |
| `chat` | 45 | AI 对话内容 |
| `code` | 40 | 代码展示 |
| `chart` | 60 | 数据可视化 |
| `data` | 55 | 数据展示 |
| `form` | 40 | 交互式表单 |
| `files` | 35 | 文件相关界面 |
| `navigation` | 55 | 导航与侧边栏 |
| `devtools` | 35 | 开发者工具 |
| `desktop` | 30 | 桌面应用组件 |
| `diagram` | 1 | 关系图 |
| `dashboard` | 35 | 数据面板 |

项目还提供了自己的组件 Gallery。([github.com](https://github.com/ELY-Open-Source/CrychicUI))

不过我会谨慎引入。

它强调大量动效和交互音效，对于长时间使用的 Agent 工作环境，我倾向于关闭不必要的动画和声音。组件数量也不能直接代表生产质量，需要实际运行和检查。

**我的建议是把它作为优先评估的组件来源，按需选择。**

特别值得研究的是它的 `agent`、`code`、`chart`、`data` 这几个包。

### 2. smallnest/uix —— MyGo 版 shadcn/ui

**smallnest/uix**

这是一个偏 shadcn/ui 风格的 MyGo 原生组件库，采用普通 Go package 的形式组织组件，拥有统一的设计变量和主题基础。([github.com](https://github.com/smallnest/uix))

我觉得它很适合拿来研究 doro 的视觉设计体系。

例如：

- Button
- Dialog
- Dropdown
- Card
- Tooltip
- Popover
- Tabs
- Sidebar
- 主题和设计变量

不过我核对了它的 `go.mod`，目前仍然依赖 MyGo `v0.6.4`，并且自身也引入了 CrychicUI。MyGo 1.0 的原生 UI API 已经发生较大的变化，需要先确认兼容性。([raw.githubusercontent.com](https://raw.githubusercontent.com/smallnest/uix/master/go.mod))

所以我会优先参考它的设计，暂时不直接把它作为整个 GUI 的基础依赖。

### 3. wuyangwang/my-ui —— 专门关注 AI 应用组件

**wuyangwang/my-ui**

这个项目也很对口。

它提供设计变量、主题、桌面复合组件，还有专门的 AI Chat、Markdown、Charts 等模块，并将较重的组件放在独立子包中。([pkg.go.dev](https://pkg.go.dev/github.com/wuyangwang/my-ui))

目前通过 GitHub API 检查到它依赖 MyGo `v0.10.0`。

我建议重点看看：

- `ai`
- `markdown`
- `chart`
- `layout`
- `overlays`
- `window`

尤其是它如何组织一个 AI 应用的复杂复合组件。

### 三个项目的综合评价

| 项目 | 定位 | 当前建议 |
|---|---|---|
| **MyGo 官方 UI** | 基础组件、布局、编辑器 | 核心依赖首选 |
| **CrychicUI** | 丰富的应用级组件 | 优先实际测试 |
| **smallnest/uix** | shadcn 风格组件与设计体系 | 参考视觉设计和组件组织 |
| **wuyangwang/my-ui** | 桌面与 AI 复合组件 | 参考 AI 界面实现 |

我不建议直接把三个组件库全部引进来。除了版本冲突，还很容易出现主题、间距、焦点行为和组件状态管理不一致的问题。

---

## 三、MyGo 有一项特性让我觉得特别适合 doro

它原生的 `ui/editor` 是一个功能相当丰富的代码编辑器。

除了语法高亮、多光标、折叠、补全和诊断，还支持一项叫作 **Blocks between lines** 的能力。

通过 `SetBlocks`，可以直接在代码行之间插入任意 UI 元素，例如图片、表格、交互控件。它支持按可见范围构建，并且可以通过稳定的 Key 在更新时保留交互状态、焦点和光标。([github.com](https://github.com/egoist/mygo/blob/main/docs/ui/code-editor.md))

这让我想到两种实现 doro 中间窗口的方法。

### 方案 A：虚拟化列表 + 活动编辑器

```text
Virtualized List
 ├── UserInput
 ├── AgentMarkdown
 ├── JSCode
 ├── ExecutionResult
 ├── InteractiveChart
 ├── AgentMarkdown
 ├── JSCode
 ├── DataTable
 └── ActiveEditor
```

每条执行记录是一个独立组件。

最后一个活动节点是输入区域。

优点：

- 非常容易嵌入各种 GUI 组件。
- 方便折叠、展开。
- 方便添加插件内容。
- 历史和当前编辑状态容易隔离。
- 适合 Agent 长时间生成。

缺点：

- 跨组件选择、复制文本需要专门处理。
- 需要验证动态高度、自动滚动和焦点管理。

### 方案 B：以 MyGo 编辑器作为整个交互文档

```text
Editor Document

user [JS] › const data = await load()

    [嵌入的执行结果组件]

user [AI] › 分析一下这些数据

    [嵌入的 Markdown 组件]

doro [JS] › ui.chart(...)

    [嵌入的图表组件]

user [JS] › ▏
```

利用它的 `SetBlocks` 和行内组件能力，把所有交互记录组织成一份可视文档。

优点：

- 更接近 IPython 和交互式代码编辑环境。
- 有机会获得更统一的文本选择和光标体验。
- 可以利用编辑器自身的虚拟化机制。

缺点：

- 必须验证历史区域能否可靠地限制编辑。
- AI 流式输出会持续改变文档。
- 自定义插件组件与编辑器的交互可能更复杂。

**我目前更倾向于方案 A，但方案 B 非常值得做一个技术原型。**

尤其是整个中间窗口的体验，才是 doro 真正值得投入研发的地方。

---

## 四、Deep View 怎么办？

这是选择 MyGo 原生 UI 后必须认真处理的问题。

你现在的 Deep View 是 TypeScript + React 实现的。如果我们采用 MyGo 原生 UI，现有 React 组件就无法直接作为 Go 原生组件调用。

不过我认为可以采取混合方案。

```mermaid
flowchart TB
    subgraph Desktop["doro Desktop · MyGo"]
        Sidebar["原生 Sidebar"]
        Console["原生 Interactive Window"]
        Inspector["原生 Inspector"]
        Settings["原生 Settings"]
    end

    Console --> Basic["基础智能 UI"]
    Console --> Advanced["高级智能 UI"]

    Basic --> Charts["MyGo Charts"]
    Basic --> Tables["MyGo Table"]
    Basic --> Forms["MyGo Form"]
    Basic --> Cards["原生组件"]

    Advanced --> WebView["MyGo WebView"]
    WebView --> Math["数学可视化"]
    WebView --> Maps["地图"]
    WebView --> Canvas["HTML Canvas"]
    WebView --> Custom["自定义插件"]
```

具体迁移策略：

| Deep View 能力 | 建议实现 |
|---|---|
| 文本、标题、指标 | MyGo 原生 |
| 表格 | MyGo 原生 |
| 基础图表 | MyGo Charts / CrychicUI |
| 表单 | MyGo 原生 |
| 用户追问 | MyGo 原生 |
| 进度显示 | MyGo 原生 |
| 流式组件协议 | 复用已有设计，迁移必要的解析逻辑 |
| 复杂关系图 | 评估原生与 WebView |
| Mafs 数学 | WebView |
| MapLibre 地图 | WebView |
| HTML 原型 | 隔离 WebView |
| Canvas | 右侧 WebView |

这里我会保留 Deep View 已经形成的组件语义、数据协议、交互行为和大量测试样例。

对于已经成熟的复杂 Web 组件，可以直接迁入 doro 的 WebView 资源中，逐步决定哪些值得原生化。

还有一个需要注意的地方，不能让一份有几千条执行记录的历史创建几百个 WebView 实例。复杂内容可以使用静态预览，用户主动展开时再加载，或者统一在右侧工作区域打开。

---

## 五、doro 自己应该开发哪些组件？

基础控件已经有了，我认为精力应该集中在这些具有 doro 特色的组件上。

```text
internal/gui/
├── app/
│   ├── lifecycle.go
│   ├── window.go
│   └── commands.go
│
├── theme/
│   ├── colors.go
│   ├── typography.go
│   └── spacing.go
│
├── sidebar/
│   ├── projects.go
│   ├── sessions.go
│   └── plugins.go
│
├── console/
│   ├── document.go
│   ├── prompt.go
│   ├── editor.go
│   ├── execution.go
│   ├── transcript.go
│   └── selection.go
│
├── inspector/
│   ├── variables.go
│   ├── objects.go
│   └── results.go
│
├── views/
│   ├── table.go
│   ├── chart.go
│   ├── form.go
│   ├── canvas.go
│   └── registry.go
│
└── plugins/
    ├── navigation.go
    ├── panels.go
    └── actions.go
```

这是概念性的职责划分。

我认为真正需要自己打磨的有：

| 组件 | 职责 |
|---|---|
| `InteractiveWindow` | 连续增长的人机交互文档 |
| `ActivePrompt` | AI / JS 原地输入和切换 |
| `ExecutionBlock` | JS 执行过程、输出和结果 |
| `AgentResponse` | Agent 流式回答与嵌入元素 |
| `ExecutionTrace` | 连续调用聚合、状态展示 |
| `ValueInspector` | JS 对象、变量和结果探索 |
| `ViewRenderer` | Deep View 智能组件分发 |
| `WindowNavigator` | 项目、会话、VM 状态 |
| `InteractionRequest` | 追问、确认、结构化表单 |

按钮、下拉菜单、弹窗、滚动条、表格这些成熟控件，尽量复用现有实现。

---

## 六、我会特别注意 MyGo 的版本风险

我刚刚通过 GitHub API 查到 MyGo 最新发布版本为 `v1.0.0-beta.17`，目前还处于 1.0 Beta 阶段。

而且官方从旧版原生 UI 到 1.0 已经做过一次较大的架构调整，从每帧运行的视图转向一次构建、响应式 Signal 更新的方式。([mygo.run](https://mygo.run/blog/introducing-mygo-1-0-beta))

因此，我建议：

- 明确锁定 MyGo 版本。
- 第三方组件库也锁定具体版本或提交。
- 将桌面构建依赖与普通 CLI 构建隔离。
- `mode`、`host`、`window` 等公共层不引用 MyGo 类型。
- 默认使用官方组件，第三方组件按需引入。
- 升级 MyGo 时运行完整的交互回归测试。

CrychicUI 声明要求 Go 1.27.3，而 doro 当前根模块声明 Go 1.27.0。这也是在正式引入之前需要核对的兼容性细节。

---

## 七、下一步我建议先做一次针对性的技术验证

在正式开发 #367、#368 之前，值得先用 MyGo 实现一个小型但真实的交互窗口。

我会重点验证以下八项：

| 验证项目 | 验证目标 |
|---|---|
| 原地输入 | 编辑器紧跟上一条输出，随内容增加高度 |
| 中文输入法 | 候选框位置正确，中文上屏不误提交 |
| JS 编辑器 | 多行、补全、高亮、撤销与快捷键 |
| 流式 Markdown | 持续输出时布局和滚动稳定 |
| 超长历史 | 10,000 条混合记录下的内存与滚动表现 |
| 文本选择 | 跨代码、回答和结果复制内容 |
| 智能 UI | 表格、图表、表单能否自然嵌入 |
| WebView 混合 | 原生窗口和 HTML 侧栏的焦点、布局与资源释放 |

另外，MyGo 官方已经有无窗口 UI 测试、Inspector 和自动化插件，这些都值得纳入 doro 的 GUI 验证体系。([github.com](https://github.com/egoist/mygo/blob/main/docs/ui/README.md))

---

## 我的最终建议

| 技术层 | 首选方案 |
|---|---|
| GUI 框架 | **MyGo Native UI** |
| 基础组件 | MyGo 官方组件 |
| 扩展组件 | CrychicUI 按需引入 |
| 视觉设计参考 | uix、my-ui |
| 代码编辑 | MyGo `ui/editor` |
| Markdown | MyGo 原生流式 Markdown |
| 长记录 | MyGo 可变高度虚拟列表 |
| 智能 UI | Deep View 协议与交互设计 |
| 普通图表 | 原生 Charts |
| 复杂可视化 | 按需 WebView |
| 插件界面 | 声明式原生组件 + 隔离 WebView |
| 业务状态 | Go |
| Agent 与执行环境 | 复用 doro 现有实现 |

我觉得这个方向甚至比我们前面讨论的 Wails + React 更符合 doro 的整体技术路线。

**绝大部分桌面应用可以保持 Go 原生实现，JavaScript 主要用于 doro 自己的可编程工作环境，以及确实需要 Web 技术的高级展示能力。**

目前这些结论来自官方文档、第三方仓库和依赖版本的检查，还没有实际编译运行 MyGo 或第三方组件库。我也暂时没有改动已经发布的 GUI issues，等我们确定这个方向后再同步技术选型。

---

**艾薇娜**

更新issue

---

**艾薇娜**

那不应该直接全上CrychicUI？

---

**Astra**

我觉得可以把 **CrychicUI 作为 doro GUI 的默认组件库**。刚才我又看了一下它的源码，发现有些地方确实比我最初考虑的更适合直接采用。

关键在于 CrychicUI 本身就是基于 MyGo 的原生组件库，两者完全可以作为同一套技术栈使用。

## 一、CrychicUI 实际上已经替我们封装了很多东西

我刚刚检查了几个具体组件的实现。

| CrychicUI 组件 | 底层实现 | doro 用途 |
|---|---|---|
| `code.CodeEditor` | MyGo `ui/editor` | JS 编辑器 |
| `data.VirtualList` | MyGo `ui.List` | 长记录、会话列表 |
| `agent.RunTimeline` | MyGo 原生绘制 | Agent 执行轨迹 |
| `chart` | MyGo `ui/chart` | 数据可视化 |
| `desktop.SourceList` | 原生桌面组件 | 项目导航 |

这些组件都是在 MyGo 的基础上提供更完整的交互和外观封装。([raw.githubusercontent.com](https://raw.githubusercontent.com/ELY-Open-Source/CrychicUI/HEAD/data/virtual_list.go))

因此，统一采用 CrychicUI 有几个明显好处：

- 统一视觉风格。
- 统一交互动效。
- 减少重复封装基础控件。
- 减少不同组件库之间的兼容性问题。
- 后续 AI 开发 GUI 时有一套明确的组件目录可以查询。
- 可以直接利用它已经提供的大量复合组件。

## 二、我会这样确定技术栈

| 层级 | 技术选择 |
|---|---|
| GUI 框架 | MyGo |
| **默认 UI 组件库** | **CrychicUI** |
| 基础布局与底层控件 | MyGo Native UI |
| 设计体系 | 沿用 CrychicUI / MyGo |
| 业务组件 | 基于 CrychicUI 组合 |
| 智能 UI | Deep View 协议 + CrychicUI 渲染 |
| 特殊 Web 内容 | MyGo WebView |
| 其他第三方组件库 | 默认不引入 |

这样 `uix`、`my-ui` 暂时都没有必要引入。

```mermaid
flowchart BT
    MyGo["MyGo Native UI"]
    Crychic["CrychicUI"]
    Doro["doro 业务组件"]
    GUI["doro Desktop"]

    MyGo --> Crychic
    Crychic --> Doro
    MyGo -.->|必要的底层定制| Doro
    Doro --> GUI

    DeepView["Deep View 数据与交互协议"] --> Doro
    WebView["MyGo WebView"] --> GUI
```

## 三、哪些地方可以直接采用 CrychicUI

我会优先按下面的方式组织。

| doro 功能 | 优先使用的 CrychicUI 包 |
|---|---|
| 项目与会话侧栏 | `navigation`、`desktop` |
| 模型选择 | `choice`、`overlay` |
| 设置页面 | `form`、`input` |
| Agent 执行过程 | `agent` |
| 代码展示 | `code` |
| 数据表格 | `data` |
| 图表 | `chart` |
| 交互式问答 | `form`、`choice` |
| 文件浏览 | `files` |
| 运行诊断 | `devtools` |
| 命令面板 | `overlay` |
| 仪表盘 | `dashboard` |
| 图标 | `icon` |

甚至 Deep View 的很多组件都可以直接映射到 CrychicUI，这样就不需要我们重新实现一套 Go 原生的数据可视化组件。

## 四、唯一需要保留自主权的是中间交互窗口

我看了 `code.CodeEditor` 的源码，它已经封装了 MyGo 编辑器，同时添加了文件标题、状态栏、边框、高度和入场动画等表现。`VirtualList` 也有自己的行间距、动画和选择行为。([raw.githubusercontent.com](https://raw.githubusercontent.com/ELY-Open-Source/CrychicUI/HEAD/code/code_editor.go))

这些对于普通桌面应用非常合适。

但我们中间的窗口有比较特殊的需求：

```text
user [JS] › const data = await load()

_1   Array(326)

user [AI] › 分析一下这些数据

doro › 好的，我先进行统计……

doro [JS] › ui.chart(...)

            ┌───────────────────────┐
            │                       │
            │        Chart          │
            │                       │
            └───────────────────────┘

user [JS] › ▏
```

这里的活动编辑器必须能够融入文档，不能强制带文件标题栏、编辑器状态栏或者固定高度。

所以我的建议是，优先尝试 CrychicUI 的现有组件。如果它的封装妨碍了我们需要的交互，就直接使用它底层的 MyGo 控件实现这一部分。

这不会造成技术栈分裂。

## 五、可以直接制定一条 GUI 开发原则

> doro GUI 使用 MyGo 原生 UI 框架，统一采用 CrychicUI 作为首选组件库。
>
> 开发 GUI 功能时，应首先检查 CrychicUI 是否已有适用组件，其次考虑组合现有组件或直接使用 MyGo 原生能力，最后才考虑自行实现或引入其他第三方组件库。
>
> 保持统一的主题、字体、间距、图标与交互行为。对于 doro 特有的交互窗口、执行记录和智能视图，允许使用底层原生能力进行必要定制。

我认为这个比之前定的「MyGo 官方组件优先，CrychicUI 按需补充」更适合作为长期的开发规范。

尤其是以后大量 GUI 工作可能会由 Agent 自己完成，**明确指定一个拥有丰富组件的默认组件库，会比让 Agent 每次自行选择 UI 实现方案更加可控。**

刚才已经更新并验证了全部 15 条 GUI issues，目前里面仍然是上一版的组件优先级。这次我先回答你的选型问题，还没有再次修改 issues。CrychicUI 的实际编译兼容性、长记录性能以及动效和音效的统一控制能力，也仍需要原型验证。

---

**艾薇娜**

可以，继续更新issue

---

**Astra**

已更新 GitHub 上的 [GUI 总单 #365](https://github.com/klarkxy/doro/issues/365) 和 12 个相关子 issue，并回读核对全部 15 条 issue，正文和父子关系均符合预期。

## 正式确定的技术选型

| 层级 | 选型 |
|---|---|
| GUI 框架 | MyGo Native UI |
| **默认组件库** | **CrychicUI** |
| 底层定制 | MyGo 原生控件 |
| 智能 UI | Deep View 协议 + CrychicUI 渲染 |
| 复杂网页内容 | 隔离 WebView |
| 其他组件库 | 默认不引入 |

同时确立了组件开发的优先顺序：

1. 直接使用 CrychicUI 现有组件。
2. 组合 CrychicUI 组件实现业务功能。
3. 遇到关键交互限制时，使用 MyGo 底层能力。
4. 前三者无法满足时，再考虑自行实现或引入其他库。

## 重点更新

- [#367 桌面壳与布局](https://github.com/klarkxy/doro/issues/367) — 统一 CrychicUI 设计体系、依赖版本、主题、动效与音效控制。
- [#368 原地交互窗口](https://github.com/klarkxy/doro/issues/368) — 优先验证 CrychicUI 的 `VirtualList` 和 `CodeEditor`。
- [#372 Deep View 迁移](https://github.com/klarkxy/doro/issues/372) — 优先将智能 UI 映射到 CrychicUI 组件。
- [#375 Agent Plugins](https://github.com/klarkxy/doro/issues/375) — 声明式插件视图优先使用 CrychicUI。
- [#377 桌面验收](https://github.com/klarkxy/doro/issues/377) — 增加版本兼容性、混合控件体验及长记录性能验证。

**技术路线已经确定，实际兼容性和性能留给原型验证。** 本次仅更新规划和验收标准，没有修改代码或发布里程碑。

---

**艾薇娜**

开一个新工作树，开始做吧，分次pr，margo那边没P0-1以后修完你认可的建议就可以合入了

---

**艾薇娜**

允许接入本机magpie的flash模型跑实机验证

---

**艾薇娜**

最晚18点以前收工

---

**艾薇娜**

尽快收尾

---

**Astra**

收工了，17:43，提前完成。

**5 个 PR 全部已合入 `main`**，最新合并提交为 `44ed593`。本次工作树已清理，原来的主工作目录保持不动。

### 可以直接试用了

- Windows 便携版 ZIP（29 MB）
- 直接运行本机 EXE
- 图表示例 sample.js
- 界面实测截图

### 今天完成的功能

| PR | 内容 |
|---|---|
| [#380](https://github.com/klarkxy/doro/pull/380) | 统一窗口交互协议，解除终端渲染耦合 |
| [#387](https://github.com/klarkxy/doro/pull/387) | MyGo + CrychicUI 原生桌面壳、多窗口、左右侧栏 |
| [#388](https://github.com/klarkxy/doro/pull/388) | Agent 接入、AI/JS 原地切换、模型选择、执行审批与追问 |
| [#389](https://github.com/klarkxy/doro/pull/389) | JS 补全、变量检查器、编号结果复用 |
| [#390](https://github.com/klarkxy/doro/pull/390) | Deep View 原生图表、指标、表格、流式卡片与数据点追问 |

中央窗口保持我们讨论的 IPython 式连续文档体验，没有固定底部输入框。

### 实机验证

本机 Magpie Flash 已跑通两条完整路径。

- 人定义变量 → Agent 执行代码 → 追问用户 → 得到 `42` → 人切回 JS 得到 `43`。
- 人准备数组 → Agent 使用已有数据绘图 → 用户选择数据点准备追问 → JS 继续计算得到 `100`。

两个最新 PR 的 Margo 复审均无 P0/P1。#390 七项 CI 全部通过，#389 合入时可选 macOS 检查仍在排队，其余检查通过。

**尚未完成的部分**包括项目归档恢复、结构化表单、插件侧栏和高级图形。真实中文输入法候选操作、成品 EXE 的自动键入仍未验证通过。成品启动、退出、布局保存和解压校验均通过。

下一批建议优先做 [#369 项目与会话管理](https://github.com/klarkxy/doro/issues/369) 和 [#373 结构化交互](https://github.com/klarkxy/doro/issues/373)，让这版 GUI 真正进入日常使用。

---

**艾薇娜**

给我一段提示词，我一会用别的agent去干活

---

**Astra**

直接把下面这段发给下一个 Agent 就行。我建议让它接着推进 **doro GUI v0.1 的日用化和人机协作闭环**。

```text
继续开发 klarkxy/doro 的原生桌面 GUI，目标是让 doro GUI v0.1 真正具备日常使用能力。

## 一、工作环境

- 主仓库：[已隐去]
- GitHub：klarkxy/doro
- GUI 总单：#365
- 本机 Margo：[已隐去]
- DSH 插件参考仓库：[已隐去]
- Deep View 参考源码：[已隐去]

先阅读全局和仓库 AGENTS.md、相关 skill，以及 GitHub #365 和关联子 issue。

执行 git fetch origin main，从最新 origin/main 创建独立工作树，放在 [已隐去] 下。不要直接在主工作目录施工，不要覆盖其他 Agent 或用户的修改。

遵循 [已隐去] 的目录规范。临时文件放 [已隐去]，缓存放 [已隐去]。

## 二、已有进度

上一轮已经完成并合入以下 PR：

- #380 统一窗口交互协议
- #387 MyGo + CrychicUI 原生桌面壳、多窗口、左右侧栏
- #388 Agent 接入、AI/JS 输入切换、模型选择、执行审批和追问
- #389 JS 补全、变量检查器、历史编号结果复用
- #390 Deep View 原生图表、指标、表格、流式卡片和数据点追问

上一轮结束时 main 最新合并提交为 44ed593，实际工作以当前远端为准。

上一轮 Windows 便携版和验证材料位于：
[已隐去]

先运行、阅读和理解现有实现，避免重复造轮子。

## 三、已经确定的产品方向

以下设计已经和我确认过，继续沿用：

1. 产品整体类似 Codex 等主流 Agent 客户端，有项目导航、窗口列表和可扩展的侧栏。

2. 中央工作区采用类似 IPython 的连续交互文档。输入直接出现在上一段输出之后，只有当前活动提示符可编辑。绝对不要增加固定底部聊天输入框。

3. 人和 Agent 共用同一个持久化 JavaScript VM。双方都可以引用已有变量、计算结果和编号结果。人可以随时接手 Agent 的中间计算。

4. AI 与 JS 模式之间可以快速切换，各自保留草稿和输入历史。

5. 使用 MyGo Native UI，默认组件库为 CrychicUI。先研究并复用已有组件，封装无法满足交互需求时再直接使用 MyGo 底层控件。

6. 桌面端维持独立 Go module，不要将 GUI 依赖引入 mode、普通 CLI、MCP 或 ACP。

7. 将 dsh-deep-view 中成熟的能力直接迁入 doro 内部维护，不需要独立发包，也不需要长期兼容 DSH。我现在继续使用 DSH 是因为 doro 尚未做完。

8. 保留 Agent Plugins 协议兼容方向，插件可以贡献侧栏视图。首版无需建设插件市场。

9. 本轮不用投入 TUI 功能开发，但不得破坏现有 TUI、CLI、MCP、ACP 的行为。

## 四、本轮开发优先级

请先核对实际 issue 内容以及 main 中的完成情况，再按照依赖关系持续推进。

第一优先级：

### #369 项目导航、窗口检索、标题与归档恢复

重点实现多项目管理、窗口搜索、重命名、未读状态、后台执行状态、窗口关闭和恢复。

参考 dsh-session-manager、dsh-current-title 的成熟设计。

务必区分热会话、归档会话和已经关闭的会话。恢复时明确说明哪些变量可恢复，哪些不可恢复，不要通过重放任意历史代码恢复状态。

### #373 结构化追问、表单回答与图表元素追问

继续现有 Deep View 实现，迁移有实际价值的交互组件。

重点实现选择、表单、数值输入等结构化交互，让 Agent 能等待用户回答，并将回答作为真实数据返回共享 JS 环境。

保留用户已有草稿，不擅自提交问题或执行代码。

第二优先级：

- #376 折叠执行轨迹、日志查看、失败步骤定位
- #368 补齐连续文档与原地编辑的交互细节
- #370 补齐模型与提供商选择、推理强度和配置失效恢复
- #372 补齐 Deep View 首版尚未完成的部分
- #375 Agent Plugins 清单兼容与本地侧栏扩展示例
- #374 首版安全的只读文件预览
- #377 Windows 打包及真实人机协作验收

#378 高级图形组件、#379 完整插件生命周期可以后置。

不要为了赶进度降低安全性或使用大量占位 UI。已完成的功能应当真正可用。每完成一批就继续下一批，不需要停下来等我确认常规实现选择。

## 五、已知问题

上一轮仍有以下需要注意的地方：

- 真实中文输入法候选窗口与组合输入尚未充分实测。
- 正式打包 EXE 的启动、退出和布局保存已经验证，自动键入还没有完整跑通。
- MyGo beta.15 和 beta.17 的独立 WebView2 最小程序均出现过退出时 0xC0000409。暂时不要将可执行 WebView 作为正常应用的默认路径。
- 现有补全和检查器使用受限快照，要注意宿主脱敏、Getter、Proxy、VM 重建、后台定时器修改结果、超大对象和取消操作等边界。
- 可以阅读上一轮 #389、#390 的本机 Margo 草稿，挑选确实值得处理的遗留建议。

## 六、实机验证

允许直接使用本机 Magpie 的 Flash 模型进行真实端到端验证。

上一轮可用配置：

- OpenAI compatible endpoint：[已隐去]
- 模型：remote-magpie/group/deepseek-v4.1-flash

先通过 magpie status 和 magpie models 核实当前配置。

使用隔离的临时项目和临时用户配置测试，不修改全局模型配置，不上传真实项目内容，不在日志中输出密钥。参考 desktop 里已有的 TestLocalMagpie、TestLocalMagpieChart 和原生窗口测试。

上一轮已经跑通：
- 人定义变量 → Agent 使用变量 → 用户补充回答 → Agent 返回 42 → JS 继续计算得到 43。
- 人准备数据 → Agent 使用已有数组绘图 → 用户选择数据点准备追问 → JS 继续统计得到 100。

本轮希望进一步跑通：

人准备数据 → AI 分析并绘图 → 人选择数据点追问 → Agent 展示结构化表单 → 人回答 → JS 获取真实返回值继续计算 → 切换项目 → 重新打开并恢复工作现场。

同时验证无模型启动、长会话、窗口切换、后台运行、中断、关闭、重启、深浅色和窄屏布局。

区分单元测试、MyGo 内存交互测试、真实模型调用、原生窗口和最终打包产物验证，不要把它们混为一谈。

## 七、PR 和合入授权

已经允许你直接创建、更新 GitHub issue，提交代码、推送开发分支、创建 PR，并在满足条件后合入。

按功能和依赖拆分多个合理大小的 PR，避免所有功能堆在一个超级 PR 里。

每个 PR 都使用本机 Margo 评审，例如：

& [已隐去] pr "klarkxy/doro#PR编号" --queue --json

通过 jobs 和 drafts preview 检查评审结果，确认评审对应当前提交。

合入规则：

- P0/P1 必须解决，修复后重新评审。
- 没有 P0/P1 后，独立判断其他建议，修复你认可的部分。
- 不需要机械接受全部低优先级意见，也不要陷入无限循环评审。
- 必需的 GitHub CI 通过，确认没有未处理的阻断问题后，可以直接合入，不需要再次询问我。
- 优先使用 merge commit。
- 不要合并其他人或其他 Agent 的无关 PR。
- 不要发布正式 Release。

可以在等待 CI 和 Margo 时继续独立的下一项开发。

## 八、交付

持续推进，阶段性向我汇报实际完成的功能、重要决策和阻塞情况。

最终提供：

1. 已完成和合入的 PR 列表。
2. 更新后的 issue 进度。
3. 可以直接运行的 Windows x64 便携版，包含图标、说明、示例和校验值。
4. 真实模型和 GUI 验证结果，附有代表性的截图。
5. 尚未完成、存在风险或需要人工验证的项目。
6. 清理本次已经完成且干净的工作树，保留必要分支和交付产物。

请直接开始工作。常规技术选择自行处理，遇到确实需要产品决策的问题再询问我。
```

这段可以直接交接，下一位 Agent 不需要重新和你讨论技术选型、GUI 形态以及 PR 合入权限。

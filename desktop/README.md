# doro 桌面端

在 PowerShell 里进入 `desktop`，使用 Go 1.27.3 或更高版本运行。普通 `doro` 和 `mode` 的构建无需桌面工具链。

```powershell
go run .
go build -trimpath -ldflags="-H windowsgui" -o "$env:TEMP/doro-desktop.exe" .
```

桌面启动沿用 [doro 的模型与工作区配置](../CLI.md)，不启动终端向导。配置有效时提示符默认使用 AI 模式。未配置模型时直接进入 JS。配置错误时回退到没有外部模块的 JS 窗口，修正配置后新建窗口即可重试。每个窗口拥有独立的 VM、草稿、输入历史和执行记录。退出应用会释放所有 VM。

## 模型与权限

按 Ctrl+/ 或点击提示符切换 AI 和 JS，两套草稿与历史独立。点击顶栏模型名称可搜索同一连接已配置的模型。模型明确支持推理时可在这里调整推理强度。设置只影响当前窗口的后续请求。切换模型会重新解析所选模型的配置，不改用户配置文件。

正常启动沿用本机交互命令的主机能力（`host_caps`，默认 `fs,exec`，其中 `exec` 自动包含 `env`；旧 `"presets"` 配置已移除，须改为 `"host_caps"`）与 `PathGuard` 路径保护，会话归档按工作区与能力/资源边界指纹隔离。请注意，用户在 JS 中直接提交的程序可读写文件和运行本机命令。模型申请执行 run_code 时会原地展示代码和输入参数，每次都需单独确认。授权一次覆盖整段程序，`PathGuard` 不是操作系统沙箱，子进程不受操作系统沙箱隔离。用户追问默认按文本回答，仅在明确勾选后才按 JS 求值。

可以在 JS 模式提交 `const baseline = 30`，切到 AI 模式要求模型使用这个变量加上一个向你询问的数字，将结果存在 `answer`。核对申请的代码再决定是否允许。输入 `12` 后切回 JS，运行 `answer + 1`。

## 在提示符上工作

1. 在 `user JS ›` 后输入 `const 基数 = 40` 并回车，再输入 `基数 + 2`。
2. 使用结果旁的实际 `_n` 编号继续计算，或用 `_` 引用上一次的结果。
3. 按 ↑ 找回整段输入，编辑后执行。点击历史代码旁的铅笔会追加到当前草稿，原记录保持不变。
4. 执行 `await sleep(30000)`，按 Ctrl+C 停止，再检查 `基数`。第一次请求取消，第二次或宽限期过后可能销毁 VM，已经发生的操作不会回滚。

| 快捷键 | 操作 |
|---|---|
| Ctrl+/ | 在 AI 与 JS 之间切换，需已配置模型 |
| Enter | 提交问题或完整表达式，未闭合代码继续换行 |
| Shift+Enter / Ctrl+Enter | 换行 / 立即运行 |
| Ctrl+C | 复制选区、清空草稿或停止执行 |
| Tab / Ctrl+Space | JS 补全 |
| Ctrl+J | 打开变量与最近结果 |
| Ctrl+N | 新建窗口 |
| Ctrl+B / Ctrl+I | 切换项目导航 / 窗口详情 |
| Ctrl+End | 回到活动提示符 |

拖动两侧分隔条调整宽度，双击恢复。窄屏用抽屉。右侧可调整界面缩放、代码字号和恢复默认布局。布局文件在用户配置目录的 `doro/layout.json`，其中不写入代码和执行结果。

## 探索当前窗口

在 JS 提示符输入标识符的前几个字，再按 Tab 或 Ctrl+Space。按方向键选择，按 Enter 或 Tab 接受。支持窗口变量、最近的编号结果、公开模块名、已挂载的常用本机模块成员、窗口 API 和可安全读取的对象字段。输入 `session.st` 可查看签名，`require("f` 可查看已挂载的模块。候选基于本轮结束时的快照，不会求值函数调用。

按 Ctrl+J 或点击顶栏的花括号，打开「变量与结果」。运行以下示例后，试着展开 students，再输入 `students[0].na` 并按 Tab。

```js
const students = [{name: "Ada", age: 36}, {name: "Grace", age: 42}]
students.length
```

- 选中变量可以展开只读对象树，顶层数组和对象每页最多 40 项。点击「插入 JS 提示符」只回填名称，不执行代码。最近的编号结果也可以直接插入，包括已流式显示的 Agent 回答。点击历史结果旁的花括号可查看执行当时的输出。
- 执行中保留上次快照，停止、重置或关闭时核对 VM 身份。后台定时器可能在两轮之间修改变量，快照时间显示在面板顶部。
- 最多列出 512 个变量。单个值预算 96 KiB，累计预算 512 KiB。循环引用以 [Circular] 标记，稀疏数组的空位以 [Empty] 标记。错误仅预览安全可读的名称和消息，二进制展示字节数和最多 32 个起始字节。代理、访问器以及超出预算或需要脱敏的数据可能只显示类型。
- VM 忙碌时快照最多排队 350 毫秒。取消、超时或身份变化后，窗口放弃这次采集。未进入 VM 的注释复用同一环境的上次快照。

## 在窗口里画图

在 JS 提示符分别运行下面两段。第一段生成数组，第二段用现有数组返回视图。Agent 可以通过同一个 run_code 请求执行第二段。无需在对话里重复整份数据。

```js
const days = ["周一", "周二", "周三", "周四", "周五"]
const visits = [12, 19, 15, 30, 24]
```

```js
({deepui: {
  title: "本周访问量",
  view: {
    type: "chart", kind: "line", categories: days,
    series: [{name: "访问", values: visits}], unit: "次"
  }
}})
```

- 点击数据点或用前后两个按钮切换。点击「追问这个点」将问题追加到 AI 草稿，发送前可以继续编辑。JS 草稿保留。
- 「查看数据」切成可排序表格。「复制表格」按当前顺序复制 Markdown。「查看原文」回到本轮原始输出。历史视图保存当时的数据，修改 visits 后重新运行会追加一张图。
- 在 Agent 的 Markdown 回复中也可以使用 `deepui` 围栏。流式接收期间先显示占位，收到完整闭合围栏后显示组件。内容不完整、超限或无法解析时保留可读文本。

```deepui
title = "本周访问量"
root = Stack([Row([total, average]), trend])
visit = [12,19,15,30,24]
total = Metric("总访问", sum(visit), "次")
average = Metric("日均访问", mean(visit), "次")
trend = Chart("bar", ["周一","周二","周三","周四","周五"], [Series("访问",visit)], "次")
```

支持 JSON 的 title / view 结构及部分 deepui-lang 声明。展示卡片支持 Stack、Row、Tabs、Text、Callout、Badge、Metric、Progress、Table、Col、Chart、Series，图表支持 bar、line 和 area；交互表单通过共享窗口的 `show_view` / `ask_view` 支持 Choice、Input、Number、Slider、Toggle、Options 与 Submit。公式支持有限数字的四则运算、余数、幂、sum、mean、avg、min、max、abs、round、ceil、floor 和 sqrt。名称只引用同一围栏的声明，不读取窗口变量。解析器只检查语法树和已列出的运算，不执行脚本。每张视图限制为 32 KiB、64 个组件、8 层嵌套（根节点深度为 0）、50 行、8 列、48 个分类和 6 组系列。

设置本机 Magpie 测试模型后可运行 `go test -count=1 -v -run '^TestLocalMagpieChart$' .`。仅允许内置示例中的一行绘图表达式，未配置模型时跳过。

## 只读文件与结果预览（v0.1）

点击顶栏「预览」图标可在右侧打开受工作区权限约束的只读预览面板，同时保留中央执行记录位置。

- **权限与大小边界**：仅允许读取当前已授权工作区目录内的普通文件，严格校验 `..` 跳转、绝对路径、符号链接及 Windows 目录联接点越界；单个文件预览上限为 **512 KiB**，表格最多展示 **200 行 × 24 列**，目录列表最多展示 **200 项**。越界、缺失或超大文件给出可读反馈，并支持一键将错误上下文填入 AI 草稿（绝不自动发送，且不覆盖 JS 草稿）。
- **只读格式与安全边界**：优先复用 CrychicUI 的 `files`、`data` 与 `code` 组件展示 CSV/TSV/JSON 表格、代码、Markdown、文本与二进制元信息，所有文本均经当前窗口脱敏器过滤。**v0.1 不启用 WebView2 且不执行任何 HTML / SVG 脚本**，`.html`/`.svg` 一律作为只读源码展示；可执行隔离画布留待后续阶段单独验收。
- **固定与生命周期**：支持将当前文件或最近执行结果（`_n`）固定到顶栏预览槽位而不移动中央文档位置；源文件修改后显示刷新提示并支持一键刷新；关闭预览自动归还焦点到活动提示符；关闭应用、切换窗口或 VM 重置时清理关联状态与过期回调。

## 插件清单兼容与侧栏扩展（v0.1）

桌面端按 [Agent Plugins 1.1.0](https://agent-plugins.org/specification)（兼容 1.0.0）规范只读发现与校验本地插件清单（扫描 `<工作区>/.doro/plugins` 与用户配置目录 `doro/plugins`，并内置一个本地「工作区速查样例」）。点击顶栏「插件」图标即可查看插件状态、固定导航、打开右侧声明式视图或卸载。

- **标准字段与私有扩展隔离**：普通标准 `plugin.json` 无需任何 GUI 字段即可识别；未知顶层字段按规范记录告警并忽略，未知 `extensions` 命名空间原样保留且不执行。桌面端声明式侧栏与白名单命令严格隔离在 `doro` 私有命名空间 `extensions["io.github.klarkxy.doro"]`（`apiVersion: "doro.desktop/v0.1"`）下，不依赖具体 Go/CrychicUI 控件类型名，由宿主映射到 CrychicUI 组件渲染。
- **只读安全与故障隔离**：读取清单不执行脚本、不启动子进程、不提升权限；严格校验重复插件/命令/视图 ID、SemVer 版本和包内路径边界（拒绝 `..`、绝对路径与越界符号链接/联接点），单个插件损坏不影响其他插件加载。卸载插件后清理全部命令与侧栏回调，重启不重复注册。

| 能力 / 字段 | 规范来源 | v0.1 状态 | 权限与边界 | 后续 |
|---|---|---|---|---|
| `plugin.json` 清单 | Agent Plugins 1.1.0 / 1.0.0 | 已支持（解析与校验） | 纯只读解析；忽略未知顶层与未知扩展，拒绝越界路径 | 持续跟进规范 |
| `skills/*/SKILL.md` | Agent Plugins 1.1.0 | 已识别（仅元数据发现） | 仅检查路径与元信息，不注入提示词或执行脚本 | #379 运行时加载 |
| `mcp.json` | Agent Plugins 1.1.0 | 已识别（仅清单与路径校验） | 校验传输类型与路径边界，不启动进程或连网 | #379 受控启动与授权 |
| `hooks.json` | Agent Plugins 1.1.0 | 已识别（仅事件与路径校验） | 校验标准事件与路径边界，不执行命令 | #379 事件调度与隔离 |
| `extensions["io.github.klarkxy.doro"]` | `doro` 私有扩展 | 已支持（声明式侧栏与白名单动作） | 宿主 CrychicUI 渲染，如写草稿不自动发送；不支持任意第三方脚本 | 网页视图沿用 #374 隔离 |

## 组件边界

桌面端是独立的 Go 模块。通过 `internal/console` 接收结构化事件，直接使用 `internal/window`，不解析终端显示文本。业务状态留在 Go，传入 UI 的回调只在主线程更新信号。关闭窗口时取消执行并释放 VM。

- MyGo `v1.0.0-beta.15` 和 CrychicUI `v1.1.1` 在 Windows 上用 Go 1.27.4 编译通过。两者均采用 MIT 许可证，随附声明见 [NOTICES.md](NOTICES.md)。升级时先实编，MyGo beta.17 与此版 CrychicUI 的 data/property_grid.go 类型不兼容。
- 默认组件库是 CrychicUI。复用桌面导航、图标和交互反馈。应用关闭其音效，动效沿用系统偏好。视图由宿主注册、卸载，注册函数仅给可信桌面代码使用。
- 原型对照中，`data.VirtualList` 能展示多行记录，但不开放跟随末尾和定位接口。`code.CodeEditor` 预设高度且始终显示状态栏。只读 `editor.State` 与 `SetBlocks` 组合也能在原文不变时编辑嵌入的草稿，但需要额外维护文档行与执行记录的映射。
- 中央文档使用相同引擎的 `ui.List` 和 `editor.View`，按记录 ID 虚拟化，`FitContent` 让输入随内容增长。提示符只占据最后一条活动记录。详情、历史和输入各自拥有独立状态。

## 验证与 Windows 便携打包

```powershell
go mod verify
go vet ./...
go test -count=1 ./...
go test -count=1 -run '^$' . -args -native-host
```

### Windows x64 便携打包、安装、升级与回退

在 `desktop` 目录内执行仓库内置脚本可生成独立可解压运行的 Windows x64 便携包（自动按 `desktop/mygo.json` 嵌入 `assets/brand/doro.ico` 作为可执行文件图标，并生成 `BUILD.txt`、`快速开始.txt`、`sample.js`、`CLI.md`、`LICENSE`、`desktop/README.md`、`desktop/NOTICES.md`、`SHA256SUMS` 与 `.zip`）：

```powershell
pwsh -File scripts/pack-windows.ps1 -OutDir H:\Temp\doro-desktop-dist
# 若本机已有预编译的 mygo.exe，可通过 -MyGoPath 指定以跳过构建工具编译：
pwsh -File scripts/pack-windows.ps1 -OutDir H:\Temp\doro-desktop-dist -MyGoPath H:\Temp\doro-gui-365\mygo.exe
# 仅验证目录打包流程（跳过 .zip 压缩，与 CI 冒烟检查一致）：
pwsh -File scripts/pack-windows.ps1 -OutDir H:\Temp\doro-desktop-dist -SkipZip
```

- **构建依赖与版本**：Go 1.27.3 或更高版本（windows/amd64，无需 CGO）、MyGo `v1.0.0-beta.15`、CrychicUI `v1.1.1`。产物不含密钥、自动启动项或已保存对话，未签名。
- **安装（免安装便携运行）**：校验 `.zip.sha256` 或解压后目录内 `SHA256SUMS`，直接运行 `doro Desktop.exe`。首次启动若无已保存的工作区状态，会在启动时的当前目录创建默认项目；已有工作区状态时将恢复上次打开的项目与窗口，可在左侧栏点击「添加项目」切入新工作区。
- **升级**：关闭所有运行中的 `doro Desktop.exe`，将新版本压缩包解压到**新目录**并启动。用户模型配置（`CLI.md`）与窗口布局/项目索引（用户配置目录下 `doro/`）自动沿用。
- **回退**：关闭新版本，直接运行旧目录中的 `doro Desktop.exe` 即可；切换版本不删除已有用户配置或归档快照。

普通测试用 MyGo 的内存渲染与真实 JS VM，覆盖连续执行、折叠轨迹与失败跳转（`Ctrl+E`）、停止恢复、窗口切换、抽屉、字号和一万条混合变高记录（`TestMixed10000`）。可将 `DORO_GUI_TEST_IMAGES` 指向已有目录保存测试截图。最后一条命令在 Windows 上单独启动隐藏的原生窗口，验证创建、缩放和退出。注入中文文本不能替代实际输入法候选框、组合态与上屏操作验收。

### 可选的本机 Magpie 验收

测试显式启用后才会发送模型请求并消耗对应额度。默认测试使用模拟客户端。单独在当前 PowerShell 进程设置 `DORO_GUI_TEST_MAGPIE_MODEL` 为 `magpie models` 中可用的模型标识，网关需在回环地址的 3425 端口提供兼容接口。所有本机实测均使用 `t.TempDir()` 临时工作区与临时用户配置目录，且仅批准与固定安全样例逐字匹配的 JS 代码。

```powershell
$env:DORO_GUI_TEST_MAGPIE_MODEL = "remote-magpie/group/deepseek-v4.1-flash"
go test -count=1 -v -run '^(TestLocalMagpie|TestLocalMagpieChart|TestLocalMagpieFullCollaboration)$' .
go test -count=1 -v -run '^$' . -args -native-agent
```

`TestLocalMagpieFullCollaboration` 覆盖完整人机协作链路：人准备 JS 数据 -> AI 引用变量绘制图表 -> 点击数据点生成追问 -> Agent 发起结构化 `ask_view` 表单 -> 人提交表单 -> JS 消费真实返回值计算 -> 切换第二项目验证隔离 -> 归档关闭重启并选择性恢复变量。

### 可选 WebView2 原型

实际桌面应用不创建 WebView。仅在 Windows 上用 `go test -count=1 -run '^$' . -args -native-web` 复现独立试验。它加载固定的本地静态页面，禁用受信任绑定，不接受外部 HTML。实测该页面可加载，但进程退出时出现 `0xC0000409`。独立于 doro 的 MyGo beta.15 与 beta.17 最小程序也能复现。需在 #374 中解决退出问题，另行验证脚本、导航、网络和宿主隔离，才能开放可执行画布。

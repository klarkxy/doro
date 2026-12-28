# doro 桌面端

在 PowerShell 里进入 `desktop`，使用 Go 1.27.3 或更高版本运行。普通 `doro` 和 `mode` 的构建无需桌面工具链。

```powershell
go run .
go build -trimpath -ldflags="-H windowsgui" -o "$env:TEMP/doro-desktop.exe" .
```

桌面启动沿用 [doro 的模型与工作区配置](../CLI.md)，不启动终端向导。配置有效时提示符默认使用 AI 模式。未配置模型时直接进入 JS。配置错误时回退到没有外部模块的 JS 窗口，修正配置后新建窗口即可重试。每个窗口拥有独立的 VM、草稿、输入历史和执行记录。退出应用会释放所有 VM。

## 模型与权限

按 Ctrl+/ 或点击提示符切换 AI 和 JS，两套草稿与历史独立。点击顶栏模型名称可搜索同一连接已配置的模型。模型明确支持推理时可在这里调整推理强度。设置只影响当前窗口的后续请求。切换模型会重新解析所选模型的配置，不改用户配置文件。

正常启动沿用本机交互命令的能力与路径保护。请注意，用户在 JS 中直接提交的程序可读写文件和运行本机命令。模型申请执行 run_code 时会原地展示代码和输入参数，每次都需单独确认。授权一次覆盖整段程序，子进程不受操作系统沙箱隔离。用户追问默认按文本回答，仅在明确勾选后才按 JS 求值。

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
| Ctrl+N | 新建窗口 |
| Ctrl+B / Ctrl+I | 切换项目导航 / 窗口详情 |
| Ctrl+End | 回到活动提示符 |

拖动两侧分隔条调整宽度，双击恢复。窄屏用抽屉。右侧可调整界面缩放、代码字号和恢复默认布局。布局文件在用户配置目录的 `doro/layout.json`，其中不写入代码和执行结果。

## 组件边界

桌面端是独立的 Go 模块。通过 `internal/console` 接收结构化事件，直接使用 `internal/window`，不解析终端显示文本。业务状态留在 Go，传入 UI 的回调只在主线程更新信号。关闭窗口时取消执行并释放 VM。

- MyGo `v1.0.0-beta.15` 和 CrychicUI `v1.1.1` 在 Windows 上用 Go 1.27.4 编译通过。两者均采用 MIT 许可证，随附声明见 [NOTICES.md](NOTICES.md)。升级时先实编，MyGo beta.17 与此版 CrychicUI 的 data/property_grid.go 类型不兼容。
- 默认组件库是 CrychicUI。复用桌面导航、图标和交互反馈。应用关闭其音效，动效沿用系统偏好。视图由宿主注册、卸载，注册函数仅给可信桌面代码使用。
- 原型对照中，`data.VirtualList` 能展示多行记录，但不开放跟随末尾和定位接口。`code.CodeEditor` 预设高度且始终显示状态栏。只读 `editor.State` 与 `SetBlocks` 组合也能在原文不变时编辑嵌入的草稿，但需要额外维护文档行与执行记录的映射。
- 中央文档使用相同引擎的 `ui.List` 和 `editor.View`，按记录 ID 虚拟化，`FitContent` 让输入随内容增长。提示符只占据最后一条活动记录。详情、历史和输入各自拥有独立状态。

## 验证

```powershell
go mod verify
go vet ./...
go test -count=1 ./...
go test -count=1 -run '^$' . -args -native-host
```

普通测试用 MyGo 的内存渲染与真实 JS VM，覆盖连续执行、停止恢复、窗口切换、抽屉、字号和一万条变高记录。可将 `DORO_GUI_TEST_IMAGES` 指向已有目录保存测试截图。最后一条命令在 Windows 上单独启动隐藏的原生窗口，验证创建、缩放和退出。注入中文文本不能替代实际输入法候选框、组合态与上屏操作验收。

### 可选的本机 Magpie 验收

测试显式启用后才会发送模型请求并消耗对应额度。默认测试使用模拟客户端。单独在当前 PowerShell 进程设置 `DORO_GUI_TEST_MAGPIE_MODEL` 为 `magpie models` 中可用的模型标识，网关需在回环地址的 3425 端口提供兼容接口。两条测试都使用临时工作区，且仅允许与测试样例完全匹配的一段 JS。

```powershell
go test -count=1 -v -run '^TestLocalMagpie$' .
go test -count=1 -v -run '^$' . -args -native-agent
```

第一条用 MyGo 内存渲染、键盘和鼠标事件，第二条在 Windows 隐藏窗口中驱动原生事件循环。

### 可选 WebView2 原型

实际桌面应用不创建 WebView。仅在 Windows 上用 `go test -count=1 -run '^$' . -args -native-web` 复现独立试验。它加载固定的本地静态页面，禁用受信任绑定，不接受外部 HTML。实测该页面可加载，但进程退出时出现 `0xC0000409`。独立于 doro 的 MyGo beta.15 与 beta.17 最小程序也能复现。需在 #374 中解决退出问题，另行验证脚本、导航、网络和宿主隔离，才能开放可执行画布。

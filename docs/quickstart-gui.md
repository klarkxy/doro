# Quickstart: Windows 桌面端 (`doro Desktop`)

`doro Desktop` 是基于 MyGo + CrychicUI 构建的原生 Windows x64 图形客户端，免安装便携分发，直接对接 `internal/window` 共享常驻 JS 窗口（不解析终端文本，v0.1 不启用 WebView2）。

> 另见：[桌面端详细说明](../desktop/README.md) · [第三方许可声明](../desktop/NOTICES.md) · [升级与回退](upgrade-and-rollback.md)

## 1. 下载、校验与免安装解压

从 [GitHub Releases](https://github.com/klarkxy/doro/releases) 下载对应版本的 Windows 便携包及校验文件：

- `doro-desktop-windows-amd64-<version>.zip`
- `doro-desktop-windows-amd64-<version>.zip.sha256`（或总校验文件 `SHA256SUMS.txt`）

在 PowerShell 中核对哈希后解压到一个**全新的独立目录**并直接运行 `doro Desktop.exe`：

```powershell
# 校验压缩包哈希（与 .zip.sha256 或 SHA256SUMS.txt 比对）
Get-FileHash .\doro-desktop-windows-amd64-v0.1.0.zip -Algorithm SHA256
Get-Content .\doro-desktop-windows-amd64-v0.1.0.zip.sha256

# 解压到新目录并启动
Expand-Archive .\doro-desktop-windows-amd64-v0.1.0.zip -DestinationPath .\doro-desktop-v0.1.0
# 进入解压出的文件夹运行 doro Desktop.exe
```

解压目录内还附带 `SHA256SUMS`、`BUILD.txt`、`快速开始.txt`、`sample.js`、`CLI.md`、`LICENSE`、`desktop/README.md` 与 `desktop/NOTICES.md`。便携包不含任何密钥、自启动项或历史对话（当前未签名）。

## 2. 应用内首次模型引导与连通性测试（无需手写 JSON）

首次启动且尚未配置模型时，桌面端提供**应用内首次配置引导**：

1. 选择模型协议（`openai` / `openai-responses` / `anthropic`）、填写网关 `Base URL`、掩码输入 `API Key` 与模型名（支持从网关拉取模型列表）。
2. 点击 **「测试连接」** 发起实时连通性探针；探针通过后再保存，配置将以原子方式写入用户级配置文件（`0600` 权限），不会把任何密钥写进项目目录或解压目录。
3. 若已有损坏的用户配置文件，保存前会自动备份原文件且绝不在报错界面中泄露密钥明文。
4. **纯 JS 回退**：如果暂不配置模型（跳过引导）或配置存在错误，应用会直接回退到可用的纯 JS 窗口；修好配置后按 `Ctrl+N` 新建窗口即可恢复 AI 模式。

## 3. 打开项目与日常窗口操作

- **添加项目**：点击左侧栏 **「添加项目」**，通过 Windows 原生文件夹选择器选定项目根目录。每个项目拥有独立的工作区、窗口列表、权限边界与归档隔离。
- **新建与切换**：
  - `Ctrl+N`：在当前项目新建独立窗口（各自拥有独立 JS VM、草稿与输入历史）。
  - `Ctrl+/`：在 AI 模式与 JS 模式之间切换（两套草稿与历史互不覆盖）。
  - `Ctrl+J`：打开「变量与结果」面板，按需展开只读对象树或点击插入变量名到草稿。
  - `Ctrl+B` / `Ctrl+I`：切换左侧项目导航 / 右侧窗口详情；`Ctrl+E` 跳转到失败步骤。
- **重开归档会话与对账横幅**：重新打开已归档的窗口时，若磁盘文件在休眠期间发生外部改动或有已停止的后台进程，窗口顶部会显示清晰的 `reconcile` 提示横幅。

## 4. 实时查看 Diff 与冲突安全撤销

当你在当前窗口（无论是手动 JS 还是 Agent 协作）修改了项目文件后：

1. 点击顶栏预览区域切到右侧 **「本次变更」** 面板，查看本次会话修改的所有文件、增删行数、完整 unified diff 与行动回执状态徽章。
2. 点击单文件旁的 **「撤销」** 按钮即可调用 `session.undo(path)` 回滚该文件——操作期间**绝不覆盖你正在编辑的 JS 或 AI 草稿**。
3. **冲突保护**：若目标文件在写入后已被其他编辑器修改（外部漂移 `external_drift`），撤销操作会明确提示冲突并拒绝覆盖，避免丢失你的手动修改。

## 5. 原位按操作审批与掩码秘密输入

- **默认 `mutating` 审批**：与 CLI 默认 `yolo` 不同，Desktop GUI 默认开启更安全的写/命令级派发审批（`mutating`）。每当模型准备执行 `run_code` 或在运行时触发文件写删/命令执行时，窗口都会在原地呈现**一次性确认卡片**（历史记录卡片不可重复点击），清晰展示脱敏后的代码、动作目标、引用的秘密环境变量名与边界说明；拒绝或关闭窗口保证产生 **0 副作用**。
- **掩码秘密输入**：当脚本或 Agent 调用 `user.ask("...", { secret: true })` 时，桌面端弹出掩码密码输入框（`Password` 模式），输入值不写入历史，若中途取消、超时或切换窗口会自动清空未提交的输入缓冲；提交后以不透明 `SecretHandle` 进入当前窗口 `Vault`，仅能定向传给命令的 `secretEnv`。
- **诚实安全边界**：`PathGuard` 仅是宿主内路径护栏而非操作系统沙箱；一旦允许执行 `exec`/`$`，子进程不受 OS 沙箱隔离。

## 6. 数据、图表与交互表单协作

Desktop GUI 保留了 doro 特色的「共享窗口数据 → 原生图表/表单协作」闭环：

1. 把解压目录中的 `sample.js` 粘贴到 JS 提示符并按 `Ctrl+Enter`，立即在记录流中渲染原生 `deepui` 指标卡与折线图。
2. 点击任意数据点并点击 **「追问这个点」**，问题会自动追加到 AI 草稿（不会自动发送，也不影响 JS 草稿）。
3. 点击 **「查看数据」** 切换为可排序表格并支持 **「复制表格」** 为 Markdown；需要人工选择或填参时，Agent 也可发起原生 `show_view` / `ask_view` 交互表单并将结果返回到同一 JS 窗口继续计算。

## 7. 升级、数据保留与从旧版 `workspace.json` 回退

- **升级**：关闭所有运行中的 `doro Desktop.exe`，将新版压缩包解压到**新的目录**启动即可（不要直接覆盖旧目录，方便随时回退）。用户模型配置、窗口布局（`layout.json`）与项目工作区索引（`workspace.json`）均保存在用户配置目录的 `doro/` 下，自动沿用。
- **旧版 `workspace.json` 自动迁移**：如果旧版本 `workspace.json` 中存在已移除的 `presets` / `pr` 字段，新版启动时会安全迁移映射为对应的 `host_caps` / `hc`（例如 `readonly` → `fs:read`、`coding` → `fs,exec`），绝不会静默扩大权限。
- **回退**：关闭新版 `doro Desktop.exe`，直接运行旧目录中的旧版 `doro Desktop.exe` 即可。详细回退与故障恢复清单见 [升级与回退指南](upgrade-and-rollback.md)。

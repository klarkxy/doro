# Quickstart: ACP (`doro acp`)

`doro acp` 通过标准 ACP（Agent Client Protocol）stdio 协议把 `doro` 接入支持 ACP 的编辑器（Zed、VS Code Insiders `formulahendry.acp-client` 等）。与 `doro mcp` 一样，`doro acp` **默认零主机能力（`host_caps: []`）**，仅在显式配置 `--cap` 或用户级 `host_caps` 后才开放文件与命令执行，并始终只向模型暴露单一工具 `run_code`。

> 另见：[Zed 模板](../integrations/acp/zed.settings.example.json) · [VS Code ACP 模板](../integrations/acp/vscode-acp.settings.example.json) · [CLI 契约](../CLI.md) · [升级与回退](upgrade-and-rollback.md)

## 1. 安装 `doro` 并配置模型

1. 按 [安装与校验](../README.md#安装与校验) 下载并校验对应平台的 `doro` 二进制，确保 `doro` 已在系统 `PATH` 中（或在编辑器配置中填绝对路径）。
2. `doro acp` 需要模型配置。最简单的方式是在终端执行一次交互式 `doro` 完成首次引导（以不回显方式写入用户级配置文件 `~/.doro/config.json` 或 `<UserConfigDir>/doro/config.json`），或通过环境变量配置（例如 `DORO_PROTOCOL`、`DORO_MODEL`、`DORO_BASE_URL`、`DORO_API_KEY`）。
3. **禁止在工作区 `.doro.json` 中写入 `api_key`、`base_url`、`host_caps`、`trust_mode` 或 `extra_secret_env_vars`**——`doro acp` 在每次 `session/new` 时都会严格校验 `<cwd>/.doro.json`，遇到提权或密钥字段会立即拒绝。

## 2. 显式选择主机能力与审批模式

`doro acp` 默认 `host_caps: []`（仅纯 JS 计算，未授权文件或命令调用会返回明确提示）。开发任务需显式传入 `--cap`：

- **开发档（推荐带按操作确认）**：`doro acp --cap fs,exec --confirm`（等价于按次确认外加 `--approval mutating` 派发期审批；写文件、删文件与执行命令前均通过 ACP `session/request_permission` 请求确认）。
- **只读档**：`doro acp --cap fs:read --confine-workdir`（仅允许读取与检索工作区内文件，禁写禁命令）。
- 也可通过 `--approval <yolo|mutating|all|readonly>` 精细控制派发期确认策略；通过 `--secret-env <VAR>` 或用户级配置 `extra_secret_env_vars` 隐藏额外开发凭据。

> **诚实安全边界**：`PathGuard` 仅是进程内路径护栏而非操作系统沙箱；一旦启用 `exec`（含 `fs:read,exec`），窗口绝非只读模式，子进程内部的文件和网络访问不受 OS 沙箱隔离。

## 3. 注册到 Zed 与 VS Code Insiders

### Zed (`settings.json`)

打开 Zed 设置文件（Windows：`%APPDATA%\Zed\settings.json`；macOS / Linux：`~/.config/zed/settings.json`），参考并合并仓库模板 [`integrations/acp/zed.settings.example.json`](../integrations/acp/zed.settings.example.json)：

```json
{
  "agent_servers": {
    "doro (dev)": {
      "type": "custom",
      "command": "doro",
      "args": ["acp", "--cap", "fs,exec", "--confirm"]
    },
    "doro (readonly)": {
      "type": "custom",
      "command": "doro",
      "args": ["acp", "--cap", "fs:read", "--confine-workdir"]
    }
  }
}
```

保存后在 Zed 的 Agent Panel 选择 **doro (dev)** 或 **doro (readonly)** 新建对话即可。

### VS Code Insiders（`formulahendry.acp-client`）

安装扩展 `formulahendry.acp-client` 后，在用户 `settings.json` 中合并 [`integrations/acp/vscode-acp.settings.example.json`](../integrations/acp/vscode-acp.settings.example.json)：

```json
{
  "acp.autoApprovePermissions": "ask",
  "acp.agents": {
    "doro (dev)": {
      "command": "doro",
      "args": ["acp", "--cap", "fs,exec", "--confirm"]
    },
    "doro (readonly)": {
      "command": "doro",
      "args": ["acp", "--cap", "fs:read", "--confine-workdir"]
    }
  }
}
```

> 保持 `"acp.autoApprovePermissions": "ask"`，确保每次文件写入或命令执行都会由编辑器弹出权限确认；如果 `doro` 不在编辑器的 `PATH` 中，把 `"command"` 替换为 `doro` 二进制的完整路径。

## 4. 启动前自检

在目标项目根目录运行：

```sh
doro acp --help
doro doctor --workdir . --cap fs,exec
```

核对：
1. `config` / `model` 为 `PASS`（若未配置模型，`doro acp` 会在初始化或建会话时报错）。
2. `workdir` 与 `capabilities` 为 `PASS`。
3. 确认未误传已移除的 `--preset` 参数。

## 5. 完成第一次「编辑 + 测试」任务

在编辑器中选中 **doro (dev)** 打开一个项目目录，发起类似任务：

> “检查 `internal/foo` 下的失败测试，修复后运行 `go test ./internal/foo` 并汇总修改。”

运行期间你将看到：
1. **按会话独立加载项目上下文**：每次 `session/new` 会为当前 `cwd` 独立解析项目根目录与级联 `AGENTS.md`（仅作只读规范参考，绝不放宽权限；并行打开两个不同项目时，它们的指令、diff、Secret Vault、后台进程与历史完全隔离）。
2. **派发期按操作确认**：在 `fs.write` / `fs.edit` / `fs.remove` / `exec.run` / `exec.start` 真正派发前，编辑器会收到 `session/request_permission` 卡片，清晰展示脱敏后的动作类型、目标路径/命令、引用的秘密环境变量名与边界说明；拒绝或取消保证产生 **0 副作用**。
3. **原生行内 Diff 与跳转定位**：文件写入/编辑后，ACP `ToolCallUpdate` 自动附带标准 `Diff` 内容块（脱敏且受字节预算约束）与 `ToolCallLocation`（文件路径与行号），可在 Zed / VS Code 中直接查看行内差异并点击跳转。
4. **行动回执与后台进程回收**：工具更新中附带脱敏的 `receipts` 状态摘要；使用 `exec.start` 启动的测试服务在 `session/close` 或编辑器断开 stdio 连接时会自动回收整棵进程树（0 孤儿进程）。

## 6. 取消续跑与已知限制

- **取消后在同一会话续跑**：点击编辑器的停止按钮触发 `session/cancel` 时，doro 先执行**软中断**，保留会话与已有变量；取消完成后可直接在同一会话继续提问。若中断发生在写入或外部命令执行中途，回执会明确标示 `HasUnknownWrite` 风险——请先让 Agent 核对磁盘或 `fs.diff()`，**不要盲目重放写入**。
- **诚实能力宣告（`InitializeResponse`）**：当前版本如实宣告 `LoadSession: false`、`McpCapabilities: {}`（不支持从 ACP 客户端侧热加载历史会话或动态注入 MCP Server）；需要跨重连持久化上下文请使用 `doro` TUI、Desktop GUI 或 `doro mcp` 命名窗口。
- **秘密输入（`user.ask(q, { secret: true })`）**：因为标准 ACP 交互问答通道无法保证无回显掩码，ACP 下调用 `user.ask(..., { secret: true })` 会**默认安全失败（fail-closed）**并返回 `ErrSecretInputUnavailable`，绝不通过明文对话回显密钥。如需向命令传递额外开发密钥，请在启动参数中传 `--secret-env MY_TOKEN` 或在用户级配置设置 `extra_secret_env_vars`。
- **无 Subagent 编排**：`doro acp` 不开放子 Agent 能力，多 Agent 编排权保留给外层编辑器或 Harness。

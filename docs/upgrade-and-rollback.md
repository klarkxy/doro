# 升级、停用、数据保留与回退指南

本文汇总 `doro` CLI/TUI、`doro mcp`、`doro acp` 与 `doro Desktop`（Windows 便携包）的升级、迁移、停用与回退步骤。所有迁移规则坚持**安全收窄（fail-closed）原则：绝不因兼容旧配置或旧归档而静默扩大权限**。

> 另见：[MCP 旧安装迁移](../integrations/MIGRATION.md) · [多宿主配置详表](../integrations/HOSTS.md) · [故障排查](../DOCTOR.md)

## 1. 升级前检查清单

1. **校验发布产物**：从 [GitHub Releases](https://github.com/klarkxy/doro/releases) 下载对应二进制或 Windows 桌面便携包后，先用 `SHA256SUMS.txt`（以及桌面包的 `.zip.sha256`）完成校验。
2. **保留旧版本副本（方便秒级回退）**：
   - CLI：升级前将旧二进制备份为 `doro.prev`（Windows 为 `doro.prev.exe`）。
   - Windows 桌面端：**始终解压到新目录**（如 `doro-desktop-v0.1.0\`），不要覆盖旧目录。
3. **停止正在运行的实例**：关闭所有运行中的 `doro Desktop.exe`，并重启挂载 `doro mcp` / `doro acp` 的外层编辑器或 Harness，以免旧进程占用文件或缓存旧工具描述。
4. **用户数据位置（升级与回退均不自动删除）**：
   - 用户级模型与入口配置：`~/.doro/config.json` 或系统用户配置目录 `<UserConfigDir>/doro/config.json`（及 `DORO_CONFIG` 指向路径）。
   - 冷归档快照：默认 `~/.doro/sessions/`（按 `ArchiveBoundary` 分目录/索引隔离）。
   - 桌面端布局与项目索引：`<UserConfigDir>/doro/layout.json`、`<UserConfigDir>/doro/workspace.json`。

## 2. 破坏性/重要变更迁移项

### 2.1 旧 `--preset` 与 `"presets"` → `--cap` 与 `"host_caps"`

旧 CLI 参数 `--preset`、JSON 字段 `"presets"` 以及窗口内 `require("coding")` / `require("readonly")` 均已移除：

| 旧写法（已移除，现报退出码 `2`） | 新写法（标准 `HostCaps`） | 说明 |
| --- | --- | --- |
| `--preset readonly` | `--cap fs:read --confine-workdir` | 只读文件与检索；MCP 只读建议再加 `--approval readonly` |
| `--preset coding` | `--cap fs,exec` | 文件读写 + 子进程命令（`exec` 自动包含 `env`） |
| `"presets": ["readonly"]` | `"host_caps": ["fs:read"]` | 适用于 MCP 配置文件；用户级 `config.json` 为按入口映射对象 |
| `"presets": ["coding"]` | `"host_caps": ["fs", "exec"]` | 严禁写入工作区 `.doro.json` |
| `require("coding")` / `require("readonly")` | `require("fs")`、`require("workspace")`、`require("exec")`、`require("$")`、`require("process")` | 宿主按已启用能力自动注入同名全局快捷方式（`cd`/`pwd` 来自 `workspace`） |

> 配置文件还启用了严格字段校验（`DisallowUnknownFields`）：任何拼写错误或未识别的 JSON 字段、重复下游 MCP 服务名、或工作区 `.doro.json` 中的提权/密钥字段（`host_caps`、`presets`、`trust_mode`、`approval`、`extra_secret_env_vars`、`api_key`、`base_url`、`workdirs`、`confine_workdir`、`mcp_servers` 等）都会直接报错且自动脱敏密钥。

### 2.2 旧 Skill 名称（`doro-code-mode` → `doro-mode`）

- 通用 Skill 路径已统一为 [`integrations/doro-mode/SKILL.md`](../integrations/doro-mode/SKILL.md)（与插件包内的 [`integrations/doro-plugin/skills/doro-mode/SKILL.md`](../integrations/doro-plugin/skills/doro-mode/SKILL.md) 保持字节级一致）。
- 若你之前在宿主的 skills 目录手动安装过 `doro-code-mode/SKILL.md`，请**先删除旧目录**再安装新版 `doro-mode/`，避免两份冲突指令同时进入模型上下文。

### 2.3 清理 Codex 与 Antigravity 的重复 MCP 注册

重复注册会导致外层 Agent 同时看到多个 `run_code` 工具并造成会话分裂。升级前后请核对：

- **Codex**：
  ```sh
  codex mcp list
  # 仅保留一个 doro 条目；如有历史重复名（如 doro-mode、jsmode）先移除：
  codex mcp remove <duplicate-name>
  ```
- **Antigravity**：
  - 插件包 `integrations/doro-plugin/` 与手动写入的 `mcp_config.json` **二选一**，不要同时启用。
  - 若从手动 `mcp_config.json` 切换到 `doro-plugin`，请先删除手动配置里的 `doro` / `mode` 条目再启用插件。
  - 若只需临时停用而不卸载，运行 `agy plugin disable doro`。

### 2.4 旧版桌面端 `workspace.json`（`presets`/`pr` → `host_caps`/`hc`）

- 旧版 `doro Desktop` 保存的 `<UserConfigDir>/doro/workspace.json` 中可能带有旧字段 `presets`（或短键 `pr`）。
- 升级后首次打开时，桌面端会将其映射为等价的 `host_caps` / `hc`（严格遵循最小权限等价，绝不把 `readonly` 升级为 `fs,exec`，也绝不自动授予未声明的能力）。
- **回退前建议**：如果计划在升级后又回退到仅识别旧字段的非常早期桌面预览版，建议在升级前先复制一份 `<UserConfigDir>/doro/workspace.json` 为 `workspace.json.bak`。

### 2.5 旧版冷归档（无 `ArchiveBoundary` 指纹）

- 新版物理冷归档按 **逻辑 `namespace` + 能力与资源边界指纹**（规范化工作区集合、`HostCaps`、`confine_workdir`、护栏规则、`modules_dir`、下游 MCP 目标身份）严格隔离。
- **为什么不会自动恢复旧版无指纹归档？** 如果允许一个 `--cap fs:read` 与 `--cap fs,exec` 会话共享旧归档，或自动挂载缺少边界信息的历史快照，就可能在不同项目或不同权限配置之间发生状态串台或权限误判。因此新版采取**安全隔离（fail-closed）**：旧归档文件仍安静留在 `~/.doro/sessions/` 磁盘上不会被删除，但不会自动作为新会话唤醒。
- **核对与取用**：
  - 使用 `doro mcp --config <cfg> --show-config` 或 `doro doctor --mcp-config <cfg>` 可核对当前生效的逻辑命名空间与归档作用域摘要。
  - 如需参考旧归档内容，旧归档是普通 UTF-8 JSON 文件，可直接在外部只读查看其中的 `history` 记录，但无需将其强行迁入新作用域。

## 3. 各入口停用与回退步骤

### 3.1 CLI / TUI（`doro`）

- **回退二进制**：关闭所有运行中的 `doro` 终端窗口，用备份的 `doro.prev`（或从 GitHub Releases 下载的旧版本二进制）替换当前 `doro`，执行 `doro version` 确认版本号。
- **验证**：运行 `doro doctor`（若回退到支持旧参数的旧版，再按需还原配置备份）。

### 3.2 MCP（`doro mcp`）

- **快速停用（零破坏）**：
  - Codex：在 `~/.codex/config.toml` 的 `[mcp_servers.doro]` 下设 `enabled = false`（或 `codex mcp remove doro`）。
  - Antigravity：执行 `agy plugin disable doro`。
  - 其他客户端（Claude Code / Cursor）：注释或移除 `.mcp.json` 中对应条目并重启客户端。
- **回退**：恢复旧版 `doro` 二进制（及必要时的旧配置模板），运行 `doro doctor --mcp-config ...` 验证，再重新启用客户端注册。

### 3.3 ACP（`doro acp`）

- **停用**：在 Zed 的 `settings.json` 移除或注释 `agent_servers` 中的 `"doro (dev)"` / `"doro (readonly)"`，或在 VS Code `settings.json` 中移除 `acp.agents` 对应条目。
- **回退**：替换回旧版 `doro` 二进制后重新打开编辑器会话即可。

### 3.4 Windows 桌面端（`doro Desktop`）

- **升级失败或需要回退**：
  1. 彻底关闭新版 `doro Desktop.exe`（确认任务管理器中无残留进程）。
  2. 如升级前备份了 `workspace.json.bak` 且回退目标是非常早期的旧版，先按需恢复 `<UserConfigDir>/doro/workspace.json`。
  3. 直接运行旧目录中的旧版 `doro Desktop.exe`。新版目录可直接删除，用户模型配置（`config.json`）、布局（`layout.json`）与历史归档（`~/.doro/sessions/`）均完好保留。
- **仅重置模型快照（源码构建场景）**：若仅是刷新 `internal/llm/models_snapshot.json` 导致异常，见 [README.md 回退方法](../README.md#模型能力快照modelsdev与依赖跟进)。

## 4. 升级后快速验收

完成升级后，按你使用的入口运行以下最小自检：

```sh
doro version
doro smoke
doro doctor                              # 检查默认用户/模型配置与隔离 stdio 探针
doro doctor --mcp-config <your-mcp.json> # 若使用 MCP 配置文件
doro doctor --workdir . --cap fs,exec    # 若使用 ACP 或 TUI 开发档
```

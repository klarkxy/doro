# Quickstart: MCP (`doro mcp`)

`doro mcp` 为任意支持 MCP stdio 的 Agent Harness（Codex、Antigravity、Claude Code、Cursor 等）提供单一工具 **`run_code`**——一个跨轮保留变量、工作目录与模块状态的常驻 JavaScript 窗口。`doro mcp` 不读取模型配置、stdout 仅输出 MCP JSON-RPC 协议帧，且**默认零模块（`host_caps: []`）**，所有主机能力均须显式授权。

> 另见：[多宿主配置详表](../integrations/HOSTS.md) · [模板与插件包](../integrations/README.md) · [升级与回退](upgrade-and-rollback.md) · [故障排查](../DOCTOR.md)

## 1. 干净安装与校验

从 [GitHub Releases](https://github.com/klarkxy/doro/releases) 下载对应平台的单文件二进制与 `SHA256SUMS.txt`：

```sh
# Linux / macOS
sha256sum -c --ignore-missing SHA256SUMS.txt   # macOS 使用 shasum -a 256 -c --ignore-missing SHA256SUMS.txt
chmod +x doro-linux-amd64 && mv doro-linux-amd64 /usr/local/bin/doro
doro version
```

```powershell
# Windows (PowerShell)
Get-FileHash .\doro-windows-amd64.exe -Algorithm SHA256
# 核对 SHA256SUMS.txt 中对应哈希后加入 PATH 并重命名为 doro.exe
doro version
```

从源码构建（Go >= 1.27，纯 Go `CGO_ENABLED=0`）：

```sh
CGO_ENABLED=0 go build -o doro .
./doro version
```

## 2. 选择能力配置：只读审查 vs 开发修改

`doro mcp` 默认零主机能力，也不继承用户级 `config.json` 中的 `host_caps`。请按场景二选一（严禁使用已移除的 `--preset` / `"presets"`）：

| 档位 | 启动命令 / 模板 | 开放能力 | 适用场景 |
| --- | --- | --- | --- |
| **只读审查（推荐起步）** | `doro mcp --config integrations/doro.mcp.readonly.example.json`<br>或 `doro mcp --cap fs:read --workdir . --confine-workdir --approval readonly` | `fs:read`（仅 `read`/`list`/`grep`/`glob`/`stat`/`diff`），目录锁定在工作区，禁写禁命令 | 代码阅读、检索、审计、日志统计 |
| **开发修改（Dev）** | `doro mcp --config integrations/doro.mcp.example.json`<br>或 `doro mcp --cap fs,exec --workdir .` | `fs,exec`（自动含 `env`），含受控文件编辑、diff/undo 与子进程/`exec.start` | 端到端改代码、跑测试、启动临时服务 |

> **诚实安全边界**：`PathGuard` 是宿主进程内的路径护栏（默认保护 `.git/`、`.env`、用户级配置、归档目录与常见凭据文件），**不是操作系统沙箱**。一旦启用 `exec`（包括 `fs:read,exec`），窗口**绝非只读模式**，子进程内部的文件和网络访问不受 OS 沙箱约束。

> **关于 MCP 下的 `--approval`**：`doro mcp` 没有交互式人工审批通道。如果配置了 `--approval mutating` 或 `--approval all`，任何需审批操作都会以结构化 `status: "approval_required"`（`ErrNoChannel`）明确拒绝并产生 **0 副作用**；需要只读阻断写入请用 `--cap fs:read --approval readonly`，需要在外部 Harness 授权下执行开发任务请使用默认 `yolo` 并结合 `--confine-workdir` 与上游宿主工具审批。

## 3. 注册到 Codex 与 Antigravity（避免重复注册）

**务必只保留一种注册来源**（例如只用插件包或只用手动 `mcpServers`，不要同时注册两个同名或重复的 `doro` / `mode` 服务）。

### Codex

```sh
# 1. 先检查现有注册，避免重复
codex mcp list

# 2a. 只读审查档
codex mcp add doro -- doro mcp --cap fs:read --workdir . --confine-workdir --approval readonly

# 2b. 或开发档（二选一，勿重复添加）
codex mcp add doro -- doro mcp --cap fs,exec --workdir .
```

也可直接在 `~/.codex/config.toml` 管理（详见 [`integrations/HOSTS.md`](../integrations/HOSTS.md)）。如需让 Codex 遵循工作流，将 [`integrations/doro-mode/SKILL.md`](../integrations/doro-mode/SKILL.md) 安装到 Codex 的 skills 目录（目录名必须为 `doro-mode`，不要与旧 `doro-code-mode` 共存）。

### Antigravity（Agent Plugins 1.1.0）

仓库内置符合 Agent Plugins 1.1.0 规范的插件包 [`integrations/doro-plugin/`](../integrations/doro-plugin/README.md)（内含 `plugin.json`、`mcp.json`、`rules/AGENTS.md` 与 `skills/doro-mode/SKILL.md`）：

- **方式 A（推荐，插件包）**：通过 Antigravity Plugins Manager 安装 `integrations/doro-plugin/`（默认 dev 档 `--cap fs,exec`；如需只读档，在安装后将 `mcp.json` / `mcp_config.json` 的参数调整为 `--cap fs:read --confine-workdir --approval readonly`）。
- **方式 B（仅手动 MCP 配置）**：若直接将 [`integrations/.mcp.json`](../integrations/.mcp.json) 合并进宿主 `mcp_config.json`，请**不要**同时启用 `doro-plugin`，否则会出现重复工具定义。

## 4. 离线自检（`doro doctor` 与 `--show-config`）

在接入前，用与目标入口一致的参数运行静态配置检查与隔离 stdio 探针（不会启动下游 MCP 或执行用户脚本）：

```sh
# 查看生效配置（核对 host_caps、approval、archive_scope 与 project_context 摘要）
doro mcp --config integrations/doro.mcp.example.json --show-config

# 离线全检：配置严格校验 + 归档作用域 + 隔离 stdio 探针（单工具 run_code 与两轮复用）
doro doctor --mcp-config integrations/doro.mcp.example.json
```

确认输出全部为 `PASS`（退出码 `0`）。若配置文件包含未知 JSON 字段、重名下游服务、旧 `"presets"` 或工作区 `.doro.json` 提权字段，启动和 `doctor` 均会立即以脱敏后的字段级错误拒绝。

## 5. 完成第一次「读取 → 修改 → 核对 Diff → 跑测试」

在外部 Agent 中通过同一命名 `session` 连续调用 `run_code`：

**第 1 轮：读取文件并保存版本基准**

```js
const doc = await fs.read("README.md")
return { bytes: doc.bytes, version: doc.version, head: doc.content.slice(0, 120) }
```

**第 2 轮：带乐观锁编辑并先检查 diff，再运行测试**

```js
// dryRun 可先预览而不落盘；正式编辑传入 expectedVersion 防并发覆盖
await fs.edit("README.md", {
  expectedVersion: doc.version,
  edits: [{ target: "旧文本", replacement: "新文本" }]
})
const diff = await fs.diff("README.md")
const test = await exec.run("go", ["test", "-count=1", "./..."])
return {
  additions: diff.additions,
  deletions: diff.deletions,
  unified: diff.unified,
  testExit: test.exitCode
}
```

**关键结构化回执说明**：
- **`receipts`**：每次发生文件修改、命令执行或下游调用时，`run_code` 结果自动附带受控脱敏的行动回执（`total`、`completed`、`failed`、`denied`、`unknown`、`has_unknown_write`、`mutated_paths`）。若出现超时或断连导致 `has_unknown_write: true`，**绝不要盲目重放写入**，先读取文件或 `await fs.diff()` 核对磁盘实际状态。
- **`diff_summary`**：本轮修改文件后回执包含紧凑 `diff_summary`，需要完整 unified diff 时在窗口内调用 `await fs.diff(path)` 按需钻取，避免把大段 diff 直接灌入上下文。
- **后台服务（`exec.start`）**：需要启动 dev server 验证接口时，使用 `exec.start` → `exec.waitReady` → `exec.logs` → `exec.stop`；即使会话关闭、重置、归档驱逐或 MCP 服务退出，所有后台进程树都会被确定性清理（0 孤儿进程）。
- **两拍归档唤醒与 `reconcile`**：空闲命名窗口冷归档后，下次调用会返回 `status: "session_archived"`（**第 1 拍不执行本次代码**），并在 `reconcile` 中报告自归档以来磁盘发生的外部改动、缺失文件、已停止后台进程及未恢复绑定；检查后再发下一轮即可在新 VM 续跑。

## 6. 升级、停用与回退

- **升级**：替换 `doro` 二进制后重新运行 `doro doctor --mcp-config ...`，重启外部宿主使工具描述与启动摘要刷新。
- **停用（不删配置）**：
  - Codex：在 `~/.codex/config.toml` 对应 `[mcp_servers.doro]` 段落设置 `enabled = false`（或 `codex mcp remove doro`）。
  - Antigravity：运行 `agy plugin disable doro`（或停用对应插件）。
- **回退**：换回旧版 `doro` 二进制并重新启用即可；归档按能力边界指纹隔离，不会破坏已有用户配置。完整迁移与回退清单见 [升级与回退指南](upgrade-and-rollback.md) 与 [旧安装迁移指南](../integrations/MIGRATION.md)。

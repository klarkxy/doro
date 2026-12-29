# Quickstart: 终端窗口 TUI (`doro`)

直接运行 `doro` 即可打开 IPython 式滚动终端窗口：没有固定底部输入框、不接管全屏、内容留在终端滚动历史里。**不再设有单独的 `doro code` 子命令（[#57](https://github.com/klarkxy/doro/issues/57)）**——编程、文件编辑、查看 diff、启动后台服务与多轮探索都直接在同一个 `doro` 窗口里完成。

> 另见：[命令行设计](../CLI.md) · [API 参考](../API.md) · [故障排查](../DOCTOR.md) · [升级与回退](upgrade-and-rollback.md)

## 1. 安装与首次配置模型

1. 按 [安装与校验](../README.md#安装与校验) 安装 `doro` 二进制并验证 `doro version`。
2. 在项目目录运行 `doro`：
   - **首次运行未配置模型时**：可按终端引导完成供应商、Base URL、模型名与 API Key 设置（API Key 输入全程无回显，写入用户级配置 `~/.doro/config.json` 或 `<UserConfigDir>/doro/config.json`，不进入 JS 窗口或项目目录）。
   - **跳过模型配置（或运行 `doro repl`）**：直接进入纯 JS 常驻窗口，无需任何账号或网络即可使用 `fs`、`exec`/`$` 与窗口变量。

## 2. 在 JS 与 AI 之间切换

- **`Ctrl+/`**（或快捷指令 `.mode ai` / `.mode js`）：在 AI 提示符与 JS 提示符之间切换，保留窗口内所有共享变量与编号结果（`_` / `_n`）。
- **所有输入保持合法 JS**：在 JS 模式下，只包含纯注释（`// 帮我把 failures 写进 report.json` 或 `/* ... */`）的提交会自动作为 `await doro.ask("...")` 发给 Agent；包含任意 JS 语句的提交则直接求值，不会误触发模型。
- 在窗口里可直接与 Agent 共享状态：先在 JS 里算好 `const rows = ...`，再切 AI 让它基于 `rows` 修改代码，无需在对话里重复粘贴数据。

## 3. 能力边界（`--cap`）与按操作确认（`--approval` / `--confirm`）

本机直接启动的 `doro` 默认启用 `fs,exec`（自动含 `env`）与 `approval: yolo`。按需要收紧权限：

```sh
# 推荐用于日常受控开发：写文件、删文件、运行命令前弹出交互确认卡片
doro --approval mutating
# 或简写（同时要求确认）
doro --confirm

# 只读探索模式：锁定工作区，仅允许读文件/检索/diff，拒绝写入与命令
doro --cap fs:read --confine-workdir --approval readonly

# 所有宿主动作（含读取）都逐次确认
doro --approval all
```

- 确认卡片会以脱敏形式展示动作类别、目标路径/命令、引用的秘密环境变量名与边界提示；仅支持单次允许（`y`/`yes`）或单次拒绝（`n`/`no`/`Esc`/`Ctrl+C`，无持久放行规则），拒绝产生 **0 副作用**。
- **诚实安全边界**：`PathGuard` 是宿主内路径护栏（默认保护 `.git/`、`.env`、用户级配置、冷归档与常见凭据文件），**不是操作系统沙箱**；启用 `exec`（含 `fs:read,exec`）后绝非只读模式，子进程内部访问不受 OS 沙箱约束。

## 4. 查看变更与冲突检测撤销（`.diff` / `.undo`）

在窗口内随时核对本次任务的文件变更，或安全撤销单文件修改：

- **快捷命令**：
  - `.diff`（或 `.diff path/to/file`）：查看当前任务追踪到的文件增删行数与 unified diff。
  - `.undo`（或 `.undo path/to/file`）：撤销本会话追踪的修改。撤销前会对比当前磁盘内容哈希——若文件已被外部编辑器改动（`external_drift`），默认拒绝覆写并提示冲突，防止误丢人工改动。
- **等价 JS 接口**（人与 Agent 共用）：
  ```js
  await fs.diff()                 // 列出本次会话全部变更摘要
  await fs.diff("internal/a.go")  // 查看单文件完整 unified diff、can_undo 与 external_drift
  await session.undo("internal/a.go")
  ```

## 5. 管理后台开发服务（`exec.start`）

无需另开终端即可启动测试服务器、等待就绪、查日志并自动清理：

```js
const srv = await exec.start("go", ["run", "./cmd/server"], { cwd: "." })
await exec.waitReady(srv.id, { pattern: "listening on", timeoutMs: 15000 })
// 注意：waitReady 超时不会杀死进程，可检查 logs 决定继续等待或停止
const logs = await exec.logs(srv.id, { tailLines: 50 })
// ... 跑集成测试 ...
await exec.stop(srv.id)
```

- 完整后台进程接口包括 `exec.start`、`exec.status`、`exec.logs`、`exec.waitReady`、`exec.waitExit`、`exec.stop`、`exec.restart`、`exec.list`。
- 即使忘记手动 `exec.stop()`，在执行 `session.reset()`、`session.close()`、归档驱逐或退出 `doro` 时，宿主都会自动终止整棵进程树（**0 孤儿进程**）。

## 6. 安全传递秘密（无回显输入与 `--secret-env`）

1. **模型 API Key 永不进入窗口**：`DORO_API_KEY`、`OPENAI_API_KEY`、`ANTHROPIC_API_KEY`、`GEMINI_API_KEY` 等模型密钥自动从 `process.env` 和子进程环境中剔除，且在输出与确认卡片中自动脱敏为 `***`。
2. **额外开发秘密（`--secret-env` / `extra_secret_env_vars`）**：
   ```sh
   doro --secret-env GITHUB_TOKEN --secret-env DB_PASSWORD
   ```
   指定变量会从 `process.env` 隐藏并移入当前窗口私有的 `Vault`（也可在用户级 `config.json` 配置 `extra_secret_env_vars`；工作区 `.doro.json` 严禁配置该字段）。
3. **交互式秘密输入（`user.ask(..., { secret: true })`）**：
   ```js
   const tok = await user.ask("输入临时测试令牌：", { secret: true })
   // TUI 在 TTY 下关闭终端回显，且绝不写入输入历史；返回不可序列化的不透明 SecretHandle
   await exec.run("curl", ["-sS", "http://127.0.0.1:8080/health"], {
     secretEnv: { API_TOKEN: tok }
   })
   ```
   `SecretHandle` 不可被 `JSON.stringify` / `String()` 打印原值，只能定向注入 `exec.run` / `exec.start` / `` $ `` 的 `secretEnv`（且禁止注入模型 API Key）。

## 7. 第一次完整「读取 → 编辑 → 测试 → 压缩」演练

```sh
doro --approval mutating
```

1. 切到 AI 模式（或输入纯注释）：
   `// 阅读 main.go 和测试，添加一个健康检查函数并运行 go test ./...`
2. 审核弹出的确认卡片，批准文件编辑（`fs.edit` 支持 `expectedVersion`、`dryRun` 与多处 `edits` 原子替换）与测试命令（`exec.run`）。
3. 输入 `.diff` 检查完整变更；若想回退某个文件，输入 `.undo <path>`。
4. 运行 `Ctrl+C` 体验**软中断**：首次按下会中止当前执行而**保留窗口变量**；连续按下或宽限期满无法停止时才会硬销毁并重建 VM。
5. 长任务上下文增长时，调用 `await doro.compact()` 触发面向开发的任务状态检查点压缩，保留已修改文件、最近命令与关键结论。

> 升级、旧 `--preset` 迁移与回退步骤见 [升级与回退指南](upgrade-and-rollback.md)。

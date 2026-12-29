# 用 `doro doctor` 排查接入问题

[首页](README.md) · [命令行设计](CLI.md) · [快速开始（MCP](docs/quickstart-mcp.md) / [ACP](docs/quickstart-acp.md) / [TUI](docs/quickstart-tui.md) / [GUI](docs/quickstart-gui.md)）· [升级与回退](docs/upgrade-and-rollback.md)

先在准备运行 doro 的目录执行 `doro doctor`，再按需带上与目标入口相同的设置。命令默认离线，不需要模型或外部客户端，**绝不启动下游 MCP 或执行未授权外部命令**。

```sh
doro doctor
doro doctor --workdir . --cap fs:read --approval readonly
doro doctor --cap fs,exec --cli "git=查询提交记录"
doro doctor --mcp-config integrations/doro.mcp.example.json
doro doctor --mcp-config integrations/doro.mcp.readonly.example.json --max-summary-bytes 256
doro doctor --config ./user.json --mcp-config ./mcp.json
doro doctor --help
```

- `--config` 检查用户和模型设置，沿用 `DORO_CONFIG`、默认配置文件、工作区 `.doro.json`（严格拒绝提权字段与 `api_key`/`base_url`/`extra_secret_env_vars`）与模型环境变量的解析规则。
- `--mcp-config` 对应 `doro mcp --config`，与运行时共享同一份严格校验（拒绝未知 JSON 字段、重名下游服务与旧 `"presets"`，报错自动脱敏）。MCP 单独解析工作目录、信任模式、审批模式（`approval`）、归档作用域、项目上下文提示与 `host_caps` 能力设置。`--workdir` 同时作用于两组检查。检查结果不包含具体路径或原始密钥，目录编号从 1 开始。
- `--cap`、`--approval`、`--cli`、`--modules-dir`、`--mcp-server`、`--trust-mode`、`--archive-dir` 和 `--no-archive` 可覆盖对应的 MCP 文件设置（`exec` 自动包含 `env`；旧参数 `--preset` 已移除，传入以退出码 `2` 报错并给出 `--cap` 迁移提示；配置文件中的旧 JSON 字段 `"presets"` 在 `doctor` 中以退出码 `1` 报 `FAIL  config` / `FAIL  mcp config` 并给出 `host_caps` 迁移提示，在普通运行入口以退出码 `2` 报错）。检查下游声明时建议使用文件，避免把凭据留在命令历史里。
- 也可配合 `doro mcp --config <path> --show-config` 核对运行时生效的 `host_caps`、`approval`、`archive_scope`、`max_summary_bytes` 与只读 `project_context` 摘要（同样零子进程、零脚本执行）。

## 看懂结果

`PASS` 表示该项本地检查通过，`FAIL` 会给出修复方向，`SKIP` 表示可选项、前置条件不足或超出离线检查范围。**没有配置模型时可以正常使用纯 JS 窗口。** 退出码 `0` 表示没有失败项，`1` 表示至少一项失败，`2` 表示命令行参数无效。配置异常时，独立的运行时和 stdio 检查仍会继续。

| 检查项 | 失败或跳过时如何处理 |
| --- | --- |
| `config` / `model` | 检查 JSON、模型名、协议和网关地址。密钥与网关放在用户配置或环境变量中。已配置只说明本地校验通过，凭据有效性和网络连通性未实测。 |
| `workdir` / `mcp workdir` | 检查目录是否存在、可列出和进入。MCP 文件中的相对目录以该文件所在目录为基准。 |
| `storage` | 检查当前工作区的归档目录权限、同名文件阻挡以及逻辑命名空间与归档作用域摘要（包含规范化 `host_caps` 与资源边界指纹；旧版无边界指纹归档不会自动回退复用）。目录已存在时只读扫描当前作用域内的归档文件并统计有效会话，绝不写入或删除归档（单个归档文件不可读也会导致检查失败）；目录尚未创建时检查最近的已存在父目录能否创建子目录。检查无法验证磁盘配额、剩余空间或未遍历子目录的权限。禁用归档时跳过。 |
| `trust` | 禁用信任时，当前版本的 `doro mcp` 会拒绝启动。只向可信调用方开放进程内执行。 |
| `approval` | 核对生效的派发期审批模式（`yolo`/`mutating`/`all`/`readonly`）。注意：`doro mcp` 无交互审批通道，配置 `mutating`/`all` 时需审批操作会以结构化 `approval_required` 拒绝（0 副作用）；只读场景建议 `--cap fs:read --approval readonly`。 |
| `project context` | `doro doctor` 对已配置工作目录执行只读静态检查（报告项目根与 `AGENTS.md` 发现状态，不执行脚本、不放宽权限、不打印文件内容）；在 `doro mcp` 运行时，仅当启用了文件系统能力（`fs:read` 或 `fs`）时才会附带紧凑 `project_context` 提示，未启用 `fs` 能力时运行时零磁盘探测。 |
| `javascript` / `commonjs` | 固定表达式或内存模块执行失败时，核对版本和安装文件。用户脚本不参与检查。 |
| `mcp initialize` / `mcp tools` | 确认本机允许启动子进程、临时目录可用、stdio 的 stdout 只有协议帧，且仅发现 `run_code`。 |
| `mcp run_code` / `mcp reuse` | 检查结构化结果、同名窗口的状态保留和轮次。复用检查要求两轮的会话 ID 和 VM 代次一致。 |

## 能力声明与实测范围

`capabilities` 统计规范化主机能力（`HostCaps`：`fs:read`、`fs`、`exec`、`env`，其中 `exec` 自动包含 `env`）、下游 MCP、本地模块和 CLI 声明。未登记可选能力时，默认窗口仍支持纯 JS。已登记表示本地声明通过检查；报告只输出统计与冲突类别（不会将启用 `exec` 的窗口标为只读），具体 `PathGuard` 与 `exec` 无 OS 沙箱的执行边界说明由窗口内 `help("fs")`、Agent 系统提示词及 MCP `run_code` 描述 / Server Instructions 展示。遇到重名时，检查下游名称，以及本地模块是否占用了内置能力模块（`fs`、`workspace`、`exec`、`$`、`process`）、`session` 或已声明的 `mcp` 名称。报告不打印私有名称、路径、端点、摘要正文或原始报错。

- `visibility` 统计离线目录中可见的模块名。禁用 MCP 信任时，只有通过共享目录名称检查的内置与本地模块才计入受限数量。`module names` 单独列出被目录过滤的名称数，以及未经核实的下游模块名称数（含 `mcp` 入口）。模块目录沿用运行时的有界扫描和名称过滤，最多列出 64 个包名。为判断入口是否可用，扫描可能检查更多候选项及其 `package.json`，不会读取或执行模块源码。能列出名称不保证模块能加载。`module scan` 标明子目录访问及完整性未核实，空扫描结果也可能来自过滤或读取限制。多个工作目录按同一组配置检查。
- 配置 `--modules-dir` 后，doctor 会将 `session`、当前 `HostCaps` 实际挂载的内置模块及其公开入口和已启用的下游模块名统一排序，再用一次有界查询检查同名的本地入口。即使 `mcp/package.json` 只导出 `"./svc"`、没有导出包根，声明下游 `svc` 也会因 `mcp/svc` 重名而触发 `FAIL  capabilities`。未导出或受保护的入口不算冲突。检查只核对文件和读取包清单，不读取或执行脚本源码，子路径不额外计入可见模块数。
- 如果预算耗尽或无法安全核实某些入口，且没有发现冲突，`SKIP  local conflicts` 会单独报告未核实的声明数。这个计数与 `module names` 中未经实测的下游名称数分开。
- `CLI discovery` 只在信任开启且已启用 `exec` 能力（挂载可执行 `exec.run`）时，按显式声明逐项查找启动时的 `PATH`。`on_path` 表示找到程序，执行效果未实测。`not_found` 表示未找到，核对命令名和宿主的 `PATH`。受限或被过滤的声明显示在 `CLI visibility`。检查不会运行命令或请求 `--help`。
- `summary` 按生效预算生成离线任务摘要，报告实际使用的 UTF-8 字节数和上限。默认 1024 字节，可在 MCP 文件中设置 `max_summary_bytes`，也可用 `--max-summary-bytes` 覆盖。两者都只接受 64 到 16384 的整数，独立于结果和日志预算。无效参数退出码为 2。文件配置无效时，`mcp config` 失败并跳过摘要，即使传入了覆盖值也一样。
- 生成的摘要为空、信任受限或前置检查失败时，`summary` 显示 `SKIP`。如果摘要仅包含省略标记和搜索提示，仍会检查其字节数。`PASS` 只表示符合字节预算。摘要可以压缩或省略条目，生成后仍超出上限才会显示 `FAIL`。可在实际窗口里用 `help.search(query)` 搜索，再用 `help(match.id)` 查看详情。
- `downstream` 只核对已声明的名称冲突。自检不启动下游、不查询工具，这些来源不计入离线摘要，实际连接后的可见名称和摘要可能不同。
- 已启用 `HostCaps` 对应的内置模块名（`fs`、`workspace`、`exec`、`$`、`process`）按运行时注册规则校验；其中 `process` 和 `$` 的包名及各自的 `/index`、`/index.js` 公开入口在对应能力启用时参与重名检查。别名不额外计入可见或受限模块数。

可重复传入 `--cli 名称=公开用途`，整组替换 MCP 文件中的 `cli` 列表。命令和别名不得重复。别名、关键词和优先级写在独立的宿主配置文件中，工作区 `.doro.json` 不允许声明 CLI。详见 [CLI 发现](integrations/CLI_DISCOVERY.md)。

## 隔离的 stdio 探针

stdio 探针使用同一可执行文件，在独立临时目录以 `mcp --no-archive --timeout 3s` 启动。它使用单独的用户目录和环境，不继承待检查的设置、凭据、脚本或调试日志。协议检查总时限为 10 秒，结束或超时后回收子进程并清理临时目录。即使目标配置禁止 MCP，隔离探针也只执行内置测试代码。

**本机通过后，仍需在实际客户端确认是否加载并选用了 `run_code`。** 若客户端没有工具，核对其可执行文件路径、`mcp` 子命令、工作目录和工具启用状态，再查看客户端日志。外层模型是否选择调用工具只能在真实宿主中验证。

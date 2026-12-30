**艾薇娜**

看下doro的issue列表

---

**Astra**

看了 [klarkxy/doro 的 GitHub Issues](https://github.com/klarkxy/doro/issues)，截至 2026 年 12 月 26 日，共有 **49 个 Open Issue**（不含 PR）。

其中有不少历史规划和已经完成实现、尚未关闭的总单。

## 一、今天新增的 6 个 Code Mode 问题

这批都是实际使用中发现的问题，值得优先关注。

| Issue | 内容 | 我的建议优先级 |
|---|---|---|
| [#149](https://github.com/klarkxy/doro/issues/149) | `fs.list` 达到 2000 项上限后静默丢失数据，导致最新记录判断错误 | 🔴 P0 |
| [#150](https://github.com/klarkxy/doro/issues/150) | `help(fs.list)` 等原生函数帮助缺少参数、返回结构和限制 | 🟠 P1 |
| [#151](https://github.com/klarkxy/doro/issues/151) | Antigravity 的工具可见性与模型主动选用率 | 🟡 P2 |
| [#152](https://github.com/klarkxy/doro/issues/152) | MCP 大结果被宿主落盘、二次读取和批量读取失败 | 🟠 P1 |
| [#153](https://github.com/klarkxy/doro/issues/153) | 分段测量 `run_code` 端到端耗时，定位额外等待 | 🟠 P1 |
| [#154](https://github.com/klarkxy/doro/issues/154) | 补充无结果与归档唤醒的可运行处理示例 | 🟡 P2 |

其中有几个数据很值得注意。

- **#149**：实际目录有 4,878 项，默认只返回 2,000 项，且没有截断标记。
- **#151**：抽样的 34 个 Antigravity 桌面端会话中，只有 1 个主动使用 doro，但使用后连续复用了 11 次。
- **#152**：一次连续分析中，11 次调用有 8 次被宿主落盘，需要额外读取。
- **#153**：60 个 Codex 样本中，外层调用耗时中位数为 **3.2 秒**，doro 内部执行中位数仅 **11 毫秒**。目前还不能确定额外耗时来自哪一层。

## 二、全部开放 Issue 分类

| 方向 | 数量 | Issue |
|---|---:|---|
| 核心运行时与版本路线 | 22 | #1、#5、#7–18、#20、#22、#36–41 |
| Margo 下游接入 | 1 | #6 |
| 独立 MCP 宿主与 CLI 接入 | 12 | #23–34 |
| CLI 与最小 Agent | 3 | #46、#53、#57 |
| 窗口优先与交互 | 4 | #72、#82–84 |
| 通用 Agent Harness | 1 | #114 |
| Code Mode 实际使用反馈 | 6 | #149–154 |
| **合计** | **49** | |

## 三、历史规划中仍然开放的功能

### 核心运行时

| Issue | 内容 |
|---|---|
| [#1](https://github.com/klarkxy/doro/issues/1) | 总设计与版本路线 |
| [#5](https://github.com/klarkxy/doro/issues/5) | 单文件 Worker、IPC 与进程回收 |
| [#7](https://github.com/klarkxy/doro/issues/7) | 资源限制、Windows 与 Linux 隔离 |
| [#8](https://github.com/klarkxy/doro/issues/8) | 逐次权限核验和撤销 |
| #9–10 | 异步调用边界、跨轮状态与宿主存储 |
| #11–12 | 输出预算、执行回执与基准测试 |
| #13–14 | 独立样例与程序复用验证 |
| #15–16 | 包发现、帮助与 MCP 适配器 |
| #17–18 | 交互式审批、大结果分页与资源引用 |
| #20 | v1.0.0 稳定性评审 |
| #22 | 单入口文章分析验证 |
| #36–38 | 事件循环、交互等待、结果历史 |
| [#39](https://github.com/klarkxy/doro/issues/39) | 显式热重载与失败回退 |
| [#40](https://github.com/klarkxy/doro/issues/40) | npm 包发现、安装与按需获取 |
| [#41](https://github.com/klarkxy/doro/issues/41) | npm 版本解析、依赖锁与缓存 |

### 独立 MCP 宿主

总单 [#23](https://github.com/klarkxy/doro/issues/23)，下面 11 个子单全部开放。

- #24 配置契约与单文件分发
- #25 多个下游 MCP 服务共用工具目录
- #26 CLI 命令映射为类型化工具
- #27 CLI 子进程执行与取消
- #28 stdio 会话操作
- #29 跨插件搜索与调用路由
- #30 授权、审批与审计
- #31 连接身份、窗口重连与隔离
- #32 跨客户端复用 CommonJS 程序
- #33 双客户端与真实 CLI 验证
- #34 文档、兼容与回退

### CLI、窗口与 Agent

| Issue | 内容 |
|---|---|
| [#46](https://github.com/klarkxy/doro/issues/46) | CLI 与最小 Agent 总单 |
| [#53](https://github.com/klarkxy/doro/issues/53) | 单工具与多工具对照实验 |
| [#57](https://github.com/klarkxy/doro/issues/57) | `doro code` 编程形态 |
| [#72](https://github.com/klarkxy/doro/issues/72) | 窗口优先 v0.1 总单 |
| [#82](https://github.com/klarkxy/doro/issues/82) | 完整 secrets、句柄与输出打码 |
| [#83](https://github.com/klarkxy/doro/issues/83) | 多 Agent、`doro.new`、`fork` 与 `@` |
| [#84](https://github.com/klarkxy/doro/issues/84) | 输入模式、快捷键与弹窗 |
| [#114](https://github.com/klarkxy/doro/issues/114) | 通用 Agent Harness 升级总单 |

## 四、值得清理的历史 Issue

我也看了几个总单的最新评论。根据 12 月 24 日的复核记录：

| Issue | 已有进展 | 剩余事项 |
|---|---|---|
| #46 | 大部分子任务已合入 | 旧设计与 #72 重叠，需要明确收口方式 |
| #53 | 已完成 40 次真实 PR 重放，确定默认单工具方案 | 决策记录与剩余实验验收 |
| #72 | 15 个研发子任务全部关闭 | Windows Terminal 中文输入法实机验收 |
| #114 | 12 个子任务全部关闭，相关 PR 全部合入 | 真实模型集成验收、外部 Benchmark |

这些是 Issue 中已有的复核结论，我尚未逐项对照当前源码重新验收。

## 五、我的建议

目前可以分三条线推进。

1. **优先解决 Code Mode 的实际使用问题**：#149 → #150 → #152 → #153 → #154 → #151。
2. **清理历史积压**：重新对照当前代码审查 #1–41，尤其是已经被窗口优先架构覆盖的旧设计，以及 #46、#53、#72、#114 的收口。
3. **重新确定下一阶段功能路线**：进程隔离、npm、下游 MCP 聚合、多 Agent、完整 secrets 等。

我认为现在最值得做的是前两项。**49 个开放 Issue 并不能准确反映当前实际剩余工作量**，尤其是早期设计与后来实现之间已经出现了明显的演进。

本次仅查看了 GitHub Issue 和相关评论，没有修改任何内容。

---

**艾薇娜**

我想把名字改成doro mode，而不是doro code mode，你觉得这个会有影响么

---

**Astra**

我赞成改成 **doro mode**，甚至觉得这个名字更符合 doro 现在的定位。

我检查了一下当前仓库，实际上已经有一部分使用了 `doro mode`，只是命名还没有完全统一。

## 1. 从产品定位来看

| 对比 | doro code mode | doro mode |
|---|---|---|
| 名字长度 | 较长 | 简洁 |
| 第一印象 | 代码执行模式 | 一种独立的工作模式 |
| 品牌辨识度 | 偏功能描述 | 更有独立品牌感 |
| 能力联想 | 编程、代码执行 | 数据分析、计算、自动化、编程等 |
| 与现有运行时命名 | 不完全一致 | 完全一致 |
| 对 Agent 的语义提示 | 更直观 | 需要描述补充 |

尤其是现在 doro 已经具备常驻窗口、跨轮状态、模块加载、宿主能力挂载、交互式探索等能力。

`code` 这个词反而容易让人误以为它主要用于编程任务。

## 2. 技术上会有什么影响？

我查了当前代码，影响范围很小。

| 组件 | 当前名称 | 建议名称 |
|---|---|---|
| 项目名 | `doro` | 保持 |
| CLI | `doro` | 保持 |
| Go 运行时 | `doro mode` | 保持 |
| Go Module | `github.com/klarkxy/doro/mode` | 保持 |
| 插件 ID | `doro` | 保持 |
| 插件内 MCP Server | `mode` | 保持 |
| MCP 工具 | `run_code` | 保持 |
| Skill | `doro-code-mode` | **`doro-mode`** |
| AGENTS.md 标题 | `doro Code Mode` | **`doro mode`** |
| Issue 分类前缀 | `[Code Mode]` | **`[doro mode]`** |

真正需要迁移的主要是 Skill。

仓库中涉及以下位置：

- `integrations/doro-code-mode/`
- `integrations/doro-plugin/skills/doro-code-mode/`
- `integrations/doro-plugin/rules/AGENTS.md`
- `integrations_test.go`
- 各级 README

另外，你本机安装的 Skill 和全局 `AGENTS.md` 也显式引用了旧名称，需要同步更新，否则 Agent 可能找不到指定的 Skill。

运行时、MCP 调用协议、已有 JavaScript 程序和会话机制都不需要改变。

## 3. 唯一值得关注的是模型调用意愿

这也是我觉得需要认真考虑的地方，尤其是结合刚才的 [#151](https://github.com/klarkxy/doro/issues/151)。

`Code Mode` 本身具有比较明确的语义，模型看到这个名字，容易联想到通过执行代码完成任务。

而 `doro mode` 是一个品牌名称，模型单看名字未必知道它是干什么的。

不过，我认为完全可以通过保留描述中的功能关键词来解决这个问题，同时实际调用率是否受影响还需要对照验证。

例如 Skill 可以这样写：

```yaml
---
name: doro-mode
description: >
  Use doro mode, a persistent JavaScript execution window
  for programmatic tool calling, multi-step analysis,
  batch processing, data transformation, and stateful
  cross-turn scripting via the run_code MCP tool.
---
```

插件的关键词也可以继续保留：

```json
"keywords": [
  "doro",
  "doro-mode",
  "code-mode",
  "javascript",
  "mcp",
  "repl",
  "programmatic-tool-calling"
]
```

**品牌名称可以简化，功能描述依然要清晰。**

## 4. 我建议最终统一的命名体系

```text
doro                        项目与产品
├── doro mode               常驻 JavaScript 窗口运行时及其工作模式
├── doro mcp                MCP 服务
├── doro acp                ACP 服务
├── doro run                程序执行
├── doro code               面向编程的 Agent 形态（规划中）
└── doro                    交互式终端
```

这样也能避免以后 `doro code` 和 `doro code mode` 两个概念发生混淆。

我甚至建议把 Code Mode 保留为一个通用技术概念，就像 REPL、PTC 一样，在介绍和搜索关键词中使用。

对外可以这样介绍：

> **doro mode** — A persistent JavaScript workspace shared by humans, agents, and programs.

> **doro mode** — 人、Agent 和程序共用的常驻 JavaScript 工作空间。

**我的结论是，值得改，而且现在改的成本比较低。** 建议连同 Skill 标识一起统一为 `doro-mode`，保留 `run_code` 工具名和现有协议，并把改名前后的模型主动选用率纳入 #151 的对照实验。

目前我只做了影响分析，还没有修改仓库或本机配置。

---

**艾薇娜**

可以，先挂issue

---

**Astra**

已创建并核实 [#155 · [doro mode] 统一对外名称，将 Skill 从 doro-code-mode 迁移到 doro-mode](https://github.com/klarkxy/doro/issues/155)，标签为 `enhancement`。

包含以下内容：

- 统一品牌名称为 **doro mode**。
- Skill 标识迁移至 `doro-mode`。
- 同步更新插件、文档、规则和测试。
- 提供旧安装迁移说明。
- 保持 `run_code` 和现有 MCP 协议兼容。
- 关联 #151，验证改名对模型主动调用率的影响。

本次仅挂 Issue，未修改代码或本机配置。

---

**艾薇娜**

其他规划中能力，你觉得还有哪些需要纳入v0.1的版本中来？

---

**Astra**

我重新看了一遍现有的 50 个开放 Issue、当前主干实现和 v0.1 的设计目标。我的看法是，**v0.1 还值得扩充一轮能力，但应该围绕 doro mode 的实际使用体验来扩充。**

目前 #72 规划的 15 个研发子任务已经全部关闭，原定的主要功能已经落地，剩余包括 Windows Terminal 中文输入法的实机验收。([github.com](https://github.com/klarkxy/doro/issues/72))

现在有条件把 v0.1 做成一个真正适合日常使用的版本。

---

## 一、我建议纳入 v0.1 的能力

### P0：发布前应该完成

| 能力 | 关联 Issue | 建议 |
|---|---|---|
| 数据完整性保障 | #149、#11 | 完整纳入 |
| 原生 API 自描述 | #150、#15 | 完整纳入常用 API |
| 大结果保留与按需回读 | #152、#18 | 纳入核心部分 |
| 窗口恢复与异常处理 | #154、#38 | 纳入 |
| 统一 doro mode 命名 | #155 | 完整纳入 |
| 多宿主安装与接入验证 | #151、#34 | 纳入基础部分 |

### P1：我倾向于一起完成

| 能力 | 关联 Issue | 建议 |
|---|---|---|
| 模块显式热重载 | #39 | 提前到 v0.1，限定本地模块 |
| 执行性能与调用观测 | #12、#153 | 纳入基础部分 |
| 后台异步任务可靠性 | #36 | 核验已有实现，补齐基础行为 |
| 交互输入模式 | #84 | 拆出代码与注释模式 |
| 可复用的标准示例 | #13、#14、#22 | 纳入 |
| 真实模型与实际任务验证 | #53、#114 | 纳入代表性场景 |

下面是我认为最值得讨论的几个方向。

---

## 二、让 doro mode 具备完整的自探索能力

**这是我认为目前最值得提前做的能力之一。**

关联 #15、#38、#150。

doro 的设计有一个非常大的特点，模型只需要认识一个 `run_code` 工具，其余能力全部通过 JavaScript 窗口发现。

这就意味着，窗口本身必须具备足够好的自描述能力。

我刚才直接在当前 doro MCP 窗口里进行了测试。

```js
const fs = require("fs")

help(fs.list)
help(fs.glob)
help(fs.grep)
help(fs.read)
```

实际得到的是：

```text
fs.list (async)
fs.glob (async)
fs.grep (async)
fs.read (async)
```

这显然还不够。

我希望 v0.1 就能做到下面这样的效果。

```js
help(fs.list)
```

```text
fs.list(path, options?) → Promise<Entry[]>

Options
  recursive       boolean
  includeHidden   boolean
  maxEntries      number    default 2000, max 50000

Returns
  Entry[]         Directory entries
  truncated       Whether more entries exist

Example
  await fs.list(".", { recursive: true })

See also
  fs.glob, fs.stat, fs.grep
```

以上是建议的展示效果，具体字段以最终接口为准。

并且进一步完善：

```js
help()
help("fs")
help("exec")
help("$")
help(session)
help(fs.read)

dir()
dir(fs)

require.available()
require.list()
require.resolve("fs")
```

我认为应该确立一个 v0.1 的验收目标：

> 一个从未使用过 doro 的模型，只知道 `run_code` 和 `help()`，就可以独立探索并完成一项中等复杂度的任务。

这样可以明显降低对 Skill 和长篇系统提示词的依赖。

---

## 三、大数据处理与结果回读能力

关联 #11、#18、#149、#152。

这是第二个我认为应该优先完成的方向。

现在已经出现了两个真实问题：

- `fs.list` 在 4,878 项的目录中只返回了 2,000 项，却没有提示数据缺失。
- Antigravity 的一次分析中，11 次调用有 8 次被宿主转存文件，产生额外读取。([github.com](https://github.com/klarkxy/doro/issues/149))

我建议 v0.1 明确处理好以下四个层次。

| 层次 | 应该具备的能力 |
|---|---|
| 数据读取 | 明确是否读取完整，支持继续读取 |
| 窗口计算 | 原始数据留在窗口内，能够继续计算 |
| 结果输出 | 超出输出预算时生成有界预览 |
| 后续回读 | 可以继续切片、过滤、聚合，无需重读原始数据 |

例如模型第一次执行：

```js
const logs = await loadLogs()
logs
```

假设结果有 20 MB，模型实际收到的可以是类似这样的回执：

```json
{
  "has_result": true,
  "truncated": true,
  "result_ref": "_12",
  "total_items": 128000,
  "notice": "Full result retained in _12. Use _12.slice(...) or filter it."
}
```

下一轮可以直接：

```js
_12.filter(x => x.level === "error").slice(0, 20)
```

当前已经有 `_n`、命名窗口、预览截断和相关提示的基础。我建议继续完善这些机制，让模型更容易判断数据是否完整、完整值是否仍然存在、下一步如何获取。

至于 #18 中的二进制资源引用、跨作用域授权、宿主资源存储和生命周期管理，可以留到后面。

**这是 doro 相比普通工具调用最有价值的差异之一，值得在首版就做好。**

---

## 四、提前支持本地模块热重载

关联 #39，原规划 v0.3.0。

这个能力我个人很希望提前。

假设用户正在用 doro 开发一个数据分析模块：

```js
const analyzer = require("analyzer")

await analyzer.run(data)
```

发现算法有问题，修改了本地 `analyzer.js`。

这时应该能够直接：

```js
const analyzer = require.reload("analyzer")

await analyzer.run(data)
```

之前加载的几百 MB 数据仍然保留在窗口里。

如果没有热重载，常驻窗口在迭代开发本地模块的时候就会遇到一个比较尴尬的问题。

我建议 v0.1 支持以下范围：

- 本地 CommonJS 模块显式重载。
- 成功后更新当前窗口的模块缓存。
- 初始化失败时保留旧实例。
- 不影响其他窗口。
- 不递归重载依赖。
- 不自动监视文件变化。
- 不涉及 npm 版本升级。
- 明确说明初始化期间已经发生的外部副作用无法自动回滚。

这与 doro mode 的常驻窗口定位非常契合，也能为后续模块复用和脚本开发打基础。

---

## 五、完善异步后台任务

关联 #36、#37。

这个方向需要先区分已有能力和剩余工作。

我检查了当前代码，发现已经存在按轮次绑定 `inputs`、延迟回调、前后台日志分离等测试，包括 #36 中明确要求的 Alice/Bob 交叉执行场景。

所以这里可以提前做一部分收尾。

我希望 v0.1 能够可靠支持这种使用方式：

```js
const task = longRunningAnalysis()
```

用户继续进行其他操作：

```js
const config = await fs.read("config.json")
```

随后再取结果：

```js
await task
```

还可以在中间查询后台任务状态。

建议的版本边界如下。

| 能力 | v0.1 |
|---|---|
| 跨轮 Promise | 支持并验证 |
| 延迟回调与定时器 | 支持并验证 |
| 每轮独立 inputs | 支持并验证 |
| 后台异常可见 | 支持 |
| 后台活动状态查询 | 建议支持 |
| 窗口关闭时资源回收 | 必须验证 |
| 跨窗口等待 | 延后 |
| 按输出内容等待 | 延后 |
| 复杂交互式进程输入 | 延后 |

这部分对日志分析、运行测试、构建项目和长时间计算都会很实用。

---

## 六、让终端输入更适合人使用

关联 #84。

当前使用注释向 Agent 下指令的方式我仍然认为很有特色。

```js
// 帮我分析一下当前目录的代码结构
```

但是如果用户连续对话十轮，每次都需要输入 `//`，还是有一定负担。

我建议从 #84 中单独拆出**持久化输入模式**。

```text
doro [JS]  >>> const data = await fs.read("data.json")
doro [JS]  >>> data.bytes
```

按下 `Ctrl+/` 切换：

```text
doro [AI]  >>> 帮我分析一下这批数据
doro [AI]  >>> 哪些记录存在异常？
doro [AI]  >>> 将异常记录按日期分组
```

再按一次返回 JS 模式。

底层依旧保持合法 JavaScript 输入，AI 模式由客户端将文本包装成注释。

这个交互只需要提前纳入 #84 的一部分。完整的快捷键配置、多行选区、弹窗和审批浮层可以继续延后。现有 #84 的复核也指出了这些功能与当前滚动式终端架构之间的差异。([github.com](https://github.com/klarkxy/doro/issues/84))

---

## 七、性能观测与真实任务验证

关联 #12、#22、#53、#114、#151、#153。

我认为在发布 v0.1 之前，应该能够回答几个非常具体的问题。

- doro mode 到底能节约多少模型上下文？
- 能减少多少次工具调用？
- 一次调用额外增加了多少耗时？
- 常驻窗口相比重复启动脚本能节约多少时间？
- 模型在没有用户明确要求时，能否主动使用它？
- 使用 doro 后，任务正确率有没有下降？

目前 #153 已经有了值得继续调查的耗时数据，#151 也有实际宿主的主动调用样本。([github.com](https://github.com/klarkxy/doro/issues/153))

我建议准备一组随仓库提供的标准任务。

| 任务 | 验证方向 |
|---|---|
| 10 万条 JSONL 日志分析 | 批量计算和上下文消耗 |
| 5000 个文件的目录统计 | 完整性与性能 |
| 多轮修改过滤条件 | 窗口状态复用 |
| 批量源代码检索 | 文件系统能力 |
| 多个 MCP 服务组合查询 | 工具组合能力 |
| 修改本地模块并重新计算 | 模块复用与热重载 |
| 长任务中断后继续分析 | 窗口可靠性 |
| 归档后恢复原有任务 | 会话生命周期 |

其中一部分可以使用离线合成数据，另一部分使用真实模型进行验证。

不需要等到完成全面的跨模型 Benchmark 才发布，但至少应当有一组能够复跑、能够说明产品价值的结果。

---

## 八、还有三个我认为值得补充的新能力

这些目前没有看到完全对应的独立 Issue。

### 1. 更完善的错误提示与纠错建议

**建议纳入 v0.1。**

例如模型习惯性写出：

```js
fs.readFileSync("a.txt")
```

应该得到类似：

```text
fs.readFileSync is not available.

Use:
  const { content } = await fs.read("a.txt")

See:
  help(fs.read)
```

项目中已经有部分相关设计，可以将它系统化，覆盖：

- Node.js API 误用。
- ESM 与 CommonJS 混用。
- 未挂载模块。
- 参数类型错误。
- 未等待 Promise。
- 历史结果已经被回收。
- 数据被截断。
- 会话已归档。

对于 Agent 来说，错误消息本身就是下一轮操作的指导。

### 2. 内置环境诊断

**建议纳入 v0.1。**

例如提供：

```shell
doro doctor
```

输出类似：

```text
doro v0.1.0

Runtime
  JavaScript engine       OK
  CommonJS                OK
  Session storage         OK

Host
  Working directory       OK
  Configuration           OK
  Model configuration     Configured
  Trust mode              Enabled

MCP
  stdio handshake         OK
  run_code                OK
  Session reuse           OK
```

这个命令可以帮助用户检查安装、配置、权限、模块和 MCP 自身是否正常。

默认仅进行本地检查，不消耗模型额度，不输出密钥。实际外部宿主是否加载了工具，仍然需要在对应宿主侧验证。

这对后续推广和排查 #151 一类的问题很有价值。

### 3. 提供官方可运行的示例目录

**建议纳入 v0.1。**

例如：

```text
examples/
├── basic/
│   ├── hello.js
│   ├── inputs.js
│   └── modules.js
├── analysis/
│   ├── jsonl.js
│   ├── directory.js
│   └── aggregate.js
├── automation/
│   ├── commands.js
│   └── parallel.js
├── sessions/
│   ├── reuse.js
│   └── recovery.js
└── mcp/
    ├── discovery.js
    └── compose.js
```

让用户安装后能够直接执行：

```shell
doro run examples/analysis/jsonl.js
```

这些示例也可以作为自动化回归测试的一部分。

现有 #13、#14、#22 的验证计划可以顺便整合进来。

---

## 九、哪些能力我不建议现在提前

| 能力 | Issue | 建议安排 | 原因 |
|---|---|---|---|
| 完整进程隔离 | #5、#7 | v0.2 | 涉及跨平台执行架构 |
| 逐操作权限核验 | #8 | v0.2 | 需要明确宿主权限模型 |
| 原位交互审批 | #17 | v0.2～0.3 | 涉及暂停、恢复与撤权 |
| 完整 Secrets 句柄 | #82 | v0.2 | 涉及完整的数据流设计 |
| 跨窗口等待 | #37 | v0.2 | 扩大异步调度契约 |
| 二进制资源管理 | #18 | v0.2 | 涉及存储、授权和回收 |
| npm 生态 | #40、#41 | v0.3～0.4 | 依赖解析和供应链管理复杂 |
| 完整 MCP 聚合平台 | #23–34 | 后续版本 | 现有桥接能力可以先满足基础使用 |
| 多 Agent 编排 | #83 | 后续版本 | 属于独立的 Agent 协作方向 |
| `doro code` | #57 | 后续版本 | 属于专门的编程产品形态 |
| Margo 接入 | #6 | 稳定后 | 维持现有独立演进策略 |

这里有一个重要前提，**v0.1 仍然明确定位于受信任的本地执行环境**。现有的路径保护、模型密钥保护、只读预设和取消回收需要充分验证。若要支持不受信任的脚本或多租户环境，进程隔离和权限体系的优先级就需要提前。

---

## 十、我心目中的 v0.1 最终形态

```text
doro v0.1
│
├── doro mode
│   ├── 常驻 JavaScript 窗口
│   ├── CommonJS 模块
│   ├── 本地模块热重载          ★
│   ├── 完整自探索能力          ★
│   ├── 异步任务与后台活动      ★
│   ├── 结果历史与按需回读      ★
│   ├── 数据完整性保障          ★
│   └── 会话归档与恢复
│
├── Host
│   ├── 文件系统与命令
│   ├── 多工作区
│   ├── MCP 桥接
│   ├── 基础安全护栏
│   └── 性能与执行观测          ★
│
├── Clients
│   ├── TUI
│   │   └── JS / AI 输入模式    ★
│   ├── MCP
│   ├── ACP
│   ├── Headless CLI
│   └── doro run
│
└── Distribution
    ├── 单文件二进制
    ├── doro-mode Skill        ★
    ├── Agent Plugin
    ├── doro doctor            ★
    ├── 官方示例                ★
    └── 可复现的任务评测         ★
```

★ 表示我建议在现有基础上新增或补齐的部分。

---

**如果让我决定 v0.1 最后一次功能扩充的优先顺序，我会这样排：**

1. **数据完整性与大结果处理。**
2. **API 自探索与错误自纠正。**
3. **doro mode 命名统一与多宿主接入。**
4. **本地模块热重载。**
5. **异步任务与窗口恢复的可靠性。**
6. **JS / AI 双输入模式。**
7. **环境诊断、官方示例与真实任务评测。**

我尤其希望把第 2 和第 4 项做好。

一个模型进入陌生的 doro 窗口，可以自己发现能力、编写函数、加载模块、修改模块、重新计算，并且始终保留之前的工作状态。这才是我认为 doro mode 最有吸引力的地方。

以上是基于当前主干源码、现有测试、GitHub 规划和实际 MCP 交互给出的版本建议，尚未修改 Issue、里程碑或代码。

---

**艾薇娜**

可以，按你的建议纳入v0.1，已有的issue更新一下，没有的补上，都挂到v0.1的里程碑里

---

**Astra**

已经全部处理完毕，统一挂到了 [**doro v0.1.0 里程碑**](https://github.com/klarkxy/doro/milestone/10)，并更新了 [#72 版本总单](https://github.com/klarkxy/doro/issues/72)。

本次共处理 **30 个 Issue**。

| 操作 | 数量 |
|---|---:|
| 新建 Issue | 7 |
| 更新已有 Issue 并纳入 v0.1 | 11 |
| 更新跨版本 Issue，明确首版与后续分工 | 10 |
| 更新设计路线 #1 和版本总单 #72 | 2 |
| **合计** | **30** |

## 一、v0.1 最终补充计划

### 🔴 P0 · 正确性、自探索与接入

共 8 项。

| Issue | 任务 |
|---|---|
| [#149](https://github.com/klarkxy/doro/issues/149) | 修复 fs.list 静默截断，保障数据完整性 |
| [#11](https://github.com/klarkxy/doro/issues/11) | 分离工具、模型、预览和日志的输出预算 |
| [#152](https://github.com/klarkxy/doro/issues/152) | 大结果保留在窗口，支持按需回读 |
| [#150](https://github.com/klarkxy/doro/issues/150) | 完善 API 自描述、模块发现与帮助 |
| [#156](https://github.com/klarkxy/doro/issues/156) 🆕 | 常见错误提供可执行的修正建议 |
| [#154](https://github.com/klarkxy/doro/issues/154) | 无结果、历史复用与归档恢复 |
| [#155](https://github.com/klarkxy/doro/issues/155) | 统一 doro mode 命名及 Skill 迁移 |
| [#151](https://github.com/klarkxy/doro/issues/151) | 多宿主安装验证、工具可见性与主动选用 |

### 🟠 P1 · 交互、开发体验与实际验证

共 10 项，全部纳入首版。

| Issue | 任务 |
|---|---|
| [#157](https://github.com/klarkxy/doro/issues/157) 🆕 | 本地 CommonJS 模块显式热重载与失败回退 |
| [#158](https://github.com/klarkxy/doro/issues/158) 🆕 | 跨轮 Promise、后台活动与窗口回收 |
| [#159](https://github.com/klarkxy/doro/issues/159) 🆕 | 终端 JS / AI 双输入模式 |
| [#160](https://github.com/klarkxy/doro/issues/160) 🆕 | `doro doctor` 本地环境与 MCP 自检 |
| [#161](https://github.com/klarkxy/doro/issues/161) 🆕 | 官方可运行示例目录与回归检查 |
| [#13](https://github.com/klarkxy/doro/issues/13) | 只读查询与窗口组合调用对照 |
| [#14](https://github.com/klarkxy/doro/issues/14) | 参数化程序复用与实例隔离 |
| [#22](https://github.com/klarkxy/doro/issues/22) | 单入口探索、文章分析与换参复用 |
| [#153](https://github.com/klarkxy/doro/issues/153) | 端到端性能测量与可复跑基准 |
| [#162](https://github.com/klarkxy/doro/issues/162) 🆕 | 代表性真实任务与模型对照评测 |

每个 Issue 都有明确的实施范围和可勾选的验收条件。

## 二、跨版本规划也已同步调整

考虑到部分旧 Issue 包含更大范围的功能，我将首版需要的部分单独提取，并在原 Issue 中补充了分工说明。

| 原 Issue | 提前至 v0.1 | 保留后续规划 |
|---|---|---|
| #12 | 基础调用观测 | 完整事件观察机制 |
| #15 | API 帮助与模块发现 | 审批、撤权与代理行为 |
| #18 | 窗口内结果回读 | 二进制资源与授权管理 |
| #34 | 基础多宿主接入 | 完整 MCP 聚合接入 |
| #36 | 跨轮异步任务 | 完整归属与授权管理 |
| #38 | 现有结果历史与恢复 | 扩展历史接口与导出 |
| #39 | 本地模块热重载 | 完整受控重载与版本锁 |
| #53 | 代表性任务对照 | 全面工具组合实验 |
| #84 | JS / AI 输入模式 | 自定义快捷键、选区与弹窗 |
| #114 | 代表性真实模型验证 | 完整跨模型 Benchmark |

原有后续版本的里程碑归属均予以保留。

## 三、当前里程碑状态

| 指标 | 数量 |
|---|---:|
| 已关闭 Issue | 18 |
| 开放 Issue | 19 |
| 其中版本总单 | 1 |
| 其中 P0 | 8 |
| 其中 P1 | 10 |
| **里程碑总计** | **37** |

**已完成 GitHub 回读验证**，30 个 Issue 的标题、正文、状态和里程碑均符合预期，#72 总单中的 18 项任务与里程碑实际任务完全一致，无遗漏。

本次只调整了 GitHub 规划，没有修改源码，没有关闭 Issue，也没有触发发布。

建议接下来优先推进 **#149 → #11 → #152 → #150 → #156**，先把数据完整性、结果回读和窗口自探索这几个核心能力做扎实。

---

**艾薇娜**

之前还个问题，就是模型知道要做什么，但是不知道doro能不能做到。比如我接入了MCP，或者让模型调CLI，但是模型不知道这个MCP、CLI已经被接入doro中了，这个问题你怎么考量

---

**Astra**

我认为这是一个非常关键的问题，甚至比刚才规划的 `help()` 自探索能力更基础。

**模型需要在决定调用 doro 之前，就知道 doro 能做什么。**

否则就会形成一个循环：

```text
模型收到任务
    ↓
不知道 doro 有对应能力
    ↓
没有调用 run_code 的动机
    ↓
没有机会执行 help() 或 require.available()
    ↓
始终不知道 doro 能完成这个任务
```

之前我们规划的 #150，主要解决了模型进入窗口之后的能力探索。你现在提出的是进入窗口之前的能力发现。

这两个阶段都需要设计。

---

## 一、doro 目前其实已经有了一部分基础

我刚才检查了当前主干的代码。

在 internal/mcpserver/server.go 中，doro 已经会根据实际挂载的能力，动态生成 `run_code` 的工具描述和 MCP Server Instructions。

例如当前我实际看到的工具描述中就包含：

```text
presets (coding)
mounted modules (coding, exec, fs)
```

如果配置了下游 MCP，还会包含类似：

```text
downstream MCP servers (github, playwright, notion)
```

在 internal/preset/mcpbridge.go 中，也已经支持读取下游 MCP 工具的名称、描述和参数 Schema。

问题在于，目前主要告诉了模型**挂载了哪些模块和服务**，缺少这些模块和服务**能够完成哪些任务**的信息。

例如：

```text
downstream MCP servers (github, playwright, foo, bar)
```

模型可能知道 GitHub 和 Playwright 能干什么，但它怎么知道 `foo` 和 `bar` 是干什么的？

更进一步，即使知道某个服务是 GitHub，也无法确定它究竟开放了哪些操作。

---

## 二、我建议将能力发现分成四层

```text
用户任务
    │
    ▼
第一层：能力摘要                调用 doro 之前
    │   知道 doro 大概能做什么
    ▼
第二层：能力搜索                进入 doro 之后
    │   找到具体可用的能力
    ▼
第三层：接口帮助
    │   知道参数、返回值、限制和用法
    ▼
第四层：实际执行
        调用、组合、计算、复用
```

整个过程依然只需要对外暴露一个 `run_code` 工具。

Anthropic 关于 Code Execution with MCP 的研究也采用了类似的渐进式披露思路，先按需搜索工具，再加载相关工具的详细定义，减少上下文占用。([anthropic.com](https://www.anthropic.com/research/code-execution-with-mcp))

### 第一层：能力摘要

这是我认为 doro 最需要补齐的部分。

例如用户接入了：

- GitHub MCP
- Playwright MCP
- PostgreSQL MCP
- 自己的小说管理 MCP
- `gh` CLI
- `docker` CLI
- `ffmpeg` CLI

那么 doro 应该自动生成类似这样的 `run_code` 工具描述。

```text
doro mode — Persistent JavaScript execution environment.

Available capabilities:

  filesystem   Read, search, edit and manage files
  github       Issues, pull requests, repositories, reviews
  browser      Navigate pages, interact with websites, screenshots
  postgres     Query databases and inspect schemas
  novel        Books, chapters, authors, rankings, publishing
  gh           GitHub CLI operations
  docker       Containers, images, logs, compose
  ffmpeg       Audio and video processing

Use help.search(query) to discover matching capabilities.
Use help(target) to inspect detailed usage.

Combine capabilities using JavaScript and retain results
across calls.
```

这样当用户要求：

> 帮我看看最近有哪些 PR 没有处理。

模型就能在第一次决策时发现 GitHub 相关能力。

当用户要求：

> 查一下最近更新的小说，再把封面批量转换成 WebP。

模型也能发现 `novel` 和 `ffmpeg` 可以组合使用。

**这里应该提供任务语义，让模型能够直接从用户意图联想到可用能力。**

### 第二层：能力搜索

假设某个用户接入了 50 个 MCP 服务、300 个 CLI 工具和 2000 个具体函数。

显然不能全部塞进 `run_code` 的描述。

我建议在窗口内提供统一的能力搜索接口，例如：

```js
help.search("github")
```

```js
help.search("查询最近更新的小说")
```

```js
help.search("视频转码")
```

返回类似：

```js
[
  {
    name: "ffmpeg",
    source: "cli",
    description: "Audio and video processing",
    capabilities: [
      "transcode",
      "extract audio",
      "resize video"
    ]
  },
  {
    name: "media.convert",
    source: "mcp",
    description: "Convert media files"
  }
]
```

这里的搜索范围可以统一覆盖：

- 内置模块。
- Preset。
- 本地 CommonJS 模块。
- 已接入的 MCP。
- 已登记的 CLI。
- 宿主注入的自定义函数。

模型不需要提前知道能力来自 MCP 还是 CLI。

它只需要知道自己想做什么。

### 第三层：详细帮助

找到目标后，再查询具体的调用方法。

以下是建议中的接口。

```js
help("mcp/github")
```

```js
help("mcp/github.list_issues")
```

```js
help("cli/ffmpeg")
```

此时再提供详细信息：

- 函数签名。
- 参数 Schema。
- 默认值。
- 返回结果。
- 使用示例。
- 权限要求。
- 副作用。
- 数据限制。

这部分和刚才的 #150 可以直接衔接。

### 第四层：执行与组合

最后模型就可以在一个窗口中进行组合。

例如，沿用当前 MCP 桥接的 `.call()` 调用形式，假设接入的服务提供对应工具：

```js
const github = require("mcp/github")
const notion = require("mcp/notion")

const issues = await github.call("list_issues", {
  state: "open"
})

// 在窗口中处理查询结果，再调用其他服务
```

实际工具名、参数和返回结构通过第三层发现。

---

## 三、能力摘要应该从哪里来？

这个问题也很重要。如果每接入一个 MCP，都要求用户手动维护一份详细描述，使用成本就太高了。

我建议采用分来源的自动发现机制，并允许用户覆盖。

| 来源 | 默认信息来源 | 用户是否需要配置 |
|---|---|---|
| 内置模块 | 模块注册元数据 | 无需 |
| Preset | Preset 自身声明 | 无需 |
| MCP | 服务名称、工具名、工具描述 | 可选 |
| CLI | 显式登记的命令及描述 | 建议 |
| CommonJS | 模块声明、配套元数据 | 可选 |
| 宿主自定义能力 | 宿主注册信息 | 由宿主提供 |

### MCP 接入

MCP 本身就有工具发现机制，能够通过 `tools/list` 获得工具的名称、描述和输入结构，也有工具目录变更通知机制。([modelcontextprotocol.io](https://modelcontextprotocol.io/specification/2026-07-28/server/tools))

因此接入 MCP 时，可以自动构建能力目录。

例如 GitHub MCP 返回：

```text
list_issues
get_issue
create_issue
list_pull_requests
get_pull_request
search_repositories
```

doro 可以生成紧凑摘要：

```text
github: issues, pull requests, repositories
```

我建议首版采用确定性的提取和去重规则，支持人工补充关键词，避免为了生成能力摘要额外调用一次 LLM。

同时，下游 MCP 返回的描述应作为外部数据处理，限制长度并过滤不适合进入高优先级提示词的内容。

### CLI 接入

CLI 需要单独考虑。

假设用户配置如下，这是建议中的配置设计：

```json
{
  "cli": {
    "gh": {
      "command": "gh",
      "description": "GitHub issues, PRs and repositories",
      "keywords": ["github", "issue", "pr", "review"]
    },
    "ffmpeg": {
      "command": "ffmpeg",
      "description": "音视频转码、剪辑、格式转换",
      "keywords": ["video", "audio", "transcode"]
    }
  }
}
```

这样 doro 就可以把 CLI 也纳入能力摘要。

不过，我认为必须明确区分下面三种情况。

| 状态 | 意义 |
|---|---|
| 系统已安装 | 本机可能存在这个程序 |
| doro 可以执行 | 当前执行能力和配置允许调用 |
| doro 已登记 | 已明确声明用途、入口和可发现信息 |

我不建议默认扫描整个 `PATH`，更不建议为了发现能力，自动执行所有程序的 `--help`。

除了性能和安全问题，很多用户机器上的可执行程序根本就不适合作为 Agent 工具公布。

可以支持用户主动登记 CLI，也可以提供显式的辅助导入机制。

---

## 四、我更倾向于建立统一的能力目录

目前我们有多个能力来源。

```text
                    doro
                      │
              Capability Registry
                 统一能力目录
                      │
    ┌─────────┬───────┼─────────┬─────────┐
    │         │       │         │         │
  Native    Preset   MCP       CLI    CommonJS
    │         │       │         │         │
    └─────────┴───────┼─────────┴─────────┘
                      │
          ┌───────────┼───────────┐
          │           │           │
      摘要生成      能力搜索      详细帮助
          │           │           │
      run_code   help.search()   help()
      工具描述
```

不同来源都能提供一份统一的元数据。

例如：

```ts
interface Capability {
  name: string
  source: "native" | "preset" | "mcp" | "cli" | "module"

  description: string
  keywords?: string[]

  summary?: string
  examples?: string[]

  inputSchema?: object
  outputSchema?: object

  available: boolean
  requiresApproval?: boolean
  readOnly?: boolean
}
```

这只是概念设计，具体实现应该复用当前的模块注册机制和元数据。

这样做还有一个很大的好处。

**同一份能力信息可以被多个入口使用。**

| 使用位置 | 用途 |
|---|---|
| MCP `run_code` 描述 | 外部 Agent 首次发现 |
| MCP Server Instructions | 补充使用引导 |
| doro 内置 Agent System Prompt | 内置模型首次发现 |
| `help()` | 查看窗口能力 |
| `help.search()` | 按任务搜索 |
| `dir()` | 查看模块成员 |
| `doro doctor` | 检查能力接入状态 |
| TUI | 自动补全和帮助 |
| Skill | 提供通用探索方法 |

这样可以避免每个入口各自维护一套能力说明。

---

## 五、能力太多以后怎么办？

这是这个方案最大的设计难点。

如果用户接入了几千个工具，哪怕每个工具只写一行，也会重新产生我们最初想通过 doro 解决的上下文膨胀问题。

我建议让摘要有明确的预算，并且根据能力数量逐步压缩。

### 少量能力

直接展示具体名称及用途。

```text
github: issues, PRs, repositories
playwright: browser automation
ffmpeg: video and audio processing
```

### 中等数量能力

按来源展示关键词，省略具体函数。

```text
MCP: github, notion, playwright, postgres, redis
CLI: git, gh, docker, kubectl, ffmpeg
```

### 大量能力

按领域归类，并提供搜索入口。

```text
Available capabilities across 86 integrations:

  Development     GitHub, GitLab, CI/CD
  Data            SQL, Redis, Elasticsearch
  Media           Image, audio, video
  Productivity    Documents, spreadsheets, messaging
  Infrastructure  Docker, Kubernetes, cloud

Discover exact tools via help.search(query).
```

同时允许宿主配置哪些能力需要优先展示，例如用户每天都在使用某个内部业务 MCP，就可以固定展示它。

具体的字节预算应该通过 #153 和 #162 的实测来决定。

---

## 六、还有一个更深层的问题，宿主本身可能延迟加载 doro

假设某个 Agent Harness 有自己的工具搜索机制。

它可能先搜索：

```text
github issues
```

然后才决定加载哪个工具。

如果 doro 对外只暴露：

```text
run_code: Execute JavaScript
```

那么宿主自己的工具搜索就可能根本搜不到 doro。

甚至还没有轮到模型做决策，doro 就已经被过滤掉了。

所以我认为，**能力摘要必须进入 `run_code` 的工具描述本身**，并同步到其他发现渠道。

MCP 的 Server Instructions 可以作为补充，但协议允许客户端自行决定如何使用这些信息，无法保证每个宿主都会将其提供给模型。([ts.sdk.modelcontextprotocol.io](https://ts.sdk.modelcontextprotocol.io/v2/api/%40modelcontextprotocol/client/client/client.html))

这也是我不希望单纯依赖 Skill 解决这个问题的原因。

---

## 七、我建议把这部分也纳入 v0.1

这次提出的问题让我重新考虑了部分原定 v0.5 的能力发现规划。

完整的 MCP 聚合平台仍然可以留在后面，但其中的能力发现部分值得提前。

| 建议任务 | 优先级 | 关联现有 Issue |
|---|---|---|
| 统一能力元数据与可见能力目录 | P0 | #15、#25、#29 |
| 动态生成任务语义明确的能力摘要 | P0 | #150、#151 |
| MCP 下游工具自动发现与索引 | P0 | #25 |
| 窗口内 `help.search()` 统一搜索 | P0 | #150、#29 |
| 显式登记 CLI 的能力描述与发现 | P1 | #26 |
| 能力摘要预算及优先展示 | P1 | #11 |
| 能力发现与模型首次选用对照实验 | P1 | #151、#162 |

暂时不需要把完整的类型化 CLI 调用协议、复杂权限审批、语义向量数据库和大规模动态路由全部提前。

尤其是搜索，我认为首版采用名称、描述、关键词、别名以及简单的文本相关性排序就已经值得做了。

---

## 八、最终我希望达到的效果

用户配置好了自己的 MCP 和 CLI。

然后直接对模型说：

> 帮我查一下上周 GitHub 上关闭的 Bug，把关联的提交找出来，再从数据库里统计这些 Bug 对应的用户反馈数量，按影响人数排序。

整个过程中，用户没有提到：

- doro
- MCP
- CLI
- JavaScript
- 任何具体工具名称

模型通过能力摘要发现 doro 同时具备 GitHub 查询、数据库查询和数据处理能力，进入窗口后搜索对应接口、查看参数、组合执行，最后返回统计结果。

用户接着说：

> 再排除掉已经回滚的提交。

模型直接复用上一轮窗口中的数据。

这才是我认为 doro mode 应该带来的使用体验。

**用户只需要描述任务，模型能够发现可用能力，doro 提供组合执行环境。**

我会把这个问题定义为 **Capability Discovery（能力发现）**，并且将其视为 doro mode 的一项核心产品能力，与常驻窗口、单工具入口、跨轮状态复用放在同一个重要程度上。

目前还没有改动 Issue。这部分涉及提前调整 #25、#26、#29 的部分规划，我建议作为一个独立的设计主题来处理。

---

**艾薇娜**

可以，能力发现这块也纳入v0.1，单独建个总issue，已有的issue更新一下，没有的补上，都挂到v0.1的里程碑里

---

**Astra**

已经完成，**能力发现（Capability Discovery）正式纳入 [doro v0.1.0 里程碑](https://github.com/klarkxy/doro/milestone/10)**。

## 一、独立总单

### [#163 · 能力发现总单 · 让模型在首次调用前知道 doro 能完成哪些任务](https://github.com/klarkxy/doro/issues/163)

已经建立 GitHub 原生父子议题关系。

```text
#72  doro v0.1 版本总单
 └── #163  能力发现总单
      ├── #164  统一能力目录
      ├── #165  MCP 自动发现与索引
      ├── #166  CLI 登记与发现
      ├── #167  调用前动态能力摘要
      └── #168  help.search() 统一搜索
```

## 二、新建的 5 个实施 Issue

| 优先级 | Issue | 内容 |
|---|---|---|
| P0 | [#164](https://github.com/klarkxy/doro/issues/164) | 统一当前窗口可见的能力目录与来源标识 |
| P0 | [#165](https://github.com/klarkxy/doro/issues/165) | 为已接入的下游 MCP 自动索引工具与用途 |
| P1 | [#166](https://github.com/klarkxy/doro/issues/166) | 让显式登记的 CLI 可按命令名和任务用途发现 |
| P0 | [#167](https://github.com/klarkxy/doro/issues/167) | 在 `run_code` 首次调用前展示可检索的任务能力摘要 |
| P0 | [#168](https://github.com/klarkxy/doro/issues/168) | 通过 `help.search(query)` 按任务跨来源查找可用能力 |

## 三、复用并更新的 6 个首版 Issue

| Issue | 新增验收内容 |
|---|---|
| [#11](https://github.com/klarkxy/doro/issues/11) | 能力摘要预算、分级压缩与优先展示 |
| [#150](https://github.com/klarkxy/doro/issues/150) | 从搜索结果进入详细帮助，获取真实调用方式 |
| [#151](https://github.com/klarkxy/doro/issues/151) | 验证宿主工具检索、延迟加载及首次决策可见性 |
| [#160](https://github.com/klarkxy/doro/issues/160) | `doro doctor` 检查能力登记和可见状态 |
| [#161](https://github.com/klarkxy/doro/issues/161) | 从业务意图到能力发现、组合执行的离线示例 |
| [#162](https://github.com/klarkxy/doro/issues/162) | 对照能力摘要引入前后的模型选用率、正确率与开销 |

另外同步更新了 #15、#23、#25、#26、#29，明确提前交付的部分，保留后续版本的完整功能规划。

## 四、已经写入总单的核心设计原则

- **一个执行入口**，继续只对外暴露 `run_code`。
- **调用前可发现**，能力摘要直接进入工具描述、MCP Instructions 和内置 Agent 默认提示。
- **调用后可搜索**，通过 `help.search()` 按任务用途跨来源检索。
- **详细信息按需加载**，通过 `help()` 获取参数、限制和调用示例。
- **统一能力目录**，覆盖 Native、Preset、MCP、CLI、CommonJS。
- **权限与发现分离**，登记和发现能力不会自动扩大执行权限。
- **控制上下文开销**，支持摘要预算、关键词、别名与优先展示。
- **保持轻量**，首版无需额外 LLM 请求或向量数据库。

同时将一个具体场景写入了端到端验收：

> 用户只描述业务目标，不提 doro。模型能够发现对应 MCP 或 CLI，查询具体用法，完成组合执行，并在下一轮复用已有结果。

## 五、更新后的 v0.1 里程碑

| 分类 | 数量 |
|---|---:|
| 版本总单 | 1 |
| 能力发现总单 | 1 |
| P0 实施任务 | 12 |
| P1 实施任务 | 11 |
| **开放 Issue 合计** | **25** |

本次共新建 6 个 Issue，更新 12 个已有 Issue。**18 个 Issue 均已回读验证，父子关系、正文、里程碑和任务清单全部核对通过。**

只更新了 GitHub 规划，未修改源码。

---

**艾薇娜**

那交给你了，清理完所有pr 以后可以进行自由探索优化。考虑到目前事情较多，你可以多并发subagent帮你加速施工。
pr不要太大，加快code review的速度。同样没P0-1，修完你认为没问题的就可以直接合入。

---

**艾薇娜**

margo送审要主动本地插队，不然的话可能会排很久

---

**艾薇娜**

继续吧

---

**艾薇娜**

记得给我留10%

---

**艾薇娜**

清理现有PR，准备收尾吧

---

**艾薇娜**

尽快收尾，没完成的告诉我还有哪些要做的事，我拿去给agy做

---

**Astra**

收尾了。**本轮开放 PR 从 89 个清理到只剩 2 个，最近一次查询额度剩余 16%。** 已停止继续施工。

主干已更新至 `b7a4b42`，本地工作区干净，未发布版本。

### 留给 agy 的任务

| PR | 剩余工作 |
|---|---|
| [#209 能力发现](https://github.com/klarkxy/doro/pull/209) | 解决与热重载的合流冲突。已有本地候选 `v01/catalog-finalize@84d53b5`，mode 全量测试、根模块编译通过，尚未推送 |
| [#193 跨轮 Promise](https://github.com/klarkxy/doro/pull/193) | 子 PR 已全部合入该分支，已修复两项 Promise 排序错误。待同步最终主干、解决冲突并全面复验 |

另外，v0.1 还有 18 个开放 issue 需要根据最终交付结果验收和回填，其中不少功能已经实现。重点补齐 Antigravity 自主选用、Windows Terminal 实体输入法和真实任务对照实验。

**完整交接文档，直接交给 agy 即可**

里面记录了工作树、提交、冲突处理、测试结果、Margo 插队命令和剩余验收事项。合流参考分支也已保留，agy 可以直接接着做。

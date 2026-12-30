**艾薇娜**

我感觉最近的doro使用记录来看，更喜欢拿doro做调查，而不是编辑文件，这是为什么

---

**Astra**

你的感觉是对的。我查了最近三天的 Codex 实际使用记录，也看了 doro 的工具描述、使用指引和文件编辑实现。

**我认为最主要的原因是，我们现在给模型的指令，实际上把 doro 定位成了一个调查和数据处理工具，而常规编辑被明确分配给了其他工具。** 其次才是编辑能力本身的设计差异。

## 一、实际使用情况

统计了 12 月 27 日至 29 日 18:45 的本机 Codex 会话记录。

| 指标 | 数量 |
|---|---:|
| 使用过 doro 的会话 | 16 |
| doro 调用次数 | 324 |
| 使用持久化会话的调用 | 314（96.9%） |
| 子代理发起的调用 | 177（54.6%） |
| 包含数组处理、过滤、切片等操作的调用 | 158 |
| 可直接识别的 `.edit()` 调用 | 1 |
| 可直接识别的 `.write()` 调用 | 0 |
| 在使用 doro 的同一轮任务中成功执行的原生补丁操作 | 74 |

尤其值得注意的是，有一个会话调用了 **101 次 doro，同时成功执行了 51 次原生补丁操作**。

这说明即使模型正在大量使用 doro，而且任务本身有大量编辑需求，它依然会在编辑时切换工具。

这里统计的是可识别的调用代码，持久化窗口中的自定义函数、间接命令写入可能没有被计入。样本也比较集中在 29 日，不能直接代表长期分布。

## 二、最直接的原因是我们自己写的指令

当前全局 AGENTS.md 里有这样一句话，仓库中的 AGENTS.md 也有相同内容。

> **Coexistence**: keep straightforward single-file reads, simple symbol searches, and standard code edits on dedicated file/search/edit tools.

翻译过来就是：

> 简单的单文件读取、符号搜索和常规代码编辑，继续使用专用的文件、搜索和编辑工具。

这个指令对模型而言相当明确。

而前面的优先使用 doro 的场景则是：

- 大文件解析
- 日志分析
- JSON/JSONL 处理
- 目录树聚合
- 跨轮次状态复用
- 并行调查
- 跨平台命令管道

没有一个明确鼓励使用 doro 编辑文件的场景。

所以现在观察到的行为，实际上非常符合我们给出的指导。

## 三、doro 自己的工具描述也在强化这种倾向

在 server.go:593 中，`run_code` 向模型介绍自己的典型使用场景是：

> multi-step analysis, batch inspection, data processing, scripting, or open-ended exploration.

即多步分析、批量调查、数据处理、脚本执行、开放式探索。

再看配套的使用示例。虽然列出了 `fs.write` 和 `fs.edit` 的能力，但是实际演示的主要是：

- 并行读取文件并汇总大小
- 执行 Git 命令
- 解析日志
- 复用之前的数据
- 管理持久化会话

**模型看到的能力列表包含编辑，但看到的使用范例几乎全是调查。**

这些因素叠加起来，就形成了非常稳定的工具选择倾向。

## 四、编辑场景下，doro 目前也确实缺少一些竞争优势

从模型实际操作的角度来看，两种工具的优势分布很不一样。

| 场景 | doro | 原生工具 |
|---|---|---|
| 同时读取几十个文件 | 优势明显 | 需要组织多次调用 |
| 从大量内容中提取少量信息 | 优势明显 | 容易产生大量上下文 |
| 跨轮次复用分析结果 | 优势明显 | 通常需要重新读取 |
| 根据计算结果批量修改 | 优势明显 | 需要生成大量补丁 |
| 手写修改一个函数 | 需要组织 JS 和字符串 | 直接写补丁 |
| 修改一个文件的多个位置 | 需要组织多次替换或自行计算 | 一个补丁即可表达 |
| 同时手写修改多个文件 | 需要自行组织操作 | 一个补丁即可表达 |
| 展示具体修改差异 | 需要额外处理 | 原生支持 |

目前的 fs.edit 实现 本质上是精确字符串替换。

```js
await fs.edit(path, target, replacement)
```

它要求目标文本精确匹配，默认只能出现一次。多处不同的修改需要组织多次调用，或者读取整个文件，在 JS 内存中完成修改，再写回去。

对于普通代码编辑，模型直接生成补丁往往更自然，还能直接获得宿主提供的变更展示。

而调查的时候，doro 可以把几万行原始信息压缩成几十行结论，这个收益就非常明显。

## 五、我觉得还有一个更深层的原因

**调查是一个非常适合程序化处理的过程，而模型通常把代码编辑当作直接创作的过程。**

例如，需要调查 100 个 Go 文件中某个接口的使用情况，模型很容易意识到应该写一段程序来完成。

但当它需要修改其中的三个函数时，它已经知道具体要写什么代码了，自然会倾向于直接输出修改内容。

实际上，doro 在编辑方面最有价值的地方，恰恰是把这两个阶段连接起来。

例如：

```js
// 调查阶段已经得到需要修改的文件和匹配位置
const targets = await findAffectedFiles()

// 根据调查结果生成修改计划
const changes = targets.map(generateChange)

// 检查修改范围
return changes.map(c => ({
  path: c.path,
  count: c.replacements.length
}))
```

下一轮直接复用调查结果执行修改，再验证修改后的状态。

这种工作方式可以避免模型重新读取文件、重新定位、重新生成重复文本。现在的指引对这条工作路径几乎没有强调。

## 六、如果要改善，我会优先做什么

我会分三个层次处理。

### P0：调整工具选择指令

取消把常规代码编辑直接划给专用工具的倾向，明确鼓励模型在以下场景使用 doro：

- 调查结果可以直接用于后续修改。
- 已经在持久化窗口中持有相关文件内容。
- 多个文件需要相似或关联的修改。
- 修改内容可以通过计算生成。
- 可以在同一个程序中完成读取、修改、验证。

同时保留模型自由选择原生补丁的权利。

### P1：补充真正的编辑使用示例

增加完整的工作流程示例：

- 调查 → 修改 → 验证
- 批量重构
- 多文件关联修改
- 基于已有变量生成文件
- 根据测试结果进行修正
- 修改前检查与修改后差异确认

并同步调整 MCP 工具描述，让模型第一次发现 doro 时就能意识到这些用途。

### P2：增强原生编辑能力

我会考虑提供类似以下的接口，这些是设计建议，目前尚未实现。

| 接口 | 用途 |
|---|---|
| `fs.patch()` | 直接应用多文件、多区块补丁 |
| `fs.editMany()` | 一次提交多处精确替换 |
| `fs.transform()` | 基于文件当前内容计算新内容 |
| `fs.diff()` | 获取变更差异 |
| 修改前置条件 | 防止覆盖调查后发生的其他修改 |

其中我最看好的是 `fs.patch()` 和支持修改前置条件的批量编辑能力。前者降低模型迁移已有编辑习惯的成本，后者发挥持久化编程环境的优势。

---

**我的判断是，当前 doro 的调查能力已经获得了模型的高度认可。** 96.9% 的调用使用持久化会话，也说明模型确实在利用它的核心特性。

接下来更值得解决的是，为什么模型完成调查以后，会离开已经积累了大量有效状态的 doro 窗口，转到另一个工具去完成修改。

我会先调整指令和使用示例，观察使用分布的变化，再决定需要补充哪些编辑 API。这样也能区分究竟有多少是引导问题，有多少是实际能力问题。

这次只进行了调查和分析，没有修改代码或全局配置。

---

**艾薇娜**

也就是说可能还得一套模型更熟悉的read、write、edit工具放在doro里，不能只靠commonjs ？

---

**Astra**

对，我觉得这里涉及一个很重要的设计问题：**doro 提供了模型可以编程的环境，但还可以进一步提供模型熟悉的操作方式。**

CommonJS 解决了能力如何组织、加载和扩展的问题，而模型使用这些能力时，还需要一个足够自然的交互层。

## 一、目前的 doro 更像一个编程环境

模型想要修改文件，需要这样思考：

```js
const fs = require("fs")

const file = await fs.read("main.go")
const updated = file.content.replace(oldText, newText)

await fs.write("main.go", updated)
```

当然，目前已经有全局 `fs` 和 `fs.edit()`，可以简化为：

```js
await fs.edit("main.go", oldText, newText)
```

但模型在选择工具的时候，首先看到的是 `run_code`，然后才是在这个工具内部可以使用的文件操作能力。

而传统 Agent 的工具通常直接呈现为：

- Read
- Write
- Edit
- Glob
- Grep
- Bash
- ApplyPatch

模型对这些操作已经有非常成熟的使用习惯。

## 二、我倾向于给 doro 增加一层 Agent 操作接口

保留现有 CommonJS 体系，同时在 coding preset 中提供一套开箱即用的全局函数。

| 全局函数 | 作用 |
|---|---|
| `read()` | 读取文件，支持行范围 |
| `write()` | 创建或覆盖文件 |
| `edit()` | 精确替换 |
| `patch()` | 应用多区块、多文件补丁 |
| `glob()` | 查找文件 |
| `grep()` | 搜索内容 |
| `ls()` | 列出目录 |
| `stat()` | 获取文件信息 |
| `diff()` | 查看差异 |
| `$` | 执行命令 |
| `cd()` | 切换目录 |
| `pwd()` | 当前目录 |

其中一部分已经存在，可以直接复用。

让模型打开窗口就能写：

```js
await read("main.go")
```

```js
await edit("main.go", "oldValue", "newValue")
```

```js
await write("config.json", JSON.stringify(config, null, 2))
```

```js
await patch(`
*** Begin Patch
*** Update File: main.go
@@
- oldValue
+ newValue
*** End Patch
`)
```

简单操作保持简单，复杂操作依然可以自由编程。

## 三、甚至可以提供模型熟悉的参数形式

例如 Claude Code 风格的参数：

```js
await edit({
  file_path: "main.go",
  old_string: "oldValue",
  new_string: "newValue",
  replace_all: true
})
```

同时支持简洁的 JavaScript 参数：

```js
await edit("main.go", "oldValue", "newValue", {
  replaceAll: true
})
```

不过我对同时支持大量不同工具的参数方言有所保留。维护成本、帮助信息长度、参数歧义都会增加。

我更倾向于先统一一套简洁、符合 JavaScript 习惯的接口，保留模型熟悉的操作名称和语义。

## 四、真正值得注意的是工具发现阶段

即便我们增加了这些全局函数，如果模型在外面看到的仍然只是：

```text
run_code
Execute JavaScript in a persistent window.
```

它仍然很可能优先选择宿主提供的编辑工具。

所以我认为应该同时解决三个层次的问题。

| 层次 | 解决的问题 |
|---|---|
| MCP 工具描述 | 让模型知道 doro 可以完成日常编码操作 |
| 全局操作函数 | 让模型无需学习模块体系就能直接操作 |
| CommonJS 模块 | 提供完整、可组合、可扩展的编程能力 |

理想情况下，模型在外面看到的工具描述可以接近这样：

```text
run_code

Read, write, edit, search and patch files, run commands,
and perform arbitrary computations in a persistent
JavaScript workspace.

Available globals:
  read(path, options?)
  write(path, content)
  edit(path, oldText, newText, options?)
  patch(diff)
  glob(pattern, options?)
  grep(pattern, options?)
  $`command`

Variables and results can persist across calls.
Use require() for additional capabilities.
```

这样模型第一次看到 doro，就知道它能直接干哪些事情。

## 五、要不要直接暴露多个 MCP 工具？

这里其实有三个方案。

| 方案 | A. 当前模式 | B. 全局函数模式 | C. 独立 MCP 工具模式 |
|---|---|---|---|
| 外部工具数量 | 1 | 1 | 多个 |
| 模型操作熟悉度 | 一般 | 高 | 很高 |
| 上下文开销 | 低 | 较低 | 较高 |
| 操作可组合性 | 高 | 高 | 单独调用时较低 |
| 持久化状态复用 | 支持 | 支持 | 需要额外设计 |
| 能力扩展 | CommonJS | CommonJS | MCP Schema |
| 对现有架构影响 | 无 | 小 | 较大 |

**我个人最倾向于 B。**

因为我觉得 doro 最有价值的设计之一，就是只有一个代码入口，却可以组合大量能力。为了让模型更容易使用文件操作就重新暴露十几个 MCP 工具，会削弱这个设计带来的优势。

## 六、最终可以形成这样的架构

```text
                    Agent / LLM
                         │
                      run_code
                         │
              Persistent JS Window
                         │
         ┌───────────────┴───────────────┐
         │                               │
    全局操作函数                    CommonJS 模块
         │                               │
    read / write                    require("fs")
    edit / patch                    require("exec")
    grep / glob                     require("coding")
    ls / stat                       require("mcp/...")
    $ / cd / pwd                    自定义模块
         │                               │
         └───────────────┬───────────────┘
                         │
                 Host Capabilities
                         │
              权限、工作区、资源限制
```

两套入口共享底层实现、权限检查和资源限制，避免重复实现文件操作逻辑。

而且这些全局函数应该由 preset 提供。例如：

- `coding` 提供完整读写和执行能力。
- `readonly` 只提供读取和搜索能力。
- 自定义 preset 可以提供自己的全局操作函数。
- 空白窗口继续保持纯净。

---

我觉得这里还有一个更深层的产品定位问题。

**doro 应该允许模型像使用传统 Agent 工具一样使用它，也允许模型随时把这些操作组合成程序。**

例如刚开始只是：

```js
await read("main.go")
```

随后发现需要调查更多文件：

```js
const files = await glob("**/*.go")
```

然后进一步处理：

```js
const sources = await Promise.all(
  files.map(path => read(path))
)
```

最后根据调查结果进行批量修改。

整个过程都可以自然地在同一个窗口中完成，模型无需提前决定这个任务是否值得编写脚本。

我认为这才是值得追求的体验。**让单次操作的使用成本接近传统工具，让复杂操作的能力上限接近完整的编程环境。**

---

**艾薇娜**

不过可能确实是我强求了，也许作为MCP的时候，没必要强烈要求模型一定用doro对吧

---

**Astra**

对，我觉得**作为 MCP，doro 完全没有必要追求高工具调用占比。**

甚至从最近的使用记录来看，模型目前的选择可能已经相当合理了。

## 1. MCP 和 Agent Runtime 的定位不同

这是我觉得需要区分的两个场景。

| | doro 作为 MCP | doro 作为 Agent Runtime |
|---|---|---|
| 宿主 | Codex、Claude Code 等 | Margo、Dorothy 等自研 Agent |
| 已有工具 | 通常有成熟的原生工具 | 可以自行设计 |
| doro 的职责 | 补充宿主能力 | 承载 Agent 的操作能力 |
| 工具选择 | 模型自由选择 | 可以统一通过代码入口 |
| 是否需要完整覆盖文件操作 | 按需提供 | 有必要 |
| 是否追求单一入口 | 无需强求 | 值得探索 |

作为 MCP，doro 面对的是一套已经相当成熟的工具体系。宿主提供的文件编辑、补丁展示、操作审批、变更审查等功能，本身就有很高的价值。

模型愿意使用这些功能是合理的。

## 2. 最近的使用方式，可能恰好体现了 doro 的价值

比如一个典型的开发流程：

| 阶段 | 模型选择的工具 |
|---|---|
| 理解项目结构 | doro |
| 批量搜索相关代码 | doro |
| 分析调用关系 | doro |
| 汇总需要修改的位置 | doro |
| 修改代码 | 原生 apply_patch |
| 执行测试 | 原生 Shell 或 doro |
| 分析大量测试日志 | doro |
| 修复问题 | 原生 apply_patch |
| 批量验证修改结果 | doro |

这其实是一种很好的分工。

尤其是之前观察到的那个会话，101 次 doro 调用，51 次原生补丁操作。换个角度看，**在拥有完整原生工具体系的情况下，模型依然主动使用了 101 次 doro。**

这本身就很值得肯定。

## 3. 如果强行要求模型使用 doro，反而可能产生负收益

例如原本只需要一个简单的补丁，却要求模型：

1. 进入 doro 窗口。
2. 组织 JavaScript 代码。
3. 处理字符串转义。
4. 调用文件修改接口。
5. 自行获取修改差异。
6. 返回修改结果。

还可能失去宿主原生的编辑展示体验。

这样虽然提高了 doro 的使用率，但未必改善了用户体验，也未必降低了 Token 消耗。

## 4. 我甚至会重新考虑刚才提出的全局函数方案

经过这个定位上的区分，我会调整之前的建议。

| 改进项 | 我的建议 |
|---|---|
| 增加 `read()`、`write()`、`edit()` 全局别名 | 暂时没有必要 |
| 增加多个独立 MCP 文件操作工具 | 不建议 |
| 强制模型优先使用 doro 编辑 | 不建议 |
| 删除对常规编辑工具的偏好指引 | 可以考虑改成中性描述 |
| 增加程序化批量修改示例 | 值得做 |
| 增加 `fs.patch()` | 有实际需求时再做 |
| 增强持久化窗口的稳定性 | 高优先级 |
| 降低工具发现和调用成本 | 高优先级 |
| 提高大规模数据处理效率 | 高优先级 |

毕竟现有的 `fs.read()`、`fs.write()`、`fs.edit()` 已经相当简洁。少写一个 `fs.`，恐怕不会实质性改变模型的工具选择。

## 5. doro 更应该关注哪些指标？

我觉得比调用占比更有意义的是：

- **上下文节省量**：原本需要返回十万 Token 的数据，是否只返回了几百 Token 的有效结果。
- **工具往返次数**：原本需要二十次独立调用的操作，是否一次就能完成。
- **状态复用率**：模型是否真正复用了之前计算得到的数据。
- **任务完成质量**：是否能进行过去因为成本过高而放弃的完整调查和验证。
- **执行可靠性**：模型能否顺利完成操作，是否频繁遇到接口误用、超时和状态丢失。
- **自主选择率**：在没有强制指令的情况下，模型是否仍然愿意使用 doro。

最后一点我尤其感兴趣。甚至可以做一个实验，去掉全局 AGENTS.md 中对 doro 的主动推荐，只保留 MCP 自身的工具描述，观察模型在真实任务中的自然选择。

这会比强制使用更有助于判断产品的真实价值。

---

我现在比较倾向于这样的定位：

**doro MCP 是给 Agent 提供一个随时可以使用的、持久化的、可编程的工作环境。**

模型可以在需要的时候进入这个环境，完成调查、计算、转换、修改、验证，也可以随时使用宿主提供的其他工具。

至于你之前一直在探索的单一代码入口、通过代码访问所有工具的 Agent 架构，我依然认为很有价值。但那个方向更适合在 **Margo 或 Dorothy 这样的 Agent 本体中验证**，因为在那里你可以控制整个工具体系、上下文管理和交互方式。

doro 作为 MCP，保持开放、好用、低侵入性就很好。模型在最适合它的场景下主动选择它，已经是一种成功。

---

**艾薇娜**

那如果只是从doro gui这种只有一个run_code工具的角度来看呢？

---

**Astra**

如果单独从 **doro GUI 这种只有一个 `run_code` 工具的 Agent** 来看，我的判断就不一样了。

我认为值得认真建设一套面向模型的原生编码操作能力，而且这可能是 doro GUI 成为一个优秀 Coding Agent 的关键。

不过，我刚才看了一下实际源码，发现我们已经有了相当不错的基础。

## 一、目前的 GUI 已经比 MCP 更接近理想状态

在 line.go 和 coding.go 中，模型的系统提示词已经明确告诉模型：

- 你只有一个 `run_code` 工具。
- 你拥有一个持久化 JavaScript 窗口。
- 变量和执行结果可以跨轮次复用。
- coding preset 提供文件操作和命令执行能力。
- 当前可用的文件操作函数签名会直接注入提示词。

也就是说，在启用 coding preset 和全局快捷方式的情况下，模型已经可以直接写：

```js
await fs.read("main.go")
```

```js
await fs.edit("main.go", oldText, newText)
```

```js
await fs.write("main.go", content)
```

并不需要每次都通过 CommonJS 加载模块。

所以，**GUI 当前更值得关注的是这些操作是否足够好用、完整，以及是否符合模型的编码习惯。**

## 二、如果只有一个工具，我希望它内部拥有完整的 Coding Agent 操作体系

我会把能力分成三个层次。

### 第一层：常规编码操作

模型可以像使用传统 Agent 工具一样，直接完成日常工作。

| 操作 | 当前能力 | 建议 |
|---|---|---|
| `fs.read()` | 已有 | 保留，优化读取体验 |
| `fs.write()` | 已有 | 增强覆盖保护 |
| `fs.edit()` | 已有 | 增强匹配与错误反馈 |
| `fs.remove()` | 已有 | 保留 |
| `fs.glob()` | 已有 | 保留 |
| `fs.grep()` | 已有 | 保留 |
| `fs.list()` | 已有 | 保留 |
| `fs.patch()` | 缺少 | **优先增加** |
| `fs.editMany()` | 缺少 | 建议增加 |
| `fs.diff()` | 缺少 | 建议增加 |
| `$` | 已有 | 保留 |

我现在反而觉得，可以继续使用 `fs` 命名空间。JavaScript 模型对 `fs.read()` 这种表达也很熟悉，没必要为了省三个字符引入大量全局变量。

### 第二层：程序化操作

这是 doro 相比传统 Coding Agent 最有潜力的地方。

例如，模型发现一个项目有 60 个文件需要进行同样的修改，可以直接在窗口中计算：

```js
const files = await fs.glob("**/*.go")

const changes = []

for (const path of files) {
  const { content, truncated } = await fs.read(path)
  if (truncated) throw Error(`Incomplete read: ${path}`)

  if (content.includes("oldAPI(")) {
    changes.push({
      path,
      before: content,
      after: content.replaceAll("oldAPI(", "newAPI(")
    })
  }
}

return changes.map(c => c.path)
```

下一轮就可以利用之前的结果生成差异、检查修改范围、执行修改。

假设未来提供相应接口：

```js
await fs.diff(changes)
```

```js
await fs.apply(changes)
```

模型不需要重新生成几十份修改内容。

### 第三层：自由编程与能力扩展

继续保留 CommonJS。

```js
const parser = require("parser")
const github = require("mcp/github")
const project = require("project")
```

让模型可以使用第三方模块、自定义模块、外部 MCP 服务，也可以自己定义函数并跨轮次复用。

这三个层次可以同时存在，共享同一个 JavaScript 窗口。

## 三、我现在认为 GUI 最缺的是 Patch 能力

如果让我只选一个优先做的功能，我会选择 `fs.patch()`。

因为模型进行代码编辑时，有两种非常典型的思维方式。

**第一种是直接创作修改内容。**

例如修改一个函数，顺便调整几个调用点。

```js
await fs.patch(`
*** Begin Patch
*** Update File: main.go
@@
-func run() {
+func run(ctx context.Context) {
@@
-    start()
+    start(ctx)
*** Update File: app.go
@@
-    run()
+    run(ctx)
*** End Patch
`)
```

**第二种是计算修改内容。**

```js
for (const file of targets) {
  await fs.edit(file, oldName, newName, {
    replaceAll: true
  })
}
```

第一种适合 Patch，第二种适合 JavaScript。

doro 目前对第二种方式的支持已经比较自然，但第一种方式还需要模型自行组织多次字符串替换。

我希望它能同时支持这两种编码习惯。

## 四、GUI 还有一个比 MCP 更重要的问题——人如何理解模型的操作

我看了 桌面端的权限实现 和 桌面端说明，目前模型每次申请执行 `run_code`，用户看到的是 JavaScript 代码和输入参数，授权覆盖整段程序。

假设模型提交：

```js
await fs.apply(changes)
```

这对模型而言非常方便，因为 `changes` 已经存在于持久化窗口中。

但是对于用户而言，仅凭这一行代码，很难知道它到底要修改什么。

因此，我认为 GUI 最终还需要具备**理解并展示实际操作的能力**。

例如下面这种界面。

```text
┌─ run_code ──────────────────────────────────┐
│                                             │
│  await fs.apply(changes)                    │
│                                             │
│  将修改 3 个文件              +28  -12       │
│                                             │
│  ▾ main.go                    +12   -4       │
│    - func run() {                           │
│    + func run(ctx context.Context) {        │
│                                             │
│  ▸ app.go                      +8   -5       │
│  ▸ main_test.go                +8   -3       │
│                                             │
│                 [拒绝]  [允许本次修改]       │
└─────────────────────────────────────────────┘
```

这需要底层文件操作在实际写入前生成可审查的变更，并由宿主负责展示和授权。任意 JavaScript 和子进程仍然需要各自适用的授权机制，不能假设所有副作用都可以提前推导出来。

这也是单工具架构需要解决的一个核心交互问题。

## 五、我对 doro GUI 的理想架构

```text
                         LLM
                          │
                       run_code
                          │
             Persistent JavaScript Window
                          │
        ┌─────────────────┼─────────────────┐
        │                 │                 │
   Coding API        JavaScript         CommonJS
        │                 │                 │
    fs.read          变量与函数          用户模块
    fs.write         数据处理            MCP 服务
    fs.edit          逻辑控制            第三方库
    fs.patch         批量操作            扩展能力
    fs.diff          状态复用
    $
        │                 │                 │
        └─────────────────┼─────────────────┘
                          │
                   Host Capabilities
                          │
              操作记录 / 权限 / 变更反馈
                          │
                       doro GUI
```

对模型而言，始终只有一个工具。

对用户而言，依然能够看到明确的文件读取、搜索、编辑、命令执行、差异展示等操作。

**单一工具入口和丰富的操作语义完全可以同时成立。**

## 六、如果是我来安排 GUI 的演进顺序

| 优先级 | 能力 |
|---|---|
| P0 | 完整的多文件 Patch 支持 |
| P0 | 编辑失败时提供足够模型自我修正的反馈 |
| P0 | 文件变更差异展示 |
| P1 | 批量编辑与修改前置条件检查 |
| P1 | 宿主层面的操作记录与结构化展示 |
| P1 | 基于实际变更内容的授权 |
| P2 | 可复用的变更计划、预览与应用 |
| P2 | 文件级修改历史与安全恢复 |
| P3 | 根据真实模型表现决定是否增加全局快捷函数 |

还有一点，之前统计的 MCP 使用记录无法直接证明 GUI 中模型的编辑体验如何。GUI 没有原生 `apply_patch` 可以切换，模型可能会熟练使用 `fs.edit()`，也可能转而频繁使用 Shell、Python 脚本或整文件重写。这需要单独测试。

---

我觉得 doro GUI 最有意思的地方就在这里。

传统 Coding Agent 把 Read、Write、Edit、Bash 等操作定义成模型可以调用的工具。doro 可以把这些操作定义成一门模型已经熟悉的编程语言里的标准库。

**工具调用协议只负责让模型进入这个环境，标准库负责让模型在这个环境里高效地工作。**

这也是我认为单一 `run_code` 架构值得继续坚持的原因。

---

**艾薇娜**

你的知识好像没看新的pr和issue

---

**Astra**

确实，我上一轮分析用的是旧版本代码。我刚刚核对了 GitHub 最新的 PR、Issue，以及对应分支的实际源码。

**本地 `main` 还停留在 `674dbea`，已经落后远端 `main` 47 个提交。而且目前还有三个非常重要的开发 PR 正在审查中。**

这直接改变了我对 doro GUI 的判断。

## 一、我之前遗漏了哪些进展

截至 2026 年 12 月 29 日，实际情况如下。

| PR | 状态 | 内容 |
|---|---|---|
| #403 | 已合并 | 拆分 preset，引入 HostCaps |
| #404 | 已合并 | 流式输出、命令环境变量 |
| #405 | 已合并 | 移除 `--preset`，切换到 `--cap` |
| #406 | 已合并 | 统一能力发现、模型提示词、MCP 描述 |
| #407 | 已合并 | 会话归档和能力边界隔离 |
| #408 | 已合并 | 文档、插件、示例与迁移验收 |
| **#425** | 审查中 | **开发 Agent 核心能力** |
| **#426** | 审查中 | **GUI、TUI、ACP、MCP 四端升级** |
| **#427** | 审查中 | **开发任务验收、打包与发布准备** |

其中 HostCaps 已经取代了我之前反复提到的 coding preset。模型的能力描述也已经根据实际挂载的能力生成。([github.com](https://github.com/klarkxy/doro/pull/406))

## 二、我之前建议增加的功能，大部分已经做了

我直接检查了 #425 最新提交 `dc2c9b5` 和 #426 最新提交 `3d8baeb` 的源码。

| 我之前的建议 | 最新 PR 中的实际情况 |
|---|---|
| 单文件多处编辑 | ✅ `fs.edit(path, { edits })` |
| 修改前置条件检查 | ✅ `expectedVersion` |
| 修改前预览 | ✅ `dryRun` |
| 文件差异 | ✅ `fs.diff()` |
| 安全写入 | ✅ 原子写入 |
| 保留换行和 BOM | ✅ 已实现 |
| 冲突检测 | ✅ 已实现 |
| 修改撤销 | ✅ `session.undo()` |
| 结构化操作记录 | ✅ Receipts |
| 按实际操作审批 | ✅ Approval Engine |
| GUI 逐文件差异面板 | ✅ 已实现 |
| GUI 操作确认 | ✅ 已实现 |
| 多文件 Patch 文本接口 | 尚未发现 |
| 审批弹窗直接展示待写入的完整差异 | 尚未发现 |

这里的 ✅ 表示对应 PR 分支已有实现，尚未全部合入主分支。

尤其是 #410 和 #411，已经完整覆盖了我上一条提出的大部分安全编辑和审批需求，甚至考虑了并发修改、用户原有 Git 差异、部分失败和选择性撤销。([github.com](https://github.com/klarkxy/doro/issues/410))

### 现在的 fs.edit 已经相当完整

按照 #425 里的实际接口，模型已经可以这样操作：

```js
const file = await fs.read("main.go")

const edits = [
  {
    target: "func run() {",
    replacement: "func run(ctx context.Context) {"
  },
  {
    target: "    start()",
    replacement: "    start(ctx)"
  }
]

await fs.edit("main.go", {
  edits,
  expectedVersion: file.version,
  dryRun: true
})
```

确认后直接复用窗口里的变量：

```js
await fs.edit("main.go", {
  edits,
  expectedVersion: file.version
})
```

再检查任务差异：

```js
await fs.diff()
```

这已经具备了我之前设想的程序化编辑工作流的主要能力。

## 三、甚至真实模型的开发验收也已经做过了

这是我之前遗漏的另一个重要信息。

#420 已经定义了 12 类开发任务的四端验收标准，其中明确要求真实模型、独立结果校验，以及区分 MCP 工具未加载、未被选择和执行失败等情况。([github.com](https://github.com/klarkxy/doro/issues/420))

而 #427 分支的 `verify/V0.1-EVIDENCE.md` 已经记录了一轮基于 `deepseek-v4.1-flash` 的真实模型验收。

| GUI 开发任务 | 记录结果 | 耗时 |
|---|---|---:|
| DEV-02 修复计算错误并补充单测 | PASS | 19.9s |
| DEV-03 跨文件实现新功能 | PASS | 4m44.1s |
| DEV-04 定位并修复失败测试 | PASS | 55.9s |
| DEV-06 保护用户已有修改 | PASS | 16.2s |
| DEV-12 首次配置并完成代码修改 | PASS | 2m47.2s |

该文档报告四端合计 **48/48 PASS**。

需要区分的是，这些是 PR 中记录的候选版本 `d5a32e6` 的验收结果。我没有独立复跑，最终合并版本也还需要重新验证，部分物理设备人工验收仍待完成。

## 四、基于最新版本，我重新回答你最初的问题

**我现在认为，doro GUI 暂时不需要额外设计一套模型熟悉的 Read、Write、Edit 工具。**

因为目前的架构实际上已经形成了这样一套体系：

```text
                   Agent
                     │
                  run_code
                     │
             Persistent JS Window
                     │
         ┌───────────┼───────────┐
         │           │           │
        fs          exec      CommonJS
         │           │           │
       read         run        modules
       write        start      plugins
       edit         logs       MCP
       diff         stop
       grep         restart
       glob
         │           │           │
         └───────────┼───────────┘
                     │
                  HostCaps
                     │
          ┌──────────┼──────────┐
          │          │          │
       Approval   Receipts   FileDiff
          │          │          │
          └──────────┼──────────┘
                     │
                 GUI / TUI
```

而且 #57 已经明确了产品目标，普通用户无需学习 JavaScript，Agent 应完成跨文件开发任务，开发能力不依赖额外顶层模型工具。([github.com](https://github.com/klarkxy/doro/issues/57))

这个方向已经非常清晰了。

## 五、现在真正值得研究的问题

我认为接下来更有价值的是研究**模型使用现有编辑接口的实际效率**。

比如：

| 观察项 | 想回答的问题 |
|---|---|
| `fs.edit` 使用率 | 模型是否自然选择精确编辑 |
| 多区块编辑使用率 | 模型是否理解 `edits` 参数 |
| `fs.write` 覆盖比例 | 模型是否频繁重写整个文件 |
| Shell 间接编辑比例 | 模型是否绕开已有文件接口 |
| 编辑失败后的重试次数 | 错误反馈是否足够有效 |
| `expectedVersion` 使用情况 | 模型是否主动利用版本保护 |
| 持久化变量复用情况 | 模型是否在调查和编辑之间复用状态 |
| 编辑阶段 Token 消耗 | 现有编辑方式是否足够经济 |

只有这些数据表明存在明显问题，才值得考虑增加 `fs.patch()` 或其他编辑接口。

---

**修正后的结论是，doro 已经走到了应该通过真实使用数据检验现有设计的阶段。**

之前我把它当成了一个还需要补齐基础编码能力的 JavaScript Agent 环境。看完最新 PR 后，它已经具备了一套相当完整的开发 Agent 基础设施。

现在应该重点观察模型能否把这套基础设施用好。单凭 MCP 环境下模型偏好使用宿主编辑工具，还不足以说明 doro 自身的编辑接口设计存在问题。

---

**艾薇娜**

那也就是需要一批工具，这批工具直接放最外层，不需要fs.这个前缀，是这个意思吗

---

**Astra**

可以这么理解，但我想区分一下这两个概念。

- **模型工具层**：依然只有一个 `run_code`。
- **JavaScript 全局层**：直接提供一批适合 Agent 使用的内置函数。

也就是让模型可以直接写：

```js
await read("main.go")
await write("main.go", content)
await edit("main.go", oldText, newText)
await grep("func main")
await glob("**/*.go")
await diff()
await $`go test ./...`
```

同时保留原有的模块化接口：

```js
const fs = require("fs")

await fs.read("main.go")
await fs.edit("main.go", oldText, newText)
```

两者共享底层实现、权限、审批、操作记录和差异追踪。

## 不过，我觉得有两种设计值得区分

### 方案 A：纯粹的全局别名

```js
read  = fs.read
write = fs.write
edit  = fs.edit
grep  = fs.grep
diff  = fs.diff
```

实现成本很低，但收益主要是减少输入和降低发现成本，同时会占用更多全局变量名。

### 方案 B：面向 Agent 优化的全局函数

全局函数可以拥有更适合模型日常操作的交互语义，底层模块继续提供完整的结构化编程接口。

例如：

```js
// 直接阅读，默认显示行号、截断信息
await read("main.go", 100, 200)

// 编程处理，取得完整的结构化结果
const file = await fs.read("main.go")
```

```js
// 日常编辑，默认返回简洁的变更反馈
await edit("main.go", oldText, newText)

// 精细控制
await fs.edit("main.go", {
  edits,
  expectedVersion,
  dryRun: true
})
```

这个方案的价值更大，但必须避免两套接口产生行为分歧，尤其不能丢失截断、冲突和部分失败等重要信息。

## 我更感兴趣的是这个设计问题

doro 的 JS 窗口究竟应该更像一个通用 JavaScript REPL，还是一个专门为人类和 Agent 设计的可编程 Shell？

如果是后者，那么全局函数就非常自然了。

```js
pwd()
cd("src")
await ls()
await read("main.go")
await grep("TODO")
await edit("main.go", "foo", "bar")
await $`go test ./...`
await diff()
```

人类可以直接使用，模型也可以直接使用。需要复杂操作时，随时可以引入变量、循环、函数和模块。

而且 doro 本来就已经有 `cd()`、`pwd()`、`glob()`、`$` 这些全局快捷方式了，沿着这个方向扩展是合理的。

**我个人倾向于保留 `fs.*` 作为稳定的编程接口，同时提供一小批高频的顶层操作函数，形成 doro 自己的交互式标准库。**

至于仅仅去掉 `fs.` 前缀能否明显改善模型表现，目前还没有数据支持。我认为它对人类直接使用 GUI 的价值，甚至可能比对模型的价值更大。

---

**艾薇娜**

我们不能做太多的commonjs以外的特化，因为模型没看过说明书的前提下是无法理解我们的设计的

---

**Astra**

是的，这其实是一个非常重要的设计约束。

**doro 应该尽可能利用模型已有的知识，减少需要模型临时学习的知识。**

模型在训练过程中已经见过大量的 JavaScript、CommonJS、Node.js 代码。当它看到：

```js
const fs = require("fs")
```

就已经建立了相当丰富的预期。

但如果我们设计：

```js
await read("main.go", 100, 200)
```

模型就需要额外知道：

- `read` 是否存在？
- 第二个参数是起始行还是偏移量？
- 第三个参数是结束行还是读取长度？
- 返回字符串还是结构化对象？
- 是否自动添加行号？

每个特化设计都会增加模型的学习成本、提示词成本和误用概率。

## 我会重新考虑刚才的建议

甚至进一步思考，doro 应该在多大程度上遵循 Node.js 已有的接口习惯。

| 设计 | 模型已有知识的可利用程度 |
|---|---|
| `require("fs")` | 很高 |
| `fs.readFile(path, "utf8")` | 很高 |
| `fs.writeFile(path, content)` | 很高 |
| `fs.read(path)` | 有一定基础，但具体语义需要说明 |
| `fs.edit(path, old, new)` | 容易推断 |
| `fs.edit(path, { edits })` | 需要了解参数结构 |
| `read(path, start, end)` | 需要了解自定义约定 |
| 自定义 DSL | 高度依赖说明书 |

当然，CommonJS 本身只规定了模块组织方式，Node.js 的 API 是另一层约定。两者都可以成为我们利用模型已有知识的来源。

## 这也意味着 doro 的特化应该集中在真正有价值的地方

我会保留这些特化：

- 持久化变量与跨轮次状态。
- 顶层 `await`。
- 编号结果 `_1`、`_2`、`_`。
- `help()`、`dir()` 等能力发现机制。
- 宿主权限、审批、操作回执。
- 安全编辑、差异追踪和撤销。

这些都是 doro 有实际价值的能力。

但对于普通的文件读写、进程执行、路径处理、数据转换，应该优先考虑模型已经熟悉的表达方式。

## 还有一个我觉得很好的设计检验标准

**假设把 doro 的说明书全部拿掉，只告诉模型以下几句话，它还能完成多少工作？**

```text
You have a persistent JavaScript environment.
CommonJS and top-level await are supported.
Use require.available() to discover modules.
Use help() to inspect unfamiliar APIs.
```

如果模型仍然能够比较顺利地完成开发任务，那么接口设计就相当成功。

如果模型必须阅读几千 Token 的专用说明，才能正确完成一次普通文件编辑，那就应该反思接口本身。

---

所以我现在更倾向于：

- 保留单一 `run_code`。
- 保留 CommonJS 作为主要能力组织方式。
- 保留 `fs.*` 等模块命名空间。
- 不急于增加 `read()`、`write()`、`edit()` 等全局别名。
- 对新增能力优先采用已有生态的常见接口约定。
- 无法沿用已有约定时，再通过自解释的命名和按需帮助提供扩展。

**模型的预训练知识，本身就是 doro 可以免费利用的一部分上下文。**

我们应该尽可能利用它。

---

**艾薇娜**

那也就是我们目前完美无缺，不需要调整？

---

**Astra**

不是。我觉得我前面的分析有一个问题，随着你提出不同的考虑，我不断调整建议，最后却没有坚持一套统一的评价标准。

重新审视之后，我认为 **doro 目前的架构方向比较合理，但面向模型的 API 设计仍然有值得优化的地方。**

尤其是你刚才提出的约束——模型没有看过说明书，也应该能够凭借已有知识使用它。如果严格按照这个标准衡量，现有 doro 其实还有不少问题。

## 一、CommonJS 的外观，并不代表模型熟悉里面的 API

例如模型看到：

```js
const fs = require("fs")
```

很自然就可能尝试：

```js
const content = await fs.readFile("main.go", "utf8")
await fs.writeFile("main.go", content)
```

而 doro 目前提供的是：

```js
const { content } = await fs.read("main.go")
await fs.write("main.go", content)
```

这里甚至存在一个潜在问题，**熟悉的模块名称会让模型产生不符合实际的 API 预期。**

`fs.read` 在 Node.js 中本身就有不同的语义。

类似的问题还有：

| 模型可能自然尝试 | doro 当前接口 |
|---|---|
| `fs.readFile()` | `fs.read()` |
| `fs.writeFile()` | `fs.write()` |
| `fs.readdir()` | `fs.list()` |
| `fs.unlink()` | `fs.remove()` |
| `require("child_process")` | `require("exec")` |
| `require("path")` | 需要根据实际挂载能力确定 |
| `await fs.read(path)` 得到字符串 | 得到包含 `content` 等字段的对象 |

我们采用了 CommonJS 的模块组织方式，但具体的操作接口仍有大量自定义约定。

这是第一个值得研究的问题。

## 二、现在的编辑接口对模型而言，仍然可能不够经济

虽然 #425 已经支持多区块编辑，但我们可以比较一下表达同一个修改需要模型生成什么。

### 现有 fs.edit

```js
await fs.edit("main.go", {
  edits: [
    {
      target: `func run() {
    fmt.Println("start")
    start()
}`,
      replacement: `func run(ctx context.Context) {
    fmt.Println("start")
    start(ctx)
}`
    }
  ]
})
```

### Patch 形式

```diff
--- a/main.go
+++ b/main.go
@@ -1,4 +1,4 @@
-func run() {
+func run(ctx context.Context) {
     fmt.Println("start")
-    start()
+    start(ctx)
 }
```

对于较长函数、包含大量上下文的修改，精确字符串替换可能需要模型重复生成相当多的内容。

另外还有一个很实际的问题，**JavaScript 本身会增加一层字符串转义。**

当模型修改的目标是 JavaScript、Go 原始字符串、正则表达式、Markdown 代码块时，反引号、反斜杠、`${}` 都可能增加操作难度。

这个问题即使加上 `patch()` 也不会完全消失，值得专门研究如何利用已有的 `inputs` 参数来承载修改内容。

所以我依然认为 Patch 能力具有潜在价值，只是优先级需要实测决定。

## 三、能力发现本身也有成本

现在 doro 有：

```js
help()
help("fs")
help.search()
require.available()
require.resolve()
dir()
```

这些能力很强，但从模型使用角度来看，发现能力也是一种开销。

假设模型只是想修改一个文件，却先执行了：

```js
require.available()
```

```js
help("fs")
```

```js
help(fs.edit)
```

最后才开始编辑。

那么即使每次返回都很精简，还是多了几次模型推理和工具往返。GUI 开启逐次确认时，还可能增加用户的操作负担。

我认为应该追求一个目标：

**高频操作可以直接使用，低频操作可以按需发现，复杂操作可以通过编程组合。**

这三者需要同时成立。

## 四、目前的验收证明了可用性，但没有充分证明易用性

这是我认为现有项目最值得补充的部分。

#427 中记录的 48/48 PASS 很有意义，但它主要回答了模型能否完成任务。

还有一些问题没有得到充分回答：

- 模型用了多少轮才完成任务？
- 有多少次调用是为了了解 doro 自己的接口？
- 有多少次 API 猜测错误？
- 有多少次编辑失败后重新读取文件？
- 有多少次通过 Shell 绕开 `fs.edit`？
- 模型是否大量使用整文件重写？
- 换一个能力较弱、训练数据不同的模型，表现如何？
- 删除详细 API 使用说明后，任务成功率会下降多少？
- 相比传统多工具 Agent，单工具架构实际节省了多少 Token？

一个任务花 5 轮完成和花 30 轮完成，都可以是 PASS，但产品体验差别很大。

## 五、如果由我决定，我会这样安排下一阶段

| 优先级 | 方向 | 我的判断 |
|---|---|---|
| P0 | 真实模型 API 误用统计 | 应该做 |
| P0 | 极简提示词下的开发任务验收 | 应该做 |
| P0 | 单工具与传统多工具的对照实验 | 应该做 |
| P1 | 高频 Node.js API 兼容性 | 值得研究 |
| P1 | Patch 与精确替换的效率对比 | 值得研究 |
| P1 | 减少代码字符串转义负担 | 值得研究 |
| P1 | 优化错误反馈与模型自恢复 | 持续改进 |
| P2 | 增加全局 `read`、`write`、`edit` | 暂无充分依据 |
| P2 | 大规模实现 Node.js 兼容层 | 暂不建议 |

我尤其想做的是一组控制变量实验。

| 实验组 | 提供给模型的环境 |
|---|---|
| A | 传统 Read、Write、Edit、Bash 等独立工具 |
| B | 当前 doro，完整默认提示词 |
| C | 当前 doro，极简提示词 |
| D | doro，增加常用 Node.js 兼容接口 |
| E | doro，增加 Patch 能力 |
| F | doro，增加顶层快捷函数 |

使用相同模型、相同任务、相同初始仓库、相同预算，重复执行，记录成功率、Token、耗时、调用次数、误用次数和修改质量。

这样我们才能判断哪些特化真正有价值。

---

**我对 doro 现阶段的核心评价是，工程机制的完善程度已经领先于模型交互效率的验证程度。**

HostCaps、审批、回执、差异、撤销、持久化窗口，这些基础设施已经做得相当深入了。

但 doro 最核心的产品假设——**一个持久化的 JavaScript 编程环境，能否让模型比使用一组传统工具更加高效、准确、自然地完成工作**——我觉得目前还没有被充分验证。

这可能才是 v0.1.0 之后，最值得投入精力的方向。

---

**艾薇娜**

关于help，其实我在想的是，既然模型每次一开始都必须先help一次拉到顶层函数，那是不是意味着可以直接动态注入更合适？

---

**Astra**

我认为是的，而且我觉得这个思路比增加一套新的全局函数更有价值。

**如果一份信息是模型在每个新窗口开始工作前都必须获取的，那么它就应该成为初始上下文的一部分。**

让模型主动调用 `help()` 获取这些信息，实际上多了一次本来可以省掉的模型推理和工具往返。

不过，我刚刚检查了 #426 分支的最新本地代码 `f1ece59`，发现 doro 目前已经部分实现了这个思路，只是还可以进一步统一。

## 一、目前已经有两套动态能力描述

| 机制 | 当前作用 |
|---|---|
| `CapabilitySummaryWithBudget()` | 根据实际注册的模块生成精简任务索引 |
| `hostcap.PromptSection()` | 根据 HostCaps 动态生成全局变量、文件操作签名、命令执行接口等 |
| `help()` | 在 JS 窗口中查询模块、内置函数、全局变量和历史结果 |
| `help("fs")` | 查询模块的具体方法 |
| `help(fs.edit)` | 查询单个方法的详细说明 |

GUI 的默认系统提示词已经包含前两部分。例如启用文件写入能力时，`fs.edit` 的签名会被注入；只读窗口则不会注入写入接口。

与此同时，当前 MCP 的使用指引仍然明确要求模型先通过 `help()` 等方法检查能力。这也是为什么我们经常能看到模型第一步就调用 `help()`。

所以这里需要区分两个问题：

- 能力信息是否已经动态生成？
- 模型是否仍然被要求重复获取这些信息？

## 二、我理想中的设计是分层注入

将 `help` 的信息按照使用频率和详细程度分成三层。

### L0：默认动态注入，模型无需调用工具

提供当前窗口的执行环境、全局符号、可用模块和高频操作签名。

例如一个开发窗口可以自动生成这样的内容：

```text
Persistent JavaScript window (CommonJS, top-level await).

Globals:
  fs, exec, $, process, cd, pwd, glob
  help, dir, sleep, require, inputs, _, _n, _error

fs:
  read(path, options?) -> { content, truncated, version, ... }
  write(path, content, options?)
  edit(path, target, replacement, options?)
  edit(path, { edits, expectedVersion?, dryRun? })
  remove(path)
  list(path?, options?)
  glob(pattern, options?)
  grep(pattern, options?)
  stat(path)
  diff(path?)

exec:
  run(command, args?, options?)
  start(command, args?, options?)
  status, logs, waitReady, waitExit, stop, restart, list

Other modules:
  workspace, process

Use help(value) for details.
Use help.search(query) to discover additional capabilities.
```

这里只是示意，实际内容根据当前窗口自动生成。

模型拿到任务就可以直接工作。

### L1：按需查询模块

```js
help("fs")
```

返回完整的方法签名、参数名称、返回值等。

适合模型知道哪个模块可以解决问题，但不确定具体有哪些选项。

### L2：按需查询详细文档

```js
help(fs.edit)
```

返回：

- 完整参数定义
- 使用示例
- 多种重载形式
- 冲突处理
- 错误语义
- 权限要求
- 操作限制
- 注意事项

低频信息不会长期占据模型上下文。

## 三、最好让注入和 help 共用同一个信息源

这是我觉得架构上最重要的一点。

目前已经存在模块注册信息、能力目录、函数 Usage、详细帮助、HostCaps 提示词等机制。可以进一步让它们共用统一的元数据。

```text
                 Module Registry
                        │
                Capability Metadata
                        │
          ┌─────────────┼─────────────┐
          │             │             │
       Compact       Overview       Detail
          │             │             │
     初始动态注入     help("fs")    help(fs.edit)
          │             │             │
       高频签名       完整签名       完整文档
```

这样以后增加一个函数，只需要在注册能力的时候定义一次元数据。

模型提示词、`help()`、能力搜索、GUI 补全等地方就可以自动同步，减少手工维护和版本漂移。

## 四、动态注入不等于每一轮都重新生成

这里还需要考虑持久化窗口和上下文缓存。

我会区分稳定信息和动态信息。

| 信息 | 注入时机 |
|---|---|
| JavaScript 执行规则 | 窗口初始化 |
| 内置函数 | 窗口初始化 |
| HostCaps 与对应 API | 窗口初始化或能力发生变化 |
| CommonJS 模块目录 | 初始化或目录变化 |
| 外部 MCP 服务 | 初始化或连接状态变化 |
| 外部 MCP 的全部工具定义 | 按需查询 |
| 用户定义的变量和函数 | 按需查询，必要时在恢复窗口时提供摘要 |
| 历史执行结果 | 按需查询 |
| 当前工作目录 | 在需要时提供最新状态 |

尽量保持系统提示词的稳定前缀，避免因为临时变量、执行结果、当前时间等变化而反复破坏缓存复用。

尤其不能直接把完整的 `help()` 输出原样塞进系统提示词，因为它还包含用户变量、加载状态、历史结果等不断变化的信息。

## 五、这个方案还可以解决我们前面讨论的 CommonJS 问题

我们之前一直担心模型不知道：

```js
fs.read(path)
```

和 Node.js 的文件读取接口有什么区别。

如果启动时已经提供：

```text
fs.read(path, options?) -> { content, truncated, version, ... }
```

模型就不需要额外学习 doro 的整套设计，也不需要猜测 `fs.readFile()` 是否存在。

同样也不需要为了提高发现概率而增加：

```js
read()
write()
edit()
```

这些额外的全局别名。

**保留清晰的模块命名空间，同时让模型天然知道当前环境提供了什么。**

## 六、我建议给 doro 确立一个明确的设计目标

> 模型在开始处理常规任务时，无需通过任何一次额外的工具调用来了解基础执行环境及高频操作。只有遇到未知能力、复杂参数或特殊行为时，才需要主动查询帮助。

相应地，可以增加几项验收指标：

- 常规任务首次有效操作前的纯能力查询次数。
- 仅用于 `help()` 的工具调用占比。
- 模型猜测不存在的 API 的次数。
- 初始能力描述的 Token 消耗。
- 能力描述与真实运行环境的一致性。
- 首次操作的成功率。

我甚至觉得，**对于常规文件读取、搜索、修改和执行测试，理想的纯帮助查询次数应该是零。**

这也符合 doro 的单工具设计哲学。传统 Agent 在注册工具时，模型天然就能看到工具名称、描述和参数 Schema。doro 把所有能力收进 `run_code` 以后，这部分信息依然有存在的必要，只是可以用更加紧凑的 JavaScript 函数签名来表达。

---

**艾薇娜**

诶，还有个问题，你刚才说的是，我们只是支持了commonJS的标准，并没有实际按nodejs来，是么？

---

**Astra**

对，准确地说，**doro 实现了自己的 JavaScript 运行环境，支持 CommonJS 模块机制，但没有按照 Node.js 的标准库 API 来实现。**

我刚刚重新核对了 #426 分支的源码，确实如此。

## 一、目前 doro 与 Node.js 的关系

| 层次 | Node.js | doro |
|---|---|---|
| JavaScript 引擎 | V8 | MoeJS |
| 宿主实现 | C++ / JavaScript 等 | Go |
| CommonJS | 支持 | 支持 |
| `require()` | Node.js 模块解析机制 | 宿主控制的模块解析机制 |
| `module.exports` | 支持 | 支持 |
| ESM | 支持 | 不支持 |
| 文件系统 API | Node.js 标准库 | doro 自定义 |
| 进程 API | Node.js 标准库 | doro 自定义 |
| 子进程 API | `child_process` | `exec`、`$` |
| npm 生态 | 原生支持 | 受控的 CommonJS 包，完整 npm 能力尚未实现 |
| 权限与审批 | Node.js 自身机制 | HostCaps、PathGuard、Approval 等 |

甚至在仓库的 README.md 中也明确写了：

> 仅提供 ESM 的包不在支持范围内，也不追求完整 Node.js 兼容。

## 二、最典型的就是 fs 模块

虽然两者都可以写：

```js
const fs = require("fs")
```

但是拿到的东西有很大区别。

| 操作 | Node.js `fs/promises` | doro `fs` |
|---|---|---|
| 读取文件 | `readFile(path, "utf8")` | `read(path)` |
| 写入文件 | `writeFile(path, content)` | `write(path, content)` |
| 列出目录 | `readdir(path)` | `list(path)` |
| 删除文件 | `unlink(path)` | `remove(path)` |
| 文件状态 | `stat(path)` | `stat(path)` |
| 精确编辑 | 无直接对应 | `edit()` |
| 内容搜索 | 无直接对应 | `grep()` |
| 文件差异 | 无直接对应 | `diff()` |

而且即便方法同名，参数和返回值也未必相同。Node.js 的 `fs.read()` 是基于文件描述符的底层读取操作。([nodejs.org](https://nodejs.org/api/fs.html))

例如读取文本文件。

**Node.js**

```js
const fs = require("node:fs/promises")

const content = await fs.readFile("main.go", "utf8")
```

直接获得字符串。([nodejs.org](https://nodejs.org/api/fs.html))

**doro**

```js
const fs = require("fs")

const { content, truncated, version } = await fs.read("main.go")
```

获得带有截断信息和版本信息的结构化结果。

## 三、甚至 CommonJS 的具体行为也存在差异

doro 支持 CommonJS 的核心模块组织方式，但模块解析仍有自己的约定。

例如：

```js
require.resolve("some-package")
```

Node.js 通常会返回解析后的文件路径。([nodejs.org](https://nodejs.org/api/modules.html))

doro 返回的是当前窗口能力目录中的标识符，可以继续交给 `help()`，找不到则返回 `null`。

另外，doro 还提供了：

```js
require.available()
require.list()
require.reload()
```

这些都是 doro 对模块系统的扩展。

## 四、这其实引出了一个很值得讨论的设计问题

**不追求完整 Node.js 兼容，与是否应该尽可能遵循 Node.js 的常用 API 习惯，是两个可以独立决定的问题。**

我们完全可以：

- 继续使用 MoeJS。
- 继续保持纯 Go 单文件分发。
- 继续保持 HostCaps 的能力控制。
- 继续保留审批、回执、版本检查和安全护栏。
- 继续使用受控 CommonJS 模块加载。
- 同时实现一部分符合 Node.js 语义的常用标准库接口。

例如未来可以同时支持：

```js
// 模型已经熟悉的 Node.js 接口
const fs = require("fs/promises")

const text = await fs.readFile("main.go", "utf8")
```

```js
// doro 专门为 Agent 提供的增强能力
await fs.edit("main.go", oldText, newText)
await fs.diff()
```

当然，兼容接口需要认真处理截断、编码、异常、返回值和权限等语义，不能简单地改个函数名。

我现在意识到，我们刚才讨论的模型学习成本，有相当一部分可能来自这里。

**我们利用了模型对 JavaScript 和 CommonJS 的已有知识，却只利用了很少一部分模型对 Node.js 标准库的已有知识。**

这件事可能比增加顶层 `read()`、`write()`、`edit()` 更值得深入研究。

---

**艾薇娜**

坏，那我感觉我们得重新搞这个……我之前以为commonjs是nodejs的一个分支

---

**Astra**

这个误解确实会影响 doro 的一些基础设计决策。我觉得有必要重新审视，但还不至于推倒重来。

而且回头看，如果你之前一直认为 CommonJS 是 Node.js 的一个分支，那么你当初说的「只支持 CommonJS」，很可能本意是**支持 Node.js 的 CommonJS 使用方式，暂时不支持 ESM**。

这和我们目前实现的东西，确实存在一定偏差。

## 一、先明确几个概念之间的关系

CommonJS 是一套独立的规范，其中的 Modules 规范定义了模块的导入、导出、作用域和依赖关系等机制，允许不同的运行环境实现它。([wiki.commonjs.org](https://wiki.commonjs.org/wiki/Modules/1.1.1))

Node.js 是一个 JavaScript 运行时，支持 CommonJS 和 ESM 两套模块系统。([nodejs.org](https://nodejs.org/api/modules.html))

可以这样理解：

```text
JavaScript / ECMAScript
│
├── Node.js
│   ├── JavaScript 引擎：V8
│   ├── 模块系统
│   │   ├── CommonJS
│   │   └── ESM
│   ├── 标准库
│   │   ├── fs
│   │   ├── path
│   │   ├── os
│   │   ├── child_process
│   │   ├── events
│   │   ├── stream
│   │   └── ...
│   └── Node.js 运行时环境
│       ├── process
│       ├── Buffer
│       └── ...
│
└── doro（目前）
    ├── JavaScript 引擎：MoeJS
    ├── 模块系统
    │   └── CommonJS（受控实现）
    ├── 自定义标准库
    │   ├── fs
    │   ├── exec
    │   ├── workspace
    │   └── ...
    └── doro 运行时环境
        ├── session
        ├── doro
        ├── user
        └── ...
```

所以我们目前做出来的是一个使用 CommonJS 的独立 JavaScript 运行环境。

## 二、这个误解影响最大的地方，其实是 npm 生态

之前我们主要讨论模型是否熟悉 API，但现在我觉得更严重的问题是第三方包兼容性。

假设一个纯 JavaScript 的 CommonJS 包内部写了：

```js
const path = require("path")
const fs = require("fs")
const { EventEmitter } = require("events")
const os = require("os")
```

即使它：

- 完全使用 CommonJS
- 没有 ESM
- 没有原生扩展
- 所有 JavaScript 语法都被 MoeJS 支持
- 已经完整下载了所有 npm 依赖

它依然可能无法在 doro 中运行。

因为它依赖的是 Node.js 提供的内置模块及其具体行为。Node.js 的模块加载规则与内置模块体系也有自己的约定。([nodejs.org](https://nodejs.org/api/modules.html))

**支持 CommonJS 并不能保证兼容使用 CommonJS 发布的 npm 包。**

这会直接影响我们后面规划的 npm 能力。

## 三、我觉得现在应该重新确立兼容性目标

如果按照你最初的理解，我猜测你真正想要的是这样的东西：

> 一个由 Go 实现、无需安装 Node.js、具有持久化窗口和受控宿主能力、尽可能兼容 Node.js CommonJS 使用习惯及常用标准库的 JavaScript Agent 运行环境。

如果是这个目标，我认为非常合理。

我们可以继续保留现有架构，同时开始建设 Node.js 兼容层。

```text
                  Agent / Human
                        │
               Persistent JS Window
                        │
                      MoeJS
                        │
                CommonJS Loader
                        │
         ┌──────────────┴──────────────┐
         │                             │
   Node.js 兼容标准库              doro 扩展能力
         │                             │
     fs / path                     session
     os / util                     user
     events                        doro
     Buffer                        help
     process                       $
     child_process                 Agent 编辑能力
         │                             │
         └──────────────┬──────────────┘
                        │
                    HostCaps
                        │
              权限、审批、回执、隔离
```

## 四、现有的东西有多少需要重做？

我的初步判断如下。

| 已有能力 | 建议 |
|---|---|
| MoeJS 引擎 | 保留 |
| 持久化 JS 窗口 | 保留 |
| 跨轮变量和结果复用 | 保留 |
| Agent Loop | 保留 |
| 单一 `run_code` | 保留 |
| HostCaps | 保留 |
| 权限审批 | 保留 |
| 操作回执 | 保留 |
| 文件差异、版本保护、撤销 | 保留 |
| GUI、TUI、MCP、ACP | 保留 |
| CommonJS 模块加载器 | 评估并增强兼容性 |
| `fs` 模块 | **需要重新审视公开接口** |
| `process` 模块 | **需要重新审视公开接口** |
| `exec` 模块 | 保留并评估 `child_process` 兼容层 |
| npm 模块解析 | **需要重新审视兼容目标** |
| 能力发现与提示词 | 随接口调整 |

尤其是 #425 做的底层安全编辑机制，依然非常有价值。完全可以在其上提供不同的公开接口。

## 五、如果要做 Node.js 兼容，我建议划分等级

不必一开始就追求完整 Node.js。

### 第一阶段：基础标准库

优先实现大量纯 JavaScript 包可能依赖的基础能力。

- `path`
- `events`
- `util`
- `assert`
- `buffer`
- `url`
- `querystring`
- `string_decoder`
- `timers`

### 第二阶段：受控宿主能力

通过现有 HostCaps 提供符合 Node.js 常用语义的接口。

- `fs`
- `fs/promises`
- `os`
- `process`
- `child_process`

这里必须保留现有权限边界，不允许兼容接口绕开审批、工作区限制和敏感路径保护。

### 第三阶段：生态兼容

- `stream`
- CommonJS 包解析规则
- `package.json` 的入口解析
- `node:` 模块标识
- `node_modules` 语义
- npm 依赖解析与安装
- 常用第三方包兼容性测试

### 暂不追求

- V8 专属接口
- Node.js 原生扩展
- V8 Inspector
- 完整 Node.js 内部 API
- 完整 ESM 支持
- 所有 Node.js 运行时行为的逐项复刻

这里仅仅是初步分层，具体优先级应该根据目标 npm 包的依赖统计来确定。

## 六、最需要重新讨论的是 fs 的归属

目前我们已经占用了：

```js
require("fs")
```

但提供的是自定义 API。

如果未来要走 Node.js 兼容路线，这个名字就存在设计冲突。

我个人倾向于考虑这样的划分：

```js
// Node.js 兼容接口
const fs = require("fs")
const fsp = require("fs/promises")
const path = require("path")

// doro 专属的增强操作
const files = require("doro/fs")
```

模型可以按已有知识直接编程：

```js
const fs = require("fs/promises")
const path = require("path")

const content = await fs.readFile(
  path.join("src", "main.go"),
  "utf8"
)
```

需要 Agent 专属能力时：

```js
const files = require("doro/fs")

await files.edit("src/main.go", {
  edits,
  expectedVersion,
  dryRun: true
})
```

当然，这会涉及现有 API 的迁移，是否值得采用需要专门评估。

---

**我认为现在发现这个认知偏差，时机其实还可以。** v0.1.0 正在做发布准备，npm 相关能力也还没有完全落地，现在重新确定公开 API 和兼容性目标，代价会比大量第三方模块和用户脚本建立在现有接口上之后更低。

我最想先和你确认的，是你当初设想的目标究竟是哪一个：

- **A.** 用 JavaScript 作为 Agent 的编程语言，提供一套独立的 doro 标准库。
- **B.** 实现一个轻量、受控、纯 Go 的 Node.js CommonJS 兼容运行环境，让模型可以尽量按照已有的 Node.js 知识编程，也能运行相当一部分现有 npm 包。
- **C.** 尽可能完整地兼容 Node.js，最终让绝大多数现有 Node.js 程序都可以直接运行。

如果你之前一直认为 CommonJS 是 Node.js 的一个分支，我推测你原本想要的很可能是 **B**。而我现在也更倾向于 B，但这确实是一次产品级的架构目标调整，值得在继续推进之前明确下来。

---

**艾薇娜**

对，这样的话，应该以支持npm包和ESM这个角度来思考

---

**艾薇娜**

MoeJS有啥更新的内容能帮到我们的也看看

---

**Astra**

查完 MoeJS 之后，我发现一个非常好的消息：**我们之前低估了 MoeJS 已经具备的能力。**

如果 doro 接下来决定走 npm 生态兼容、CommonJS + ESM 双模块系统的路线，现有技术基础比预想的要好很多。

截至 2026 年 12 月 29 日，MoeJS 最新发布版本是 `v0.2.0-alpha.7`，12 月 26 日发布，最新主分支也指向同一提交 `a315d91`。doro 目前已经依赖这个版本，无需先升级引擎。([github.com](https://github.com/MoeForge/moejs/releases))

## 一、MoeJS 已经提供了哪些我们需要的能力

我检查了 MoeJS 的源码、开发文档、未实现清单，并在本机运行了相关测试。

| 能力 | MoeJS 现状 | doro 当前使用情况 |
|---|---|---|
| CommonJS | 可由宿主实现 | 已自主实现 |
| ESM 静态导入导出 | ✅ 支持 | 主动禁止 |
| 动态 `import()` | ✅ 支持 | 主动禁止 |
| `import.meta` | ✅ 支持 | 未接入 |
| ESM 模块依赖图 | ✅ 支持 | 未接入 |
| ESM 循环依赖 | ✅ 支持 | 未接入 |
| 模块级顶层 `await` | ✅ 支持 | 未接入 ESM |
| TypeScript 类型擦除 | ✅ 部分支持 | 未作为模块能力接入 |
| `node:fs` | ✅ 部分实现 | 使用自定义 fs |
| `node:fs/promises` | ✅ 部分实现 | 未接入 |
| `node:buffer` | ✅ 部分实现 | 未接入该模块 |
| Web Streams | ✅ 可选组件 | 可评估复用 |
| Fetch / URL / AbortController | ✅ 可选组件 | 可评估复用 |
| npm Registry 与包管理 | 需要宿主实现 | 规划中 |
| JSON Modules | ❌ 暂不支持 | — |
| Node.js 完整标准库 | ❌ 暂不支持 | — |

MoeJS 已经实现模块编译、依赖链接、动态加载、TypeScript 类型擦除等机制，并提供独立的 Node.js 和 Web API 组件。([raw.githubusercontent.com](https://raw.githubusercontent.com/MoeForge/moejs/v0.2.0-alpha.7/docs/guide.md))

这里面有几个特别值得关注的地方。

## 二、ESM 其实已经有了完整度相当高的引擎基础

MoeJS 提供了这些接口：

```go
moejs.Compile(...)
moejs.Link(...)
moejs.CompileTS(...)
moejs.Importer{}
```

其中 `moejs.Link()` 允许宿主提供自己的模块解析器，`Importer` 则负责动态 `import()` 和 `import.meta`。

这非常符合 doro 当前的架构。

MoeJS 可以负责：

- JavaScript 模块编译
- 模块间的绑定关系
- 依赖图链接
- 模块初始化
- 异步模块求值
- 同一运行时内的模块实例复用

doro 继续负责：

- 模块从哪里来
- 是否允许加载
- npm 包版本选择
- 依赖锁
- 文件访问权限
- 宿主能力映射
- 资源限制
- 模块缓存和生命周期

MoeJS 官方明确允许宿主自定义解析逻辑，同一个编译后的模块也可以供不同运行时使用，各运行时分别实例化。([raw.githubusercontent.com](https://raw.githubusercontent.com/MoeForge/moejs/v0.2.0-alpha.7/docs/guide.md))

### 我实际运行了相关测试

| 测试范围 | 本机结果 |
|---|---|
| 动态 import | ✅ 通过 |
| 从普通 Script 发起 import | ✅ 通过 |
| import.meta | ✅ 通过 |
| 模块图链接 | ✅ 通过 |
| 模块循环依赖与暂时性死区 | ✅ 通过 |
| 模块顶层 await | ✅ 通过 |
| 异步模块中断 | ✅ 通过 |
| TypeScript 模块链接 | ✅ 通过 |
| TypeScript 动态导入 | ✅ 通过 |

因此 **ESM 的主要实施工作可以集中在 doro 的宿主接入与兼容语义上**。目前没有必要自己编写一套 ESM 引擎，也没有明显理由先引入 esbuild 把所有 ESM 转换成 CommonJS。

当然，这些是 MoeJS 上游组件测试，尚未验证接入 doro 后的完整行为。

## 三、最让我意外的是 MoeJS 已经有 Node.js 文件系统实现

MoeJS 提供独立的 `node` 包，目前已经支持：

```js
import fs from "node:fs"
import fsp from "node:fs/promises"
import { Buffer } from "node:buffer"
```

同时支持不带 `node:` 前缀的模块名称。

文件系统覆盖的常用 API 包括：

| 分类 | 已实现的部分接口 |
|---|---|
| 读取 | `readFile`、`readdir`、`readlink` |
| 状态 | `stat`、`lstat`、`access`、`realpath` |
| 写入 | `writeFile`、`appendFile` |
| 目录 | `mkdir`、`rmdir` |
| 文件管理 | `rm`、`unlink`、`rename` |
| 复制 | `copyFile`、`cp` |
| 搜索 | `glob`、`globSync` |
| 二进制 | `Buffer` |

其中多项接口同时提供同步、回调和 Promise 形式，还包含针对 Node.js 行为的对照测试。([raw.githubusercontent.com](https://raw.githubusercontent.com/MoeForge/moejs/v0.2.0-alpha.7/docs/guide.md))

更重要的是，MoeJS 已经考虑了受控工作区：

```go
type FSOptions struct {
    Root    string
    Mount   string
    Cwd     string
    Write   bool
    Allow   func(op, path string) error
    Workers int
    // ...
}
```

它支持工作区根目录、虚拟挂载路径、读写控制、逐次访问检查，以及自定义事件循环接入。([raw.githubusercontent.com](https://raw.githubusercontent.com/MoeForge/moejs/v0.2.0-alpha.7/node/node.go))

### 但我不建议直接替换 doro 的 fs

因为 doro 的 #425 已经建立了一套更适合 Agent 的文件操作机制。

| 能力 | MoeJS node:fs | doro #425 |
|---|---|---|
| Node.js API 兼容 | 较强 | 自定义 |
| 同步、回调、Promise | 支持多种形式 | 主要为 Promise |
| 工作区限制 | 支持 | 支持 |
| 逐次访问检查 | 支持 | 支持 |
| 修改前版本检查 | 需要额外接入 | 已有 |
| Agent 操作回执 | 需要额外接入 | 已有 |
| 本次任务差异 | 需要额外接入 | 已有 |
| 冲突安全撤销 | 需要额外接入 | 已有 |
| 多区块精确编辑 | 需要额外接入 | 已有 |

尤其是 MoeJS 的 `Allow` 回调主要提供操作类别与路径，并不能单独承担 doro 全部变更追踪和审批语义。

我会优先研究能不能让 MoeJS 的 Node.js API 实现接入 doro 提供的文件系统后端。如果目前接口做不到，再考虑向上游提案，或者在 doro 中实现必要的适配。

另外，我在 Windows 上运行 `TestCustomLoop` 时发现一处失败。测试期望 `d/b.ts`，实际返回 `d\b.ts`。我也对照了本机 Node.js v26.10.0，Node.js 在 Windows 上同样返回反斜杠路径。这个案例更像上游测试的跨平台预期问题，尚未完全定位。

## 四、MoeJS 最近还有几个直接关系到 doro 的提案

我也看了上游当前开放的 Issue 和 PR。

### 你在 12 月 27 日提交的三个提案

| Issue | 内容 | 对 doro 的价值 |
|---|---|---|
| #50 | Promise 回调与原生 await 的宿主上下文追踪 | 正确识别跨轮异步任务归属 |
| #51 | 按执行作用域取消 | 取消一轮任务时保留其他轮次的 Promise |
| #52 | 长期运行环境的交互式顶层 await | 减少 doro 自己维护的 JavaScript 源码改写 |

三个提案目前仍然开放，尚未进入已发布实现。([github.com](https://github.com/MoeForge/moejs/issues/50))

**开始考虑 ESM 之后，我认为 #50 和 #51 的重要性进一步提高了。**

因为 npm 包内部可能有大量原生异步代码。doro 目前可以对自己处理的脚本执行 AST 改写，但如果今后把模块直接交给 MoeJS 的 ESM 引擎执行，就需要重新验证这些模块中的异步操作能否正确归属、取消和恢复。

MoeJS 当前的模块加载实现也明确记录了一个边界：模块求值被中断后可能在该运行时中持续保留失败状态，而中断时正在等待的动态导入 Promise 可能一直保持 pending。长期运行的窗口还必须限制编译脚本和模块记录的增长。([raw.githubusercontent.com](https://raw.githubusercontent.com/MoeForge/moejs/v0.2.0-alpha.7/importer.go))

### 其他开发者提交的相关 PR

| PR | 内容 | 关注程度 |
|---|---|---|
| #26 | 异步模块返回稳定的求值 Promise | 很高 |
| #28 | 宿主直接标记已处理 Promise | 很高 |
| #47 | 输出预算、Go 值转换限制和取消后重置 | 高 |
| #46 | Web Streams 与 Request 行为修复 | 中 |
| #43 | Buffer 的 UTF-16 搜索兼容性 | 中 |

其中 #26 涉及模块在第一次 `await` 之前抛出错误时可能产生额外的未处理拒绝，#28 可以帮助宿主直接消费 Promise 结果。两项目前都是草稿 PR，不能当作已有能力依赖。([github.com](https://github.com/MoeForge/moejs/pull/26))

## 五、从 npm 生态重新思考 doro 的架构

看完这些以后，我认为我们应该把 doro 的目标调整为：

**在 MoeJS 基础上提供一个支持 CommonJS、ESM 和 npm 包的受控 JavaScript 运行环境，并优先兼容实际开发所需的 Node.js API。**

我会把架构划分成下面几层。

```text
                  Human / Agent
                        │
                 Persistent Window
                        │
           ┌────────────┴────────────┐
           │                         │
        require()               import / import()
           │                         │
           └────────────┬────────────┘
                        │
              Unified Module Resolver
                        │
       ┌────────────────┼────────────────┐
       │                │                │
   Node Builtins     npm Packages     doro Modules
       │                │                │
     fs              Registry          doro/fs
     path            Lockfile          doro/exec
     events          Cache             session
     buffer          Dependencies      user
     process         Versions          MCP
       │                │                │
       └────────────────┼────────────────┘
                        │
             HostCaps / Permissions
                        │
                      MoeJS
```

这里面我认为最重要的是 **统一模块解析器**。

目前 doro 的模块解析器已经支持虚拟 `node_modules`、`package.json`、`main`、部分 `exports` 和相对依赖，可以继续复用。

但目前源码中有一个值得特别注意的设计：

```go
for _, cond := range []string{"require", "node", "default"} {
    // ...
}
```

它按照固定优先级选取 CommonJS 条件入口。

Node.js 的条件导出则需要考虑包作者声明的条件顺序，以及当前加载方式、嵌套条件等规则。([nodejs.org](https://nodejs.org/api/packages.html))

如果接下来支持 npm 和 ESM，这里需要正式调整。

## 六、交互式窗口和 npm 包可以采用不同的执行方式

这是我这次调查之后最想强调的一点。

**支持 ESM npm 包，并不要求把整个 doro 交互窗口立即改造成 ES Module。**

例如，第一轮模型直接写：

```js
const { default: chalk } = await import("chalk")
```

下一轮继续：

```js
chalk.green("Hello doro")
```

也可以：

```js
const { readFile } = await import("node:fs/promises")
const text = await readFile("README.md", "utf8")
```

对于 CommonJS 包，则继续使用：

```js
const lodash = require("lodash")
```

由宿主处理两套模块之间的互操作。

这样可以同时保留：

- 顶层变量跨轮次复用
- 顶层 `return`
- 最后一个表达式自动返回
- 当前的窗口历史
- 当前的 Agent Loop
- 现有的 CommonJS 模块

而 npm 包内部可以正常使用静态 `import`、`export`、动态导入和顶层等待。

后续再单独解决交互窗口直接输入下面这种代码时的跨轮绑定语义：

```js
import chalk from "chalk"
```

这里需要专门设计，因为 ES Module 自身的模块作用域与 doro 当前持久化窗口的变量语义存在差异。

## 七、现有 Issue 路线图也需要重新审视

我看了 doro 目前的 #19、#40 和 #41。

- **#19** 已完成受控 CommonJS 加载，其虚拟路径、窗口隔离、资源限制等设计可以保留。([github.com](https://github.com/klarkxy/doro/issues/19))
- **#40** 目前明确要求只使用 CommonJS 条件入口，拒绝仅提供 ESM 的包。这个要求与我们现在讨论的新方向直接冲突。([github.com](https://github.com/klarkxy/doro/issues/40))
- **#41** 的版本解析、锁记录、多版本共存、共享缓存和完整性验证仍然适用。([github.com](https://github.com/klarkxy/doro/issues/41))

我会建议把后续开发顺序调整为：

| 阶段 | 核心工作 |
|---|---|
| 1 | 明确 Node.js API 兼容目标和模块命名空间 |
| 2 | 接入 MoeJS ESM、动态导入与模块级顶层 await |
| 3 | 统一 CommonJS 和 ESM 模块解析、缓存与互操作 |
| 4 | 复用 MoeJS 的 Buffer、文件系统和必要 Web API |
| 5 | 补齐目标 npm 包依赖的 Node.js 内置模块 |
| 6 | npm Registry、依赖解析、锁文件、缓存和离线复现 |
| 7 | 真实 npm 包兼容性矩阵、跨窗口生命周期和权限验收 |
| 8 | 交互窗口静态 import 与进一步的 TypeScript 支持 |

真实 npm 包的兼容性测试应该从第二阶段就开始建立，用测试结果决定第五阶段优先补哪些标准库。

---

## 我的最终判断

这次调查实际上让我对这个方向更有信心了。

之前我以为，如果要兼容 Node.js 和 ESM，我们可能需要自己承担相当大一部分 JavaScript 模块运行时的实现工作。

现在确认了，MoeJS 已经提供了：

- ESM 编译器和模块链接器。
- 动态加载和模块异步求值。
- 部分 Node.js 标准库。
- Buffer 和二进制处理。
- 可选的 Web API、事件循环和 TypeScript 支持。

**doro 最值得投入的部分，是把这些能力组织成一个兼容 npm 生态、受宿主控制、适合 Agent 长期使用的运行环境。**

至于此前讨论的 `read()`、`write()`、`edit()` 全局快捷函数，我会暂时搁置。等 Node.js 兼容接口和 npm 模块系统的方向确定以后，再决定 doro 应该提供哪些独有的增强能力。

这次完成的是源码调查、上游进展核对和针对性组件测试，没有修改 doro 代码、GitHub Issue 或现有 PR。

---

**艾薇娜**

你唤起agy，去和neon讨论一下

---

**Astra**

已经通过 `agy` 和 **Gemini Neon XHigh** 讨论了两轮。第一轮让它独立审视方案，第二轮我针对它提出的几个设计问题进行了反驳和追问。

讨论之后，我们基本形成了一致的方向，但也发现了几个之前没有充分考虑的问题。

## 一、我们达成的架构共识

| 设计问题 | 讨论后的共识 |
|---|---|
| 是否继续使用 MoeJS | 继续使用 |
| 是否支持 ESM | 支持，优先利用 MoeJS 原生实现 |
| 是否保留 CommonJS | 保留 |
| 是否支持 npm | 支持，以真实包兼容性为导向 |
| 是否兼容 Node.js API | 优先兼容实际 npm 包需要的接口 |
| 是否保留单一 `run_code` | 保留 |
| 是否保留持久化 JS 窗口 | 保留 |
| 是否直接使用 MoeJS 的文件系统 | 需要接入 doro 的宿主权限和变更机制 |
| 是否需要等待 MoeJS 全部相关提案完成 | 无需等待，按实际行为验证决定 |

## 二、Neon 提出了一个我觉得很好的 fs 划分方案

我们之前一直在讨论，doro 的自定义 `fs` 和 Node.js 的 `fs` 应该如何共存。

Neon 建议保留全局 `fs` 作为 Agent 的增强操作接口，同时将正式模块名称让给 Node.js 兼容层。

### doro 原生增强能力

```js
await fs.read("main.go")
await fs.edit("main.go", oldText, newText)
await fs.diff()
```

也可以显式加载：

```js
const files = require("doro:fs")
```

### Node.js 兼容能力

```js
const fs = require("fs")
const fsp = require("fs/promises")
const path = require("path")
```

或者：

```js
import fs from "node:fs"
import { readFile } from "node:fs/promises"
import path from "node:path"
```

这样既保留了已有的 Agent 操作体验，又给 npm 包提供了符合预期的接口。

不过，这里仍有一个设计取舍。全局 `fs` 和 `require("fs")` 指向不同的对象，可能造成模型困惑。

**我个人更倾向于进一步考虑将自定义能力统一收归 `doro` 命名空间。**

```js
await doro.fs.read("main.go")
await doro.fs.edit("main.go", oldText, newText)
await doro.fs.diff()
```

或者：

```js
const dfs = require("doro:fs")
```

然后把 `fs` 的所有常规使用方式完整地留给 Node.js 兼容层。

这一点还没有最终定论。

## 三、关于 ESM，我们有过一次比较重要的分歧

Neon 第一轮建议，在窗口入口直接将静态 import 自动转换为动态 import。

例如：

```js
import { count, inc } from "counter"
```

转换成：

```js
const { count, inc } = await import("counter")
```

我提出了一个反例。

```js
import { count, inc } from "counter"

inc()

return count
```

ESM 导入的是实时绑定，如果 `inc()` 修改了模块导出的 `count`，导入方应该看到变化。而普通解构赋值得到的是当时的值，两者语义不同。([developer.mozilla.org](https://developer.mozilla.org/en-US/docs/Web/JavaScript/Reference/Statements/import))

Neon 接受了这个反例，第二轮修正了建议。

最终我们建议分开处理两个场景。

| 场景 | 支持方式 |
|---|---|
| npm 包内部 | 原生 ESM，完整保留模块绑定语义 |
| doro 交互窗口 | 优先支持动态 `import()` |
| CommonJS 包 | 继续使用 `require()` |
| 交互窗口静态 import | 单独解决跨轮绑定和模块语义 |
| 暂不支持的语法 | 提供可以直接使用的替代示例 |

这样一来，我们可以先实现 npm ESM 包兼容，同时保留现有窗口行为。

## 四、Neon 认为最容易低估的是取消问题

这是本次讨论里我认为最有价值的提醒。

设想模型执行：

```js
const pkg = await import("some-package")
```

而这个包初始化时执行：

```js
const config = await loadConfig()

export const client = await initialize(config)
```

此时用户取消了这一轮。

我们需要回答：

- 这个模块是否还在后台初始化？
- 取消之后，它还能不能继续触发文件写入？
- 初始化失败的模块是否还留在缓存中？
- 下次导入同一个模块会发生什么？
- 其他轮次的变量和异步任务是否正常？
- 审批和操作回执应该归属于哪一轮？

MoeJS 当前确实存在相关的特殊语义。被运行时中断的模块可能持续处于失败状态，中断时正在等待的动态导入 Promise 也可能保持 pending。([raw.githubusercontent.com](https://raw.githubusercontent.com/MoeForge/moejs/v0.2.0-alpha.7/importer.go))

Neon 最初认为必须等待 MoeJS #50、#51、#52 全部落地。我对此提出异议，因为交互式顶层 await 等提案并不一定都是接入 ESM 的必要条件。

第二轮我们达成了更合理的判断，**以实际可验证的行为决定能否启用 ESM。**

至少需要满足：

1. 取消模块初始化后，其他模块与跨轮变量仍然正常。
2. 已取消任务不会继续产生未经授权的副作用。
3. 异步操作的审批和回执能够正确归属。
4. 中断模块的状态明确，重试行为可预测。

## 五、npm 安装和模块加载需要分离

这里 Neon 提出了一个值得重新审视 #40 的观点。

MoeJS 的模块解析回调会在运行时执行过程中同步调用。如果在里面直接处理联网下载、依赖安装和用户审批，就可能长时间阻塞当前窗口。([raw.githubusercontent.com](https://raw.githubusercontent.com/MoeForge/moejs/v0.2.0-alpha.7/importer.go))

Neon 建议第一阶段明确分离安装与加载。

```js
// 异步准备依赖
await npm.install("globby")
```

```js
// 从已授权、已校验的本地依赖中加载
const { globby } = await import("globby")
```

对应的架构如下。

```text
npm.install()
    │
    ├── Registry
    ├── 权限审批
    ├── 依赖解析
    ├── 完整性校验
    ├── 包缓存
    └── Lockfile
             │
             ▼
      Local Module Registry
             │
      ┌──────┴──────┐
      │             │
   require()     import()
      │             │
   CommonJS        ESM
```

这一点我基本认同。

但我仍然希望未来能支持模型直接写：

```js
const { globby } = await import("globby")
```

缺失依赖时由宿主按配置处理自动获取和审批。只是实现这种体验时，需要单独处理异步等待、取消和恢复，避免重新执行整段已经产生过副作用的脚本。

## 六、Neon 建议用四个真实 npm 包决定技术路线

它建议先选用以下四类包进行兼容性预研。

| npm 包 | 主要验证目标 |
|---|---|
| `zod` | 双模块入口、条件导出、纯 JS 数据处理 |
| `remark-parse` | ESM 多层依赖图 |
| `globby` | ESM 与 CommonJS 互操作、文件系统、路径处理 |
| `csv-parse` | Buffer、Stream、数据解析 |

其中 **Neon 最推荐优先验证 `globby`**。

我核对了具体版本，`globby@14.1.0` 是 ESM 包，依赖 `fast-glob@^3.3.3`，而 `fast-glob@3.3.3` 使用传统的 CommonJS 入口。这个组合确实适合验证混合模块加载。([raw.githubusercontent.com](https://raw.githubusercontent.com/sindresorhus/globby/v14.1.0/package.json))

它可以一次暴露很多问题：

- ESM 模块加载。
- ESM 调用 CommonJS。
- npm 传递依赖。
- Node.js 文件系统接口。
- 路径处理。
- 异步任务与生命周期。
- HostCaps 权限控制。

我会增加几个更简单的基准包作为对照，避免一开始就遇到大量缺失能力却无法定位原因。

## 七、我和 Neon 讨论后建议的下一步

我觉得现在最合适的是做一次正式的技术预研，类似当初 doro 决定采用 goja、后来迁移 MoeJS 时做的预研。

### 预研 A：原生 ESM 接入

- 在现有持久化窗口接入 `moejs.Importer`。
- 验证动态 import。
- 验证模块级静态 import。
- 验证模块级顶层 await。
- 验证循环依赖、实时绑定和实例复用。
- 验证取消与跨轮状态。

### 预研 B：Node.js 兼容层

- 研究 MoeJS `node` 包的复用程度。
- 实现或接入基础 `path`、`buffer`、`events`。
- 验证文件系统如何接入 HostCaps。
- 确定原有 `fs` 的迁移方案。

### 预研 C：真实 npm 包兼容性

- 使用锁定版本和完整依赖树。
- 不修改第三方包源码。
- 不依赖外部 Node.js 执行包。
- 分别测试 CJS、ESM、双入口及混合依赖。
- 记录所有缺失接口和运行时语义差异。

### 预研 D：模型易用性

- 极简提示词。
- 不要求模型提前阅读 doro 说明书。
- 观察模型是否能直接使用常见 Node.js API。
- 对比当前版本的工具调用次数、误用率和 Token 消耗。

---

**我和 Neon 都认为，这个方向值得推进，而且没有必要推翻现有 doro 的主体架构。**

真正需要重新设计的是模块兼容契约、npm 依赖管理，以及 Node.js 标准库与 doro 宿主能力之间的关系。

我现在更倾向于将 doro 的长期定位明确为：

> 一个面向人类与 AI Agent 的持久化 JavaScript 运行环境，兼容 CommonJS、ESM 和常用 Node.js API，能够受控地使用 npm 生态，并提供可审查、可追踪的宿主操作能力。

本次 Neon 讨论会话 ID 为 `[已隐去]`，可以继续在同一会话中深入讨论。双方目前只进行了架构讨论，没有修改代码、现有 PR 或 GitHub Issue。

---

**艾薇娜**

有必要保留doro原生工具么？理论上fs是能覆盖所有能力的

---

**Astra**

我觉得**没有必要长期保留两套文件操作 API**。尤其是如果我们已经决定将 Node.js 和 npm 生态兼容作为未来的方向。

不过需要区分三个层次：

1. Node.js 已经提供的文件操作能力。
2. 可以通过 JavaScript 和 npm 生态组合实现的能力。
3. 只有 doro 宿主才能保障的能力。

我们可以逐项拆解一下。

## 一、目前 doro 的 fs 还剩多少不可替代的能力？

| doro 当前接口 | Node.js 对应方案 | 是否需要保留自定义 API |
|---|---|---|
| `fs.read()` | `fs.readFile()`、`FileHandle.readLines()` | 不需要 |
| `fs.write()` | `fs.writeFile()` | 不需要 |
| `fs.list()` | `fs.readdir()` | 不需要 |
| `fs.stat()` | `fs.stat()` | 不需要 |
| `fs.remove()` | `fs.rm()` | 不需要 |
| `fs.glob()` | `fs.glob()` | 不需要 |
| `fs.grep()` | JS 正则、流式读取、npm 包 | 可以移除，需评估性能 |
| `fs.edit()` | 读取、字符串处理、写入 | 可以移除，需评估便利性 |
| `fs.diff()` | Git、diff 库、宿主变更记录 | 迁移到宿主会话层 |

Node.js 本身已经提供了很完整的文件操作 API，包括同步、异步、Promise、流式读取和文件句柄操作。([nodejs.org](https://nodejs.org/api/fs.html))

从能力覆盖角度来说，大部分自定义接口确实可以被替代。

## 二、甚至 edit 也未必需要作为内置工具存在

例如目前：

```js
await fs.edit("main.go", "oldValue", "newValue")
```

使用标准 Node.js API：

```js
const fs = require("node:fs/promises")

const source = await fs.readFile("main.go", "utf8")
await fs.writeFile("main.go", source.replace("oldValue", "newValue"))
```

模型对这种写法已经非常熟悉。

复杂一些：

```js
const source = await fs.readFile("main.go", "utf8")

const updated = source
  .replace("oldValue", "newValue")
  .replaceAll("oldAPI", "newAPI")
  .replace(/version: \d+/, "version: 2")

await fs.writeFile("main.go", updated)
```

甚至可以使用专业的 AST 处理库修改代码。

这里需要承认一个差异，当前 `fs.edit()` 默认会拒绝未命中或多处命中的替换，而普通 `String.replace()` 没有这种保障。如果实践证明模型经常因为这个问题产生错误，就有理由保留一个可选的编辑辅助库。

但它完全可以是一个普通的 JS 模块，未必需要成为 doro 核心运行时的原生接口。

## 三、真正应该保留的能力，可以全部下沉到 Host

这可能是整个设计中最重要的一点。

假设模型执行：

```js
const fs = require("node:fs/promises")

await fs.writeFile("main.go", content)
```

模型看到的是标准 Node.js API。

而 doro 底层实际上可以执行：

```text
fs.writeFile()
      │
      ▼
Host Filesystem
      │
      ├── 路径检查
      ├── 权限审批
      ├── 用户修改保护
      ├── 记录原始文件状态
      ├── 执行写入
      ├── 生成变更差异
      ├── 记录操作回执
      └── 保存撤销所需信息
```

模型不需要知道这些机制的存在，也不需要主动传递一堆自定义参数。

实际上我刚才重新看了 #425/#426 分支的 `internal/filediff/tracker.go`，目前已经有 `RecordRead()` 和 `CheckPrecondition()` 机制，能够记录读取版本并在写入前检查文件状态。

这说明我们已经具备了一部分实现基础。

当然，底层保护也必须考虑 Node.js 的文件描述符、追加写入、流式写入、硬链接、重命名等语义。不能简单地将所有写入都替换成整文件原子覆盖，否则会破坏部分 npm 包的预期行为。

## 四、diff 和 undo 应该属于 session

因为它们关注的是当前 Agent 任务造成的变化。

例如：

```js
await session.diff()
await session.undo("main.go")
await session.changes()
```

这类接口很合理。

它们需要知道：

- 本次任务开始之前文件是什么状态。
- 哪些是用户原有的修改。
- 哪些是模型产生的修改。
- 文件是否被其他进程再次修改。
- 当前还能否安全撤销。

这些信息只有 doro 宿主掌握，Node.js 的普通文件系统 API 无法独立提供。

而且将这些能力放在 session 层，还有一个好处。未来无论是 npm 包、用户脚本还是模型自己操作文件，都可以共享相同的任务变更记录，前提是相关操作经过宿主可观察的文件系统后端。

## 五、这个思路其实还可以继续推广

如果我们决定采取这种设计哲学，那么其他 doro 自定义模块也值得重新审视。

| 当前能力 | 未来方向 |
|---|---|
| `fs` | Node.js `fs`、`fs/promises` |
| `exec` | Node.js `child_process` |
| `process` | Node.js 兼容的 `process` |
| `workspace` | `process.cwd()`、`process.chdir()` 和 `path` |
| `glob` | `fs.glob()` |
| `$` | 可选的 JS 便利库 |
| `help()` | 保留，运行环境的能力发现 |
| `dir()` | 保留，交互窗口检查 |
| `session` | 保留，窗口生命周期与任务状态 |
| `doro` | 保留，Agent 交互与控制 |
| `user` | 保留，用户交互 |
| `show_view()` | 保留，GUI 特有能力 |
| `ask_view()` | 保留，GUI 特有能力 |
| `mcp` | 保留，外部能力桥接 |

进程管理也可以采用相同的思路。标准的 `child_process` 用于启动命令，doro 宿主负责生命周期、审批、输出限制和取消清理。跨轮查询后台进程等 Node.js 接口没有直接对应的功能，可以继续由会话层提供。

## 六、最终我希望 doro 的代码看起来像这样

```js
const fs = require("node:fs/promises")
const path = require("node:path")
const { parse } = require("csv-parse/sync")

const files = await fs.readdir("./data")

const results = []

for (const file of files) {
  if (!file.endsWith(".csv")) continue

  const content = await fs.readFile(
    path.join("./data", file),
    "utf8"
  )

  results.push(...parse(content, { columns: true }))
}

await fs.writeFile(
  "./result.json",
  JSON.stringify(results, null, 2)
)

return results.length
```

这段代码放到 doro 里，用户应该能够直接运行。

而把它放到普通 Node.js 中，除了交互式顶层 `return`、`await` 的执行环境差异，也应该很容易运行。

模型无需学习 doro 自定义文件系统接口，现有的 npm 包也能够直接复用。

## 七、我甚至建议确立一条新的设计原则

> **凡是 ECMAScript、Node.js 标准库或成熟 npm 生态已经能够合理表达的能力，doro 优先复用其公开接口。只有涉及宿主控制、持久化窗口、人机交互和 Agent 特有行为时，才引入 doro 专属接口。**

按照这个原则，doro 最终的特化能力可以收敛到非常少的几个领域：

- **Window**：持久化执行、跨轮变量、结果历史。
- **Session**：生命周期、变更记录、撤销、恢复。
- **Agent**：模型交互、上下文管理、任务控制。
- **Human**：用户询问、审批、可视化交互。
- **Host**：权限、资源、隔离、外部能力桥接。
- **Discovery**：动态能力发现与按需帮助。

其他地方尽可能让 JavaScript 和 npm 生态自己解决。

---

我现在认为，这比刚才和 Neon 讨论出来的双 `fs` 方案更简洁，也更符合你一直以来对 doro 的设计要求。

**doro 最有价值的能力是让模型可以长期、安全、方便地运行 JavaScript 程序。文件操作本身没有必要成为 doro 的特色。**

现有的安全编辑、审批、差异追踪、撤销等工程成果依然值得保留，只是可以逐步从公开的自定义 API 下沉为宿主基础设施。

---

**艾薇娜**

同意，给我一个提示词，我让agy去施工

---

**艾薇娜**

挂个新的总issue，然后拆单吧

---

**艾薇娜**

旧issue也得调整吧

---

**Astra**

已经调整完毕。这次将新路线同步到了旧 Issue，避免后续开发时出现互相矛盾的要求。

## 新总单

**[#428 让现成 npm 包在 doro 持久窗口运行 · ESM、CommonJS 与 Node.js 兼容总单](https://github.com/klarkxy/doro/issues/428)**

已挂在 #1 总路线下，共有 **14 张子单**，其中新增 12 张，复用 2 张。

| Issue | 任务 |
|---|---|
| [#429](https://github.com/klarkxy/doro/issues/429) | 真实 npm 包兼容基线与 Node.js 对照测试 |
| [#430](https://github.com/klarkxy/doro/issues/430) | 统一 require 与 import 模块解析 |
| [#431](https://github.com/klarkxy/doro/issues/431) | 接入 MoeJS 原生 ESM |
| [#432](https://github.com/klarkxy/doro/issues/432) | 异步模块取消、跨轮归属与恢复 |
| [#433](https://github.com/klarkxy/doro/issues/433) | CommonJS 与 ESM 混合依赖及互操作 |
| [#434](https://github.com/klarkxy/doro/issues/434) | Node.js 内置模块与全局对象 |
| [#435](https://github.com/klarkxy/doro/issues/435) | 统一文件系统后端、权限与变更保护 |
| [#436](https://github.com/klarkxy/doro/issues/436) | 收敛自定义 fs，迁移旧脚本与编辑能力 |
| [#40](https://github.com/klarkxy/doro/issues/40) | npm 包发现与受控获取（复用） |
| [#41](https://github.com/klarkxy/doro/issues/41) | 版本解析、依赖锁及共享缓存（复用） |
| [#437](https://github.com/klarkxy/doro/issues/437) | npm 安装、模块加载与离线复现 |
| [#438](https://github.com/klarkxy/doro/issues/438) | 交互窗口静态 import 与跨轮绑定 |
| [#439](https://github.com/klarkxy/doro/issues/439) | 动态注入能力摘要，减少重复 help |
| [#440](https://github.com/klarkxy/doro/issues/440) | 四端兼容验收、文档迁移和回退 |

## 已同步修改的 9 张旧 Issue

| Issue | 调整内容 |
|---|---|
| [#1 总设计与版本路线](https://github.com/klarkxy/doro/issues/1) | 修改标题、模块设计、阶段 4 计划及验收目标，正式纳入 ESM 与 Node.js 兼容 |
| [#15 能力发现](https://github.com/klarkxy/doro/issues/15) | 区分已安装、可加载、已授权，支持 ESM 发现 |
| [#20 稳定版评审](https://github.com/klarkxy/doro/issues/20) | 增加 npm 兼容性及迁移证据 |
| [#32 跨客户端模块复用](https://github.com/klarkxy/doro/issues/32) | 扩展至 ESM 和混合依赖 |
| [#40 npm 获取](https://github.com/klarkxy/doro/issues/40) | **删除仅支持 CommonJS 的要求，正式接受纯 ESM 包** |
| [#41 版本与缓存](https://github.com/klarkxy/doro/issues/41) | 增加双入口、条件导出和模块身份验收 |
| [#72 v0.1 发布总单](https://github.com/klarkxy/doro/issues/72) | 更新后续路线引用 |
| [#163 能力发现总单](https://github.com/klarkxy/doro/issues/163) | 纳入首轮动态注入与帮助查询优化 |
| [#321 HostCaps 总单](https://github.com/klarkxy/doro/issues/321) | 明确现有模块划分属于 v0.1，后续接口允许演进 |

## 最终组织关系

```text
#1 doro mode 总设计与版本路线
│
├── #19 已完成的受控 CommonJS 基础
│
└── #428 npm、ESM 与 Node.js 兼容总单
    ├── #429–#433 模块运行时
    ├── #434–#436 Node.js API 与宿主能力
    ├── #40、#41、#437 npm 生态
    ├── #438–#439 交互体验
    └── #440 集成验收
```

我保留了已经完成的历史 Issue 原文，包括 #19 当时的 CommonJS-only 阶段约束。新的长期设计由 #1 和 #428 明确接续，避免追溯性修改历史验收依据。

所有新增工作均归入现有 **backlog** 里程碑，没有扩大 v0.1.0 的发布条件。

**已从 GitHub 回读验证**，14 张子单的父子关系、里程碑以及 9 张旧 Issue 的修改内容全部正确。没有修改代码或现有 PR。

---

**艾薇娜**

给我个提示词我拿去给agy

---

**Astra**

这份可以直接交给 agy，建议使用 **Gemini Neon XHigh**。我按完整实施任务来写，允许它自主组织 Swarm、开展技术预研和分阶段开发。

你负责 doro 下一阶段的架构演进与完整实施，仓库为 `klarkxy/doro`，本地主仓位于 `[已隐去]`。

请从 GitHub 总单开始，阅读全部子 Issue、相关设计决策、现有实现和最新 PR，制定实施计划后直接推进。

**总单 https://github.com/klarkxy/doro/issues/428**

## 一、背景与设计方向

我们重新审视了 doro 的长期定位。

此前设计中的 CommonJS-only 来源于对 CommonJS 与 Node.js 关系的理解偏差。我们真正希望得到的是一个由 Go 实现、无需安装 Node.js、能够使用 npm 生态、兼容 CommonJS 和 ESM、具有持久化窗口和受控宿主能力的 JavaScript 运行环境。

模型对 JavaScript、Node.js 和 npm 生态已经拥有大量预训练知识。doro 应充分利用这些知识，尽量减少模型需要额外学习的自定义 API、参数约定和特殊语法。

未来的设计原则如下。

- 优先遵循 ECMAScript、Node.js 和成熟 npm 生态的公开接口及行为。
- 尽可能让已有的 JavaScript 代码和 npm 包无需修改即可运行。
- 保留纯 Go、单文件分发、无需外部 Node.js 运行时的产品特点。
- 保留单一 `run_code` 模型工具入口。
- 保留持久化窗口、跨轮变量、顶层 await、顶层 return、编号结果及中断恢复能力。
- doro 的特有能力集中在持久化执行、宿主控制、权限、生命周期、Agent 交互和人机协作。
- 不追求无条件完整复刻 Node.js。通过真实 npm 包的兼容测试决定实现范围。

上述方向已经同步到 GitHub #1 和 #428。旧设计文档中的 CommonJS-only、拒绝 ESM 等限制属于历史阶段决策，按照更新后的 Issue 执行。

## 二、实施范围

完整处理 #428 下的 14 张子 Issue。

| Issue | 工作内容 |
|---|---|
| #429 | 真实 npm 包兼容性基线与 Node.js 对照测试 |
| #430 | 统一 require、import 与包解析 |
| #431 | MoeJS 原生 ESM 与动态 import |
| #432 | 模块异步归属、跨轮取消与恢复 |
| #433 | ESM 与 CommonJS 混合依赖及互操作 |
| #434 | Node.js 内置模块与全局对象 |
| #435 | 文件系统后端、权限、审批与变更保护 |
| #436 | 收敛自定义 fs，迁移旧接口和脚本 |
| #40 | npm Registry、包发现与受控获取 |
| #41 | 版本解析、依赖锁及跨窗口缓存 |
| #437 | npm 安装、模块加载和离线复现 |
| #438 | 交互窗口静态 import 和持久绑定 |
| #439 | 动态能力注入与帮助发现 |
| #440 | 四端集成验收、文档和回退 |

同时阅读已经调整的 #1、#15、#20、#32、#72、#163、#321，以及 #19、#350、#352 等已有实现。

特别关注 #425、#426、#427 及其后续提交。启动时检查这些 PR 的真实状态，采用包含相关最新成果的正确开发基线，避免从落后的本地主仓分支开发或覆盖其他正在进行的修改。

## 三、先充分研究 MoeJS

doro 此前已使用 MoeJS `v0.2.0-alpha.7`。开始工作时重新检查实际依赖、上游最新版本、main、开放 Issue 和 PR。

仓库 https://github.com/MoeForge/moejs

已知 MoeJS 提供或涉及以下能力。

- `moejs.Compile`
- `moejs.Link`
- `moejs.Importer`
- 原生 ESM、动态 import、import.meta
- 模块级顶层 await、循环依赖、实时绑定
- TypeScript 类型擦除
- `node:fs`、`node:fs/promises`、`node:buffer` 的部分实现
- 可选 Web API 和事件循环
- 自定义解析器与宿主接入机制

关注上游 #26、#28、#47、#50、#51、#52 等相关工作，特别是异步上下文、按执行作用域取消、模块初始化中断和交互窗口入口。

先研究已有能力和最新变更，尽可能复用上游实现。对需要自行实现的非平凡能力，调查现有 Go 库、npm 包及 GitHub 项目，评估兼容性、维护状态、许可证、安全性和集成成本。

不要重复造已有的成熟轮子。也不要简单假设必须等待上游功能完成。通过实际预研确认哪些可以直接接入，哪些需要适配，哪些确实需要上游支持。

## 四、重点设计要求

### 1. CommonJS 与 ESM

建立统一的模块解析机制，支持 npm 包实际使用的加载方式。

覆盖：

- `.js`、`.cjs`、`.mjs`
- `package.json` 的 type、main、exports、imports
- 条件导出及声明顺序
- 相对路径、包子路径、作用域包
- CJS 与 ESM 互操作
- 动态 import
- 模块身份与缓存
- 循环依赖
- 顶层 await
- 模块初始化失败和取消恢复

包内优先采用原生 ESM。

交互窗口保留现有 Script 运行能力，先接入 `await import()`，再处理直接输入静态 import 的交互语义。不能用简单解构替换掩盖实时绑定、提升和只读语义的差异。

### 2. Node.js 标准库

优先根据真实包依赖决定实现顺序，重点研究以下模块：

```text
fs
fs/promises
path
os
process
buffer
events
util
assert
url
stream
string_decoder
timers
child_process
```

支持常规裸模块名和 `node:` 标识。

检查现有 npm 包所需的同步、回调、Promise 和流式接口。对已经声明支持的接口，尽可能保持 Node.js 的参数、返回值、错误和行为兼容。

不要通过空函数、虚假成功或无实际行为的占位实现提高兼容率。

### 3. 收敛 doro 自定义工具

这是本次设计调整的重点。

原则上不再长期维护两套功能重复的文件操作 API，也不需要为了模型使用习惯而额外创建大量 `read()`、`write()`、`edit()` 等全局快捷函数。

目标是让模型能够自然使用：

```js
const fs = require("node:fs/promises")
const path = require("node:path")

const content = await fs.readFile("main.go", "utf8")
await fs.writeFile("main.go", content)
```

现有的 fs.read、fs.write、fs.list、fs.glob、fs.stat、fs.remove 等接口应评估向标准 Node.js API 迁移。

fs.edit、fs.grep 等能力优先评估能否通过 JavaScript、标准库或普通 npm 包合理完成。如果存在明确的性能、可靠性或模型使用成本优势，可以保留独立的可选辅助能力，给出证据。

fs.diff、撤销、任务变更记录等属于宿主会话能力，评估收归 session。

对 exec、workspace、process、$ 等自定义能力也进行相同的合理性审视。

允许在原有设计基础上重新划分模块责任。不要为了维护历史接口而永久背负不必要的兼容层，同时提供明确的迁移和回退路径。

### 4. 保留宿主安全机制

Node.js 兼容不能削弱已有能力边界。

以下机制必须得到保留并实际验证：

- HostCaps
- PathGuard
- 敏感路径与凭据保护
- 逐动作权限审批
- 操作回执
- 文件版本与外部修改保护
- 任务差异追踪
- 冲突安全撤销
- 资源预算与取消
- 跨窗口状态隔离

无论操作来自用户脚本、Agent 生成的代码还是第三方 npm 包，都必须遵守对应的宿主策略。

特别研究 MoeJS 内置 node 文件系统与 doro 现有文件后端如何复用。同一份能力不能存在绕开审批和变更追踪的第二条访问路径。

不得简单地把进程内文件访问限制宣传为操作系统级沙箱。

### 5. npm 生态

实现受控的 npm 包发现、安装、依赖解析、缓存和重现。

先支持显式准备依赖和离线加载，再处理获准的自动获取。

需要考虑：

- Registry 配置与私有源
- semver 与依赖版本选择
- 直接及传递依赖
- 同包多版本并存
- 内容完整性校验
- 锁文件
- 并发下载去重
- 缓存隔离与撤权
- 网络失败和取消
- 包安装与模块执行的权限分离

禁止为了通过测试而调用外部 Node.js 执行第三方包。Node.js 可以作为独立的行为对照环境。

不要自动执行第三方安装脚本，不得因私有包解析失败而偷偷转向公共 Registry。

### 6. 动态能力发现

我们希望模型尽量不需要阅读 doro 专属说明书，也不需要每次开始工作时先执行一次 `help()`。

复用现有模块注册信息、HostCaps、能力目录和函数元数据，动态生成当前窗口真正需要的精简初始能力描述。

- 常规操作可以直接使用。
- 低频操作通过 help 按需发现。
- 详细文档、特殊限制和示例按需查询。
- 初始提示、工具描述、帮助、补全和实际可用能力保持一致。
- 避免重复注入完整说明书，兼顾上下文成本和前缀缓存。

## 五、必须进行真实兼容性预研

建议从以下包开始，可以根据实际依赖补充或调整，但必须覆盖相应的技术场景。

- 小型纯 CommonJS 包
- zod
- unified + remark-parse
- globby@14.1.0
- csv-parse
- 其他具有代表性的实际开发和数据处理包

特别关注 globby，它能够暴露 ESM、CommonJS 混合依赖、文件系统、路径与异步操作等多方面的问题。

锁定完整依赖树，在参考 Node.js 和 doro 中使用相同输入进行行为对比。

明确区分：

1. 能够解析包。
2. 能够下载安装。
3. 能够加载模块。
4. 能够调用实际 API。
5. 能够完成真实任务。
6. 与 Node.js 的结果和副作用一致。
7. 在 doro 的权限、中断、跨轮和资源限制下仍然正确。

不能仅通过导入成功就宣称兼容。

## 六、施工方式

你可以自主组织 Swarm，按照依赖关系并行推进。建议先由主 Agent 完成整体架构分析与接口协调，然后按模块拆分独立工作。

建议的并行方向：

- MoeJS、ESM 与执行生命周期。
- CommonJS、依赖解析与模块互操作。
- Node.js 标准库。
- 文件系统与宿主安全机制。
- npm Registry、锁文件与缓存。
- 模型交互、动态能力描述。
- 兼容性测试、四端集成验收与文档。

具体分工由你根据实际代码和冲突情况安排。

遵循本机 AGENTS.md 和仓库规范。主仓保留在 `[已隐去]`，开发工作树放在 `[已隐去]`，缓存放在 `[已隐去]`，临时文件放在 `[已隐去]`。

保护已有用户修改和其他 Agent 的工作。协调共享接口和文件所有权，避免多个 Agent 分别实现相同的基础设施。

不要为了第一阶段能跑起来就停在不完整的原型。预研是实施过程中的决策依据，预研完成后继续推进能够确认的正式实现。

遇到局部阻塞时继续其他独立工作。涉及真实架构取舍时，给出证据、备选方案和推荐意见。不要默默缩减总单目标。

## 七、交付与验收

- 每个 Issue 对应实际实现、测试及验收证据。
- 保持根模块、mode、desktop 和各客户端的兼容性。
- 验证 Windows 和 Linux。
- 覆盖正常路径、失败路径、权限拒绝、取消、中断、恢复及回退。
- 完成真实 npm 包矩阵与真实模型使用体验对照。
- 同步 README、API、CLI、GUI、MCP 插件、Skills 和示例。
- 给出实际支持范围、与 Node.js 的已知差异及尚未解决的问题。
- 使用独立校验机制核对模型产出的文件和执行结果。
- 整合所有分支后重新验证最终版本，不能只引用各子 Agent 的局部测试。

本次授权包括技术预研、本地代码实施、测试和本地提交。远端推送、创建或合并 PR、发布和关闭 Issue 等外部操作遵循用户现有授权，未获得授权时单独确认。

**请先理解最新仓库状态和所有相关 Issue，然后自主组织实施。重点是完成真正可用的 npm 与 ESM 兼容环境，同时保留 doro 已有的核心优势。**

我特意把**旧原生工具的去留、Node.js 兼容层、MoeJS 上游复用和 npm 真实包验证**写成了重点，同时给 Neon 保留了基于实测调整技术方案的空间，避免它机械地按照我们前面讨论的某一种实现方式施工。

# doro mode API 参考草案

[首页](README.md) · [讨论记录](history/README.md) · [交付计划](https://github.com/klarkxy/doro/issues/1)

本文描述 `doro mode` 的目标行为；其中 v0.1 最小形态已实现并测试通过（见下述范围说明）。字段名和错误码用于对齐样例，随实现验证；0.x 阶段不承诺公开 Go SDK 稳定性。以下 `exec`、`read` 等表示宿主操作，代码块里的 JS 在窗口内运行。宿主可把这些操作映射为一个 `run_code` 入口，`doro mcp` 即如此。

> **v0.1 只实现其中一部分。** 同步 `exec`（不带 `yield_time_ms`、执行 ID 与游标）、第 2 节求值语义、`console` 与宿主登记的 `require(name)`。窗口同一时间只运行一段代码，忙时再提交会报错。结果能转 JSON 的直接返回，否则返回有界预览并标明 `preview: true`。提交结束后残留定时器的日志和未处理的 Promise 拒绝，随下一次提交以 `background_logs` 返回。`read`、`write`、`wait`、历史、npm 与审批在 v0.1 稳定后再规划。

## 1. 提交代码

~~~json
{
  "action": "exec",
  "session": "checks",
  "code": "const failed = inputs.rows.filter(x => !x.ok)\nfailed.length",
  "inputs": {"rows": [{"name": "parser", "ok": false}]},
  "yield_time_ms": 500,
  "timeout_ms": 30000
}
~~~

| 字段 | 行为 |
| --- | --- |
| `session` | 宿主选择的窗口。可用名称或默认窗口，创建、重连和回收由宿主决定。后续操作应引用返回的实例 ID |
| `code` | 一次提交的源码。语法或运行错误都不会触发自动重跑 |
| `inputs` | 本次提交的数据快照。省略时按空对象处理。宿主可额外绑定函数代理，普通 JSON 不能声明权限或伪造函数 |
| `yield_time_ms` | 这次请求最多等多久。`0` 表示提交即返回，超时后凭执行 ID 继续查 |
| `timeout_ms` | 请求的执行期限，受宿主硬上限约束。与单次等待、审批等待和窗口空闲回收分别计时。到期会销毁整个窗口，回执标明窗口已失效 |

一次完成的示例回执如下。ID 是示例值，实际调用以返回的标识为准。

~~~json
{
  "session_id": "s1",
  "execution_id": "e1",
  "index": 1,
  "status": "completed",
  "has_result": true,
  "result": 1,
  "truncated": false,
  "cursor": 1
}
~~~

`queued`、`running`、`waiting_input` 和 `waiting_approval` 表示执行尚未结束。`completed` 或 `failed` 描述这段代码的前台结果。窗口可能仍有后台活动。一个窗口同时只处理一个前台输入，排队顺序与输入序号一致。普通异常后继续处理下一项。

一次性调用沿用相同操作。宿主创建临时窗口、提交并取回所需结果，最后关闭。需要后台活动时应保留窗口。断开观察和关闭窗口是不同操作。

## 2. 求值与参数

~~~js
const rows = inputs.rows
const bad = rows.filter(row => !row.ok)
if (!bad.length) return []
bad.map(row => row.name)
~~~

- 单表达式或末尾表达式产生最终值。`return` 可提前结束，顶层允许 `await`。返回 Promise 时等待它完成。仅声明变量或裸 `return;` 不产生结果。`has_result` 区分无结果与 `undefined`、`null`、`false`、`0`。末尾是赋值表达式（`x = 1`、`a.b = 2`、`x += 1`）时不自动返回，需要取值时请写 `return`。
- 代码只解析一次，失败不换写法重试。单独提交对象字面量须写成 `({a: 1})` 或 `return {a: 1}`。语法错误完全不执行，错误行列对应提交的原文。
- 单轮使用 JS 的词法规则。跨轮可重新声明同名全局变量、函数和类，以最近一次成功绑定为准。`const` 跨轮仍只读：直接赋值抛 `TypeError`，覆盖时重新写 `const` 或 `let`。初始化失败保留旧绑定；已发生的对象修改或外部操作不会自动回滚。
- 已定义的函数读取最新全局绑定。局部闭包、旧对象引用以及每轮独立的 `inputs` 保留原有语义。回调不会意外拿到下一轮的输入。
- 宿主函数默认异步，可作为模块成员或 `inputs` 的成员传入。代理到期或撤权后，再次调用会失败。`try/catch` 可处理常规异常，宿主硬性回收不保证进入 `finally`。

## 3. 窗口与输出

| 宿主操作 | 用途 |
| --- | --- |
| `list` | 列出有权看到的窗口、前台状态和后台活动摘要 |
| `exec` | 提交代码，取得本次执行 ID。可附带 `wait_for` 从本次提交前的游标开始等输出 |
| `read` | 按 `after` 游标增量读取，可按执行 ID、流或末尾条数筛选 |
| `write` | 向指定输入请求提供内容，不会作为新 JS 执行，也不能回答权限审批 |
| `wait` | 等待完成、新输出、匹配项或需要输入等条件。支持多个目标的 `any` 和 `all` |
| `close` | 关闭窗口，结束队列、回收活动、释放实例和历史。未确认的外部效果单独报告 |

~~~json
{
  "action": "wait",
  "targets": [{"session_id": "s1", "execution_id": "e2", "after": 1}],
  "on": "output",
  "pattern": {"text": "Server started"},
  "mode": "any",
  "yield_time_ms": 5000
}
~~~

只从指定游标之后匹配，允许文本跨输出块。正则用结构化字段如 `{"regex":"PASS|FAIL","flags":"i"}`，受计算预算限制。返回命中片段、来源 ID、原因和新游标。等待到期只结束观察。来源确定关闭后结束等待。缓冲淘汰时明确报告缺口和可读起点。各调用者独立维护游标。

`read`、`wait`、`write` 不排在前台代码之后。运行期间可以离开窗口，稍后读取。支持的宿主可订阅事件，普通客户端也可在下次调用时接收其他获准窗口的变化摘要。没有保留窗口的中断操作。宿主可以提前终止正在运行的代码，效果与执行超时相同：整个窗口销毁，回执标明窗口已失效。`doro` 命令的 Ctrl+C 按此处理，见 [CLI.md](CLI.md)。

| 窗口内接口 | 结果 |
| --- | --- |
| `console.log(...)`、`console.error(...)` | 产生带序号和来源的日志或错误记录 |
| `emit(value)` | 提交阶段性结构化结果，不结束本轮 |
| `await input(prompt)` | 请求额外数据，由宿主通过 `write` 回答 |
| `In[n]`、`Out[n]` | 第 n 轮代码和已保留的原始结果。对象按引用保存，后续修改可见 |
| `$_` | 最近一次成功产生的结果 |
| `dir()`、`dir(obj)`、`help(obj)` | 检查名称、成员和用法。可选辅助函数以当前环境列举结果为准 |
| `inspect(value, options)` | 请求受限预览，如 `{depth: 2, maxArrayLength: 5}` |

预览截断不修改窗口中的原值。工具源本身只返回一页时，`Out[n]` 也只有这一页。输出缓冲和历史有独立容量上限。历史引用失效时需明确报告，不能把后续结果填到旧序号。

## 4. CommonJS 与 npm

~~~js
const rules = require("review-rules") // 由宿主提供
const report = await rules.check(inputs.text)
return report.slice(0, 5)
~~~

| 接口 | 语义 |
| --- | --- |
| `require(name)` | 按当前来源和依赖锁同步取得模块。加载成功后在本窗口复用实例 |
| `require.resolve(name)` | 查询可见的来源身份。不得泄露宿主私有路径 |
| `require.list()`、`require.available()` | 分别列出已加载和当前可直接加载的包 |
| `require.reload(name)` | 显式重新初始化当前目标。成功后更新本窗口缓存，失败保留旧实例。不递归更新，不自动升版 |
| `require.dependencies()` | 读取已解析版本摘要。完整依赖锁的持久化由宿主负责 |
| `require("npm")` | 提供异步的 `search`、`info`、`versions`、`readme`、`install`，来源为配置的 Registry |

~~~js
const npm = require("npm")
const candidates = await npm.search("csv parser")
return candidates.slice(0, 3)
~~~

已知包名时可直接请求 `require("lodash@4")`。支持精确版本、主次版本、兼容范围、显式标签及作用域名称，如 `@scope/pkg@^2.1.0`。只有宿主允许的来源可以按需获取。缓存共享不共享授权、依赖选择和 JS 实例。宿主私有名称解析失败不能自动查询公网。

使用 `module.exports` 或 `exports` 导出。无静态或动态 `import`、ESM 转译或原生扩展。双入口包只选 CommonJS。示例包名用来说明语法，具体包与 API 的兼容性须经验证。

## 5. 审批与错误

已开放的函数可以正常导入和引用。实际操作发生时，运行时按 API 和参数预分类，向宿主请求决策。通过后原位继续，拒绝时抛出可捕获异常。授权是否记住、记多久、适用于哪些资源，由宿主决定。安装包不等于同意包内的外部操作。

| 典型情况 | 调用者应如何处理 |
| --- | --- |
| 找不到模块或模块格式不兼容 | 查来源、版本或更换包；不会静默切换加载器 |
| 等待到期 | 保留执行 ID 与游标，再次观察，避免重复提交 |
| 普通 JS 异常或权限拒绝 | 查看错误位置和已执行动作，修改后再提交 |
| 预算耗尽、执行超时或提前终止、进程退出或窗口失效 | 按回执确认窗口是否仍存活。超时或终止后窗口已销毁，新实例没有旧堆，不能假定变量还在 |
| 外部写入结果未知 | 先由宿主核对目标状态，禁止自动重放 |

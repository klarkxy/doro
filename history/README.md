# 2026-12-22 · go-ptc 功能讨论纪要

**艾薇娜 × Astra**　[逐字稿](2026-12-22-go-ptc.md) · [设计总单](https://github.com/klarkxy/go-ptc/issues/1) · [版本里程碑](https://github.com/klarkxy/go-ptc/milestones)

> 我们的核心就是在我们的虚拟nodejs里执行大模型（甚至可能不是大模型）发来的一段nodejs脚本。
>
> —— 艾薇娜，第 13 轮，节选

原文保留 44 轮讨论的发言、示例、笔误及后来撤回的提议。省略工具过程和整理归档的指令。下表链接到各段原文的起始行。读到早期方案时，可以对照后面做决定的那一轮。

| 轮次 | 讨论焦点 | 结论 |
| --- | --- | --- |
| [1–6](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L1) | 为什么选 JS | 让模型先写程序，按需探索、报错和纠错。保留 go-ptc 的定位，等 Margo 收尾后再核对基础设施。 |
| [7–10](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L1306) | 像终端一样离开和回来 | 等待多久由调用者决定。可查状态、等待一个或多个窗口，顺带收到状态变化。宿主决定是否主动唤醒模型。 |
| [11–13](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L2145) | 谁保存程序 | 文件系统、程序存储和模块来源交给宿主。核心运行收到的代码，不判断脚本的业务用途。 |
| [14–20](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L2458) | 同一窗口连续试验 | 支持末尾表达式、顶层 await 和 return。跨轮允许重新声明，最新成功绑定生效。In 保存输入，Out 保留结果引用，展示截断不改原值。 |
| [21–27](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L3279) | 每个窗口只有一个前台队列 | Session 独立于 Agent Loop。FIFO 执行，可等待特定输出。排除 Ctrl+C。一次性执行就是用完即关的 Session。 |
| [28–31](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L4040) | 给程序传数据和能力 | 每次提交独立绑定 inputs，支持宿主函数，默认异步。Go SDK 和反射映射推迟讨论。 |
| [32–36](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L4566) | 何时审批 | 已开放 API 可正常发现和引用。运行时预分类、拦截实际操作，宿主解释“始终允许”、保存并撤销授权。 |
| [37–42](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L5158) | 怎样找包和换版本 | 显式热重载。已知包名直接 require，陌生包通过 npm 搜索和安装。支持指定版本，缓存共享，运行实例隔离。 |
| [43–44](https://github.com/klarkxy/go-ptc/blob/main/history/2026-12-22-go-ptc.md?plain=1#L5796) | 兼容到哪里 | 只支持 CommonJS。放弃 ESM 和完整 Node.js 兼容目标，保留熟悉的 JS 写法。 |

## 留给后续验证的问题

- 第 1 轮约定先等 Margo。迁入时记录可复用的测试、隔离、预算和回执，实测引擎对跨轮绑定、事件循环及 CommonJS 的支持。
- 第 31 轮暂缓 Go SDK。先通过脚本和宿主交互样例验证需求，再判断是否需要公开 Go 接口。
- 第 39–44 轮明确了 npm 的作用。兼容包清单、安装策略和具体权限默认值要靠样例验证。讨论里的包名和版本号都不能当成已验证支持的声明。

后续实现进度以 [Issues](https://github.com/klarkxy/go-ptc/issues) 和 [Pull requests](https://github.com/klarkxy/go-ptc/pulls) 为准。这里保留当时的讨论依据。

## 会后补录 · 2026-12-22

上表记录最初 44 轮讨论。原文末尾另附艾薇娜随后 6 条补充，包括归档范围、署名和开发顺序的调整。

**开发顺序已变更。** go-ptc 从[独立实现](https://github.com/klarkxy/go-ptc/issues/2)开始，不再等待或整体迁入 Margo。两边在执行窗口、模块和审批上的需求已经分化。待 go-ptc 运行稳定后再安排 [Margo 侧接入](https://github.com/klarkxy/go-ptc/issues/6)。第 1 轮及上文关于等待 Margo 的记录保留作历史依据。

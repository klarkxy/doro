# 在同一个窗口更新本地 CommonJS 模块

用 `--modules-dir` 挂载已有目录。在同一个 REPL 窗口或同一个 MCP 命名会话中，先加载一次数据与分析函数。假设 `analyzer.js` 的内容为 `module.exports = rows => rows.length`。

~~~js
const rows = [2, 3]
const first = require("analyzer")
first(rows) // 2
~~~

把文件改成 `module.exports = rows => rows[0] + rows[1]`，再在原窗口执行下一段。

~~~js
const cached = require("analyzer")
const sum = require.reload("analyzer")
console.log(cached === first, sum === require("analyzer")) // true true
console.log(first(rows), sum(rows)) // 2 5
~~~

`require.reload(name)` 同步返回新版本的 `module.exports`。重新赋值给新的变量，或用 `let` 保存希望更新的引用。其他窗口仍然使用各自的缓存。一次性 MCP 调用结束后窗口会关闭，重置或归档后恢复的新 VM 也需要重新加载模块。

## 缓存与失败行为

- 先调用 `require(name)`。支持本地 CommonJS 源文件与 JSON，模块内部可用 `require.reload("./config.json")` 更新已经加载的相对依赖。原生模块、预设内存源码和未提供重载支持的宿主来源会报错。
- 重载重新检查包入口、`exports` 和读取权限。虚拟路径、包边界、目录布局或链接指向的文件发生变化时拒绝替换。编辑器在原路径保存或替换文件可以正常重载。
- 只重新初始化指定目标。已经缓存的依赖照常复用，新引入的依赖按普通 `require` 规则加载。重载过程中不能嵌套调用 `require.reload`。没有文件监视、递归刷新、远程查询或自动安装。
- 语法错误、同步初始化异常、超额、文件缺失或访问被拒都会抛错。普通 `require` 继续返回旧版本。修好后再次显式调用 `require.reload(name)`。失败的候选及其新依赖不会进入缓存，初始化期间创建的定时器会取消，未完成的异步宿主调用会收到取消信号。
- 缓存回退无法撤销外部调用、已写入的文件、对全局量或共享对象的修改，以及已经提交给 JS 引擎的 Promise 任务。导出 Promise 时，加载器不会等待它完成。把有副作用的操作放到导出函数中，在调用方确认加载成功后再执行。

## 运行完整循环

在仓库根目录使用 Go 1.26 运行 [reload.js](reload.js)。示例用 `coding` 的 `fs.write` 模拟编辑文件。`--modules-dir` 本身只提供读取能力。工作目录和模块目录都指向同一个新建的空目录，脚本会在其中留下修复后的 `analyzer.js`，发现同名文件时会停止。

PowerShell 7

~~~powershell
$dir = [System.IO.Directory]::CreateTempSubdirectory('doro-reload-').FullName
go run . run --preset coding --workdir $dir --confine-workdir --modules-dir $dir examples/reload.js
~~~

Bash

~~~sh
dir="$(mktemp -d)"
go run . run --preset coding --workdir "$dir" --confine-workdir --modules-dir "$dir" examples/reload.js
~~~

结果中的 `cached` 和 `original` 分别验证普通加载与旧引用，`failed` 和 `retained` 验证初始化抛错后上一版仍在缓存中。

~~~json
{"cached":2,"failed":true,"fixed":6,"original":2,"retained":true,"sum":5}
~~~

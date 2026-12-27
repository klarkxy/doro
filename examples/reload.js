// Run with --workdir and --modules-dir pointing to the same empty directory.
// Only this example needs fs.write. The module loader itself is read-only.
const io = require("fs");
const file = "analyzer.js";
if ((await io.stat(file)).exists) {
  throw new Error("Use a fresh directory. analyzer.js already exists.");
}

const rows = [2, 3];
await io.write(file, "module.exports = rows => rows.length");
const original = require("analyzer");

await io.write(file, "module.exports = rows => rows[0] + rows[1]");
const cached = require("analyzer")(rows);
const sum = require.reload("analyzer");

await io.write(file, 'throw new Error("broken revision")');
let failed = false;
try {
  require.reload("analyzer");
} catch (error) {
  if (error.message !== "broken revision") throw error;
  failed = true;
}
const retained = require("analyzer") === sum;

await io.write(file, "module.exports = rows => rows[0] * rows[1]");
const product = require.reload("analyzer");
({ cached, sum: sum(rows), failed, retained, fixed: product(rows), original: original(rows) });

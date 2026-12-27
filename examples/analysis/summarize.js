const files = require("fs");

// List each directory directly so an unreadable child fails the whole scan.
// Ask for one extra entry, even when the shared budget is exactly exhausted.
const maxEntries = 100;
const entries = [];
const pending = ["logs"];
while (pending.length) {
  const children = await files.list(pending.pop(), { maxEntries: maxEntries - entries.length + 1 });
  entries.push(...children);
  if (entries.length > maxEntries) throw new Error("too many entries for this example");
  for (const child of children) {
    if (child.isDir) pending.push(child.path);
  }
}

async function readComplete(path) {
  const { content, truncated } = await files.read(path, { maxBytes: 8192 });
  if (truncated) throw new Error("incomplete read: " + path);
  return content;
}

const data = entries.filter(item => !item.isDir);
const logs = data.filter(item => item.name.endsWith(".jsonl"));
const manifest = "logs/manifest.json";
if (!data.some(item => item.path === manifest)) throw new Error("incomplete sample: missing manifest");
const contents = await readComplete(manifest);
let expected;
try {
  expected = JSON.parse(contents);
} catch {
  throw new Error("incomplete sample: invalid manifest");
}
const found = new Set(logs.map(item => item.path));
if (!Array.isArray(expected) || !expected.length || expected.some(path => !found.has(path))) {
  throw new Error("incomplete sample: check the manifest and generated logs");
}

async function summarize(file) {
  const content = await readComplete(file.path);
  let requests = 0;
  let failures = 0;
  for (const [index, line] of content.split(/\r?\n/).entries()) {
    if (!line.trim()) continue;
    let row;
    try {
      row = JSON.parse(line);
    } catch {
      throw new Error(file.path + ":" + (index + 1) + " invalid JSON");
    }
    if (!row || !Number.isInteger(row.status) || row.status < 100 || row.status > 599) {
      throw new Error(file.path + ":" + (index + 1) + " invalid HTTP status");
    }
    requests++;
    if (row.status >= 500) failures++;
  }
  return { requests, failures };
}

const totals = await Promise.all(logs.map(summarize));
({
  directories: entries.length - data.length,
  files: data.length,
  jsonl: logs.length,
  requests: totals.reduce((n, file) => n + file.requests, 0),
  failures: totals.reduce((n, file) => n + file.failures, 0),
});

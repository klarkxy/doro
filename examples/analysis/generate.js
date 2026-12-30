// Each run needs its own freshly created --workdir. This check only catches
// serial reuse: checking stat before mkdir cannot reserve a shared directory atomically.
const fsp = require("node:fs/promises");
const logsExists = await fsp.stat("logs").then(() => true, (e) => {
  if (e && e.code === "ENOENT") return false;
  throw e;
});
if (logsExists) {
  throw new Error("logs already exists; choose a fresh workdir");
}

const batches = [
  ["api", [200, 503, 200]],
  ["worker", [500, 204]],
];
const paths = [];
for (const [service, statuses] of batches) {
  const rows = statuses.map(status => JSON.stringify({ status }));
  const dir = "logs/" + service;
  const path = dir + "/requests.jsonl";
  await fsp.mkdir(dir, { recursive: true });
  await fsp.writeFile(path, rows.join("\n") + "\n");
  paths.push(path);
}
// Only a complete JSON array written after the last batch marks the sample ready.
await fsp.writeFile("logs/manifest.json", JSON.stringify(paths));
({ generated: batches.length });

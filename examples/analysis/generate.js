// Each run needs its own freshly created --workdir. This check only catches
// serial reuse: fs.write cannot reserve a shared directory atomically.
const files = require("fs");
if ((await files.stat("logs")).exists) {
  throw new Error("logs already exists; choose a fresh workdir");
}

const batches = [
  ["api", [200, 503, 200]],
  ["worker", [500, 204]],
];
const paths = [];
for (const [service, statuses] of batches) {
  const rows = statuses.map(status => JSON.stringify({ status }));
  const path = "logs/" + service + "/requests.jsonl";
  await files.write(path, rows.join("\n") + "\n");
  paths.push(path);
}
// Only a complete JSON array written after the last batch marks the sample ready.
await files.write("logs/manifest.json", JSON.stringify(paths));
({ generated: batches.length });

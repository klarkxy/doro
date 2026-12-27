// Pass a trusted doro executable as one argument, even if its path contains spaces.
const binary = process.argv[2];
if (!binary) throw new Error("pass the path to doro");

// Keep even long JSON numbers below the Windows command-line limit. Run
// one child for empty or invalid input too, so slow.js still validates it.
const chunkSize = 1000;
const chunks = [];
if (Array.isArray(inputs.ms) && inputs.ms.length > chunkSize) {
  for (let i = 0; i < inputs.ms.length; i += chunkSize) {
    chunks.push(inputs.ms.slice(i, i + chunkSize));
  }
} else {
  chunks.push(inputs.ms);
}

async function countSlow(limit) {
  let count = 0;
  for (const ms of chunks) {
    const input = JSON.stringify({ ms, limit });
    let child;
    try {
      child = await $`${binary} run --trust-mode=false --json --inputs ${input} examples/basic/slow.js`
        .quiet().nothrow();
    } catch {
      return { limit, error: "command failed" };
    }
    if (child.exitCode !== 0) return { limit, exit: child.exitCode };
    if (child.stdoutTruncated) return { limit, error: "incomplete output" };

    let run;
    try {
      run = child.json();
    } catch {
      return { limit, error: "invalid JSON" };
    }
    if (run?.preview || run?.truncated) return { limit, error: "incomplete result" };
    if (run?.status !== "completed" || !run.has_result || !Array.isArray(run.result)) {
      return { limit, error: "expected an array" };
    }
    count += run.result.length;
  }
  return { limit, count };
}

await Promise.all([15, "typo", 30].map(countSlow));

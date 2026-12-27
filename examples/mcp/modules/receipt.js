// Bind only the command and argument contract approved for this fixture.
// Discovery can check the entry point without starting a subprocess.
exports.printerFor = function ({ module, name }) {
  if (module !== "exec" || name !== "shopctl") throw new Error("unexpected formatter");
  const exec = require("exec");
  if (typeof exec.run !== "function") throw new Error("missing exec.run");

  return async function printReceipt({ sku, units, totalCents }) {
    if (!Number.isInteger(totalCents) || totalCents < 0 || totalCents > 4294967295) {
      throw new Error("expected an unsigned 32-bit amount in cents");
    }
    const args = ["cents", String(totalCents)];
    const result = await exec.run(name, args, { quiet: true });
    if (result.exitCode !== 0 || result.timedOut || result.stdoutTruncated ||
        !/^\d+\.\d{2}$/.test(result.stdout)) {
      throw new Error("failed to format amount");
    }
    return { sku, units, amount: result.stdout };
  };
};

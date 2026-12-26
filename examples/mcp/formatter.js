// A name and a business query use the same catalog. Never run help text.
const page = help.search(inputs.query);
if (page.partial || page.truncated) throw new Error("search incomplete");
const commands = page.matches.filter(item => item.source === "cli");
if (commands.length !== 1) throw new Error(inputs.query + ": " + commands.length + " commands");
const formatter = commands[0];
console.log(help(formatter.id));
if (formatter.status !== "on_path") throw new Error("formatter unavailable");

// The host supplies this trusted CommonJS package separately from the CLI.
const packages = help.search("receipt");
const local = packages.matches.find(item => item.source === "package" && item.name === "receipt");
if (packages.partial || packages.truncated || !local) throw new Error("missing receipt package");
console.log(help(local.id));
const printReceipt = require(local.module).printerFor(formatter);
({ formatter: formatter.id, receipt: local.id });

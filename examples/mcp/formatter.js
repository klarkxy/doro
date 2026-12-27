// A name and a business query use the same catalog. Never run help text.
function search(query, source) {
  const matches = [];
  let offset = 0;
  let page = help.search(query);
  for (;;) {
    if (page.partial) throw new Error("search incomplete");
    matches.push(...page.matches.filter(item => item.source === source));
    if (!page.truncated) return matches;
    if (!Number.isSafeInteger(page.nextOffset) || page.nextOffset <= offset) {
      throw new Error("search incomplete");
    }
    offset = page.nextOffset;
    page = help.search(query, offset);
  }
}

const commands = search(inputs.query, "cli");
if (commands.length !== 1) throw new Error(inputs.query + ": " + commands.length + " commands");
const formatter = commands[0];
console.log(help(formatter.id));
if (formatter.status !== "on_path") throw new Error("formatter unavailable");

// The host supplies this trusted CommonJS package separately from the CLI.
const local = search("receipt", "package").find(item => item.name === "receipt");
if (!local) throw new Error("missing receipt package");
console.log(help(local.id));
const printReceipt = require(local.module).printerFor(formatter);
({ formatter: formatter.id, receipt: local.id });

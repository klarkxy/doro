// Ask for the task, then inspect the indexed operation and its live schema.
// This example requires a unique match across two small, complete catalogs.
async function select(query) {
  const page = help.search(query);
  const matches = page.matches.filter(item => item.source === "mcp");
  if (page.partial || page.truncated) throw new Error("search incomplete");
  if (matches.length !== 1) throw new Error(query + ": " + matches.length + " matches");
  const match = matches[0];
  if (match.status !== "listed") throw new Error("refresh the service directory");
  console.log(help(match.id));

  // Both services export lookup. Keep the module name with the operation.
  const { module, name } = match;
  const tools = await require(module).tools();
  const tool = tools.find(item => item.name === name);
  if (tool?.inputSchema?.properties?.sku?.type !== "string") {
    throw new Error("expected a current tool with a string sku");
  }
  return { module, name };
}

const stock = await select(inputs.stockQuery);
const price = await select(inputs.priceQuery);
({ stock, price });

# Describing an existing MCP tool

Use `--mcp-hint svc_a/lookup=inventory` alongside `--mcp-server` to explain what an opaque tool does. For an MCP config file, supply an array of hints. For example, if your existing local server exposes `lookup`, the following configuration describes it in two languages.

```json
{
  "mcp_servers": ["svc_a=stdio:inventory-server"],
  "mcp_hints": [
    {
      "server": "svc_a",
      "tool": "lookup",
      "description": "库存查询",
      "aliases": ["inventory"],
      "keywords": ["stock", "SKU"],
      "priority": 5
    }
  ]
}
```

Use public, single-line descriptions without secrets or paths. Restart the host to pick up config changes. Supplying `--mcp-server` replaces the file’s server list and clears associated hints. Supplying `--mcp-hint` replaces the file’s hint list.

Try `help.search("stock")`, then `help(match.id)`. Dispatch still uses the actual tool identifier, for example `await require("mcp/svc_a").call("lookup", {sku: "A"})` if that server accepts this input. An alias never registers another command. Only tools currently listed by the exact server receive annotations. To refresh a live directory, run `await require("mcp/svc_a").tools()`. Reconnect the outer client to update its startup tool description.

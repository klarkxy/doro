# Discovering a CLI

A declaration gives an existing command a public name and purpose. It grants no permissions and installs nothing. For example, in a trusted working directory with `--cap fs,exec` (or `--cap exec`), run

```sh
doro mcp --cap fs,exec --cli "gh=GitHub issues and pull requests"
```

For aliases, multilingual keywords and priority, use a separate host configuration file with `doro mcp --config <path>`.

```json
{
  "host_caps": ["fs", "exec"],
  "cli": [
    {
      "command": "gh",
      "description": "GitHub issues and pull requests",
      "aliases": ["GitHub CLI"],
      "keywords": ["议题", "代码评审"],
      "priority": 5
    }
  ]
}
```

Repeat `--cli` to declare more commands. Supplying the flag replaces the file's list. Use a bare command name and a short public description. Keep paths, private arguments and secrets out of all discovery metadata. Duplicate names and aliases are rejected.

Discovery looks up only the named programs on the startup PATH, without executing them. A missing program is reported as `not_found`. The `on_path` status describes the startup snapshot only. The window’s PATH may change, and a particular operation can still fail. Restart the host after editing declarations. With no executable `exec.run` capability, including `--cap fs:read`, the declarations are hidden.

With search enabled, try `help.search("议题")`, then `help(match.id)` for one of the candidates. The execution entry remains `await require("exec").run("gh", args)` with an array of argument strings. Verify the arguments and effects before calling. Enabling `--cap exec` (such as `--cap fs,exec`) permits local commands in a trusted environment (`PathGuard` is not an OS sandbox).

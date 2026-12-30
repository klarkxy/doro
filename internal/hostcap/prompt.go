package hostcap

import (
	"fmt"
	"strings"
)

// PromptContext supplies effective runtime and workspace metadata when rendering
// concise, model-facing capability guidance for mounted host capabilities.
type PromptContext struct {
	WorkDir             string
	WorkDirs            []string
	ConfineWorkDir      bool
	DynamicWorkDir      bool // true when each session may choose its own CWD (e.g. unpinned ACP)
	GlobalsBootstrapped bool
	HasOtherCaps        bool
	InstalledPackages   []string // optional sanitized "name@version" list for #439 card
}

// PromptSection returns concise, Node-first, model-facing capability guidance
// derived from normalized HostCaps (#439). It never overclaims an OS sandbox
// and never describes a window as read-only when exec or other external
// capabilities are enabled.
func PromptSection(caps HostCaps, ctx PromptContext) string {
	caps = caps.Normalize()
	if caps.IsEmpty() {
		return ""
	}

	wsScope := formatWorkspaceScope(ctx)
	var sb strings.Builder

	switch {
	case caps.IsReadOnlyFSOnly():
		var boundary string
		if ctx.HasOtherCaps {
			boundary = "FS exposes read-only operations via PathGuard (not an OS sandbox); other mounted modules/MCP tools below have their own capabilities and may have side effects"
		} else {
			boundary = "read-only filesystem profile via PathGuard (not an OS sandbox); no file-write, edit, remove, or command-execution modules are mounted"
		}
		sb.WriteString(fmt.Sprintf("Host capabilities [%s] (%s; %s):\n", strings.Join(caps.Names(), ", "), boundary, wsScope))
	case caps.FS == FSRead && caps.Exec:
		extra := ""
		if ctx.HasOtherCaps {
			extra = "; other mounted modules/MCP tools below may also have side effects"
		}
		sb.WriteString(fmt.Sprintf("Host capabilities [%s] (FS is inspection-only via PathGuard, while exec runs local host subprocesses without an OS sandbox and may modify files%s; %s):\n", strings.Join(caps.Names(), ", "), extra, wsScope))
	case caps.FS == FSRead && caps.Env:
		extra := ""
		if ctx.HasOtherCaps {
			extra = "; other mounted modules/MCP tools below may also have side effects"
		}
		sb.WriteString(fmt.Sprintf("Host capabilities [%s] (FS is read-only via PathGuard, not an OS sandbox, plus host process.env access%s; %s):\n", strings.Join(caps.Names(), ", "), extra, wsScope))
	default:
		extra := ""
		if caps.Exec {
			extra = "exec subprocesses are NOT OS-sandboxed; "
		}
		sb.WriteString(fmt.Sprintf("Host capabilities [%s] (%s%s):\n", strings.Join(caps.Names(), ", "), extra, wsScope))
	}

	if caps.HasFS() {
		procNote := "`node:process` (`cwd`, `chdir`)"
		if caps.Env {
			procNote = "`node:process` (`cwd`, `chdir`, `env`)"
		}
		if caps.HasFSWrite() {
			sb.WriteString("- FS: `import fs from \"node:fs/promises\"` (`readFile`, `writeFile`, `appendFile`, `readdir`, `stat`, `lstat`, `rm`, `mkdir`, `rename`, `copyFile`, `glob`) + `node:path`, `node:buffer`, " + procNote + ". Writes are atomic and auto-tracked for diff/undo.\n")
			sb.WriteString("- Helpers: `doro/edit` (`edit` atomic multi-hunk patch, BOM/CRLF-safe), `doro/grep` (`grep` .gitignore-aware streaming search), `session.diff(path?)`, `session.undo(path?)`.\n")
		} else if caps.Exec {
			sb.WriteString("- FS (inspection-only): `import fs from \"node:fs/promises\"` (`readFile`, `readdir`, `stat`, `lstat`, `realpath`, `glob`) + `node:path`, `node:buffer`, " + procNote + ". No FS write access (exec subprocesses below are NOT OS-sandboxed).\n")
			sb.WriteString("- Helpers: `doro/grep` (`grep` .gitignore-aware streaming search), `session.diff(path?)`.\n")
		} else if ctx.HasOtherCaps {
			sb.WriteString("- FS (inspection-only): `import fs from \"node:fs/promises\"` (`readFile`, `readdir`, `stat`, `lstat`, `realpath`, `glob`) + `node:path`, `node:buffer`, " + procNote + ". Other mounted modules/MCP tools below may have side effects.\n")
			sb.WriteString("- Helpers: `doro/grep` (`grep` .gitignore-aware streaming search), `session.diff(path?)`.\n")
		} else {
			sb.WriteString("- FS (read-only): `import fs from \"node:fs/promises\"` (`readFile`, `readdir`, `stat`, `lstat`, `realpath`, `glob`) + `node:path`, `node:buffer`, " + procNote + ". No write or exec access.\n")
			sb.WriteString("- Helpers: `doro/grep` (`grep` .gitignore-aware streaming search), `session.diff(path?)`.\n")
		}
	}

	if caps.Exec {
		sb.WriteString("- Exec (not an OS sandbox; subprocesses run with host-user permissions): `exec.run(cmd, args?, opts?)`, `exec.start(...)` (`status`/`logs`/`waitReady`/`waitExit`/`stop`/`restart`/`list`), ``$`cmd arg` `` (no shell; `.env()`, `.secretEnv()`, `.text()`, `.json()`, `.lines()`, `.bytes()`, `.nothrow()`).\n")
	}

	if caps.HasWorkspace() {
		if ctx.GlobalsBootstrapped {
			sb.WriteString("- Workspace: `process.cwd()` / `process.chdir(dir)` (plus globals `cd(dir)` / `pwd()`) stay synced across mounted FS and exec operations; use `Promise.all([...])` for parallel I/O.")
		} else {
			sb.WriteString("- Workspace: `process.cwd()` / `process.chdir(dir)` stay synced across mounted FS and exec operations; use `Promise.all([...])` for parallel I/O.")
		}
	}

	if caps.Env && !caps.HasWorkspace() {
		sb.WriteString("- Process: `node:process` / `process` (`platform`, `cwd()`, `env` — window-isolated with automatic secret scrubbing).")
	} else if caps.Env {
		sb.WriteString("\n- Process: `node:process` / `process` (`platform`, `cwd()`, `env` — window-isolated with automatic secret scrubbing).")
	}

	if len(ctx.InstalledPackages) > 0 {
		sb.WriteString("\n- Installed npm packages: " + strings.Join(ctx.InstalledPackages, ", ") + " (import directly; `require.available()` for full list).")
	}

	if caps.HasFSWrite() || caps.Exec {
		sb.WriteString("\n- Workspace hygiene: for analysis, inspection, or review tasks, do not modify tracked files or leave temporary/untracked files in the workspace (keep scratch data in JS window memory; delete any temporary files before finishing).")
	}
	writeReportingDisciplineGuidance(&sb)
	return sb.String()
}

func formatWorkspaceScope(ctx PromptContext) string {
	if ctx.DynamicWorkDir {
		if ctx.ConfineWorkDir {
			return "confined to each session's working directory"
		}
		return "anchored to each session's working directory; cross-directory access allowed subject to sensitive-path guardrails"
	}
	wd := strings.TrimSpace(ctx.WorkDir)
	if wd == "" {
		wd = "."
	}
	if ctx.ConfineWorkDir {
		if len(ctx.WorkDirs) > 1 {
			return fmt.Sprintf("confined to workspaces %q", ctx.WorkDirs)
		}
		return fmt.Sprintf("confined to workspace %q", wd)
	}
	if len(ctx.WorkDirs) > 1 {
		return fmt.Sprintf("primary workspace %q, workspaces %q; cross-directory access allowed subject to sensitive-path guardrails", wd, ctx.WorkDirs)
	}
	return fmt.Sprintf("primary workspace %q; cross-directory access allowed subject to sensitive-path guardrails", wd)
}

func writeReportingDisciplineGuidance(sb *strings.Builder) {
	sb.WriteString("\n- Reporting discipline: report only concrete issues and conclusions verified against code paths or execution evidence; stay scoped to the requested task or changes rather than flagging unrelated pre-existing code, intentional design trade-offs, or speculative style preferences as defects.")
}

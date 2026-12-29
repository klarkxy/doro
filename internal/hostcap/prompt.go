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
}

// PromptSection returns concise, model-facing capability guidance derived from
// normalized HostCaps. It never describes a window as read-only when exec or
// other external capabilities are enabled.
func PromptSection(caps HostCaps, ctx PromptContext) string {
	caps = caps.Normalize()
	if caps.IsEmpty() {
		return ""
	}

	wsScope := formatWorkspaceScope(ctx)
	var shortcuts []string
	var reqParts []string
	if caps.HasFS() {
		shortcuts = append(shortcuts, "fs", "glob")
		reqParts = append(reqParts, `const fs = require("fs")`)
	}
	if caps.HasWorkspace() {
		shortcuts = append(shortcuts, "cd", "pwd")
		reqParts = append(reqParts, `const { cd, pwd } = require("workspace")`)
	}
	if caps.Exec {
		shortcuts = append(shortcuts, "exec", "$")
		reqParts = append(reqParts, `const exec = require("exec"), $ = require("$")`)
	}
	if caps.Env {
		shortcuts = append(shortcuts, "process")
		reqParts = append(reqParts, `const process = require("process")`)
	}

	accessHint := "bind via " + strings.Join(reqParts, "; ")
	if ctx.GlobalsBootstrapped {
		accessHint = "globals " + strings.Join(shortcuts, ", ") + " and require(...)"
	}

	var sb strings.Builder
	switch {
	case caps.IsReadOnlyFSOnly():
		var boundary string
		if ctx.HasOtherCaps {
			boundary = "fs module exposes inspection methods only (PathGuard interface restriction, not an OS sandbox); other mounted modules/MCP tools below have their own capabilities and may have side effects"
		} else {
			boundary = "built-in read-only filesystem capability set (PathGuard interface restriction, not an OS sandbox); no file-write, edit, remove, or command-execution modules are mounted"
		}
		sb.WriteString(fmt.Sprintf("Host capabilities [%s] (%s; %s; %s):\n", strings.Join(caps.Names(), ", "), boundary, accessHint, wsScope))
	case caps.FS == FSRead && caps.Exec:
		extra := ""
		if ctx.HasOtherCaps {
			extra = "; other mounted modules/MCP tools below may also have side effects"
		}
		sb.WriteString(fmt.Sprintf("Host capabilities [%s] (fs API is inspection-only via PathGuard, while exec runs local host subprocesses without an OS sandbox and may modify files%s; %s; %s):\n", strings.Join(caps.Names(), ", "), extra, accessHint, wsScope))
	case caps.FS == FSRead && caps.Env:
		extra := ""
		if ctx.HasOtherCaps {
			extra = "; other mounted modules/MCP tools below may also have side effects"
		}
		sb.WriteString(fmt.Sprintf("Host capabilities [%s] (fs API is inspection-only via PathGuard, not an OS sandbox, plus host process.env access%s; %s; %s):\n", strings.Join(caps.Names(), ", "), extra, accessHint, wsScope))
	default:
		sb.WriteString(fmt.Sprintf("Host capabilities [%s] (%s; %s):\n", strings.Join(caps.Names(), ", "), accessHint, wsScope))
	}

	if caps.HasFS() {
		switch {
		case caps.HasFSWrite():
			sb.WriteString("- require(\"fs\") (all methods return Promises, use await):\n")
		case caps.Exec:
			sb.WriteString("- require(\"fs\") (inspection methods only via PathGuard; exec subprocesses below are not OS-sandboxed and may modify files; all methods return Promises, use await):\n")
		default:
			sb.WriteString("- require(\"fs\") (inspection methods only via PathGuard; all methods return Promises, use await):\n")
		}
		writeReadOnlyFSGuidance(&sb)
		if caps.HasFSWrite() {
			sb.WriteString("  - " + fsWriteUsage + "\n")
			sb.WriteString("  - " + fsEditUsage + "\n")
			sb.WriteString("  - " + fsRemoveUsage + "\n")
		}
	}

	if caps.Exec {
		sb.WriteString("- require(\"exec\") & require(\"$\") (not an OS sandbox; subprocesses run with host-user permissions and may modify files):\n")
		sb.WriteString("  - " + execRunUsage + "\n")
		sb.WriteString("  - " + execStartUsage + " (plus status, logs, waitReady, waitExit, stop, restart, list)\n")
		sb.WriteString("  - $`cmd arg` (no shell; .env(), .secretEnv(), .text(), .json(), .lines(), .bytes(), .nothrow())\n")
	}

	if caps.HasWorkspace() {
		if ctx.GlobalsBootstrapped {
			sb.WriteString("- require(\"workspace\") -> { cd, pwd }; use cd(dir)/pwd() for per-window cwd (synced across mounted fs/exec/$ operations) and Promise.all([...]) for parallel I/O/commands.")
		} else {
			sb.WriteString("- require(\"workspace\") -> { cd, pwd }; load via require(...) before calling mounted modules, and use Promise.all([...]) for parallel I/O/commands.")
		}
	}

	if caps.Env && !caps.HasWorkspace() {
		sb.WriteString("- require(\"process\") -> { platform, cwd(), env } (window-isolated environment variables with secret scrubbing).")
	} else if caps.Env {
		sb.WriteString("\n- require(\"process\") -> { platform, cwd(), env } (window-isolated environment variables with secret scrubbing).")
	}

	if caps.HasFSWrite() || caps.Exec {
		sb.WriteString("\n- Workspace hygiene: for analysis, inspection, or review tasks, do not modify tracked files or leave temporary/untracked files in the workspace (keep scratch data in JS window memory; if an external tool must write temporary files, use the system temp directory when permitted or delete them before finishing).")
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

func writeReadOnlyFSGuidance(sb *strings.Builder) {
	sb.WriteString("  - " + fsReadUsage + "\n")
	sb.WriteString("  - " + fsListUsage + "\n")
	sb.WriteString("  - " + fsGrepUsage + "\n")
	sb.WriteString("  - " + fsGlobUsage + "\n")
	sb.WriteString("  - " + fsStatUsage + "\n")
	sb.WriteString("  - " + fsDiffUsage + "\n")
}

func writeReportingDisciplineGuidance(sb *strings.Builder) {
	sb.WriteString("\n- Reporting discipline: report only concrete issues and conclusions verified against code paths or execution evidence; stay scoped to the requested task or changes rather than flagging unrelated pre-existing code, intentional design trade-offs, or speculative style preferences as defects.")
}

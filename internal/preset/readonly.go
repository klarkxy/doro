package preset

import (
	"context"
	"fmt"
	"strings"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/mode"
)

// ReadOnlyPresetName is the CLI name of the built-in read-only preset (`--preset readonly`).
const ReadOnlyPresetName = "readonly"

// ReadOnlyGlobalsBootstrapJS installs the strictly read-only window globals
// (fs, readonly, cd, pwd, glob) without mounting exec, $, coding, or process.
const ReadOnlyGlobalsBootstrapJS = `"use strict";
(function () {
  const ro = require("readonly");
  globalThis.readonly = ro;
  globalThis.fs = ro.fs;
  globalThis.cd = ro.cd;
  globalThis.pwd = ro.pwd;
  globalThis.glob = ro.glob;
})();
`

// BootstrapReadOnlySession silently installs the read-only window globals
// (fs, readonly, cd, pwd, glob) in sess.
func BootstrapReadOnlySession(ctx context.Context, sess *mode.Session) error {
	return sess.Bootstrap(ctx, ReadOnlyGlobalsBootstrapJS)
}

// ReadOnlyPreset registers strictly read-only filesystem ("fs") and workspace
// helper ("readonly") modules using positive capability registration.
//
// It never registers fs.write, fs.edit, fs.remove, exec, $, coding, or process,
// and reuses PathGuard sensitive-path and workspace-confinement guardrails.
// ReadOnlyPreset is a built-in read-only capability set, not an OS sandbox.
type ReadOnlyPreset struct{}

// NewReadOnlyPreset returns a new ReadOnlyPreset instance.
func NewReadOnlyPreset() ReadOnlyPreset {
	return ReadOnlyPreset{}
}

// Name returns "readonly".
func (ReadOnlyPreset) Name() string { return ReadOnlyPresetName }

// Description returns a concise human-readable description of the readonly preset.
func (ReadOnlyPreset) Description() string {
	return "read-only filesystem (fs.read/list/grep/glob/stat) and workspace helpers (cd/pwd/glob) with sensitive-path guardrails"
}

// RequiresTrustMode returns false because readonly exposes no file mutations or
// command execution (agent and MCP CLI modes still enforce their own trust policy).
func (ReadOnlyPreset) RequiresTrustMode() bool { return false }

// OwnedModules returns the native module names registered by ReadOnlyPreset.
func (ReadOnlyPreset) OwnedModules() []string {
	return []string{"fs", ReadOnlyPresetName}
}

// ConflictingPresets declares that readonly cannot be combined with coding.
func (ReadOnlyPreset) ConflictingPresets() []string {
	return []string{CodingPresetName}
}

// GlobalsBootstrapJS returns the JS snippet installing read-only convenience globals.
func (ReadOnlyPreset) GlobalsBootstrapJS() string {
	return ReadOnlyGlobalsBootstrapJS
}

// PromptSection returns the concise model-facing capability description co-located
// with ReadOnlyPreset's registration logic.
func (ReadOnlyPreset) PromptSection(ctx PromptContext) string {
	wsScope := formatWorkspaceScope(ctx)
	accessHint := `bind first via const fs = require("fs"), { cd, pwd, glob } = require("readonly")`
	if ctx.GlobalsBootstrapped {
		accessHint = `globals fs, readonly, cd, pwd, glob and require("fs") / require("readonly")`
	}

	var boundary string
	if ctx.HasOtherCaps {
		boundary = "built-in read-only filesystem capability set (not an OS sandbox); other mounted modules/MCP tools below have their own capabilities and may have side effects"
	} else {
		boundary = "built-in read-only filesystem capability set (not an OS sandbox); no file-write, edit, remove, or command-execution modules are mounted"
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Preset %q (%s; %s; %s):\n", ReadOnlyPresetName, boundary, accessHint, wsScope))
	sb.WriteString("- require(\"fs\") (read-only; all methods return Promises, use await):\n")
	writeReadOnlyFSGuidance(&sb)
	if ctx.GlobalsBootstrapped {
		sb.WriteString("- require(\"readonly\") -> { fs, cd, pwd, glob, workdir }; use cd(dir)/pwd() for per-window cwd (synced across fs.* and glob) and Promise.all([...]) for parallel reads/searches.")
	} else {
		sb.WriteString("- require(\"readonly\") -> { fs, cd, pwd, glob, workdir }; load with const { cd, pwd, glob } = require(\"readonly\") for per-window cwd (synced across fs.* and glob) and use Promise.all([...]) for parallel reads/searches.")
	}
	writeReportingDisciplineGuidance(&sb)
	return sb.String()
}

// Apply positively registers ONLY read-only filesystem and workspace helper modules.
func (ReadOnlyPreset) Apply(_ context.Context, opts ApplyOptions, reg *mode.StaticRegistry) error {
	ws, err := newWorkspace(opts)
	if err != nil {
		return err
	}

	fsExports := ws.readOnlyFSModule()
	ws.bindRegistry(reg)
	if err := reg.RegisterNativeWithDescription(
		"fs",
		"read-only filesystem inspection (read, list, grep, glob, stat) with sensitive-path guardrails",
		fsExports,
	); err != nil {
		return fmt.Errorf("register readonly fs module: %w", err)
	}
	if err := reg.RegisterNativeWithDescription(
		ReadOnlyPresetName,
		"read-only workspace facade ({ fs, cd, pwd, glob, workdir })",
		map[string]any{
			"fs":      fsExports,
			"cd":      ws.cdFunc(),
			"pwd":     ws.pwdFunc(),
			"glob":    ws.asyncFS("glob", fsGlobUsage, ws.fsGlob),
			"workdir": ".",
		},
	); err != nil {
		return fmt.Errorf("register readonly module: %w", err)
	}
	return nil
}

// readOnlyFSModule constructs the read-only fs export map positively (never by
// cloning and deleting from the mutable coding fs module).
func (w *workspace) readOnlyFSModule() map[string]any {
	return map[string]any{
		"read": w.asyncFS("fs.read", fsReadUsage, w.fsRead),
		"list": w.asyncFS("fs.list", fsListUsage, w.fsList),
		"grep": w.asyncFS("fs.grep", fsGrepUsage, w.fsGrep),
		"glob": w.asyncFS("fs.glob", fsGlobUsage, w.fsGlob),
		"stat": w.asyncFS("fs.stat", fsStatUsage, w.fsStat),
	}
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

// Shared by dynamic help() and the built-in agent's prompt.
const (
	fsReadUsage   = "await fs.read(path, { startLine?, endLine?, numbered?, maxBytes? }?) -> { path, content, bytes, truncated }"
	fsListUsage   = "await fs.list(dir?, { recursive?, includeHidden?, maxEntries?, offset? }?) -> [{ name, path, isDir, size }]"
	fsGrepUsage   = "await fs.grep(pattern, { path?, regex?, caseInsensitive?, glob?, context?, mode?, offset?, maxMatches?, noIgnore? }?) -> { mode, matches, offset, truncated, truncatedReason? } (respects .gitignore by default; mode: \"content\"|\"files\"|\"count\"; context: 0-10 merged hunks)"
	fsGlobUsage   = "await fs.glob(pattern, { cwd?, includeHidden?, maxEntries? }?) -> [path]"
	fsStatUsage   = "await fs.stat(path) -> { exists, isDir, size }"
	fsWriteUsage  = "await fs.write(path, content) -> { path, bytes }"
	fsEditUsage   = "await fs.edit(path, target, replacement, { replaceAll? }?) -> { path, replacements }"
	fsRemoveUsage = "await fs.remove(path) -> { path, removed }"
	execRunUsage  = "await exec.run(cmd, args?, { cwd?, timeoutMs?, maxOutputBytes?, stdin?, quiet? }?) -> { exitCode, stdout, stderr, stdoutTruncated, stderrTruncated, timedOut, durationMs }"
)

func (w *workspace) asyncFS(name, usage string, handler mode.HostFuncHandler) *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: name, Description: usage, Detail: fsHelpDetail(name), CaptureContext: w.withActiveCWD,
	}, debuglog.Measure(name, handler))
}

func (w *workspace) cdFunc() *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{Name: "cd", Sync: true, Description: "cd(dir) -> new window directory"}, w.codingCD)
}

func (w *workspace) pwdFunc() *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{Name: "pwd", Sync: true, Description: "pwd() -> current window directory"}, w.codingPWD)
}

func writeReadOnlyFSGuidance(sb *strings.Builder) {
	sb.WriteString("  - " + fsReadUsage + "\n")
	sb.WriteString("  - " + fsListUsage + "\n")
	sb.WriteString("  - " + fsGrepUsage + "\n")
	sb.WriteString("  - " + fsGlobUsage + "\n")
	sb.WriteString("  - " + fsStatUsage + "\n")
}

func writeReportingDisciplineGuidance(sb *strings.Builder) {
	sb.WriteString("\n- Reporting discipline: report only concrete issues and conclusions verified against code paths or execution evidence; stay scoped to the requested task or changes rather than flagging unrelated pre-existing code, intentional design trade-offs, or speculative style preferences as defects.")
}

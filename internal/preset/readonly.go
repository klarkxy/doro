package preset

import (
	"context"
	"fmt"
	"strings"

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
			"cd":      mode.NewSyncFunc("cd", ws.codingCD),
			"pwd":     mode.NewSyncFunc("pwd", ws.codingPWD),
			"glob":    mode.NewFunc("glob", ws.fsGlob),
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
		"read": mode.NewFunc("fs.read", w.fsRead),
		"list": mode.NewFunc("fs.list", w.fsList),
		"grep": mode.NewFunc("fs.grep", w.fsGrep),
		"glob": mode.NewFunc("fs.glob", w.fsGlob),
		"stat": mode.NewFunc("fs.stat", w.fsStat),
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

func writeReadOnlyFSGuidance(sb *strings.Builder) {
	sb.WriteString("  - await fs.read(path, { startLine?, endLine?, numbered?, maxBytes? }?) -> { path, content, bytes, truncated }\n")
	sb.WriteString("  - await fs.list(dir?, { recursive?, includeHidden?, maxEntries? }?) -> [{ name, path, isDir, size }]\n")
	sb.WriteString("  - await fs.grep(pattern, { path?, regex?, caseInsensitive?, glob?, context?, mode?, offset?, maxMatches?, noIgnore? }?) -> { mode, matches, offset, truncated, truncatedReason? } (respects .gitignore by default; mode: \"content\"|\"files\"|\"count\"; context: 0-10 merged hunks)\n")
	sb.WriteString("  - await fs.glob(pattern, { cwd?, includeHidden?, maxEntries? }?) -> [path]\n")
	sb.WriteString("  - await fs.stat(path) -> { exists, isDir, size }\n")
}

func writeReportingDisciplineGuidance(sb *strings.Builder) {
	sb.WriteString("\n- Reporting discipline: report only concrete issues and conclusions verified against code paths or execution evidence; stay scoped to the requested task or changes rather than flagging unrelated pre-existing code, intentional design trade-offs, or speculative style preferences as defects.")
}

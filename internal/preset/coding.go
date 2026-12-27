package preset

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
	"golang.org/x/sync/singleflight"
)

const (
	// CodingPresetName is the CLI name of the built-in coding preset (`--preset coding`).
	CodingPresetName = "coding"

	// Capability-layer safety valves (#92): sized to let scripts filter multi-MB
	// files and command outputs inside the window while still preventing host OOM.
	defaultReadMaxBytes  = 4 * 1024 * 1024  // 4 MiB
	hardReadMaxBytes     = 32 * 1024 * 1024 // 32 MiB
	maxLineScanFileBytes = 64 * 1024 * 1024 // 64 MiB
	maxEditFileBytes     = 32 * 1024 * 1024 // 32 MiB

	defaultListMaxEntries = 2000
	hardListMaxEntries    = 50000

	defaultGrepMaxMatches      = 500
	hardGrepMaxMatches         = 5000
	defaultGrepMaxFiles        = 20000
	defaultGrepMaxHunkLines    = 500
	defaultGrepMaxContextLines = 5000
	defaultGrepMaxOutputBytes  = 8 * 1024 * 1024 // 8 MiB (well under mode's 32 MiB InputLimits)
	maxGrepContext             = 10
	maxGrepFileBytes           = 16 * 1024 * 1024 // 16 MiB
	maxGrepLineChars           = 2000
)

// Package-level safety caps for fs.grep so unit tests can exercise truncation
// boundaries deterministically without allocating huge fixtures on disk.
var (
	grepMaxScannedFiles = defaultGrepMaxFiles
	grepMaxHunkLines    = defaultGrepMaxHunkLines
	grepMaxContextLines = defaultGrepMaxContextLines
	grepMaxOutputBytes  = defaultGrepMaxOutputBytes
)

// CodingPreset registers filesystem ("fs"), command execution ("exec"),
// and combined ("coding") host modules. Because command execution and file I/O
// run in-process without isolation or approval in v0.1, this preset requires --trust-mode.
type CodingPreset struct{}

// NewCodingPreset returns a new CodingPreset instance.
func NewCodingPreset() CodingPreset {
	return CodingPreset{}
}

// Name returns "coding".
func (CodingPreset) Name() string { return CodingPresetName }

// Description returns a concise human-readable description of the coding preset.
func (CodingPreset) Description() string {
	return "filesystem (fs) and command execution (exec) modules with sensitive-path guardrails; requires --trust-mode"
}

// RequiresTrustMode always returns true because coding enables local command execution
// and file writes before v0.3 approval (#17) or process isolation (#5/#7).
func (CodingPreset) RequiresTrustMode() bool { return true }

// OwnedModules returns the native module names registered by CodingPreset.
func (CodingPreset) OwnedModules() []string {
	return []string{"fs", "exec", CodingPresetName}
}

// ConflictingPresets declares that coding cannot be combined with readonly.
func (CodingPreset) ConflictingPresets() []string {
	return []string{ReadOnlyPresetName}
}

// GlobalsBootstrapJS returns the JS snippet installing coding convenience globals.
func (CodingPreset) GlobalsBootstrapJS() string {
	return CodingGlobalsBootstrapJS
}

// PromptSection returns the concise model-facing capability description co-located
// with CodingPreset's registration logic.
func (CodingPreset) PromptSection(ctx PromptContext) string {
	wsScope := formatWorkspaceScope(ctx)
	accessHint := `bind first via const fs = require("fs"), exec = require("exec"), $ = require("$"), { cd, pwd, glob } = require("coding")`
	if ctx.GlobalsBootstrapped {
		accessHint = `globals fs, exec, $, cd, pwd, glob, process, coding and require(...)`
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Preset %q (%s; %s):\n", CodingPresetName, accessHint, wsScope))
	sb.WriteString("- require(\"fs\") (all methods return Promises, use await):\n")
	writeReadOnlyFSGuidance(&sb)
	sb.WriteString("  - " + fsWriteUsage + "\n")
	sb.WriteString("  - " + fsEditUsage + "\n")
	sb.WriteString("  - " + fsRemoveUsage + "\n")
	sb.WriteString("- require(\"exec\") & require(\"$\"):\n")
	sb.WriteString("  - " + execRunUsage + "\n")
	sb.WriteString("  - $`cmd arg` (no shell; .text(), .json(), .lines(), .bytes(), .nothrow())\n")
	if ctx.GlobalsBootstrapped {
		sb.WriteString("- require(\"coding\") -> { fs, exec, cd, pwd, glob, workdir }; use cd(dir)/pwd() for per-window cwd (synced across fs.*, glob, $) and Promise.all([...]) for parallel I/O/commands.")
	} else {
		sb.WriteString("- require(\"coding\") -> { fs, exec, cd, pwd, glob, workdir }; load via require(...) before calling fs/exec/$/cd/pwd/glob, and use Promise.all([...]) for parallel I/O/commands.")
	}
	sb.WriteString("\n- Workspace hygiene: for read-only analysis, inspection, or review tasks, do not modify tracked files or leave temporary/untracked files in the workspace (keep scratch data in JS window memory; if an external tool must write temporary files, use the system temp directory when permitted or delete them before finishing).")
	writeReportingDisciplineGuidance(&sb)
	return sb.String()
}

// Apply validates trust mode and workspace configuration, then registers "fs",
// "exec", and "coding" modules.
func (CodingPreset) Apply(_ context.Context, opts ApplyOptions, reg *mode.StaticRegistry) error {
	if !opts.TrustMode {
		return fmt.Errorf(
			"%w: preset %q exposes filesystem writes and local command execution in-process without isolation (#5/#7) or approval (#17); model-generated code and read files may carry prompt injection — pass --trust-mode to explicitly opt in",
			ErrPresetRequiresTrustMode, CodingPresetName,
		)
	}

	ws, err := newWorkspace(opts)
	if err != nil {
		return err
	}

	fsExports := ws.fsModule()
	ws.bindRegistry(reg)
	execExports := ws.execModule()

	if err := reg.RegisterNativeWithDescription(
		"fs",
		"filesystem read/write/edit/list/grep/glob/stat/remove with sensitive-path guardrails",
		fsExports,
	); err != nil {
		return fmt.Errorf("register fs module: %w", err)
	}
	if err := reg.RegisterNativeWithDescription(
		"exec",
		"direct subprocess execution (exec.run) with secret scrubbing and output bounds",
		execExports,
	); err != nil {
		return fmt.Errorf("register exec module: %w", err)
	}
	if err := reg.RegisterNativeWithDescription(
		"coding",
		"coding workspace facade ({ fs, exec, cd, pwd, glob, workdir })",
		map[string]any{
			"fs":       fsExports,
			"exec":     execExports,
			"cd":       ws.cdFunc(),
			"pwd":      ws.pwdFunc(),
			"glob":     ws.asyncFS("glob", fsGlobUsage, ws.fsGlob),
			"_process": ws.processHostExports(),
			"workdir":  ".",
		},
	); err != nil {
		return fmt.Errorf("register coding module: %w", err)
	}
	if err := registerCodingPackage(reg, "$", dollarModuleSource, dollarHelp()); err != nil {
		return fmt.Errorf("register $ module: %w", err)
	}
	if err := registerCodingPackage(reg, "process", processModuleSource, nil); err != nil {
		return fmt.Errorf("register process module: %w", err)
	}
	return nil
}

// Bare require probes package.json and sibling files before index.js. Keep
// bootstrap entirely in memory even when a local module mount is unavailable.
// Export the existing index aliases without importing local subpaths.
func registerCodingPackage(reg *mode.StaticRegistry, name, source string, help *mode.PackageHelp) error {
	if err := reg.RegisterPackage(name, map[string]string{
		"package.json": `{"exports":{".":"./index.js","./index":"./index.js","./index.js":"./index.js"}}`,
	}); err != nil {
		return err
	}
	return reg.RegisterSourceWithHelp("/node_modules/"+name+"/index.js", []byte(source), help)
}

type workspace struct {
	guard         *PathGuard
	readDirs      singleflight.Group
	state         *WindowState
	externalState bool
	childEnv      func([]string) []string
	secrets       *SecretScrubber
	onExecOutput  func(stream, chunk string)
}

func newWorkspace(opts ApplyOptions) (*workspace, error) {
	guard, err := NewPathGuard(opts.EffectiveWorkDirs(), opts.ConfineWorkDir, opts.PathGuard)
	if err != nil {
		return nil, err
	}

	childEnv := opts.ChildEnv
	if childEnv == nil {
		childEnv = defaultNestedChildEnv
	}

	secrets := NewSecretScrubberFromEnv(os.Environ(), opts.SecretValues...)
	state := opts.WindowState
	if state == nil {
		state = newWindowState(guard, secrets, opts)
	} else if state.secrets != nil {
		// Merge any workspace-supplied SecretValues into the reused WindowState's scrubber
		// and share it so fs.* and exec.run redact all window-level secrets consistently.
		for _, v := range opts.SecretValues {
			state.secrets.AddValue(v)
		}
		secrets = state.secrets
	}

	return &workspace{
		guard:         guard,
		state:         state,
		externalState: opts.WindowState != nil,
		childEnv:      childEnv,
		secrets:       secrets,
		onExecOutput:  opts.OnExecOutput,
	}, nil
}

func (w *workspace) activeState(ctx context.Context) *WindowState {
	if ctx != nil {
		if b, ok := ctx.Value(windowStateCtxKey{}).(*windowBinding); ok {
			return b.resolve(w.state, w.externalState)
		}
	}
	if ws := WindowStateFromContext(ctx); ws != nil {
		return ws
	}
	return w.state
}

func (w *workspace) activeSecrets(ctx context.Context) *SecretScrubber {
	if st := w.activeState(ctx); st != nil && st.secrets != nil {
		return st.secrets
	}
	return w.secrets
}

func (w *workspace) withActiveCWD(ctx context.Context) context.Context {
	if ctx != nil {
		if _, captured := ctx.Value(cwdContextKey{}).(string); captured {
			return ctx
		}
	}
	return WithCWD(ctx, w.activeState(ctx).CWD())
}

// readCWD shares only overlapping resolutions of the same captured cwd on
// this workspace. No entry survives completion. Target paths, contents,
// guard decisions and all mutating operations are deliberately independent.
func (w *workspace) readCWD(ctx context.Context) string {
	dir := CWDFromContext(ctx)
	cwd, _, _ := w.readDirs.Do(dir, func() (any, error) {
		return w.guard.effectiveCWD(dir), nil
	})
	return cwd.(string)
}

func (w *workspace) codingCD(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: cd(dir) requires a directory path", mode.ErrInvalidArgument)
	}
	dir, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: cd(dir) path must be a string", mode.ErrInvalidArgument)
	}
	return w.activeState(ctx).CD(ctx, dir)
}

func (w *workspace) codingPWD(ctx context.Context, _ []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return filepath.ToSlash(w.activeState(ctx).EffectiveCWD(ctx)), nil
}

func (w *workspace) fsModule() map[string]any {
	exports := w.readOnlyFSModule()
	exports["write"] = w.asyncFS("fs.write", fsWriteUsage, w.fsWrite)
	exports["edit"] = w.asyncFS("fs.edit", fsEditUsage, w.fsEdit)
	exports["remove"] = w.asyncFS("fs.remove", fsRemoveUsage, w.fsRemove)
	return exports
}

func (w *workspace) fsWrite(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 2 {
		return nil, fmt.Errorf("%w: fs.write(path, content) requires path and content", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.write path must be a non-empty string", mode.ErrInvalidArgument)
	}
	content, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.write content must be a string", mode.ErrInvalidArgument)
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
		return nil, err
	}

	parentDir := filepath.Dir(absPath)
	if w.guard.Confined() {
		if _, ok := w.guard.matchRoot(parentDir); !ok {
			return nil, fmt.Errorf("path %q escapes workspace", rawPath)
		}
	}
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return nil, fmt.Errorf("create parent directories for %q failed", displayPath)
	}

	// Re-verify parent symlinks after MkdirAll and ensure target is not protected or a directory.
	absPath, displayPath, hops, err = w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
		return nil, err
	}
	perm := fs.FileMode(0o644)
	if info, statErr := os.Stat(absPath); statErr == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("cannot overwrite directory %q with a file", displayPath)
		}
		perm = info.Mode().Perm()
	}

	data := []byte(content)
	if err := os.WriteFile(absPath, data, perm); err != nil {
		return nil, fmt.Errorf("write %q failed", displayPath)
	}

	return map[string]any{
		"path":  displayPath,
		"bytes": int64(len(data)),
	}, nil
}

func (w *workspace) fsEdit(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 3 {
		return nil, fmt.Errorf("%w: fs.edit(path, target, replacement, opts?) requires path, target, and replacement", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.edit path must be a non-empty string", mode.ErrInvalidArgument)
	}
	target, ok := args[1].(string)
	if !ok || target == "" {
		return nil, fmt.Errorf("%w: fs.edit target must be a non-empty string", mode.ErrInvalidArgument)
	}
	replacement, ok := args[2].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.edit replacement must be a string", mode.ErrInvalidArgument)
	}

	replaceAll := false
	if len(args) >= 4 && args[3] != nil {
		opts, ok := args[3].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.edit opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["replaceAll"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: replaceAll must be a boolean", mode.ErrInvalidArgument)
			}
			replaceAll = b
		}
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(PathOpEdit, rawPath, absPath, displayPath, hops); err != nil {
		return nil, err
	}

	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file not found: %q", displayPath)
		}
		return nil, fmt.Errorf("cannot stat %q", displayPath)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("cannot edit directory %q", displayPath)
	}
	if info.Size() > maxEditFileBytes {
		return nil, fmt.Errorf("file %q exceeds maximum editable size (%d bytes)", displayPath, maxEditFileBytes)
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read %q failed", displayPath)
	}
	src := string(raw)
	count := strings.Count(src, target)
	if count == 0 {
		return nil, fmt.Errorf("target text not found in %q", displayPath)
	}
	if count > 1 && !replaceAll {
		return nil, fmt.Errorf("target text matched %d times in %q; provide more surrounding context or pass { replaceAll: true }", count, displayPath)
	}

	var updated string
	var replacements int
	if replaceAll {
		updated = strings.ReplaceAll(src, target, replacement)
		replacements = count
	} else {
		updated = strings.Replace(src, target, replacement, 1)
		replacements = 1
	}

	if err := os.WriteFile(absPath, []byte(updated), info.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("write edited %q failed", displayPath)
	}

	return map[string]any{
		"path":         displayPath,
		"replacements": int64(replacements),
	}, nil
}

func (w *workspace) fsList(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	rawDir := "."
	if len(args) >= 1 && args[0] != nil {
		s, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("%w: fs.list dir must be a string", mode.ErrInvalidArgument)
		}
		if strings.TrimSpace(s) != "" {
			rawDir = s
		}
	}

	recursive := false
	includeHidden := false
	var opts map[string]any

	if len(args) >= 2 && args[1] != nil {
		var ok bool
		opts, ok = args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.list opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["recursive"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: recursive must be a boolean", mode.ErrInvalidArgument)
			}
			recursive = b
		}
		if v, exists := opts["includeHidden"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: includeHidden must be a boolean", mode.ErrInvalidArgument)
			}
			includeHidden = b
		}
	}
	page, err := newEntryPage(opts)
	if err != nil {
		return nil, err
	}

	activeCWD := w.readCWD(ctx)
	absDir, displayDir, hops, err := w.guard.resolvePathFrom(activeCWD, rawDir, true)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(PathOpList, rawDir, absDir, displayDir, hops); err != nil {
		return nil, err
	}

	info, err := os.Stat(absDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("directory not found: %q", displayDir)
		}
		return nil, fmt.Errorf("cannot list %q", displayDir)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("path %q is not a directory", displayDir)
	}

	// WalkDir visits siblings in filename order. Prune after emitting a
	// directory in shallow mode, including when it precedes the requested page.
	err = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if path == absDir {
				return fmt.Errorf("read directory %q failed", displayDir)
			}
			page.unknown = "ioError"
			return nil
		}
		if path == absDir {
			return nil
		}
		if !page.canProbe() {
			return filepath.SkipAll
		}
		if shouldSkipDefaultDir(d.Name(), d.IsDir(), includeHidden) || !page.allowed(w, path, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			page.unknown = "ioError"
		} else if page.take() {
			page.items = append(page.items, map[string]any{
				"name": d.Name(), "path": w.guard.displayPath(path, activeCWD),
				"isDir": d.IsDir(), "size": fi.Size(),
			})
		}
		if page.more {
			return filepath.SkipAll
		}
		if d.IsDir() && !recursive {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return page.result("fs.list"), nil
}

func (w *workspace) fsStat(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.stat(path) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.stat path must be a string", mode.ErrInvalidArgument)
	}

	absPath, _, _, err := w.guard.resolvePathFrom(w.readCWD(ctx), rawPath, true)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var info fs.FileInfo
	if err == nil {
		info, err = os.Stat(absPath)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]any{
				"exists": false,
				"isDir":  false,
				"size":   int64(0),
			}, nil
		}
		return nil, fmt.Errorf("stat %q failed", rawPath)
	}
	return map[string]any{
		"exists": true,
		"isDir":  info.IsDir(),
		"size":   info.Size(),
	}, nil
}

func (w *workspace) fsRemove(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.remove(path) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.remove path must be a non-empty string", mode.ErrInvalidArgument)
	}

	targetPath, displayPath, hops, err := w.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(PathOpRemove, rawPath, targetPath, displayPath, hops); err != nil {
		return nil, err
	}

	var linfo fs.FileInfo
	if err == nil {
		linfo, err = os.Lstat(targetPath)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]any{
				"path":    displayPath,
				"removed": false,
			}, nil
		}
		return nil, fmt.Errorf("remove %q failed", displayPath)
	}

	// For symlinks and irregular reparse points (such as Windows junctions),
	// verify confinement and unlink only the link itself rather than deleting its target.
	if linfo.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		if err := w.guard.checkUnlinkTarget(targetPath, rawPath); err != nil {
			return nil, err
		}
		if err := os.Remove(targetPath); err != nil {
			return nil, fmt.Errorf("remove %q failed", displayPath)
		}
		return map[string]any{
			"path":    displayPath,
			"removed": true,
		}, nil
	}

	// Before recursively deleting a directory tree, verify no descendant triggers
	// a sensitive-path or write-protection guardrail (without following symlinks).
	if linfo.IsDir() {
		if err := w.guard.CheckRemoveTree(ctx, targetPath); err != nil {
			return nil, err
		}
	}

	if err := os.RemoveAll(targetPath); err != nil {
		return nil, fmt.Errorf("remove %q failed", displayPath)
	}
	return map[string]any{
		"path":    displayPath,
		"removed": true,
	}, nil
}

func shouldSkipDefaultDir(name string, isDir, includeHidden bool) bool {
	if isDir && (strings.EqualFold(name, ".git") || strings.EqualFold(name, "node_modules")) {
		return true
	}
	if !includeHidden && strings.HasPrefix(name, ".") {
		return true
	}
	return false
}

func toPositiveInt(v any, field string) (int, error) {
	n, err := toPositiveInt64(v, field)
	if err != nil {
		return 0, err
	}
	if int64(int(n)) != n {
		return 0, fmt.Errorf("%w: %s exceeds the platform integer range", mode.ErrInvalidArgument, field)
	}
	return int(n), nil
}

// Keep capped options wide until their hard limits have been applied,
// including when the host's int is only 32 bits.
func toPositiveInt64(v any, field string) (int64, error) {
	switch n := v.(type) {
	case int64:
		if n <= 0 {
			return 0, fmt.Errorf("%w: %s must be > 0 (got %d)", mode.ErrInvalidArgument, field, n)
		}
		return n, nil
	case float64:
		if n <= 0 || n != float64(int64(n)) {
			return 0, fmt.Errorf("%w: %s must be a positive integer", mode.ErrInvalidArgument, field)
		}
		return int64(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a positive integer", mode.ErrInvalidArgument, field)
	}
}

func toNonNegativeInt(v any, field string) (int, error) {
	n, err := toNonNegativeInt64(v, field)
	if err != nil {
		return 0, err
	}
	if int64(int(n)) != n {
		return 0, fmt.Errorf("%w: %s exceeds the platform integer range", mode.ErrInvalidArgument, field)
	}
	return int(n), nil
}

func toNonNegativeInt64(v any, field string) (int64, error) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, fmt.Errorf("%w: %s must be >= 0 (got %d)", mode.ErrInvalidArgument, field, n)
		}
		return n, nil
	case float64:
		if n < 0 || n != float64(int64(n)) {
			return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
		}
		return int64(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
	}
}

func truncateUTF8Bytes[T ~[]byte | ~string](data T, maxBytes int) T {
	if maxBytes <= 0 {
		var zero T
		return zero
	}
	if len(data) > maxBytes {
		data = data[:maxBytes]
	}
	// Inspect at most the last 4 bytes to trim an incomplete trailing UTF-8 rune in O(1).
	n := len(data)
	start := max(0, n-utf8.UTFMax)
	for i := n - 1; i >= start; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune([]byte(data[i:])) {
				return data[:i]
			}
			break
		}
	}
	return data
}

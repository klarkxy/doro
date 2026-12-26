package preset

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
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

	defaultExecMaxOutput = 4 * 1024 * 1024  // 4 MiB per stream
	hardExecMaxOutput    = 32 * 1024 * 1024 // 32 MiB per stream
	execProcessWaitDelay = 2 * time.Second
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
	sb.WriteString("  - await fs.write(path, content) -> { path, bytes }\n")
	sb.WriteString("  - await fs.edit(path, target, replacement, { replaceAll? }?) -> { path, replacements }\n")
	sb.WriteString("  - await fs.remove(path) -> { path, removed }\n")
	sb.WriteString("- require(\"exec\") & require(\"$\"):\n")
	sb.WriteString("  - await exec.run(cmd, args?, { cwd?, timeoutMs?, maxOutputBytes?, stdin?, quiet? }?) -> { exitCode, stdout, stderr, stdoutTruncated, stderrTruncated, timedOut, durationMs }\n")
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
			"cd":       mode.NewSyncFunc("cd", ws.codingCD),
			"pwd":      mode.NewSyncFunc("pwd", ws.codingPWD),
			"glob":     mode.NewFunc("glob", ws.fsGlob),
			"_process": ws.processHostExports(),
			"workdir":  ".",
		},
	); err != nil {
		return fmt.Errorf("register coding module: %w", err)
	}
	if err := registerDollarModuleSource(reg); err != nil {
		return fmt.Errorf("register $ module: %w", err)
	}
	if err := registerProcessModuleSource(reg); err != nil {
		return fmt.Errorf("register process module: %w", err)
	}
	return nil
}

type workspace struct {
	guard        *PathGuard
	state        *WindowState
	childEnv     func([]string) []string
	secrets      *SecretScrubber
	onExecOutput func(stream, chunk string)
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
		guard:        guard,
		state:        state,
		childEnv:     childEnv,
		secrets:      secrets,
		onExecOutput: opts.OnExecOutput,
	}, nil
}

func (w *workspace) activeState(ctx context.Context) *WindowState {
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
	if CWDFromContext(ctx) != "" {
		return ctx
	}
	return WithCWD(ctx, w.activeState(ctx).CWD())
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
	return map[string]any{
		"read":   mode.NewFunc("fs.read", w.fsRead),
		"write":  mode.NewFunc("fs.write", w.fsWrite),
		"edit":   mode.NewFunc("fs.edit", w.fsEdit),
		"list":   mode.NewFunc("fs.list", w.fsList),
		"grep":   mode.NewFunc("fs.grep", w.fsGrep),
		"glob":   mode.NewFunc("fs.glob", w.fsGlob),
		"stat":   mode.NewFunc("fs.stat", w.fsStat),
		"remove": mode.NewFunc("fs.remove", w.fsRemove),
	}
}

func (w *workspace) execModule() map[string]any {
	return map[string]any{
		"run": mode.NewFunc("exec.run", w.execRun),
	}
}

func (w *workspace) fsRead(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.read(path, opts?) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.read path must be a non-empty string", mode.ErrInvalidArgument)
	}

	var startLine, endLine int
	maxBytes := defaultReadMaxBytes
	numbered := false

	if len(args) >= 2 && args[1] != nil {
		opts, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.read opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["startLine"]; exists && v != nil {
			n, err := toPositiveInt(v, "startLine")
			if err != nil {
				return nil, err
			}
			startLine = n
		}
		if v, exists := opts["endLine"]; exists && v != nil {
			n, err := toPositiveInt(v, "endLine")
			if err != nil {
				return nil, err
			}
			endLine = n
		}
		if startLine > 0 && endLine > 0 && endLine < startLine {
			return nil, fmt.Errorf("%w: endLine (%d) must be >= startLine (%d)", mode.ErrInvalidArgument, endLine, startLine)
		}
		if v, exists := opts["maxBytes"]; exists && v != nil {
			n, err := toPositiveInt(v, "maxBytes")
			if err != nil {
				return nil, err
			}
			maxBytes = min(n, hardReadMaxBytes)
		}
		if v, exists := opts["numbered"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: numbered must be a boolean", mode.ErrInvalidArgument)
			}
			numbered = b
		}
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(PathOpRead, rawPath, absPath, displayPath, hops); err != nil {
		return nil, err
	}

	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file not found: %q", displayPath)
		}
		return nil, fmt.Errorf("cannot read %q", displayPath)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("cannot read directory %q as a file", displayPath)
	}

	f, err := os.Open(absPath)
	if err != nil {
		return nil, fmt.Errorf("open %q failed", displayPath)
	}
	defer f.Close()

	secrets := w.activeSecrets(ctx)
	if startLine > 0 || endLine > 0 || numbered {
		if startLine == 0 {
			startLine = 1
		}
		content, truncated, err := readLineRange(ctx, f, startLine, endLine, maxBytes, numbered, secrets)
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", displayPath, err)
		}
		return map[string]any{
			"path":      displayPath,
			"content":   content,
			"bytes":     int64(len(content)),
			"truncated": truncated,
		}, nil
	}

	// Read iteratively with lookahead so multiple redacted secrets shortening the
	// buffer can never pull an incomplete second secret prefix across maxBytes.
	content, truncated, err := readRedactedBounded(ctx, f, maxBytes, secrets)
	if err != nil {
		return nil, fmt.Errorf("read %q failed", displayPath)
	}

	return map[string]any{
		"path":      displayPath,
		"content":   content,
		"bytes":     int64(len(content)),
		"truncated": truncated,
	}, nil
}

func readRedactedBounded(ctx context.Context, r io.Reader, maxBytes int, secrets *SecretScrubber) (string, bool, error) {
	lookahead := secrets.MaxSecretLen()
	if lookahead == 0 {
		target := maxBytes + 1
		if target < 1 {
			target = 1
		}
		var out []byte
		chunk := make([]byte, min(64*1024, max(4096, target)))
		hitEOF := false
		for len(out) < target {
			if err := ctx.Err(); err != nil {
				return "", false, err
			}
			want := min(len(chunk), target-len(out))
			n, err := r.Read(chunk[:want])
			if n > 0 {
				out = append(out, chunk[:n]...)
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					hitEOF = true
					break
				}
				return "", false, err
			}
		}
		truncated := !hitEOF
		if len(out) > maxBytes {
			out = truncateUTF8Bytes(out, maxBytes)
			truncated = true
		}
		return string(out), truncated, nil
	}

	rawCap := min(int64(hardReadMaxBytes)+int64(lookahead)+1, int64(maxBytes)*4+int64(lookahead)+4096)
	if rawCap < int64(maxBytes)+int64(lookahead)+1 {
		rawCap = int64(maxBytes) + int64(lookahead) + 1
	}

	chunkSize := min(int64(max(64*1024, lookahead*2)), rawCap)
	chunk := make([]byte, chunkSize)
	var out []byte
	var pending []byte
	var totalRawRead int64
	hitEOF := false
	hitCap := false

	for {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if len(out) > maxBytes {
			break
		}
		if totalRawRead >= rawCap {
			hitCap = true
			break
		}
		want := int(min(int64(len(chunk)), rawCap-totalRawRead))
		n, err := r.Read(chunk[:want])
		if n > 0 {
			totalRawRead += int64(n)
			pending = append(pending, chunk[:n]...)
			var consumed int
			out, consumed = secrets.appendRedactedWindowPrefix(out, pending, lookahead)
			if consumed > 0 {
				remaining := copy(pending, pending[consumed:])
				pending = pending[:remaining]
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				hitEOF = true
				break
			}
			return "", false, err
		}
	}

	if len(out) <= maxBytes && len(pending) > 0 {
		tail := secrets.Redact(string(pending))
		if hitCap && !hitEOF {
			tail = secrets.RedactTrailingPrefix(tail)
		}
		out = append(out, tail...)
	}
	truncated := !hitEOF
	if len(out) > maxBytes {
		out = truncateUTF8Bytes(out, maxBytes)
		truncated = true
	}
	return string(out), truncated, nil
}

func readLineRange(ctx context.Context, r io.Reader, startLine, endLine, maxBytes int, numbered bool, secrets *SecretScrubber) (string, bool, error) {
	if secrets != nil && secrets.HasMultilineSecret() {
		return readLineRangeMultilineSecrets(ctx, r, startLine, endLine, maxBytes, numbered, secrets)
	}
	limited := io.LimitReader(r, maxLineScanFileBytes+1)
	br := bufio.NewReader(limited)

	var out bytes.Buffer
	lineNum := 0
	truncated := false
	totalRead := 0

	for {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			totalRead += len(line)
			if totalRead > maxLineScanFileBytes {
				truncated = true
				break
			}
			lineNum++
			if endLine > 0 && lineNum > endLine {
				break
			}
			if lineNum >= startLine {
				// Redact each line BEFORE adding line-number prefix or truncating to
				// maxBytes so a secret at the truncation boundary never leaks a partial prefix.
				if secrets != nil {
					line = secrets.Redact(line)
				}
				if numbered {
					line = strconv.Itoa(lineNum) + ": " + line
				}
				if out.Len()+len(line) > maxBytes {
					remaining := maxBytes - out.Len()
					if remaining > 0 {
						out.Write(truncateUTF8Bytes([]byte(line), remaining))
					}
					truncated = true
					break
				}
				out.WriteString(line)
				if endLine > 0 && lineNum == endLine {
					break
				}
				if out.Len() == maxBytes {
					if err != nil {
						if errors.Is(err, io.EOF) {
							break
						}
						return "", false, err
					}
					// Check whether another byte remains within the requested range without
					// reading an arbitrarily large subsequent line into memory.
					if _, peekErr := br.Peek(1); peekErr == nil {
						truncated = true
					} else if !errors.Is(peekErr, io.EOF) {
						return "", false, peekErr
					}
					break
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", false, err
		}
	}

	return out.String(), truncated, nil
}

// readLineRangeMultilineSecrets streams chunks through a secret-lookahead window
// so registered secrets containing newlines are redacted across line boundaries
// (preserving newline count so physical line numbers stay aligned) BEFORE lines
// are split, numbered, or truncated to maxBytes.
func readLineRangeMultilineSecrets(ctx context.Context, r io.Reader, startLine, endLine, maxBytes int, numbered bool, secrets *SecretScrubber) (string, bool, error) {
	lookahead := secrets.MaxSecretLen()
	chunkSize := max(64*1024, lookahead*2)
	chunk := make([]byte, chunkSize)

	var out bytes.Buffer
	var pending []byte
	redactedPos := 0 // bytes in pending[:redactedPos] have already been redacted (except tail overlap)
	lineNum := 0
	totalRead := 0
	hitEOF := false
	hitScanCap := false

	emitLine := func(line string, hasMoreAfter bool) (done bool, truncated bool) {
		lineNum++
		if endLine > 0 && lineNum > endLine {
			return true, false
		}
		if lineNum < startLine {
			return false, false
		}
		if numbered {
			line = strconv.Itoa(lineNum) + ": " + line
		}
		if out.Len()+len(line) > maxBytes {
			remaining := maxBytes - out.Len()
			if remaining > 0 {
				out.Write(truncateUTF8Bytes([]byte(line), remaining))
			}
			return true, true
		}
		out.WriteString(line)
		if endLine > 0 && lineNum == endLine {
			return true, false
		}
		if out.Len() == maxBytes {
			return true, hasMoreAfter
		}
		return false, false
	}

	for {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if !hitEOF && !hitScanCap {
			want := min(len(chunk), maxLineScanFileBytes+1-totalRead)
			if want <= 0 {
				hitScanCap = true
			} else {
				n, err := r.Read(chunk[:want])
				if n > 0 {
					if totalRead+n > maxLineScanFileBytes {
						keep := maxLineScanFileBytes - totalRead
						if keep > 0 {
							pending = append(pending, chunk[:keep]...)
						}
						totalRead = maxLineScanFileBytes + 1
						hitScanCap = true
					} else {
						pending = append(pending, chunk[:n]...)
						totalRead += n
					}
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						hitEOF = true
					} else {
						return "", false, err
					}
				}
			}
		}

		// Redact only the newly arrived tail plus lookahead overlap in O(chunk) time
		// rather than rescanning the entire pending buffer on every read.
		winStart := max(0, redactedPos-lookahead)
		for winStart > 0 && !utf8.RuneStart(pending[winStart]) {
			winStart--
		}
		tail := secrets.RedactPreservingLines(string(pending[winStart:]))
		if hitScanCap && !hitEOF {
			tail = secrets.RedactTrailingPrefix(tail)
		}
		pending = append(pending[:winStart], tail...)
		redactedPos = len(pending)

		safeEnd := len(pending)
		if !hitEOF && !hitScanCap {
			safeEnd = len(pending) - lookahead
			if safeEnd < 0 {
				safeEnd = 0
			}
			for safeEnd > 0 && !utf8.RuneStart(pending[safeEnd]) {
				safeEnd--
			}
		}

		// Peel complete lines strictly within pending[:safeEnd].
		consumed := 0
		for consumed < safeEnd {
			nl := bytes.IndexByte(pending[consumed:safeEnd], '\n')
			if nl < 0 {
				break
			}
			line := string(pending[consumed : consumed+nl+1])
			consumed += nl + 1

			hasMore := len(pending)-consumed > 0 || !hitEOF
			if done, trunc := emitLine(line, hasMore); done {
				return out.String(), trunc, nil
			}
		}
		if consumed > 0 {
			remaining := copy(pending, pending[consumed:])
			pending = pending[:remaining]
			redactedPos = max(0, redactedPos-consumed)
			safeEnd -= consumed
		}

		// Handle very long single lines without '\n' in bounded O(1) memory:
		// - If we are still before startLine, discard already-redacted prefix bytes
		//   (preserving lookahead) so pending never grows unboundedly.
		// - If we are at/after startLine and have enough safe bytes to fill the
		//   remaining maxBytes budget, emit immediately and stop.
		if !hitEOF && !hitScanCap && safeEnd > 0 {
			if lineNum+1 < startLine {
				remaining := copy(pending, pending[safeEnd:])
				pending = pending[:remaining]
				redactedPos = max(0, redactedPos-safeEnd)
			} else if safeEnd > maxBytes-out.Len() {
				line := string(pending[:safeEnd])
				if numbered {
					line = strconv.Itoa(lineNum+1) + ": " + line
				}
				remBudget := maxBytes - out.Len()
				if remBudget > 0 {
					out.Write(truncateUTF8Bytes([]byte(line), remBudget))
				}
				return out.String(), true, nil
			}
		}

		if hitEOF || hitScanCap {
			if len(pending) > 0 {
				if done, trunc := emitLine(string(pending), hitScanCap && !hitEOF); done {
					return out.String(), trunc, nil
				}
			}
			return out.String(), hitScanCap && !hitEOF, nil
		}
	}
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
	maxEntries := defaultListMaxEntries

	if len(args) >= 2 && args[1] != nil {
		opts, ok := args[1].(map[string]any)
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
		if v, exists := opts["maxEntries"]; exists && v != nil {
			n, err := toPositiveInt(v, "maxEntries")
			if err != nil {
				return nil, err
			}
			maxEntries = min(n, hardListMaxEntries)
		}
	}

	absDir, displayDir, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawDir, true)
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

	entries := make([]any, 0)
	if !recursive {
		dirEntries, err := os.ReadDir(absDir)
		if err != nil {
			return nil, fmt.Errorf("read directory %q failed", displayDir)
		}
		for _, de := range dirEntries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			name := de.Name()
			if shouldSkipDefaultDir(name, de.IsDir(), includeHidden) {
				continue
			}
			full := filepath.Join(absDir, name)
			if !w.guard.EntryAllowed(full, de) {
				continue
			}
			if w.guard.IsSensitiveForTraversal(full) {
				continue
			}
			if de.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
				if resolved, evalErr := filepath.EvalSymlinks(full); evalErr == nil && w.guard.IsSensitiveForTraversal(resolved) {
					continue
				}
			}
			fi, err := de.Info()
			if err != nil {
				continue
			}
			entries = append(entries, map[string]any{
				"name":  name,
				"path":  w.guard.displayPath(full, w.guard.EffectiveCWD(ctx)),
				"isDir": de.IsDir(),
				"size":  fi.Size(),
			})
			if len(entries) >= maxEntries {
				break
			}
		}
		return entries, nil
	}

	stopWalk := errors.New("max entries reached")
	walkErr := filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return nil
		}
		if path == absDir {
			return nil
		}
		name := d.Name()
		if shouldSkipDefaultDir(name, d.IsDir(), includeHidden) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !w.guard.EntryAllowed(path, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if w.guard.IsSensitiveForTraversal(path) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && d.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
			if resolved, evalErr := filepath.EvalSymlinks(path); evalErr == nil && w.guard.IsSensitiveForTraversal(resolved) {
				return nil
			}
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		entries = append(entries, map[string]any{
			"name":  name,
			"path":  w.guard.displayPath(path, w.guard.EffectiveCWD(ctx)),
			"isDir": d.IsDir(),
			"size":  fi.Size(),
		})
		if len(entries) >= maxEntries {
			return stopWalk
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, stopWalk) {
		return nil, walkErr
	}
	return entries, nil
}

func (w *workspace) fsGrep(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.grep(pattern, opts?) requires pattern", mode.ErrInvalidArgument)
	}
	pattern, ok := args[0].(string)
	if !ok || pattern == "" {
		return nil, fmt.Errorf("%w: fs.grep pattern must be a non-empty string", mode.ErrInvalidArgument)
	}

	searchPath := "."
	useRegex := false
	caseInsensitive := false
	maxMatches := defaultGrepMaxMatches
	grepMode := "content"
	contextLines := 0
	offset := 0
	noIgnore := false
	rawGlob := ""

	if len(args) >= 2 && args[1] != nil {
		opts, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.grep opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["path"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: grep path must be a string", mode.ErrInvalidArgument)
			}
			if strings.TrimSpace(s) != "" {
				searchPath = s
			}
		}
		if v, exists := opts["regex"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: regex must be a boolean", mode.ErrInvalidArgument)
			}
			useRegex = b
		}
		if v, exists := opts["caseInsensitive"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: caseInsensitive must be a boolean", mode.ErrInvalidArgument)
			}
			caseInsensitive = b
		}
		if v, exists := opts["maxMatches"]; exists && v != nil {
			n, err := toPositiveInt(v, "maxMatches")
			if err != nil {
				return nil, err
			}
			maxMatches = min(n, hardGrepMaxMatches)
		}
		if v, exists := opts["glob"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: glob must be a string", mode.ErrInvalidArgument)
			}
			if strings.ContainsRune(s, '\x00') {
				return nil, fmt.Errorf("%w: grep glob pattern contains NUL byte", ErrPathGuardDenied)
			}
			rawGlob = s
		}
		if v, exists := opts["context"]; exists && v != nil {
			n, err := toNonNegativeInt(v, "context")
			if err != nil {
				return nil, err
			}
			if n > maxGrepContext {
				return nil, fmt.Errorf("%w: context must be between 0 and %d (got %d)", mode.ErrInvalidArgument, maxGrepContext, n)
			}
			contextLines = n
		}
		if v, exists := opts["mode"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: grep mode must be a string", mode.ErrInvalidArgument)
			}
			switch s {
			case "content", "files", "count":
				grepMode = s
			default:
				return nil, fmt.Errorf("%w: grep mode must be one of \"content\", \"files\", \"count\" (got %q)", mode.ErrInvalidArgument, s)
			}
		}
		if v, exists := opts["offset"]; exists && v != nil {
			n, err := toNonNegativeInt(v, "offset")
			if err != nil {
				return nil, err
			}
			offset = n
		}
		if v, exists := opts["noIgnore"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: noIgnore must be a boolean", mode.ErrInvalidArgument)
			}
			noIgnore = b
		}
	}

	var matcher func(string) bool
	if useRegex {
		expr := pattern
		if caseInsensitive {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid grep regex: %v", mode.ErrInvalidArgument, err)
		}
		matcher = re.MatchString
	} else if caseInsensitive {
		lowerPat := strings.ToLower(pattern)
		matcher = func(line string) bool {
			return strings.Contains(strings.ToLower(line), lowerPat)
		}
	} else {
		matcher = func(line string) bool {
			return strings.Contains(line, pattern)
		}
	}

	globFilter, err := compileGrepGlob(rawGlob)
	if err != nil {
		return nil, err
	}

	absTarget, displayTarget, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, searchPath, true)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(PathOpGrep, searchPath, absTarget, displayTarget, hops); err != nil {
		return nil, err
	}

	info, err := os.Stat(absTarget)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("path not found: %q", displayTarget)
		}
		return nil, fmt.Errorf("cannot search %q", displayTarget)
	}

	secrets := w.activeSecrets(ctx)
	hasMultilineSecret := secrets != nil && secrets.HasMultilineSecret()
	activeCWD := w.guard.EffectiveCWD(ctx)
	matches := make([]any, 0)
	seenItems := 0
	scannedFiles := 0
	emittedContextLines := 0
	emittedBytes := 0
	truncated := false
	truncatedReason := ""

	// emitItem applies deterministic offset/maxMatches pagination with lookahead-by-1
	// so truncated is true if and only if at least one more result exists past the page.
	emitItem := func(item any, byteCost int) error {
		seenItems++
		if seenItems <= offset {
			return nil
		}
		if len(matches) >= maxMatches {
			truncated = true
			truncatedReason = "maxMatches"
			return errGrepLimitReached
		}
		if len(matches) > 0 && emittedBytes+byteCost > grepMaxOutputBytes {
			truncated = true
			truncatedReason = "maxOutput"
			return errGrepLimitReached
		}
		emittedBytes += byteCost
		matches = append(matches, item)
		return nil
	}

	formatLine := func(line string) string {
		text := secrets.Redact(line)
		if len(text) > maxGrepLineChars {
			text = string(truncateUTF8Bytes([]byte(text), maxGrepLineChars)) + "..."
		}
		return text
	}

	scanFile := func(filePath, displayPath string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fi, err := os.Stat(filePath)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxGrepFileBytes {
			return nil
		}
		if scannedFiles >= grepMaxScannedFiles {
			truncated = true
			truncatedReason = "maxFiles"
			return errGrepLimitReached
		}
		scannedFiles++

		f, err := os.Open(filePath)
		if err != nil {
			return nil
		}
		defer f.Close()

		data, err := io.ReadAll(io.LimitReader(f, maxGrepFileBytes))
		if err != nil {
			return nil
		}
		// Skip binary files containing NUL bytes in their header.
		probeLen := min(len(data), 8192)
		if bytes.IndexByte(data[:probeLen], 0) >= 0 {
			return nil
		}
		if hasMultilineSecret {
			data = []byte(secrets.RedactPreservingLines(string(data)))
		}

		switch grepMode {
		case "files":
			rem := data
			for len(rem) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				line, next := nextGrepLine(rem)
				rem = next
				if matcher(line) {
					return emitItem(displayPath, len(displayPath)+16)
				}
			}
			return nil

		case "count":
			var count int64
			rem := data
			for len(rem) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				line, next := nextGrepLine(rem)
				rem = next
				if matcher(line) {
					count++
				}
			}
			if count > 0 {
				return emitItem(map[string]any{
					"path":  displayPath,
					"count": count,
				}, len(displayPath)+32)
			}
			return nil

		default: // "content"
			if contextLines == 0 {
				lineNo := 0
				rem := data
				for len(rem) > 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
					line, next := nextGrepLine(rem)
					rem = next
					lineNo++
					if matcher(line) {
						text := formatLine(line)
						if err := emitItem(map[string]any{
							"path": displayPath,
							"line": int64(lineNo),
							"text": text,
						}, len(displayPath)+len(text)+48); err != nil {
							return err
						}
					}
				}
				return nil
			}

			// context > 0: stream lines in a single pass with O(contextLines) buffers,
			// merging overlapping/adjacent context ranges on the fly while bounding total
			// context lines and output bytes so large matching files never OOM or exceed
			// mode's cross-boundary InputLimits.
			type numberedRawLine struct {
				lineNo int
				raw    string
			}
			prevBuf := make([]numberedRawLine, 0, contextLines)
			gapBuf := make([]numberedRawLine, 0, contextLines)

			inHunk := false
			hunkEmitting := false
			hunkLineCount := 0
			trailingRemaining := 0
			hunkStartLine := 0
			hunkEndLine := 0
			var hunkMatchLines []any
			var hunkLines []any

			appendHunkLine := func(ln int, raw string, isMatch bool) bool {
				ft := formatLine(raw)
				cost := len(ft) + 48
				if emittedContextLines >= grepMaxContextLines || emittedBytes+cost > grepMaxOutputBytes {
					return false
				}
				emittedContextLines++
				emittedBytes += cost
				if hunkStartLine == 0 {
					hunkStartLine = ln
				}
				hunkEndLine = ln
				if isMatch {
					hunkMatchLines = append(hunkMatchLines, int64(ln))
				}
				hunkLines = append(hunkLines, map[string]any{
					"line":  int64(ln),
					"text":  ft,
					"match": isMatch,
				})
				return true
			}

			flushHunk := func() {
				if !inHunk {
					return
				}
				seenItems++
				if hunkEmitting && len(hunkMatchLines) > 0 {
					matches = append(matches, map[string]any{
						"path":       displayPath,
						"startLine":  int64(hunkStartLine),
						"endLine":    int64(hunkEndLine),
						"matchLines": hunkMatchLines,
						"lines":      hunkLines,
					})
				}
				inHunk = false
				hunkEmitting = false
				hunkLineCount = 0
				trailingRemaining = 0
				hunkStartLine = 0
				hunkEndLine = 0
				hunkMatchLines = nil
				hunkLines = nil
				gapBuf = gapBuf[:0]
			}

			hitOutputCap := func() error {
				if hunkEmitting && len(hunkMatchLines) > 0 {
					flushHunk()
				}
				truncated = true
				truncatedReason = "maxOutput"
				return errGrepLimitReached
			}

			openNewHunk := func(matchLineNo int, rawLine string, before []numberedRawLine) error {
				if seenItems >= offset && len(matches) >= maxMatches {
					truncated = true
					truncatedReason = "maxMatches"
					return errGrepLimitReached
				}
				inHunk = true
				hunkEmitting = seenItems >= offset
				hunkLineCount = len(before) + 1
				if hunkEmitting {
					emittedBytes += len(displayPath) + 64
					for _, pl := range before {
						if !appendHunkLine(pl.lineNo, pl.raw, false) {
							return hitOutputCap()
						}
					}
					if !appendHunkLine(matchLineNo, rawLine, true) {
						return hitOutputCap()
					}
				}
				trailingRemaining = contextLines
				return nil
			}

			lineNo := 0
			rem := data
			for len(rem) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				rawLine, next := nextGrepLine(rem)
				rem = next
				lineNo++

				if matcher(rawLine) {
					if !inHunk {
						if err := openNewHunk(lineNo, rawLine, prevBuf); err != nil {
							return err
						}
						prevBuf = prevBuf[:0]
					} else if hunkLineCount+len(gapBuf)+1 > grepMaxHunkLines {
						// Deterministically split oversized merged hunks into consecutive
						// paginated hunks (applied identically while skipping offset and
						// while emitting) so callers can page through every match cleanly.
						savedGap := slices.Clone(gapBuf)
						flushHunk()
						if err := openNewHunk(lineNo, rawLine, savedGap); err != nil {
							return err
						}
					} else {
						// Merging into an already-open hunk (overlapping or directly adjacent).
						hunkLineCount += len(gapBuf) + 1
						if hunkEmitting {
							// Verify the bridged gap lines plus this match line fit within both
							// line and byte budgets so we never append orphan trailing gap lines.
							if emittedContextLines+len(gapBuf)+1 > grepMaxContextLines {
								return hitOutputCap()
							}
							formattedGap := make([]string, len(gapBuf))
							neededBytes := 0
							for i, gl := range gapBuf {
								ft := formatLine(gl.raw)
								formattedGap[i] = ft
								neededBytes += len(ft) + 48
							}
							formattedMatch := formatLine(rawLine)
							neededBytes += len(formattedMatch) + 48
							if emittedBytes+neededBytes > grepMaxOutputBytes {
								return hitOutputCap()
							}
							for i, gl := range gapBuf {
								emittedContextLines++
								emittedBytes += len(formattedGap[i]) + 48
								hunkEndLine = gl.lineNo
								hunkLines = append(hunkLines, map[string]any{
									"line":  int64(gl.lineNo),
									"text":  formattedGap[i],
									"match": false,
								})
							}
							emittedContextLines++
							emittedBytes += len(formattedMatch) + 48
							hunkEndLine = lineNo
							hunkMatchLines = append(hunkMatchLines, int64(lineNo))
							hunkLines = append(hunkLines, map[string]any{
								"line":  int64(lineNo),
								"text":  formattedMatch,
								"match": true,
							})
						}
						gapBuf = gapBuf[:0]
						trailingRemaining = contextLines
					}
					continue
				}

				// Non-matching line.
				if inHunk {
					if trailingRemaining > 0 && hunkLineCount < grepMaxHunkLines {
						hunkLineCount++
						if hunkEmitting {
							if !appendHunkLine(lineNo, rawLine, false) {
								return hitOutputCap()
							}
						}
						trailingRemaining--
					} else if trailingRemaining > 0 {
						// Current hunk reached grepMaxHunkLines during trailing context:
						// close it cleanly and begin tracking prevBuf for any later match.
						flushHunk()
						prevBuf = append(prevBuf[:0], numberedRawLine{lineNo: lineNo, raw: rawLine})
					} else if len(gapBuf) < contextLines {
						gapBuf = append(gapBuf, numberedRawLine{lineNo: lineNo, raw: rawLine})
					} else {
						// More than contextLines non-matching lines after the open hunk's end:
						// any future match is guaranteed not to overlap or be adjacent.
						// Shift last contextLines of (gapBuf + current) into prevBuf before flushing.
						prevBuf = prevBuf[:0]
						if contextLines > 1 {
							prevBuf = append(prevBuf, gapBuf[1:]...)
						}
						prevBuf = append(prevBuf, numberedRawLine{lineNo: lineNo, raw: rawLine})
						flushHunk()
					}
				} else {
					if len(prevBuf) == contextLines {
						copy(prevBuf, prevBuf[1:])
						prevBuf[contextLines-1] = numberedRawLine{lineNo: lineNo, raw: rawLine}
					} else {
						prevBuf = append(prevBuf, numberedRawLine{lineNo: lineNo, raw: rawLine})
					}
				}
			}

			if inHunk {
				flushHunk()
			}
			return nil
		}
	}

	buildResult := func() map[string]any {
		res := map[string]any{
			"mode":      grepMode,
			"matches":   matches,
			"offset":    int64(offset),
			"truncated": truncated,
		}
		if truncated && truncatedReason != "" {
			res["truncatedReason"] = truncatedReason
		}
		return res
	}

	if !info.IsDir() {
		// Match against filepath.Base(absTarget) — i.e., path relative to the target's
		// containing directory — for consistent, CWD-independent semantics with directory grep.
		if globFilter == nil || globFilter.Match(filepath.Base(absTarget)) {
			err := scanFile(absTarget, displayTarget)
			if err != nil && !errors.Is(err, errGrepLimitReached) {
				return nil, err
			}
		}
		return buildResult(), nil
	}

	var ignoreStack *gitignoreStack
	if !noIgnore {
		ignoreStack = loadAncestorGitignores(w.guard, absTarget)
	}

	var walkDir func(dir string) error
	walkDir = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		pushed := false
		if ignoreStack != nil {
			pushed = ignoreStack.PushDir(w.guard, dir)
		}
		if pushed {
			defer ignoreStack.Pop()
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		// os.ReadDir sorts entries by lexical UTF-8 filename order, guaranteeing
		// stable deterministic traversal order across platforms.
		for _, d := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := d.Name()
			full := filepath.Join(dir, name)
			isDir := d.IsDir()

			// Always skip .git internals; skip node_modules by default unless noIgnore is set.
			if isDir && strings.EqualFold(name, ".git") {
				continue
			}
			if isDir && !noIgnore && strings.EqualFold(name, "node_modules") {
				continue
			}

			// PathGuard confinement and sensitive-path rules ALWAYS apply, even with noIgnore: true.
			if !w.guard.EntryAllowed(full, d) {
				continue
			}
			if w.guard.IsSensitiveForTraversal(full) {
				continue
			}
			isLink := d.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0
			if isLink {
				resolved, evalErr := filepath.EvalSymlinks(full)
				if evalErr != nil {
					continue
				}
				if w.guard.IsSensitiveForTraversal(resolved) {
					continue
				}
			}

			// Respect .gitignore rules (including nested .gitignore & negation) unless noIgnore is true.
			if ignoreStack != nil && ignoreStack.IsIgnored(full, isDir) {
				continue
			}

			if isDir {
				// Never descend into symlink/junction directories (matches filepath.WalkDir).
				if isLink {
					continue
				}
				if err := walkDir(full); err != nil {
					return err
				}
				continue
			}

			if globFilter != nil {
				rel, relErr := filepath.Rel(absTarget, full)
				if relErr != nil || !globFilter.Match(filepath.ToSlash(rel)) {
					continue
				}
			}

			if err := scanFile(full, w.guard.displayPath(full, activeCWD)); err != nil {
				return err
			}
		}
		return nil
	}

	walkErr := walkDir(absTarget)
	if walkErr != nil && !errors.Is(walkErr, errGrepLimitReached) {
		return nil, walkErr
	}
	return buildResult(), nil
}

func nextGrepLine(data []byte) (string, []byte) {
	idx := bytes.IndexByte(data, '\n')
	var raw, rest []byte
	if idx < 0 {
		raw = data
	} else {
		raw = data[:idx]
		rest = data[idx+1:]
	}
	if len(raw) > 0 && raw[len(raw)-1] == '\r' {
		raw = raw[:len(raw)-1]
	}
	return string(raw), rest
}

var errGrepLimitReached = errors.New("grep match limit reached")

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

	absPath, _, err := w.guard.ResolvePathCtx(ctx, rawPath, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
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
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(PathOpRemove, rawPath, targetPath, displayPath, hops); err != nil {
		return nil, err
	}

	linfo, err := os.Lstat(targetPath)
	if err != nil {
		if os.IsNotExist(err) {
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
		if err := w.guard.CheckLinkTargetConfined(targetPath, rawPath); err != nil {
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

func (w *workspace) execRun(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: exec.run(cmd, args?, opts?) requires cmd", mode.ErrInvalidArgument)
	}
	cmdName, ok := args[0].(string)
	if !ok || strings.TrimSpace(cmdName) == "" {
		return nil, fmt.Errorf("%w: exec.run cmd must be a non-empty string", mode.ErrInvalidArgument)
	}

	var cmdArgs []string
	if len(args) >= 2 && args[1] != nil {
		rawSlice, ok := args[1].([]any)
		if !ok {
			return nil, fmt.Errorf("%w: exec.run args must be an array of strings", mode.ErrInvalidArgument)
		}
		cmdArgs = make([]string, len(rawSlice))
		for i, item := range rawSlice {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run args[%d] must be a string", mode.ErrInvalidArgument, i)
			}
			cmdArgs[i] = s
		}
	}

	cwdAbs := w.guard.EffectiveCWD(ctx)
	var timeout time.Duration
	hasExplicitTimeout := false
	maxOutput := defaultExecMaxOutput
	var stdinText string
	quiet := false

	if len(args) >= 3 && args[2] != nil {
		opts, ok := args[2].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: exec.run opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["cwd"]; exists && v != nil {
			cwdStr, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run opts.cwd must be a string", mode.ErrInvalidArgument)
			}
			resolvedCwd, displayCwd, err := w.guard.ResolvePathCtx(ctx, cwdStr, true)
			if err != nil {
				return nil, err
			}
			fi, err := os.Stat(resolvedCwd)
			if err != nil || !fi.IsDir() {
				return nil, fmt.Errorf("exec cwd %q is not an existing directory", displayCwd)
			}
			cwdAbs = resolvedCwd
		}
		if v, exists := opts["timeoutMs"]; exists && v != nil {
			ms, err := toNonNegativeInt(v, "timeoutMs")
			if err != nil {
				return nil, err
			}
			if ms > 0 {
				const maxTimeoutMs = int64(math.MaxInt64 / time.Millisecond)
				clamped := min(int64(ms), maxTimeoutMs)
				timeout = time.Duration(clamped) * time.Millisecond
				hasExplicitTimeout = true
			}
		}
		if v, exists := opts["maxOutputBytes"]; exists && v != nil {
			n, err := toPositiveInt(v, "maxOutputBytes")
			if err != nil {
				return nil, err
			}
			maxOutput = min(n, hardExecMaxOutput)
		}
		if v, exists := opts["stdin"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run opts.stdin must be a string", mode.ErrInvalidArgument)
			}
			stdinText = s
		}
		if v, exists := opts["quiet"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: exec.run opts.quiet must be a boolean", mode.ErrInvalidArgument)
			}
			quiet = b
		}
	}

	state := w.activeState(ctx)
	secrets := w.activeSecrets(ctx)
	resolvedCmd := resolveCommandPath(cmdName, cwdAbs, state)
	if resolvedCmd == "" && !strings.ContainsAny(cmdName, `/\`) {
		notFoundErr := &exec.Error{Name: cmdName, Err: exec.ErrNotFound}
		msg := secrets.Redact(notFoundErr.Error())
		if hint := unixBuiltinHint(cmdName); hint != "" {
			return nil, fmt.Errorf("exec %q failed: %s (hint: %s)", cmdName, msg, hint)
		}
		return nil, fmt.Errorf("exec %q failed: %s", cmdName, msg)
	}
	if runtime.GOOS == "windows" {
		if err := ValidateBatchArgs(cmdName, resolvedCmd, cmdArgs); err != nil {
			return nil, err
		}
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if hasExplicitTimeout {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// Build child env from per-window isolated env (never mutating host os.Environ),
	// always scrubbing doro API keys and attaching recursion-guard markers.
	windowEnv := state.Environ()
	secrets.AddFromEnv(os.Environ())

	execTarget := cmdName
	if resolvedCmd != "" {
		execTarget = resolvedCmd
	}
	cmd := exec.CommandContext(runCtx, execTarget, cmdArgs...)
	if resolvedCmd != "" && len(cmd.Args) > 0 {
		cmd.Args[0] = cmdName
	}
	if runtime.GOOS == "windows" {
		if err := ValidateBatchArgs(cmdName, cmd.Path, cmdArgs); err != nil {
			return nil, err
		}
	}
	cmd.Dir = cwdAbs
	cmd.Env = secrets.ScrubEnv(w.childEnv(windowEnv))
	cmd.WaitDelay = execProcessWaitDelay

	procTree := prepareProcessTree(cmd)

	lookahead := secrets.MaxSecretLen()
	captureLimit := min(maxOutput+lookahead, hardExecMaxOutput+lookahead)
	stdoutBuf := &limitedBuffer{limit: captureLimit}
	stderrBuf := &limitedBuffer{limit: captureLimit}

	var stdoutStream, stderrStream *redactingStreamWriter
	if w.onExecOutput != nil && !quiet {
		stdoutStream = newRedactingStreamWriter("stdout", maxOutput, secrets, w.onExecOutput)
		stderrStream = newRedactingStreamWriter("stderr", maxOutput, secrets, w.onExecOutput)
		cmd.Stdout = io.MultiWriter(stdoutBuf, stdoutStream)
		cmd.Stderr = io.MultiWriter(stderrBuf, stderrStream)
	} else {
		cmd.Stdout = stdoutBuf
		cmd.Stderr = stderrBuf
	}
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}

	start := time.Now()
	var err error
	if startErr := cmd.Start(); startErr != nil {
		procTree.close(false)
		err = startErr
	} else {
		_ = procTree.afterStart()
		err = cmd.Wait()
		procTree.close(runCtx.Err() != nil)
	}
	durationMs := time.Since(start).Milliseconds()

	stdoutStr, stdoutTruncated := finalizeExecStream(stdoutBuf, maxOutput, secrets)
	stderrStr, stderrTruncated := finalizeExecStream(stderrBuf, maxOutput, secrets)

	if stdoutStream != nil {
		stdoutStream.Flush(stdoutTruncated || runCtx.Err() != nil)
	}
	if stderrStream != nil {
		stderrStream.Flush(stderrTruncated || runCtx.Err() != nil)
	}

	if hasExplicitTimeout && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return map[string]any{
			"exitCode":        int64(-1),
			"stdout":          stdoutStr,
			"stderr":          stderrStr,
			"stdoutTruncated": stdoutTruncated,
			"stderrTruncated": stderrTruncated,
			"timedOut":        true,
			"durationMs":      durationMs,
		}, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	exitCode := int64(0)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = int64(exitErr.ExitCode())
		} else {
			msg := secrets.Redact(err.Error())
			if errors.Is(err, exec.ErrNotFound) {
				if hint := unixBuiltinHint(cmdName); hint != "" {
					return nil, fmt.Errorf("exec %q failed: %s (hint: %s)", cmdName, msg, hint)
				}
			}
			return nil, fmt.Errorf("exec %q failed: %s", cmdName, msg)
		}
	}

	return map[string]any{
		"exitCode":        exitCode,
		"stdout":          stdoutStr,
		"stderr":          stderrStr,
		"stdoutTruncated": stdoutTruncated,
		"stderrTruncated": stderrTruncated,
		"timedOut":        false,
		"durationMs":      durationMs,
	}, nil
}

func finalizeExecStream(buf *limitedBuffer, maxOutput int, secrets *SecretScrubber) (string, bool) {
	raw, captureTruncated := buf.Snapshot()
	decoded := decodeProcessOutput(raw)
	redactedStr := secrets.Redact(decoded)
	if captureTruncated {
		redactedStr = secrets.RedactTrailingPrefix(redactedStr)
	}
	redacted := []byte(redactedStr)
	truncated := captureTruncated
	if len(redacted) > maxOutput {
		redacted = truncateUTF8Bytes(redacted, maxOutput)
		truncated = true
	}
	return string(redacted), truncated
}

func resolveCommandPath(cmdName, cwdAbs string, state *WindowState) string {
	if state == nil || strings.TrimSpace(cmdName) == "" {
		return ""
	}
	hasSep := strings.ContainsAny(cmdName, `/\`)
	if runtime.GOOS == "windows" {
		pathExt, _ := state.EnvGet("PATHEXT")
		if strings.TrimSpace(pathExt) == "" {
			pathExt = ".COM;.EXE;.BAT;.CMD"
		}
		var exts []string
		for _, e := range strings.Split(pathExt, ";") {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			exts = append(exts, e)
		}
		findWin := func(base string) string {
			if filepath.Ext(base) != "" {
				if fi, err := os.Stat(base); err == nil && !fi.IsDir() {
					return base
				}
			}
			for _, ext := range exts {
				cand := base + ext
				if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
					return cand
				}
			}
			return ""
		}
		if hasSep {
			base := cmdName
			if !filepath.IsAbs(base) {
				base = filepath.Join(cwdAbs, base)
			}
			return findWin(base)
		}
		pathVal, ok := state.EnvGet("PATH")
		if !ok || strings.TrimSpace(pathVal) == "" {
			return ""
		}
		for _, dir := range filepath.SplitList(pathVal) {
			// Skip empty or relative PATH entries (such as ".") to preserve Go's
			// os/exec.ErrDot protection against workspace-planted executable hijacking.
			if dir == "" || !filepath.IsAbs(dir) {
				continue
			}
			if found := findWin(filepath.Join(dir, cmdName)); found != "" {
				return found
			}
		}
		return ""
	}

	// Unix: resolve explicit relative/absolute paths or search absolute window PATH dirs.
	isExec := func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0
	}
	if hasSep {
		base := cmdName
		if !filepath.IsAbs(base) {
			base = filepath.Join(cwdAbs, base)
		}
		if isExec(base) {
			return base
		}
		return ""
	}
	pathVal, ok := state.EnvGet("PATH")
	if !ok || strings.TrimSpace(pathVal) == "" {
		return ""
	}
	for _, dir := range filepath.SplitList(pathVal) {
		// Skip empty or relative PATH entries (preserving os/exec.ErrDot protection).
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		cand := filepath.Join(dir, cmdName)
		if isExec(cand) {
			return cand
		}
	}
	return ""
}

type redactingStreamWriter struct {
	mu       sync.Mutex
	stream   string
	secrets  *SecretScrubber
	emit     func(stream, chunk string)
	rawBuf   []byte
	textBuf  string
	holdback int
	maxBytes int
	emitted  int
	capped   bool
}

func newRedactingStreamWriter(stream string, maxBytes int, secrets *SecretScrubber, emit func(stream, chunk string)) *redactingStreamWriter {
	hold := 0
	if secrets != nil {
		if m := secrets.MaxSecretLen(); m > 1 {
			// Never cap holdback below MaxSecretLen()-1 so arbitrarily long secrets
			// split across multiple writes are always buffered until full redaction.
			hold = m - 1
		}
	}
	return &redactingStreamWriter{
		stream:   stream,
		secrets:  secrets,
		emit:     emit,
		holdback: hold,
		maxBytes: maxBytes,
	}
}

func (w *redactingStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 || w.emit == nil {
		return len(p), nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.capped {
		return len(p), nil
	}

	w.rawBuf = append(w.rawBuf, p...)
	// Decode immediately when valid UTF-8; for Windows legacy code pages (e.g. CP936),
	// flush up to the last newline (or cap at 4 KiB) so multi-byte characters stay intact.
	var decoded string
	if utf8.Valid(w.rawBuf) {
		decoded = string(w.rawBuf)
		w.rawBuf = w.rawBuf[:0]
	} else if idx := bytes.LastIndexByte(w.rawBuf, '\n'); idx >= 0 {
		decoded = decodeProcessOutput(w.rawBuf[:idx+1])
		w.rawBuf = append(w.rawBuf[:0], w.rawBuf[idx+1:]...)
	} else if len(w.rawBuf) >= 4096 {
		decoded = decodeProcessOutput(w.rawBuf)
		w.rawBuf = w.rawBuf[:0]
	}

	if decoded != "" {
		w.pushDecodedLocked(decoded)
	}
	return len(p), nil
}

func (w *redactingStreamWriter) emitBoundedLocked(chunk string) {
	if chunk == "" || w.capped {
		return
	}
	if w.maxBytes > 0 {
		rem := w.maxBytes - w.emitted
		if rem <= 0 {
			w.capped = true
			return
		}
		if len(chunk) > rem {
			chunk = string(truncateUTF8Bytes([]byte(chunk), rem))
			w.capped = true
		}
	}
	if chunk != "" {
		w.emitted += len(chunk)
		w.emit(w.stream, chunk)
	}
}

func (w *redactingStreamWriter) pushDecodedLocked(decoded string) {
	w.textBuf += decoded
	if w.secrets != nil {
		w.textBuf = w.secrets.Redact(w.textBuf)
	}
	if w.holdback <= 0 {
		if w.textBuf != "" {
			w.emitBoundedLocked(w.textBuf)
			w.textBuf = ""
		}
		return
	}
	if len(w.textBuf) > w.holdback {
		cut := len(w.textBuf) - w.holdback
		// Keep UTF-8 boundary intact.
		for cut > 0 && !utf8.RuneStart(w.textBuf[cut]) {
			cut--
		}
		if cut > 0 {
			w.emitBoundedLocked(w.textBuf[:cut])
			w.textBuf = w.textBuf[cut:]
		}
	}
}

func (w *redactingStreamWriter) Flush(truncated bool) {
	if w.emit == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.capped {
		w.rawBuf = nil
		w.textBuf = ""
		return
	}
	if len(w.rawBuf) > 0 {
		w.textBuf += decodeProcessOutput(w.rawBuf)
		w.rawBuf = w.rawBuf[:0]
	}
	if w.textBuf != "" {
		if w.secrets != nil {
			w.textBuf = w.secrets.Redact(w.textBuf)
			if truncated {
				w.textBuf = w.secrets.RedactTrailingPrefix(w.textBuf)
			}
		}
		w.emitBoundedLocked(w.textBuf)
		w.textBuf = ""
	}
}

type limitedBuffer struct {
	mu        sync.Mutex
	limit     int // internal capture limit (includes secret lookahead)
	buf       bytes.Buffer
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		take := min(len(p), rem)
		b.buf.Write(p[:take])
		if take < len(p) {
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) Snapshot() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.buf.Bytes()), b.truncated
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
	switch n := v.(type) {
	case int64:
		if n <= 0 {
			return 0, fmt.Errorf("%w: %s must be > 0 (got %d)", mode.ErrInvalidArgument, field, n)
		}
		return int(n), nil
	case float64:
		if n <= 0 || n != float64(int64(n)) {
			return 0, fmt.Errorf("%w: %s must be a positive integer", mode.ErrInvalidArgument, field)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a positive integer", mode.ErrInvalidArgument, field)
	}
}

func toNonNegativeInt(v any, field string) (int, error) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, fmt.Errorf("%w: %s must be >= 0 (got %d)", mode.ErrInvalidArgument, field, n)
		}
		return int(n), nil
	case float64:
		if n < 0 || n != float64(int64(n)) {
			return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
	}
}

func truncateUTF8Bytes(data []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return nil
	}
	if len(data) > maxBytes {
		data = data[:maxBytes]
	}
	// Inspect at most the last 4 bytes to trim an incomplete trailing UTF-8 rune in O(1).
	n := len(data)
	start := max(0, n-utf8.UTFMax)
	for i := n - 1; i >= start; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				return data[:i]
			}
			break
		}
	}
	return data
}

// defaultNestedChildEnv provides fallback recursion-guard env markers when
// ApplyOptions.ChildEnv is not supplied by the caller.
func defaultNestedChildEnv(base []string) []string {
	depth := 0
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "DORO_NESTING_DEPTH") {
			if d, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && d > depth {
				depth = d
			} else if strings.TrimSpace(v) != "" {
				depth = max(depth, 1)
			}
		} else if strings.EqualFold(k, "DORO_NESTED") && strings.TrimSpace(v) != "" && v != "0" && !strings.EqualFold(v, "false") {
			depth = max(depth, 1)
		}
	}
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(k, "DORO_NESTED") || strings.EqualFold(k, "DORO_NESTING_DEPTH")) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "DORO_NESTED=1", "DORO_NESTING_DEPTH="+strconv.Itoa(depth+1))
	return slices.Clone(out)
}

package preset

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

	defaultReadMaxBytes  = 512 * 1024 // 512 KiB
	hardReadMaxBytes     = 768 * 1024 // stays safely inside mode.DefaultMaxInputBytes (1 MiB)
	maxLineScanFileBytes = 8 * 1024 * 1024

	defaultListMaxEntries = 500
	hardListMaxEntries    = 2000

	defaultGrepMaxMatches = 100
	hardGrepMaxMatches    = 500
	maxGrepFileBytes      = 2 * 1024 * 1024
	maxGrepLineChars      = 500

	defaultExecTimeout   = 30 * time.Second
	maxExecTimeout       = 5 * time.Minute
	defaultExecMaxOutput = 64 * 1024  // 64 KiB per stream
	hardExecMaxOutput    = 256 * 1024 // 256 KiB per stream
	execProcessWaitDelay = 2 * time.Second
)

// CodingPreset registers workspace-confined filesystem ("fs"), command execution ("exec"),
// and combined ("coding") host modules. Because command execution and workspace file I/O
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
	return "workspace-confined filesystem (fs) and command execution (exec) modules; requires --trust-mode"
}

// RequiresTrustMode always returns true because coding enables local command execution
// and file writes before v0.3 approval (#17) or process isolation (#5/#7).
func (CodingPreset) RequiresTrustMode() bool { return true }

// Apply validates trust mode and WorkDir, then registers "fs", "exec", and "coding" modules.
func (CodingPreset) Apply(_ context.Context, opts ApplyOptions, reg *mode.StaticRegistry) error {
	if !opts.TrustMode {
		return fmt.Errorf(
			"%w: preset %q exposes filesystem writes and local command execution in-process without isolation (#5/#7) or approval (#17); model-generated code and read files may carry prompt injection — pass --trust-mode to explicitly opt in",
			ErrPresetRequiresTrustMode, CodingPresetName,
		)
	}

	ws, err := newWorkspace(opts.WorkDir, opts.ChildEnv)
	if err != nil {
		return err
	}

	fsExports := ws.fsModule()
	execExports := ws.execModule()

	if err := reg.RegisterNative("fs", fsExports); err != nil {
		return fmt.Errorf("register fs module: %w", err)
	}
	if err := reg.RegisterNative("exec", execExports); err != nil {
		return fmt.Errorf("register exec module: %w", err)
	}
	if err := reg.RegisterNative("coding", map[string]any{
		"fs":      fsExports,
		"exec":    execExports,
		"workdir": ".",
	}); err != nil {
		return fmt.Errorf("register coding module: %w", err)
	}
	return nil
}

type workspace struct {
	root     string
	childEnv func([]string) []string
}

func newWorkspace(workDir string, childEnv func([]string) []string) (*workspace, error) {
	dir := strings.TrimSpace(workDir)
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve workspace directory: %w", err)
		}
		dir = wd
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace path: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("stat workspace directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("workspace path is not a directory")
	}
	realRoot, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, fmt.Errorf("evaluate workspace symlinks: %w", err)
	}

	if childEnv == nil {
		childEnv = defaultNestedChildEnv
	}

	return &workspace{
		root:     realRoot,
		childEnv: childEnv,
	}, nil
}

// resolvePath confines rawPath strictly inside w.root, rejecting host absolute paths
// outside the workspace, parent traversals, and symlinks/junctions escaping w.root.
// Returned errors never expose w.root or host parent paths.
func (w *workspace) resolvePath(rawPath string, allowRoot bool) (absPath string, relSlash string, err error) {
	if strings.ContainsRune(rawPath, '\x00') {
		return "", "", fmt.Errorf("path %q contains NUL byte", rawPath)
	}

	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." {
		if !allowRoot {
			return "", "", fmt.Errorf("path %q refers to workspace root", rawPath)
		}
		return w.root, ".", nil
	}

	var candidate string
	if isAbsolutePathLike(trimmed) {
		cleanedAbs := filepath.Clean(filepath.FromSlash(trimmed))
		if !filepath.IsAbs(cleanedAbs) || !isWithinDir(w.root, cleanedAbs) {
			return "", "", fmt.Errorf("path %q is outside workspace", rawPath)
		}
		candidate = cleanedAbs
	} else {
		// Normalize both "/" and "\" cleanly across OSes.
		normalized := filepath.FromSlash(strings.ReplaceAll(trimmed, `\`, `/`))
		candidate = filepath.Join(w.root, normalized)
		if !isWithinDir(w.root, candidate) {
			return "", "", fmt.Errorf("path %q escapes workspace", rawPath)
		}
	}

	// Verify symlinks/junctions on the deepest existing ancestor AND on candidate itself.
	resolved, err := w.resolveWithinRoot(candidate, rawPath)
	if err != nil {
		return "", "", err
	}

	rel, err := filepath.Rel(w.root, resolved)
	if err != nil || !isWithinDir(w.root, resolved) {
		return "", "", fmt.Errorf("path %q escapes workspace", rawPath)
	}
	relSlash = filepath.ToSlash(rel)
	if relSlash == "." && !allowRoot {
		return "", "", fmt.Errorf("path %q refers to workspace root", rawPath)
	}
	return resolved, relSlash, nil
}

func (w *workspace) resolveWithinRoot(candidate, rawPath string) (string, error) {
	resolved, err := w.resolveLinksFromRoot(candidate, rawPath)
	if err != nil {
		return "", err
	}
	if !isWithinDir(w.root, resolved) {
		return "", fmt.Errorf("path %q escapes workspace", rawPath)
	}
	return resolved, nil
}

const maxWorkspaceLinkHops = 40

// resolveLinksFromRoot walks candidate component-by-component starting at w.root,
// resolving both POSIX/Windows symlinks (os.ModeSymlink) AND Windows NTFS directory
// junctions / reparse points (fs.ModeIrregular via os.Readlink). Any link escaping
// w.root or failing resolution is immediately rejected without leaking host paths.
func (w *workspace) resolveLinksFromRoot(candidate, rawPath string) (string, error) {
	if !isWithinDir(w.root, candidate) {
		return "", fmt.Errorf("path %q escapes workspace", rawPath)
	}
	if candidate == w.root {
		return w.root, nil
	}

	rel, err := filepath.Rel(w.root, candidate)
	if err != nil {
		return "", fmt.Errorf("path %q escapes workspace", rawPath)
	}
	remaining := splitPathComponents(rel)
	cur := w.root
	hops := 0

	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]
		next := filepath.Join(cur, part)
		if !isWithinDir(w.root, next) {
			return "", fmt.Errorf("path %q escapes workspace", rawPath)
		}

		linfo, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				// Current component and all trailing components do not exist yet;
				// cur has already been verified inside w.root.
				finalPath := next
				for _, tail := range remaining {
					finalPath = filepath.Join(finalPath, tail)
				}
				if !isWithinDir(w.root, finalPath) {
					return "", fmt.Errorf("path %q escapes workspace", rawPath)
				}
				return finalPath, nil
			}
			return "", fmt.Errorf("access path %q: permission or filesystem error", rawPath)
		}

		if linfo.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
			hops++
			if hops > maxWorkspaceLinkHops {
				return "", fmt.Errorf("path %q exceeded maximum symlink depth", rawPath)
			}
			target, rlErr := os.Readlink(next)
			if rlErr != nil {
				return "", fmt.Errorf("path %q is an unresolvable symlink", rawPath)
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(next), target)
			}
			target = filepath.Clean(target)
			if evalTarget, evalErr := filepath.EvalSymlinks(target); evalErr == nil {
				target = evalTarget
			}
			if !isWithinDir(w.root, target) {
				return "", fmt.Errorf("path %q escapes workspace via symlink", rawPath)
			}
			targetRel, relErr := filepath.Rel(w.root, target)
			if relErr != nil {
				return "", fmt.Errorf("path %q escapes workspace via symlink", rawPath)
			}
			// Re-walk from w.root through the resolved target + remaining components
			// so chained links inside target are also verified.
			cur = w.root
			targetParts := splitPathComponents(targetRel)
			remaining = append(targetParts, remaining...)
			continue
		}

		cur = next
	}

	// Final belt-and-suspenders EvalSymlinks check on the resolved existing path.
	if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
		if !isWithinDir(w.root, resolved) {
			return "", fmt.Errorf("path %q escapes workspace via symlink", rawPath)
		}
		cur = resolved
	}
	return cur, nil
}

func splitPathComponents(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	raw := strings.Split(filepath.ToSlash(rel), "/")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if p != "" && p != "." {
			out = append(out, p)
		}
	}
	return out
}

func (w *workspace) fsModule() map[string]any {
	return map[string]any{
		"read":   mode.NewFunc("fs.read", w.fsRead),
		"write":  mode.NewFunc("fs.write", w.fsWrite),
		"edit":   mode.NewFunc("fs.edit", w.fsEdit),
		"list":   mode.NewFunc("fs.list", w.fsList),
		"grep":   mode.NewFunc("fs.grep", w.fsGrep),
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
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.read(path, opts?) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.read path must be a non-empty string", mode.ErrInvalidArgument)
	}

	var startLine, endLine int
	maxBytes := defaultReadMaxBytes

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
	}

	absPath, relPath, err := w.resolvePath(rawPath, false)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file not found: %q", relPath)
		}
		return nil, fmt.Errorf("cannot read %q", relPath)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("cannot read directory %q as a file", relPath)
	}

	f, err := os.Open(absPath)
	if err != nil {
		return nil, fmt.Errorf("open %q failed", relPath)
	}
	defer f.Close()

	if startLine > 0 || endLine > 0 {
		if startLine == 0 {
			startLine = 1
		}
		content, truncated, err := readLineRange(ctx, f, startLine, endLine, maxBytes)
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", relPath, err)
		}
		return map[string]any{
			"path":      relPath,
			"content":   content,
			"bytes":     int64(len(content)),
			"truncated": truncated,
		}, nil
	}

	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("read %q failed", relPath)
	}
	truncated := false
	if len(data) > maxBytes {
		data = truncateUTF8Bytes(data, maxBytes)
		truncated = true
	}

	return map[string]any{
		"path":      relPath,
		"content":   string(data),
		"bytes":     int64(len(data)),
		"truncated": truncated,
	}, nil
}

func readLineRange(ctx context.Context, r io.Reader, startLine, endLine, maxBytes int) (string, bool, error) {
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
				if out.Len()+len(line) > maxBytes {
					remaining := maxBytes - out.Len()
					if remaining > 0 {
						out.Write(truncateUTF8Bytes([]byte(line), remaining))
					}
					truncated = true
					break
				}
				out.WriteString(line)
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

func (w *workspace) fsWrite(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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

	absPath, relPath, err := w.resolvePath(rawPath, false)
	if err != nil {
		return nil, err
	}
	if isProtectedGitPath(relPath) {
		return nil, fmt.Errorf("refusing to write inside protected .git directory: %q", relPath)
	}

	parentDir := filepath.Dir(absPath)
	if !isWithinDir(w.root, parentDir) {
		return nil, fmt.Errorf("path %q escapes workspace", rawPath)
	}
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return nil, fmt.Errorf("create parent directories for %q failed", relPath)
	}

	// Re-verify parent symlinks after MkdirAll and ensure target is not protected or a directory.
	absPath, relPath, err = w.resolvePath(rawPath, false)
	if err != nil {
		return nil, err
	}
	if isProtectedGitPath(relPath) {
		return nil, fmt.Errorf("refusing to write inside protected .git directory: %q", relPath)
	}
	perm := fs.FileMode(0o644)
	if info, statErr := os.Stat(absPath); statErr == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("cannot overwrite directory %q with a file", relPath)
		}
		perm = info.Mode().Perm()
	}

	data := []byte(content)
	if err := os.WriteFile(absPath, data, perm); err != nil {
		return nil, fmt.Errorf("write %q failed", relPath)
	}

	return map[string]any{
		"path":  relPath,
		"bytes": int64(len(data)),
	}, nil
}

func (w *workspace) fsEdit(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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

	absPath, relPath, err := w.resolvePath(rawPath, false)
	if err != nil {
		return nil, err
	}
	if isProtectedGitPath(relPath) {
		return nil, fmt.Errorf("refusing to edit inside protected .git directory: %q", relPath)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file not found: %q", relPath)
		}
		return nil, fmt.Errorf("cannot stat %q", relPath)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("cannot edit directory %q", relPath)
	}
	if info.Size() > maxLineScanFileBytes {
		return nil, fmt.Errorf("file %q exceeds maximum editable size (%d bytes)", relPath, maxLineScanFileBytes)
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read %q failed", relPath)
	}
	src := string(raw)
	count := strings.Count(src, target)
	if count == 0 {
		return nil, fmt.Errorf("target text not found in %q", relPath)
	}
	if count > 1 && !replaceAll {
		return nil, fmt.Errorf("target text matched %d times in %q; provide more surrounding context or pass { replaceAll: true }", count, relPath)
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
		return nil, fmt.Errorf("write edited %q failed", relPath)
	}

	return map[string]any{
		"path":         relPath,
		"replacements": int64(replacements),
	}, nil
}

func (w *workspace) fsList(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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

	absDir, relDir, err := w.resolvePath(rawDir, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("directory not found: %q", relDir)
		}
		return nil, fmt.Errorf("cannot list %q", relDir)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("path %q is not a directory", relDir)
	}

	entries := make([]any, 0)
	if !recursive {
		dirEntries, err := os.ReadDir(absDir)
		if err != nil {
			return nil, fmt.Errorf("read directory %q failed", relDir)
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
			if !w.entryWithinRoot(full, de) {
				continue
			}
			fi, err := de.Info()
			if err != nil {
				continue
			}
			relPath := name
			if relDir != "." {
				relPath = relDir + "/" + name
			}
			entries = append(entries, map[string]any{
				"name":  name,
				"path":  relPath,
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
		if !w.entryWithinRoot(path, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(w.root, path)
		if err != nil {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		entries = append(entries, map[string]any{
			"name":  name,
			"path":  filepath.ToSlash(rel),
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

	absTarget, relTarget, err := w.resolvePath(searchPath, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absTarget)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("path not found: %q", relTarget)
		}
		return nil, fmt.Errorf("cannot search %q", relTarget)
	}

	matches := make([]any, 0)
	scanFile := func(filePath, relPath string) error {
		fi, err := os.Stat(filePath)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxGrepFileBytes {
			return nil
		}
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

		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 0, 64*1024), maxGrepFileBytes)
		lineNo := 0
		for scanner.Scan() {
			if err := ctx.Err(); err != nil {
				return err
			}
			lineNo++
			line := scanner.Text()
			if matcher(line) {
				text := line
				if len(text) > maxGrepLineChars {
					text = string(truncateUTF8Bytes([]byte(text), maxGrepLineChars)) + "..."
				}
				matches = append(matches, map[string]any{
					"path": relPath,
					"line": int64(lineNo),
					"text": text,
				})
				if len(matches) >= maxMatches {
					return errGrepLimitReached
				}
			}
		}
		return nil
	}

	if !info.IsDir() {
		err := scanFile(absTarget, relTarget)
		if err != nil && !errors.Is(err, errGrepLimitReached) {
			return nil, err
		}
		return matches, nil
	}

	walkErr := filepath.WalkDir(absTarget, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return nil
		}
		if path == absTarget {
			return nil
		}
		if d.IsDir() && (strings.EqualFold(d.Name(), ".git") || strings.EqualFold(d.Name(), "node_modules")) {
			return filepath.SkipDir
		}
		if !w.entryWithinRoot(path, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(w.root, path)
		if err != nil {
			return nil
		}
		return scanFile(path, filepath.ToSlash(rel))
	})
	if walkErr != nil && !errors.Is(walkErr, errGrepLimitReached) {
		return nil, walkErr
	}
	return matches, nil
}

var errGrepLimitReached = errors.New("grep match limit reached")

func (w *workspace) fsStat(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.stat(path) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.stat path must be a string", mode.ErrInvalidArgument)
	}

	absPath, _, err := w.resolvePath(rawPath, true)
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
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.remove(path) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.remove path must be a non-empty string", mode.ErrInvalidArgument)
	}

	targetPath, relPath, err := w.resolveLeafPath(rawPath)
	if err != nil {
		return nil, err
	}
	if isProtectedGitPath(relPath) {
		return nil, fmt.Errorf("refusing to remove protected .git path: %q", relPath)
	}

	linfo, err := os.Lstat(targetPath)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{
				"path":    relPath,
				"removed": false,
			}, nil
		}
		return nil, fmt.Errorf("remove %q failed", relPath)
	}

	// For symlinks and irregular reparse points (such as Windows junctions),
	// verify confinement and unlink only the link itself rather than deleting its target.
	if linfo.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		if _, err := w.resolveLinksFromRoot(targetPath, rawPath); err != nil {
			return nil, err
		}
		if err := os.Remove(targetPath); err != nil {
			return nil, fmt.Errorf("remove %q failed", relPath)
		}
		return map[string]any{
			"path":    relPath,
			"removed": true,
		}, nil
	}

	if err := os.RemoveAll(targetPath); err != nil {
		return nil, fmt.Errorf("remove %q failed", relPath)
	}
	return map[string]any{
		"path":    relPath,
		"removed": true,
	}, nil
}

// resolveLeafPath resolves the parent directory of rawPath within w.root without
// following a symlink at the final path component itself.
func (w *workspace) resolveLeafPath(rawPath string) (absPath string, relSlash string, err error) {
	if strings.ContainsRune(rawPath, '\x00') {
		return "", "", fmt.Errorf("path %q contains NUL byte", rawPath)
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." {
		return "", "", fmt.Errorf("path %q refers to workspace root", rawPath)
	}

	var candidate string
	if isAbsolutePathLike(trimmed) {
		cleanedAbs := filepath.Clean(filepath.FromSlash(trimmed))
		if !filepath.IsAbs(cleanedAbs) || !isWithinDir(w.root, cleanedAbs) {
			return "", "", fmt.Errorf("path %q is outside workspace", rawPath)
		}
		candidate = cleanedAbs
	} else {
		normalized := filepath.FromSlash(strings.ReplaceAll(trimmed, `\`, `/`))
		candidate = filepath.Join(w.root, normalized)
		if !isWithinDir(w.root, candidate) {
			return "", "", fmt.Errorf("path %q escapes workspace", rawPath)
		}
	}

	if candidate == w.root {
		return "", "", fmt.Errorf("path %q refers to workspace root", rawPath)
	}

	resolvedParent, err := w.resolveWithinRoot(filepath.Dir(candidate), rawPath)
	if err != nil {
		return "", "", err
	}
	leaf := filepath.Base(candidate)
	if leaf == "" || leaf == "." || leaf == ".." {
		return "", "", fmt.Errorf("path %q escapes workspace", rawPath)
	}
	target := filepath.Join(resolvedParent, leaf)
	if !isWithinDir(w.root, target) || target == w.root {
		return "", "", fmt.Errorf("path %q escapes workspace", rawPath)
	}
	rel, err := filepath.Rel(w.root, target)
	if err != nil {
		return "", "", fmt.Errorf("path %q escapes workspace", rawPath)
	}
	return target, filepath.ToSlash(rel), nil
}

func (w *workspace) execRun(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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

	cwdAbs := w.root
	timeout := defaultExecTimeout
	maxOutput := defaultExecMaxOutput
	var stdinText string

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
			resolvedCwd, relCwd, err := w.resolvePath(cwdStr, true)
			if err != nil {
				return nil, err
			}
			fi, err := os.Stat(resolvedCwd)
			if err != nil || !fi.IsDir() {
				return nil, fmt.Errorf("exec cwd %q is not an existing directory", relCwd)
			}
			cwdAbs = resolvedCwd
		}
		if v, exists := opts["timeoutMs"]; exists && v != nil {
			ms, err := toPositiveInt(v, "timeoutMs")
			if err != nil {
				return nil, err
			}
			timeout = min(time.Duration(ms)*time.Millisecond, maxExecTimeout)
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
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, cmdName, cmdArgs...)
	cmd.Dir = cwdAbs
	cmd.Env = w.childEnv(os.Environ())
	cmd.WaitDelay = execProcessWaitDelay

	stdoutBuf := &limitedBuffer{limit: maxOutput}
	stderrBuf := &limitedBuffer{limit: maxOutput}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}

	start := time.Now()
	err := cmd.Run()
	durationMs := time.Since(start).Milliseconds()

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return map[string]any{
			"exitCode":        int64(-1),
			"stdout":          stdoutBuf.String(),
			"stderr":          stderrBuf.String(),
			"stdoutTruncated": stdoutBuf.Truncated(),
			"stderrTruncated": stderrBuf.Truncated(),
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
			return nil, fmt.Errorf("exec %q failed: %w", cmdName, err)
		}
	}

	return map[string]any{
		"exitCode":        exitCode,
		"stdout":          stdoutBuf.String(),
		"stderr":          stderrBuf.String(),
		"stdoutTruncated": stdoutBuf.Truncated(),
		"stderrTruncated": stderrBuf.Truncated(),
		"timedOut":        false,
		"durationMs":      durationMs,
	}, nil
}

type limitedBuffer struct {
	mu        sync.Mutex
	limit     int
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

func (b *limitedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	data := slices.Clone(b.buf.Bytes())
	if b.truncated {
		data = truncateUTF8Bytes(data, len(data))
	}
	return string(data)
}

func (w *workspace) entryWithinRoot(fullPath string, d fs.DirEntry) bool {
	if !isWithinDir(w.root, fullPath) {
		return false
	}
	// Resolve symlinks, Windows NTFS directory junctions (fs.ModeIrregular),
	// and directories so escaping links/junctions can never be listed or traversed.
	if d.IsDir() || d.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		if _, err := w.resolveLinksFromRoot(fullPath, d.Name()); err != nil {
			return false
		}
	}
	return true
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

func isProtectedGitPath(relSlash string) bool {
	lower := strings.ToLower(relSlash)
	return lower == ".git" || strings.HasPrefix(lower, ".git/")
}

func isAbsolutePathLike(p string) bool {
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return true
	}
	return false
}

func isWithinDir(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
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

package projectctx

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/pathguard"
)

func loadAllInstructions(ctx *Context, opts ResolveOptions, confined bool) {
	remaining := opts.MaxTotalBytes
	loadedCanon := make(map[string]struct{})

	// Layer 1 (highest authority): User-level global AGENTS.md.
	// Strictly require absolute UserConfigDir/HomeDir so unset env vars can NEVER
	// load a repo-local relative `.config/doro/AGENTS.md` as trusted user rules.
	if !opts.DisableUserGlobal {
		for _, cand := range userGlobalAgentsCandidates(opts.UserConfigDir, opts.HomeDir) {
			readInstructionCandidate(ctx, cand.path, cand.display, "user", "", opts, false, &remaining, loadedCanon)
		}
	}

	// Layer 2..N: Cascading project AGENTS.md from ProjectRoot down to ActiveDir.
	if ctx.ProjectRoot == "" || ctx.ActiveDir == "" {
		return
	}

	dirs := cascadeDirectories(ctx.ProjectRoot, ctx.ActiveDir)
	boundaryRoot := ctx.ProjectRoot
	if confined && ctx.WorkspaceRoot != "" && isPathWithin(ctx.WorkspaceRoot, ctx.ProjectRoot) {
		boundaryRoot = ctx.WorkspaceRoot
	}

	for i, dir := range dirs {
		scope := "subdir"
		if i == 0 {
			scope = "root"
		}
		candidate := filepath.Join(dir, AgentsFilename)
		display := displayRelPath(ctx.ProjectRoot, candidate)
		readInstructionCandidate(ctx, candidate, display, scope, boundaryRoot, opts, true, &remaining, loadedCanon)
	}
}

type globalCandidate struct {
	path    string
	display string
}

func userGlobalAgentsCandidates(userConfigDir, homeDir string) []globalCandidate {
	var out []globalCandidate
	add := func(dir, display string) {
		d := strings.TrimSpace(dir)
		if d == "" || !filepath.IsAbs(d) {
			return
		}
		out = append(out, globalCandidate{
			path:    filepath.Join(d, AgentsFilename),
			display: display,
		})
	}
	if d := strings.TrimSpace(userConfigDir); d != "" && filepath.IsAbs(d) {
		add(filepath.Join(d, "doro"), "<user-config>/doro/"+AgentsFilename)
	}
	if h := strings.TrimSpace(homeDir); h != "" && filepath.IsAbs(h) {
		add(filepath.Join(h, ".doro"), "~/.doro/"+AgentsFilename)
	}
	return out
}

// cascadeDirectories returns the ordered list of directories from root down to
// active (inclusive). If active is not within root, returns [root].
func cascadeDirectories(root, active string) []string {
	r := filepath.Clean(root)
	a := filepath.Clean(active)
	if samePath(r, a) || !isPathWithin(r, a) {
		return []string{r}
	}
	rel, err := filepath.Rel(r, a)
	if err != nil || rel == "." {
		return []string{r}
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	dirs := make([]string, 0, len(parts)+1)
	cur := r
	dirs = append(dirs, cur)
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		cur = filepath.Join(cur, p)
		dirs = append(dirs, cur)
	}
	return dirs
}

func readInstructionCandidate(
	ctx *Context,
	candidatePath string,
	display string,
	scope string,
	boundaryRoot string,
	opts ResolveOptions,
	projectScoped bool,
	remaining *int,
	loadedCanon map[string]struct{},
) {
	lfi, err := os.Lstat(candidatePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
			Path:   display,
			Reason: "unreadable",
			Detail: "cannot inspect instruction file",
		})
		return
	}

	isSymlink := lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
	resolvedPath := candidatePath

	if projectScoped {
		eval, traversedLink, evalErr := evalPathWithJunctions(candidatePath)
		if traversedLink {
			isSymlink = true
		}
		if evalErr != nil {
			reason := "unreadable"
			detail := "instruction path could not be resolved"
			if isSymlink {
				reason = "symlink_escaped"
				detail = "instruction symlink or junction target could not be resolved"
			}
			ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
				Path:   display,
				Reason: reason,
				Detail: detail,
			})
			return
		}
		resolvedPath = filepath.Clean(eval)
		if !samePath(candidatePath, resolvedPath) {
			isSymlink = true
		}
		if boundaryRoot != "" && !isPathWithin(boundaryRoot, resolvedPath) {
			reason := "out_of_bounds"
			detail := "instruction file is outside project boundary"
			if isSymlink {
				reason = "symlink_escaped"
				detail = "instruction symlink or junction escapes project boundary"
			}
			ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
				Path:   display,
				Reason: reason,
				Detail: detail,
			})
			return
		}

		// Always validate project-scoped files through PathGuard when supplied so
		// custom ProtectedPaths and workspace confinement are strictly honored.
		if opts.Guard != nil {
			dir := filepath.Dir(candidatePath)
			absP, dispP, hops, rErr := opts.Guard.ResolvePathFrom(dir, filepath.Base(candidatePath), false)
			if rErr != nil {
				reason := "out_of_bounds"
				if isSymlink {
					reason = "symlink_escaped"
				}
				ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
					Path:   display,
					Reason: reason,
					Detail: "blocked by PathGuard confinement",
				})
				return
			}
			if cErr := opts.Guard.CheckOperationWithHops(pathguard.PathOpRead, filepath.Base(candidatePath), absP, dispP, hops); cErr != nil {
				ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
					Path:   display,
					Reason: "out_of_bounds",
					Detail: "blocked by PathGuard sensitive-path rule",
				})
				return
			}
			resolvedPath = absP
		}
	} else if isSymlink {
		// User-level global file: resolve symlink/junction cleanly to check regular file + dedup.
		eval, _, evalErr := evalPathWithJunctions(candidatePath)
		if evalErr != nil {
			ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
				Path:   display,
				Reason: "unreadable",
				Detail: "user instruction symlink target could not be resolved",
			})
			return
		}
		resolvedPath = filepath.Clean(eval)
	}

	fi, statErr := os.Stat(resolvedPath)
	if statErr != nil || !fi.Mode().IsRegular() {
		ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
			Path:   display,
			Reason: "unreadable",
			Detail: "instruction path is not a regular file",
		})
		return
	}

	canonKey := pathFoldKey(resolvedPath)
	if _, seen := loadedCanon[canonKey]; seen {
		return
	}
	loadedCanon[canonKey] = struct{}{}

	if *remaining <= 0 {
		ctx.Omitted = append(ctx.Omitted, display)
		ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
			Path:   display,
			Reason: "budget_exceeded",
			Detail: fmt.Sprintf("total instruction budget (%d bytes) exhausted", opts.MaxTotalBytes),
		})
		return
	}

	allowed := min(opts.MaxFileBytes, *remaining)
	content, truncated, readErr := readBoundedUTF8File(resolvedPath, allowed)
	if readErr != nil {
		ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
			Path:   display,
			Reason: "unreadable",
			Detail: readErr.Error(),
		})
		return
	}

	if truncated {
		ctx.Diagnostics = append(ctx.Diagnostics, Diagnostic{
			Path:   display,
			Reason: "budget_exceeded",
			Detail: fmt.Sprintf("instruction truncated to %d bytes (limit %d bytes)", len(content), allowed),
		})
	}

	if strings.TrimSpace(content) == "" {
		return
	}

	if truncated && allowed >= *remaining {
		// Total budget was reached on this file; do not hand leftover line-break
		// scraps to deeper files, so they are cleanly reported in Omitted.
		*remaining = 0
	} else {
		*remaining -= len(content)
		if *remaining < 0 {
			*remaining = 0
		}
	}
	ctx.Instructions = append(ctx.Instructions, InstructionSource{
		Scope:     scope,
		Path:      display,
		AbsPath:   resolvedPath,
		Bytes:     len(content),
		Truncated: truncated,
		Content:   content,
	})
}

func readBoundedUTF8File(path string, maxBytes int) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, errors.New("cannot open instruction file")
	}
	defer f.Close()

	// Read up to maxBytes + 4 (enough for UTF-8 BOM + one boundary detection byte).
	limit := int64(maxBytes) + 4
	raw, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", false, errors.New("failed reading instruction file")
	}

	// Strip UTF-8 BOM if present.
	raw = []byte(strings.TrimPrefix(string(raw), "\uFEFF"))

	truncated := false
	if len(raw) > maxBytes {
		truncated = true
		raw = raw[:maxBytes]
		raw = trimIncompleteUTF8Tail(raw)
	}
	if !utf8.Valid(raw) {
		return "", false, errors.New("instruction file is not valid UTF-8")
	}

	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if truncated {
		// Prefer cutting at the last newline when at least half the allowed text
		// survives so we don't split a markdown instruction mid-word.
		if idx := strings.LastIndexByte(text, '\n'); idx > len(text)/2 {
			text = text[:idx]
		}
	}
	return text, truncated, nil
}

// trimIncompleteUTF8Tail removes 1..3 trailing bytes of a split multi-byte UTF-8
// rune at an artificial byte-length boundary.
func trimIncompleteUTF8Tail(b []byte) []byte {
	n := len(b)
	for drop := 0; drop < 4 && drop < n; drop++ {
		if utf8.Valid(b[:n-drop]) {
			return b[:n-drop]
		}
	}
	return b
}

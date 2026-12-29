// Package projectctx implements read-only project root detection, user-global
// and cascading AGENTS.md convention loading, and static language/build/test
// discovery (#409).
//
// Security & architectural invariants:
//   - Strictly read-only: NEVER executes repository scripts or installs packages.
//   - Zero privilege escalation: project text is framed as advisory coding
//     conventions only and cannot modify HostCaps, TrustMode, PathGuard,
//     approval rules, credentials, or user-level instructions.
//   - Strictly respects PathGuard and --confine-workdir; symlink escapes,
//     out-of-bounds targets, budget overflows, and unreadable files produce
//     explicit Diagnostics without silently loading untrusted files.
//   - Stateless & goroutine-safe: switching or running concurrent projects
//     never carries over rules from one project into another.
package projectctx

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/pathguard"
)

const (
	// DefaultMaxTotalBytes caps total instruction bytes loaded across all
	// user-level and cascading project AGENTS.md sources (16 KiB).
	DefaultMaxTotalBytes = 16 * 1024
	// DefaultMaxFileBytes caps a single AGENTS.md file before UTF-8 truncation (8 KiB).
	DefaultMaxFileBytes = 8 * 1024
	// AgentsFilename is the canonical project instruction file name.
	AgentsFilename = "AGENTS.md"
)

// ResolveOptions configures project context discovery for a single active directory.
type ResolveOptions struct {
	// ActiveDir is the active session/project directory (TUI workspace, GUI
	// selected project, or ACP session cwd). Falls back to first WorkDir.
	ActiveDir string
	// WorkDirs lists authorized workspace roots (first entry is primary).
	WorkDirs []string
	// UserConfigDir optionally supplies the absolute user config directory
	// (e.g. os.UserConfigDir()). Relative paths are ignored for security.
	UserConfigDir string
	// HomeDir optionally supplies the absolute user home directory.
	// Relative paths are ignored for security.
	HomeDir string
	// ConfineWorkDir restricts project root and instruction discovery strictly
	// within configured WorkDirs (also honored if Guard.Confined() is true).
	ConfineWorkDir bool
	// Guard optionally enforces PathGuard read and symlink rules on project files.
	Guard *pathguard.PathGuard
	// MaxTotalBytes caps combined instruction text (defaults to DefaultMaxTotalBytes).
	MaxTotalBytes int
	// MaxFileBytes caps each instruction file (defaults to DefaultMaxFileBytes).
	MaxFileBytes int
	// DisableUserGlobal suppresses loading user-level AGENTS.md (useful in isolated tests).
	DisableUserGlobal bool
}

// InstructionSource describes one loaded instruction file in precedence order.
type InstructionSource struct {
	Scope     string `json:"scope"`               // "user" | "root" | "subdir"
	Path      string `json:"path"`                // safe display path
	AbsPath   string `json:"-"`                   // host path (never exposed in InspectSummary/MCP)
	Bytes     int    `json:"bytes"`               // UTF-8 bytes included in Content
	Truncated bool   `json:"truncated,omitempty"` // true if trimmed due to file or total budget
	Content   string `json:"-"`
}

// Diagnostic records a non-fatal discovery boundary, escape, budget, or read issue.
type Diagnostic struct {
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason"` // "out_of_bounds" | "symlink_escaped" | "budget_exceeded" | "unreadable"
	Detail string `json:"detail,omitempty"`
}

// ToolingInfo summarizes statically detected project languages, package managers,
// build/test command hints, and entry points without executing any code.
type ToolingInfo struct {
	HasGit          bool     `json:"has_git"`
	GitBranch       string   `json:"git_branch,omitempty"`
	Languages       []string `json:"languages,omitempty"`
	PackageManagers []string `json:"package_managers,omitempty"`
	BuildHints      []string `json:"build_hints,omitempty"`
	TestHints       []string `json:"test_hints,omitempty"`
	EntryPoints     []string `json:"entry_points,omitempty"`
}

// Context is an immutable snapshot of resolved project root, active instructions,
// diagnostics, and static tooling metadata for one project/directory scope.
type Context struct {
	ProjectRoot   string              `json:"project_root"`
	ActiveDir     string              `json:"active_dir"`
	WorkspaceRoot string              `json:"workspace_root,omitempty"`
	IsGitRepo     bool                `json:"is_git_repo"`
	Instructions  []InstructionSource `json:"instructions,omitempty"`
	Omitted       []string            `json:"omitted,omitempty"`
	Diagnostics   []Diagnostic        `json:"diagnostics,omitempty"`
	Tooling       ToolingInfo         `json:"tooling"`

	opts ResolveOptions
}

var nonGitRootMarkers = []string{
	"go.mod",
	"go.work",
	"package.json",
	"Cargo.toml",
	"pyproject.toml",
	"pom.xml",
	"build.gradle",
	"build.gradle.kts",
	"CMakeLists.txt",
	"Makefile",
}

// Resolve discovers the active project root, loads user-global and cascading
// AGENTS.md files within budget, and inspects static project tooling.
func Resolve(opts ResolveOptions) *Context {
	normOpts := normalizeResolveOptions(opts)
	ctx := &Context{
		opts: normOpts,
	}

	workRoots := canonicalizeWorkDirs(normOpts.WorkDirs)
	explicitWorkDirs := len(workRoots) > 0
	if !explicitWorkDirs && normOpts.Guard != nil {
		if pr := strings.TrimSpace(normOpts.Guard.PrimaryRoot()); pr != "" {
			workRoots = canonicalizeWorkDirs([]string{pr})
		}
	}

	confined := normOpts.ConfineWorkDir || (normOpts.Guard != nil && normOpts.Guard.Confined())

	activeDir, activeDiag := resolveActiveDir(normOpts.ActiveDir, workRoots, explicitWorkDirs, confined, normOpts.Guard)
	if activeDiag != nil {
		ctx.Diagnostics = append(ctx.Diagnostics, *activeDiag)
	}
	if activeDir == "" && len(workRoots) > 0 {
		activeDir = workRoots[0]
	}
	ctx.ActiveDir = activeDir

	// Determine the most-specific workspace root containing activeDir (supporting
	// both explicit WorkDirs and all roots registered on Guard).
	matchedRoot := containingWorkspaceRoot(workRoots, explicitWorkDirs, normOpts.Guard, activeDir)
	ctx.WorkspaceRoot = matchedRoot

	if activeDir != "" {
		stopDir := ""
		if confined && matchedRoot != "" {
			stopDir = matchedRoot
		}
		homeStop := canonicalAbsDir(normOpts.HomeDir)
		root, isGit := detectProjectRoot(activeDir, stopDir, matchedRoot, homeStop)
		ctx.ProjectRoot = root
		ctx.IsGitRepo = isGit
	}

	loadAllInstructions(ctx, normOpts, confined)
	if ctx.ProjectRoot != "" {
		ctx.Tooling = detectTooling(ctx.ProjectRoot, ctx.IsGitRepo, workRoots, explicitWorkDirs, confined, normOpts.Guard)
	}

	return ctx
}

// ForSubdir resolves project context for a cross-directory target file or
// directory under the same workspace/security options. Switching to another
// project root never carries over rules from the previous project.
func (c *Context) ForSubdir(targetPath string) *Context {
	if c == nil {
		return Resolve(ResolveOptions{ActiveDir: targetPath})
	}
	nextOpts := c.opts
	target := strings.TrimSpace(targetPath)
	if target == "" {
		return Resolve(nextOpts)
	}
	if !filepath.IsAbs(target) && c.ActiveDir != "" {
		target = filepath.Join(c.ActiveDir, target)
	}
	// Check Lstat BEFORE Stat so a symlink/junction to an outside file is NOT
	// silently replaced by its local parent directory, allowing resolveActiveDir
	// to detect and report symlink_escaped.
	if lfi, lerr := os.Lstat(target); lerr == nil {
		if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 && !lfi.IsDir() {
			target = filepath.Dir(target)
		}
	} else {
		// If the file doesn't exist yet (e.g. creating a new file in a subdir),
		// use its parent directory if that parent exists (preserving symlink
		// parents so resolveActiveDir still checks confinement).
		parent := filepath.Dir(target)
		if pLfi, pErr := os.Lstat(parent); pErr == nil {
			if pLfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || pLfi.IsDir() {
				target = parent
			}
		}
	}
	nextOpts.ActiveDir = target
	return Resolve(nextOpts)
}

func normalizeResolveOptions(opts ResolveOptions) ResolveOptions {
	out := opts
	if out.MaxTotalBytes <= 0 {
		out.MaxTotalBytes = DefaultMaxTotalBytes
	}
	if out.MaxFileBytes <= 0 {
		out.MaxFileBytes = DefaultMaxFileBytes
	}
	if out.MaxFileBytes > out.MaxTotalBytes {
		out.MaxFileBytes = out.MaxTotalBytes
	}
	out.WorkDirs = slices.Clone(opts.WorkDirs)
	return out
}

func canonicalizeWorkDirs(dirs []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(dirs))
	for _, raw := range dirs {
		c := canonicalAbsDir(raw)
		if c == "" {
			continue
		}
		key := pathFoldKey(c)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	return out
}

func canonicalAbsDir(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	abs, err := filepath.Abs(s)
	if err != nil {
		return ""
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		abs = eval
	}
	return filepath.Clean(abs)
}

func resolveActiveDir(rawActive string, workRoots []string, explicitWorkDirs bool, confined bool, guard *pathguard.PathGuard) (string, *Diagnostic) {
	raw := strings.TrimSpace(rawActive)
	if raw == "" {
		if len(workRoots) > 0 {
			return workRoots[0], nil
		}
		return "", nil
	}

	abs, err := filepath.Abs(raw)
	if err != nil {
		return fallbackWorkRoot(workRoots), &Diagnostic{
			Path:   filepath.ToSlash(raw),
			Reason: "unreadable",
			Detail: "cannot resolve active directory",
		}
	}
	abs = filepath.Clean(abs)

	resolved, isLink, evalErr := evalPathWithJunctions(abs)
	if evalErr != nil {
		if isLink {
			return fallbackWorkRoot(workRoots), &Diagnostic{
				Path:   filepath.ToSlash(raw),
				Reason: "symlink_escaped",
				Detail: "active directory symlink or junction could not be resolved",
			}
		}
		return fallbackWorkRoot(workRoots), &Diagnostic{
			Path:   filepath.ToSlash(raw),
			Reason: "unreadable",
			Detail: "active directory does not exist or is unreadable",
		}
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return fallbackWorkRoot(workRoots), &Diagnostic{
			Path:   filepath.ToSlash(raw),
			Reason: "unreadable",
			Detail: "active directory does not exist or is unreadable",
		}
	}
	if !info.IsDir() {
		resolved = filepath.Dir(resolved)
	}

	if confined && (len(workRoots) > 0 || guard != nil) && containingWorkspaceRoot(workRoots, explicitWorkDirs, guard, resolved) == "" {
		reason := "out_of_bounds"
		detail := "active directory is outside configured workspaces"
		if isLink {
			reason = "symlink_escaped"
			detail = "active directory symlink or junction escapes configured workspaces"
		}
		return fallbackWorkRoot(workRoots), &Diagnostic{
			Path:   filepath.ToSlash(raw),
			Reason: reason,
			Detail: detail,
		}
	}

	if guard != nil && confined {
		if _, _, _, gErr := guard.ResolvePathFrom(guard.PrimaryRoot(), abs, true); gErr != nil {
			reason := "out_of_bounds"
			detail := "active directory blocked by PathGuard confinement"
			if isLink {
				reason = "symlink_escaped"
				detail = "active directory symlink or junction blocked by PathGuard confinement"
			}
			return fallbackWorkRoot(workRoots), &Diagnostic{
				Path:   filepath.ToSlash(raw),
				Reason: reason,
				Detail: detail,
			}
		}
	}

	return resolved, nil
}

// containingWorkspaceRoot returns the most-specific workspace root containing
// candidate. When opts.WorkDirs was explicitly provided, those roots take
// precedence; otherwise all roots registered on guard (including secondary
// workspaces) are checked via guard.MatchRoot.
func containingWorkspaceRoot(workRoots []string, explicitWorkDirs bool, guard *pathguard.PathGuard, candidate string) string {
	if candidate == "" {
		return ""
	}
	if explicitWorkDirs {
		return mostSpecificContainingRoot(workRoots, candidate)
	}
	if guard != nil {
		if root, ok := guard.MatchRoot(candidate); ok {
			if c := canonicalAbsDir(root); c != "" {
				return c
			}
			return filepath.Clean(root)
		}
	}
	return mostSpecificContainingRoot(workRoots, candidate)
}

// evalPathWithJunctions resolves both POSIX/Windows symlinks and Windows NTFS
// directory junctions (which os.Lstat marks ModeIrregular and os.Readlink
// returns with \??\ or \\?\ prefixes), reporting whether any link was traversed.
func evalPathWithJunctions(absPath string) (resolved string, hasLink bool, err error) {
	cur := filepath.Clean(absPath)
	const maxHops = 40
	hops := 0

	for {
		vol := filepath.VolumeName(cur)
		rest := cur[len(vol):]
		root := vol
		if strings.HasPrefix(rest, string(filepath.Separator)) || strings.HasPrefix(rest, "/") {
			root += string(filepath.Separator)
			rest = strings.TrimLeft(rest, `/\`)
		}
		if rest == "" {
			return cur, hasLink, nil
		}

		parts := strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' })
		walked := root
		restarted := false
		for i, part := range parts {
			next := filepath.Join(walked, part)
			lfi, lerr := os.Lstat(next)
			if lerr != nil {
				return "", hasLink, lerr
			}
			if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				hasLink = true
				hops++
				if hops > maxHops {
					return "", true, os.ErrInvalid
				}
				target, rerr := readLinkClean(next)
				if rerr != nil {
					return "", true, rerr
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(walked, target)
				}
				if i+1 < len(parts) {
					tail := append([]string{target}, parts[i+1:]...)
					cur = filepath.Clean(filepath.Join(tail...))
				} else {
					cur = filepath.Clean(target)
				}
				restarted = true
				break
			}
			walked = next
		}
		if !restarted {
			return walked, hasLink, nil
		}
	}
}

func readLinkClean(linkPath string) (string, error) {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" {
		return target, nil
	}
	for _, prefix := range []string{`\??\`, `\\?\`} {
		if strings.HasPrefix(target, prefix) {
			rest := target[len(prefix):]
			if strings.HasPrefix(strings.ToUpper(rest), `UNC\`) {
				target = `\\` + rest[4:]
			} else {
				target = rest
			}
			break
		}
	}
	return target, nil
}

func fallbackWorkRoot(roots []string) string {
	if len(roots) > 0 {
		return roots[0]
	}
	return ""
}

func detectProjectRoot(activeDir, stopDir, matchedWorkRoot, homeStop string) (root string, isGit bool) {
	// Pass 1: Walk upward looking for a .git directory or worktree file.
	for dir := activeDir; dir != ""; {
		if hasGitMarker(dir) {
			return dir, true
		}
		if stopDir != "" && samePath(dir, stopDir) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == "" || samePath(parent, dir) {
			break
		}
		dir = parent
	}

	// Pass 2 (non-Git directory): Walk upward looking for standard project manifest
	// markers, stopping at stopDir, matchedWorkRoot (if any), or user home dir so
	// unrelated home-level dotfiles never hijack a standalone directory.
	for dir := activeDir; dir != ""; {
		if homeStop != "" && samePath(dir, homeStop) && !samePath(activeDir, homeStop) {
			break
		}
		if hasNonGitRootMarker(dir) {
			return dir, false
		}
		if stopDir != "" && samePath(dir, stopDir) {
			break
		}
		if matchedWorkRoot != "" && samePath(dir, matchedWorkRoot) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == "" || samePath(parent, dir) {
			break
		}
		dir = parent
	}

	if matchedWorkRoot != "" {
		return matchedWorkRoot, false
	}
	return activeDir, false
}

func hasGitMarker(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	return info.IsDir() || info.Mode().IsRegular()
}

func hasNonGitRootMarker(dir string) bool {
	for _, marker := range nonGitRootMarkers {
		if info, err := os.Lstat(filepath.Join(dir, marker)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func mostSpecificContainingRoot(roots []string, candidate string) string {
	if candidate == "" {
		return ""
	}
	best := ""
	bestLen := -1
	for _, r := range roots {
		if isPathWithin(r, candidate) && len(r) > bestLen {
			best = r
			bestLen = len(r)
		}
	}
	return best
}

func isPathWithin(root, candidate string) bool {
	r := filepath.Clean(root)
	c := filepath.Clean(candidate)
	if samePath(r, c) {
		return true
	}
	rel, err := filepath.Rel(r, c)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

func samePath(a, b string) bool {
	return pathFoldKey(filepath.Clean(a)) == pathFoldKey(filepath.Clean(b))
}

func pathFoldKey(p string) string {
	s := filepath.ToSlash(filepath.Clean(p))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(s)
	}
	return s
}

func displayRelPath(base, target string) string {
	if base != "" {
		if rel, err := filepath.Rel(base, target); err == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(target)
}

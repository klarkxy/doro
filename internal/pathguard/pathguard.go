package pathguard

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// ErrPathGuardDenied indicates an operation was refused by a workspace confinement
// rule or a sensitive path/file guardrail.
var ErrPathGuardDenied = errors.New("path access denied by guardrail")

var ErrPathInspection = errors.New("permission or filesystem error")

// PathOp classifies the filesystem operation being validated by PathGuard.
type PathOp string

const (
	PathOpRead   PathOp = "read"
	PathOpWrite  PathOp = "write"
	PathOpEdit   PathOp = "edit"
	PathOpRemove PathOp = "remove"
	PathOpList   PathOp = "list"
	PathOpGrep   PathOp = "grep"
	PathOpStat   PathOp = "stat"
)

func (op PathOp) isMutating() bool {
	return op == PathOpWrite || op == PathOpEdit || op == PathOpRemove
}

type cwdContextKey struct{}
type cwdProviderCtxKey struct{}

// CWDProvider exposes a live per-window working directory for context-based
// path resolution without coupling pathguard to hostcap's WindowState.
type CWDProvider interface {
	CurrentCWD() string
}

type cwdProviderEntry struct {
	provider CWDProvider
	live     bool
}

// WithLiveCWDProvider attaches a live per-VM CWD provider read by both
// CaptureCWD and CWDFromContext when no explicit WithCWD override is present.
func WithLiveCWDProvider(ctx context.Context, p CWDProvider) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, cwdProviderCtxKey{}, cwdProviderEntry{provider: p, live: true})
}

// WithFallbackCWDProvider attaches a per-session CWD provider captured by
// CaptureCWD (shadowing any outer live provider) without overriding explicit
// CWDFromContext checks.
func WithFallbackCWDProvider(ctx context.Context, p CWDProvider) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, cwdProviderCtxKey{}, cwdProviderEntry{provider: p, live: false})
}

// WithCWD returns a derived context carrying a per-session working directory for
// relative path resolution in PathGuard (allowing concurrent sessions sharing a
// module registry to remain isolated when per-window cd() is wired).
func WithCWD(ctx context.Context, dir string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	// A resolved path can legitimately end in whitespace on POSIX.
	return context.WithValue(ctx, cwdContextKey{}, dir)
}

// HasCapturedCWD reports whether ctx already carries an explicit WithCWD value.
func HasCapturedCWD(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.Value(cwdContextKey{}).(string)
	return ok
}

// CaptureCWD freezes the live window's directory for an asynchronous
// filesystem operation. It does no filesystem I/O on the JS event loop.
func CaptureCWD(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if _, ok := ctx.Value(cwdContextKey{}).(string); ok {
		return ctx
	}
	if entry, ok := ctx.Value(cwdProviderCtxKey{}).(cwdProviderEntry); ok && entry.provider != nil {
		// Before the first hostcap call an empty CWD means the configured
		// root. Capture that choice too, hiding any later binding changes.
		return WithCWD(ctx, entry.provider.CurrentCWD())
	}
	return ctx
}

// CWDFromContext returns an explicit WithCWD override or the live window cwd.
func CWDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(cwdContextKey{}).(string); ok {
		return v
	}
	if entry, ok := ctx.Value(cwdProviderCtxKey{}).(cwdProviderEntry); ok && entry.live && entry.provider != nil {
		return entry.provider.CurrentCWD()
	}
	return ""
}

// PathGuardConfig configures extensible custom sensitive-path guardrails layered
// on top of doro's built-in defaults.
type PathGuardConfig struct {
	// ProtectedPaths adds patterns blocked for all read/write/edit/remove operations.
	ProtectedPaths []string `json:"protected_paths,omitempty"`

	// ProtectedWritePaths adds patterns blocked for write/edit/remove operations.
	ProtectedWritePaths []string `json:"protected_write_paths,omitempty"`

	// AllowedPaths adds explicit allowlist patterns that override built-in and custom
	// sensitive-path rules. Allowlists never bypass --confine-workdir workspace confinement.
	AllowedPaths []string `json:"allowed_paths,omitempty"`

	// HomeDir optionally overrides os.UserHomeDir() (primarily for unit tests).
	HomeDir string `json:"-"`

	// UserConfigDir optionally overrides os.UserConfigDir() (primarily for unit tests).
	UserConfigDir string `json:"-"`
}

// PathGuard enforces optional multi-workspace confinement (--confine-workdir) and
// built-in + custom sensitive path/file guardrails across Windows and POSIX path styles.
// PathGuard is immutable after construction and safe for concurrent use across sessions.
type PathGuard struct {
	roots          []string // canonical workspace roots (roots[0] is primary)
	normRoots      []string // normalizeForMatch(r) for each root, sorted outer-first
	nestedRoots    []string // subset of normRoots nested inside another root (shares string backing)
	confineWorkDir bool

	homeDir           string
	homeSSH           string
	homeAWS           string
	homeGNUPG         string
	homeDoroSessions  string // precomputed structural path for ~/.doro/sessions
	userConfigDir     string
	doroConfigPaths   []string // precomputed structural paths for doro user config files
	systemRoots       []string
	structSystemRoots []string

	protectedRead  []guardPattern
	protectedWrite []guardPattern
	allowed        []guardPattern
}

type guardPattern struct {
	raw           string
	normalized    string // slash-normalized, expanded (~), cleaned
	structNorm    string // normalizePathForStructuralMatch(normalized)
	isDir         bool
	hasSlash      bool
	isAbs         bool
	hasWildcard   bool
	isWinStyle    bool
	segs          []string
	winSegs       []string
	dirWildSegs   []string
	starStarSegs  []string
	relDirAnySegs []string
	relDirEndSegs []string
}

const (
	maxWorkspaceLinkHops    = 40
	maxGuardPatternSegments = 64
)

// NewPathGuard constructs a PathGuard for the given workspace roots, confinement mode,
// and extensible guardrail configuration.
func NewPathGuard(workDirs []string, confineWorkDir bool, cfg PathGuardConfig) (*PathGuard, error) {
	roots, err := resolveWorkspaceRoots(workDirs, true)
	if err != nil {
		return nil, err
	}
	g := newPathGuard(roots, confineWorkDir, cfg)
	g.initNestedViews()
	return g, nil
}

// initNestedViews makes relative guardrail evaluation independent of workspace
// root ordering when one workspace root is nested inside another. Like
// ModuleReadGuard, it sorts normRoots outer-first and records the subset of
// roots nested inside another root in O(N) memory so relative rules are checked
// for every containing workspace root without weakening protection.
func (g *PathGuard) initNestedViews() {
	if len(g.normRoots) <= 1 {
		return
	}
	ordered := slices.Clone(g.normRoots)
	slices.SortFunc(ordered, func(a, b string) int {
		if c := cmp.Compare(len(a), len(b)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	g.normRoots = ordered
	if len(g.allowed) == 0 && len(g.protectedRead) == 0 && len(g.protectedWrite) == 0 {
		return
	}
	byFoldKey := make(map[string][]string, len(ordered))
	for _, root := range ordered {
		nested := false
		for parent := slashParent(root); parent != ""; parent = slashParent(parent) {
			if cands := byFoldKey[strings.ToLower(parent)]; len(cands) > 0 {
				for _, cand := range cands {
					if _, ok := relativeToPreNorm(cand, root); ok {
						nested = true
						break
					}
				}
			}
			if nested {
				break
			}
		}
		if nested {
			g.nestedRoots = append(g.nestedRoots, root)
		}
		k := strings.ToLower(root)
		byFoldKey[k] = append(byFoldKey[k], root)
	}
}

func slashParent(norm string) string {
	if norm == "" || norm == "/" {
		return ""
	}
	if len(norm) == 3 && isWindowsDrivePath(norm) && norm[2] == '/' {
		return ""
	}
	if len(norm) == 2 && isWindowsDrivePath(norm) {
		return ""
	}
	idx := strings.LastIndexByte(norm, '/')
	if idx < 0 {
		return ""
	}
	if idx == 0 {
		return "/"
	}
	parent := norm[:idx]
	if len(parent) == 2 && isWindowsDrivePath(parent) {
		return parent + "/"
	}
	return parent
}

// ResolveImplicitGuardDirs resolves the canonical HomeDir and UserConfigDir
// actually used by NewPathGuard for built-in credential/config protections and
// "~/" pattern expansion.
func ResolveImplicitGuardDirs(cfg PathGuardConfig) (homeDir, userConfigDir string) {
	homeDir = strings.TrimSpace(cfg.HomeDir)
	if homeDir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			homeDir = strings.TrimSpace(h)
		}
	}
	homeDir = canonicalizeOptionalDir(homeDir)

	userConfigDir = strings.TrimSpace(cfg.UserConfigDir)
	if userConfigDir == "" {
		if d, err := os.UserConfigDir(); err == nil {
			userConfigDir = strings.TrimSpace(d)
		}
	}
	userConfigDir = canonicalizeOptionalDir(userConfigDir)
	return homeDir, userConfigDir
}

// CanonicalizeOptionalDir normalizes an optional host base directory identically
// to PathGuard's HomeDir and UserConfigDir handling.
func CanonicalizeOptionalDir(dir string) string {
	return canonicalizeOptionalDir(dir)
}

// newPathGuard compiles rules for already canonicalized roots.
func newPathGuard(roots []string, confineWorkDir bool, cfg PathGuardConfig) *PathGuard {
	homeDir, userCfgDir := ResolveImplicitGuardDirs(cfg)

	var sysRoots []string
	for _, envKey := range []string{"SystemRoot", "WINDIR"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			norm := normalizeForMatch(v)
			if norm != "" && !slices.Contains(sysRoots, norm) {
				sysRoots = append(sysRoots, norm)
			}
		}
	}

	normRoots := make([]string, len(roots))
	for i, r := range roots {
		normRoots[i] = normalizeForMatch(r)
	}
	structSysRoots := make([]string, len(sysRoots))
	for i, sr := range sysRoots {
		structSysRoots[i] = normalizePathForStructuralMatch(sr)
	}
	var doroConfigPaths []string
	var homeSSH, homeAWS, homeGNUPG, homeDoroSessions string
	if homeDir != "" {
		homeSSH = homeDir + "/.ssh"
		homeAWS = homeDir + "/.aws"
		homeGNUPG = homeDir + "/.gnupg"
		structHome := normalizePathForStructuralMatch(homeDir)
		homeDoroSessions = structHome + "/.doro/sessions"
		doroConfigPaths = append(doroConfigPaths,
			structHome+"/.doro/config.json",
			structHome+"/.config/doro/config.json",
			structHome+"/Library/Application Support/doro/config.json",
		)
	}
	if userCfgDir != "" {
		doroConfigPaths = append(doroConfigPaths, normalizePathForStructuralMatch(userCfgDir)+"/doro/config.json")
	}

	g := &PathGuard{
		roots:             roots,
		normRoots:         normRoots,
		confineWorkDir:    confineWorkDir,
		homeDir:           homeDir,
		homeSSH:           homeSSH,
		homeAWS:           homeAWS,
		homeGNUPG:         homeGNUPG,
		homeDoroSessions:  homeDoroSessions,
		userConfigDir:     userCfgDir,
		doroConfigPaths:   doroConfigPaths,
		systemRoots:       sysRoots,
		structSystemRoots: structSysRoots,
	}

	for _, raw := range cfg.ProtectedPaths {
		if pat, ok := compileGuardPattern(raw, homeDir); ok {
			g.protectedRead = append(g.protectedRead, pat)
		}
	}
	for _, raw := range cfg.ProtectedWritePaths {
		if pat, ok := compileGuardPattern(raw, homeDir); ok {
			g.protectedWrite = append(g.protectedWrite, pat)
		}
	}
	for _, raw := range cfg.AllowedPaths {
		if pat, ok := compileGuardPattern(raw, homeDir); ok {
			g.allowed = append(g.allowed, pat)
		}
	}

	return g
}

func resolveWorkspaceRoots(workDirs []string, defaultToCWD bool) ([]string, error) {
	var inputs []string
	for _, raw := range workDirs {
		if s := strings.TrimSpace(raw); s != "" {
			inputs = append(inputs, s)
		}
	}
	if len(inputs) == 0 && defaultToCWD {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve workspace directory: %w", err)
		}
		inputs = []string{wd}
	}

	roots := make([]string, 0, len(inputs))
	seen := make(map[string]bool, len(inputs))
	for _, dir := range inputs {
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
		key := canonicalPathKey(realRoot)
		if !seen[key] {
			seen[key] = true
			roots = append(roots, realRoot)
		}
	}
	return roots, nil
}

func canonicalizeOptionalDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if isAbsolutePathLike(dir) && !filepath.IsAbs(dir) {
		return normalizeForMatch(dir)
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if eval, err := filepath.EvalSymlinks(dir); err == nil {
		dir = eval
	}
	return normalizeForMatch(dir)
}

// PrimaryRoot returns the canonical first workspace root.
func (g *PathGuard) PrimaryRoot() string {
	return g.roots[0]
}

// Roots returns a defensive copy of the canonical configured workspace roots
// in configured order (PrimaryRoot first).
func (g *PathGuard) Roots() []string {
	if g == nil {
		return nil
	}
	return slices.Clone(g.roots)
}

// HomeDir returns the canonical effective home directory compiled into g.
func (g *PathGuard) HomeDir() string {
	if g == nil {
		return ""
	}
	return g.homeDir
}

// UserConfigDir returns the canonical effective user config directory compiled into g.
func (g *PathGuard) UserConfigDir() string {
	if g == nil {
		return ""
	}
	return g.userConfigDir
}

// Confined reports whether strict multi-workspace confinement (--confine-workdir) is active.
func (g *PathGuard) Confined() bool {
	return g.confineWorkDir
}

// EffectiveCWD returns the working directory for ctx, falling back to PrimaryRoot.
// HasAllowedRules reports whether custom allowlist rules are configured.
func (g *PathGuard) HasAllowedRules() bool {
	return g != nil && len(g.allowed) > 0
}

// EffectiveCWDDir resolves an optional raw CWD override into an effective absolute directory.
func (g *PathGuard) EffectiveCWDDir(override string) string {
	return g.effectiveCWD(override)
}

// ResolvePathFrom resolves rawPath relative to an explicit cwd directory.
func (g *PathGuard) ResolvePathFrom(cwd, rawPath string, allowRoot bool) (absPath string, displayPath string, hops []string, err error) {
	return g.resolvePathFrom(cwd, rawPath, allowRoot)
}

// ResolveNativePath validates a host-native path (such as a persisted session
// CWD or resolved workspace fallback directory) without rewriting legal native
// filename characters like '\' on Unix, while still enforcing confinement,
// symlink/junction hop walking, and path syntax checks.
func (g *PathGuard) ResolveNativePath(nativePath string, allowRoot bool) (absPath string, displayPath string, hops []string, err error) {
	if strings.ContainsRune(nativePath, '\x00') {
		return "", "", nil, fmt.Errorf("%w: path %q contains NUL byte", ErrPathGuardDenied, nativePath)
	}
	if strings.TrimSpace(nativePath) == "" {
		return "", "", nil, fmt.Errorf("%w: empty path", ErrPathGuardDenied)
	}
	if err := validatePathSyntax(nativePath); err != nil {
		return "", "", nil, err
	}
	cwd := g.PrimaryRoot()
	var candidate string
	if filepath.IsAbs(nativePath) {
		candidate = filepath.Clean(nativePath)
	} else {
		candidate = filepath.Join(cwd, nativePath)
	}
	if g.confineWorkDir {
		if !filepath.IsAbs(candidate) {
			return "", "", nil, fmt.Errorf("%w: path %q is outside workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, nativePath)
		}
		resolved, linkHops, err := g.resolveConfinedWithHops(candidate, nativePath)
		if err != nil {
			return "", "", linkHops, err
		}
		if !allowRoot && g.isWorkspaceRoot(resolved) {
			return "", "", nil, fmt.Errorf("%w: path %q refers to workspace root (rule: builtin:workspace-root)", ErrPathGuardDenied, nativePath)
		}
		return resolved, g.displayPath(resolved, cwd), linkHops, nil
	}
	resolved, linkHops, err := g.resolveLinksUnconfinedWithHops(candidate, nativePath)
	if err != nil {
		return "", "", linkHops, err
	}
	if !allowRoot && (g.isWorkspaceRoot(resolved) || isFilesystemRoot(resolved)) {
		return "", "", nil, fmt.Errorf("%w: path %q refers to workspace or filesystem root (rule: builtin:workspace-root)", ErrPathGuardDenied, nativePath)
	}
	return resolved, g.displayPath(resolved, cwd), linkHops, nil
}

// CheckEntry validates a directory traversal entry against confinement and sensitive-path rules.
func (g *PathGuard) CheckEntry(fullPath string, d fs.DirEntry) (bool, error) {
	return g.checkEntry(fullPath, d)
}

// CheckUnlinkTarget validates unlinking a symlink or irregular reparse point.
func (g *PathGuard) CheckUnlinkTarget(targetPath, rawPath string) error {
	return g.checkUnlinkTarget(targetPath, rawPath)
}

// ExpandTilde expands a leading "~" using the guard's configured home directory.
func (g *PathGuard) ExpandTilde(p string) string {
	return g.expandTilde(p)
}

// MatchRoot returns the first workspace root containing candidate.
func (g *PathGuard) MatchRoot(candidate string) (string, bool) {
	return g.matchRoot(candidate)
}

// DisplayPath formats absPath for JS display relative to cwd or workspace roots.
func (g *PathGuard) DisplayPath(absPath, cwd string) string {
	return g.displayPath(absPath, cwd)
}

// SplitSlashSegments splits a slash-normalized path into non-empty segments.
func SplitSlashSegments(norm string) []string {
	return splitSlashSegments(norm)
}

// SplitPathComponents splits a path into non-empty path components.
func SplitPathComponents(p string) []string {
	return splitPathComponents(p)
}

// IsWindowsStylePath reports whether p uses Windows-style drive, UNC, or backslash syntax.
func IsWindowsStylePath(p string) bool {
	return isWindowsStylePath(p)
}

// IsWindowsDriveAbsolute reports whether p starts with a Windows drive absolute prefix (e.g. C:/ or C:\).
func IsWindowsDriveAbsolute(p string) bool {
	return isWindowsDriveAbsolute(p)
}

func (g *PathGuard) EffectiveCWD(ctx context.Context) string {
	return g.effectiveCWD(CWDFromContext(ctx))
}

func (g *PathGuard) effectiveCWD(override string) string {
	if override != "" {
		if abs, err := filepath.Abs(override); err == nil {
			if eval, err := filepath.EvalSymlinks(abs); err == nil {
				abs = eval
			}
			if !g.confineWorkDir {
				return abs
			}
			if _, ok := g.matchRoot(abs); ok {
				return abs
			}
		}
	}
	return g.roots[0]
}

// ResolvePath resolves rawPath relative to PrimaryRoot.
func (g *PathGuard) ResolvePath(rawPath string, allowRoot bool) (absPath string, displayPath string, err error) {
	return g.ResolvePathCtx(context.Background(), rawPath, allowRoot)
}

// ResolvePathCtx resolves rawPath to an absolute host path and a safe display path
// using the per-call working directory from ctx (defaulting to PrimaryRoot).
// When ConfineWorkDir is enabled, rawPath (including all symlinks and Windows
// NTFS junctions) must stay within the union of configured workspace roots and
// errors wrap ErrPathGuardDenied without exposing host root paths.
func (g *PathGuard) ResolvePathCtx(ctx context.Context, rawPath string, allowRoot bool) (absPath string, displayPath string, err error) {
	absPath, displayPath, _, err = g.ResolvePathWithHopsCtx(ctx, rawPath, allowRoot)
	return absPath, displayPath, err
}

// ResolvePathWithHopsCtx resolves rawPath like ResolvePathCtx and additionally
// returns any intermediate symlink/junction hop paths encountered so callers can
// pass them into CheckOperationWithHops (preventing chained-symlink bypasses).
func (g *PathGuard) ResolvePathWithHopsCtx(ctx context.Context, rawPath string, allowRoot bool) (absPath string, displayPath string, hops []string, err error) {
	absPath, displayPath, hops, err = g.resolvePathFrom(g.EffectiveCWD(ctx), rawPath, allowRoot)
	if err != nil {
		// Partial hops are only used internally to classify glob exclusions.
		return "", "", nil, err
	}
	return absPath, displayPath, hops, nil
}

// resolvePathFrom takes a cwd already resolved by this guard. All target
// checks still run on each invocation, including intermediate link checks.
func (g *PathGuard) resolvePathFrom(cwd, rawPath string, allowRoot bool) (absPath string, displayPath string, hops []string, err error) {
	if strings.ContainsRune(rawPath, '\x00') {
		return "", "", nil, fmt.Errorf("%w: path %q contains NUL byte", ErrPathGuardDenied, rawPath)
	}

	if strings.TrimSpace(rawPath) == "" || rawPath == "." {
		if !allowRoot && g.isWorkspaceRoot(cwd) {
			return "", "", nil, fmt.Errorf("%w: path %q refers to workspace root (rule: builtin:workspace-root)", ErrPathGuardDenied, rawPath)
		}
		return cwd, g.displayPath(cwd, cwd), nil, nil
	}

	if err := validatePathSyntax(rawPath); err != nil {
		return "", "", nil, err
	}

	expanded := g.expandWorkspaceAlias(g.expandTilde(rawPath), cwd)
	candidate := resolveCandidatePath(expanded, cwd)

	if g.confineWorkDir {
		if !filepath.IsAbs(candidate) {
			return "", "", nil, fmt.Errorf("%w: path %q is outside workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
		}
		resolved, linkHops, err := g.resolveConfinedWithHops(candidate, rawPath)
		if err != nil {
			return "", "", linkHops, err
		}
		if !allowRoot && g.isWorkspaceRoot(resolved) {
			return "", "", nil, fmt.Errorf("%w: path %q refers to workspace root (rule: builtin:workspace-root)", ErrPathGuardDenied, rawPath)
		}
		return resolved, g.displayPath(resolved, cwd), linkHops, nil
	}

	resolved, linkHops, err := g.resolveLinksUnconfinedWithHops(candidate, rawPath)
	if err != nil {
		return "", "", linkHops, err
	}
	if !allowRoot && (g.isWorkspaceRoot(resolved) || isFilesystemRoot(resolved)) {
		return "", "", nil, fmt.Errorf("%w: path %q refers to workspace or filesystem root (rule: builtin:workspace-root)", ErrPathGuardDenied, rawPath)
	}
	return resolved, g.displayPath(resolved, cwd), linkHops, nil
}

// ResolveLeafPath resolves the parent directory of rawPath without following a
// symlink or NTFS junction at the final component itself.
func (g *PathGuard) ResolveLeafPath(rawPath string) (absPath string, displayPath string, err error) {
	return g.ResolveLeafPathCtx(context.Background(), rawPath)
}

// ResolveLeafPathCtx resolves the parent directory of rawPath using ctx's working
// directory without following a symlink or NTFS junction at the final component
// itself (used by fs.remove). It also blocks removing workspace roots, ancestors
// of configured workspaces, the user's home directory, and filesystem roots.
func (g *PathGuard) ResolveLeafPathCtx(ctx context.Context, rawPath string) (absPath string, displayPath string, err error) {
	absPath, displayPath, _, err = g.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	return absPath, displayPath, err
}

// ResolveLeafPathWithHopsCtx resolves the parent directory of rawPath like
// ResolveLeafPathCtx and also returns any intermediate symlink hops traversed
// along the parent chain so fs.remove can validate them with CheckOperationWithHops.
func (g *PathGuard) ResolveLeafPathWithHopsCtx(ctx context.Context, rawPath string) (absPath string, displayPath string, hops []string, err error) {
	if strings.ContainsRune(rawPath, '\x00') {
		return "", "", nil, fmt.Errorf("%w: path %q contains NUL byte", ErrPathGuardDenied, rawPath)
	}
	cwd := g.EffectiveCWD(ctx)
	if strings.TrimSpace(rawPath) == "" || rawPath == "." {
		return "", "", nil, fmt.Errorf("%w: path %q refers to workspace root (rule: builtin:workspace-root)", ErrPathGuardDenied, rawPath)
	}
	if err := validatePathSyntax(rawPath); err != nil {
		return "", "", nil, err
	}

	expanded := g.expandWorkspaceAlias(g.expandTilde(rawPath), cwd)
	candidate := resolveCandidatePath(expanded, cwd)

	if err := g.checkNotProtectedAncestor(candidate, rawPath); err != nil {
		return "", "", nil, err
	}

	resolveParent := g.resolveLinksUnconfinedWithHops
	if g.confineWorkDir {
		if !filepath.IsAbs(candidate) {
			return "", "", nil, fmt.Errorf("%w: path %q is outside workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
		}
		resolveParent = g.resolveConfinedWithHops
	}

	resolvedParent, parentHops, err := resolveParent(filepath.Dir(candidate), rawPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// There is no resolved parent. Only the caller's display name is
			// meaningful for the missing result, never a path for removal.
			return "", g.displayPath(candidate, cwd), parentHops, err
		}
		return "", "", nil, err
	}
	leaf := filepath.Base(candidate)
	if leaf == "" || leaf == "." || leaf == ".." {
		return "", "", nil, fmt.Errorf("%w: path %q is invalid", ErrPathGuardDenied, rawPath)
	}
	target := filepath.Join(resolvedParent, leaf)
	if g.confineWorkDir {
		if _, ok := g.matchRoot(target); !ok {
			return "", "", nil, fmt.Errorf("%w: path %q escapes workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
		}
	}
	if err := g.checkNotProtectedAncestor(target, rawPath); err != nil {
		return "", "", nil, err
	}
	return target, g.displayPath(target, cwd), parentHops, nil
}

// ResolveLeafStatPathWithHopsCtx resolves rawPath for read-only metadata
// operations (such as lstat) without following a symlink or NTFS junction at
// the final component itself. Unlike ResolveLeafPathWithHopsCtx (which blocks
// removing "." and workspace/home/filesystem roots), this allows inspecting
// "." and workspace roots while still enforcing parent symlink hop resolution
// and workspace confinement.
func (g *PathGuard) ResolveLeafStatPathWithHopsCtx(ctx context.Context, rawPath string) (absPath string, displayPath string, hops []string, err error) {
	if strings.ContainsRune(rawPath, '\x00') {
		return "", "", nil, fmt.Errorf("%w: path %q contains NUL byte", ErrPathGuardDenied, rawPath)
	}
	cwd := g.EffectiveCWD(ctx)
	if strings.TrimSpace(rawPath) == "" || rawPath == "." {
		return cwd, g.displayPath(cwd, cwd), nil, nil
	}
	if err := validatePathSyntax(rawPath); err != nil {
		return "", "", nil, err
	}

	expanded := g.expandWorkspaceAlias(g.expandTilde(rawPath), cwd)
	candidate := resolveCandidatePath(expanded, cwd)

	if g.confineWorkDir && !filepath.IsAbs(candidate) {
		return "", "", nil, fmt.Errorf("%w: path %q is outside workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
	}

	if g.isWorkspaceRoot(candidate) {
		return candidate, g.displayPath(candidate, cwd), nil, nil
	}

	parent := filepath.Dir(candidate)
	if parent == candidate {
		// Filesystem root itself (e.g. "/" or "C:\").
		if g.confineWorkDir {
			if _, ok := g.matchRoot(candidate); !ok {
				return "", "", nil, fmt.Errorf("%w: path %q escapes workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
			}
		}
		return candidate, g.displayPath(candidate, cwd), nil, nil
	}

	resolveParent := g.resolveLinksUnconfinedWithHops
	if g.confineWorkDir {
		resolveParent = g.resolveConfinedWithHops
	}

	resolvedParent, parentHops, err := resolveParent(parent, rawPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", g.displayPath(candidate, cwd), parentHops, err
		}
		return "", "", nil, err
	}
	leaf := filepath.Base(candidate)
	if leaf == "" || leaf == "." || leaf == ".." {
		return "", "", nil, fmt.Errorf("%w: path %q is invalid", ErrPathGuardDenied, rawPath)
	}
	target := filepath.Join(resolvedParent, leaf)
	if g.confineWorkDir {
		if _, ok := g.matchRoot(target); !ok {
			return "", "", nil, fmt.Errorf("%w: path %q escapes workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
		}
	}
	return target, g.displayPath(target, cwd), parentHops, nil
}

func (g *PathGuard) checkNotProtectedAncestor(target, rawPath string) error {
	if isFilesystemRoot(target) {
		return fmt.Errorf("%w: refusing to remove filesystem root %q (rule: builtin:system-dir)", ErrPathGuardDenied, rawPath)
	}
	normTarget := normalizePathForStructuralMatch(target)
	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin" || isWindowsStylePath(normTarget)
	for _, r := range g.roots {
		if isNormWithin(normTarget, normalizePathForStructuralMatch(r), fold) {
			return fmt.Errorf("%w: refusing to remove workspace root or ancestor %q (rule: builtin:workspace-root)", ErrPathGuardDenied, rawPath)
		}
	}
	if g.homeDir != "" && isNormWithin(normTarget, normalizePathForStructuralMatch(g.homeDir), fold) {
		return fmt.Errorf("%w: refusing to remove home directory or ancestor %q (rule: builtin:home-dir)", ErrPathGuardDenied, rawPath)
	}
	return nil
}

// CheckRemoveTree walks a directory target without following symlinks (matching
// os.RemoveAll semantics) and verifies that no descendant hits a sensitive-path
// or write-protection guardrail before any file is deleted. Fails closed on
// walk errors or context cancellation.
func (g *PathGuard) CheckRemoveTree(ctx context.Context, targetPath string) error {
	cwd := g.EffectiveCWD(ctx)
	return filepath.WalkDir(targetPath, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return fmt.Errorf("%w: cannot inspect directory tree before remove (%q): permission or filesystem error", ErrPathGuardDenied, g.displayPath(path, cwd))
		}
		if path == targetPath {
			return nil
		}
		if err := g.checkNotProtectedAncestor(path, g.displayPath(path, cwd)); err != nil {
			return err
		}
		if err := g.CheckOperation(PathOpRemove, path, path, g.displayPath(path, cwd)); err != nil {
			return err
		}
		return nil
	})
}

// CheckOperation evaluates built-in and custom sensitive-path guardrails for op
// against both rawPath (as supplied by caller) and absPath (resolved on host).
// Refusal errors wrap ErrPathGuardDenied and clearly identify the triggered rule
// without leaking secret values or host workspace roots when confined.
func (g *PathGuard) CheckOperation(op PathOp, rawPath, absPath, displayPath string) error {
	return g.CheckOperationWithHops(op, rawPath, absPath, displayPath, nil)
}

// CheckOperationWithHops evaluates built-in and custom sensitive-path guardrails
// against absPath, rawPath, and any intermediate symlink hop paths encountered
// during resolution (preventing bypasses when a sensitive path itself is a symlink).
func (g *PathGuard) CheckOperationWithHops(op PathOp, rawPath, absPath, displayPath string, hopPaths []string) error {
	if op == PathOpStat {
		return nil
	}
	label := displayPath
	if label == "" {
		label = rawPath
	}
	candidates := g.guardCandidates(rawPath, absPath, hopPaths)
	if err := g.checkOperationCandidates(op, label, candidates); err != nil {
		return err
	}
	if len(g.nestedRoots) == 0 || len(candidates) == 0 {
		return nil
	}
	var viewCandidates []guardCandidate
	for _, nestedRoot := range g.nestedRoots {
		matched := false
		for i := range candidates {
			if _, ok := relativeToPreNorm(nestedRoot, candidates[i].full); ok {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if viewCandidates == nil {
			viewCandidates = make([]guardCandidate, len(candidates))
		}
		copy(viewCandidates, candidates)
		for i := range viewCandidates {
			if relFromNested, ok := relativeToPreNorm(nestedRoot, viewCandidates[i].full); ok {
				viewCandidates[i].rel = relFromNested
				viewCandidates[i].relSegsPlain = nil
				viewCandidates[i].relSegsPlainSet = false
				viewCandidates[i].relSegsWin = nil
				viewCandidates[i].relSegsWinSet = false
			}
		}
		if err := g.checkOperationCandidates(op, label, viewCandidates); err != nil {
			return err
		}
	}
	return nil
}

func (g *PathGuard) checkOperationCandidates(op PathOp, label string, candidates []guardCandidate) error {

	// 1. Explicit allowlist overrides built-in & custom sensitive-path rules
	// (confinement was already enforced prior to CheckOperation).
	// Evaluate allowlist ONLY against the canonical resolved target (candidates[0])
	// so a symlink placed inside an allowlisted directory cannot bypass protection
	// of its real target.
	if len(candidates) > 0 && g.matchesAnyPattern(g.allowed, &candidates[0]) {
		return nil
	}

	// 2. Custom protected read/write paths (all ops).
	for i := range g.protectedRead {
		pat := &g.protectedRead[i]
		for j := range candidates {
			if g.matchesPattern(pat, &candidates[j]) {
				return fmt.Errorf("%w: refusing to %s %q (rule: custom:protected-path:%s)", ErrPathGuardDenied, op, label, pat.raw)
			}
		}
	}

	// 3. Custom write-only protected paths (write/edit/remove).
	if op.isMutating() {
		for i := range g.protectedWrite {
			pat := &g.protectedWrite[i]
			for j := range candidates {
				if g.matchesPattern(pat, &candidates[j]) {
					return fmt.Errorf("%w: refusing to %s %q (rule: custom:protected-write:%s)", ErrPathGuardDenied, op, label, pat.raw)
				}
			}
		}
	}

	// 4. Built-in read+write sensitive path rules (apply to read, write, edit, remove,
	// direct list/grep).
	for j := range candidates {
		if rule := g.matchBuiltinSensitive(&candidates[j]); rule != "" {
			return fmt.Errorf("%w: refusing to %s %q (rule: %s)", ErrPathGuardDenied, op, label, rule)
		}
	}

	// 5. Built-in write/delete protection (.git internals, critical OS system dirs).
	if op.isMutating() {
		for j := range candidates {
			if rule := g.matchBuiltinWriteProtected(&candidates[j]); rule != "" {
				return fmt.Errorf("%w: refusing to %s %q (rule: %s)", ErrPathGuardDenied, op, label, rule)
			}
		}
	}

	return nil
}

// IsSensitiveForTraversal reports whether absPath is blocked for read access by
// guardrails (used to silently skip sensitive files/dirs during recursive fs.list
// and fs.grep rather than leaking contents or aborting the entire walk).
func (g *PathGuard) IsSensitiveForTraversal(absPath string) bool {
	// Fast path skips redundant rawPath normalization when absPath is a clean local
	// path whose cleanGuardRawPath would be identical to normalizeForMatch(absPath).
	// UNC paths (// or \\), tilde prefixes, and ".." segments fall back to full
	// rawPath candidate generation for exact parity with CheckOperation.
	if strings.HasPrefix(absPath, "//") || strings.HasPrefix(absPath, `\\`) ||
		strings.HasPrefix(absPath, "~") || strings.Contains(absPath, "..") {
		return g.CheckOperationWithHops(PathOpRead, absPath, absPath, absPath, nil) != nil
	}
	return g.CheckOperationWithHops(PathOpRead, "", absPath, absPath, nil) != nil
}

// EntryAllowed reports whether a directory entry discovered while walking
// is permitted under current confinement rules.
//
// Callers must walk from a root already verified by resolvePathFrom or
// effectiveCWD and must not descend into symlink or junction directories.
func (g *PathGuard) EntryAllowed(fullPath string, d fs.DirEntry) bool {
	ok, _ := g.checkEntry(fullPath, d)
	return ok
}

// Explicit exclusions do not affect completeness. A failed filesystem probe
// means the caller cannot know whether all eligible entries were enumerated.
func (g *PathGuard) checkEntry(fullPath string, d fs.DirEntry) (bool, error) {
	isLink := d.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0
	if g.confineWorkDir {
		if _, ok := g.matchRoot(fullPath); !ok {
			return false, nil
		}
	}
	if !isLink {
		return true, nil
	}
	if validatePathSyntax(fullPath) != nil {
		return false, nil
	}

	// WalkDir/ReadDir already supplied a native path. Re-parsing it as
	// user input can change which link is checked (e.g. '\' on Unix).
	resolve := g.resolveLinksWithinRootsWithHops
	if !g.confineWorkDir {
		resolve = g.resolveLinksUnconfinedWithHops
	}
	target, hops, err := resolve(fullPath, d.Name())
	if err != nil {
		if g.confineWorkDir && errors.Is(err, ErrPathGuardDenied) {
			return false, nil
		}
		// A protected hop excludes the entry only if the unknown final
		// target cannot override that denial. Never allow a failed lookup.
		if len(g.allowed) == 0 {
			for _, hop := range hops {
				if g.IsSensitiveForTraversal(hop) {
					return false, nil
				}
			}
		}
		return false, err
	}
	if g.CheckOperationWithHops(PathOpRead, fullPath, target, fullPath, hops) != nil {
		return false, nil
	}
	return true, nil
}

// CheckLinkTargetConfined verifies that an existing symlink/junction at targetPath
// stays within configured roots when ConfineWorkDir is enabled.
func (g *PathGuard) CheckLinkTargetConfined(targetPath, rawPath string) error {
	if !g.confineWorkDir {
		return nil
	}
	_, err := g.resolveLinksWithinRoots(targetPath, rawPath)
	return err
}

func (g *PathGuard) resolveConfinedWithHops(candidate, rawPath string) (string, []string, error) {
	mapped := g.canonicalizePrefixToRoot(candidate)
	resolved, hops, err := g.resolveLinksWithinRootsWithHops(mapped, rawPath)
	if err != nil {
		return "", hops, err
	}
	if _, ok := g.matchRoot(resolved); !ok {
		return "", nil, fmt.Errorf("%w: path %q escapes workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
	}
	return resolved, hops, nil
}

// canonicalizePrefixToRoot resolves symlinked host ancestors above a workspace root
// (such as macOS /var -> /private/var or Windows 8.3 paths) so a legitimate absolute
// path into a configured workspace maps cleanly onto its canonical root before
// strict component-by-component confinement walking begins.
func (g *PathGuard) canonicalizePrefixToRoot(candidate string) string {
	if _, ok := g.matchRoot(candidate); ok {
		return candidate
	}
	cur := filepath.Clean(candidate)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if _, ok := g.matchRoot(resolved); ok {
				out := resolved
				for i := len(tail) - 1; i >= 0; i-- {
					out = filepath.Join(out, tail[i])
				}
				return out
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
	return candidate
}

func resolveCandidatePath(expanded, cwd string) string {
	if isAbsolutePathLike(expanded) {
		slashed := strings.ReplaceAll(expanded, `\`, `/`)
		// On Windows, a root-relative path without a drive letter (e.g. "\Windows\win.ini"
		// or "/Windows/win.ini") resolves against the current drive root; anchor it to cwd's
		// volume explicitly so CheckOperation and OS calls evaluate the exact same drive path.
		if runtime.GOOS == "windows" && strings.HasPrefix(slashed, "/") && !strings.HasPrefix(slashed, "//") {
			if vol := filepath.VolumeName(cwd); vol != "" {
				return filepath.Clean(vol + filepath.FromSlash(slashed))
			}
		}
		return filepath.Clean(filepath.FromSlash(slashed))
	}
	normalized := filepath.FromSlash(strings.ReplaceAll(expanded, `\`, `/`))
	return filepath.Join(cwd, normalized)
}

// resolveLinksWithinRoots walks candidate component-by-component starting from its
// matching workspace root, resolving both POSIX/Windows symlinks (os.ModeSymlink)
// and Windows NTFS directory junctions / reparse points (fs.ModeIrregular via os.Readlink).
// Any link target escaping the union of configured workspace roots is rejected
// with ErrPathGuardDenied without leaking host root paths.
func (g *PathGuard) resolveLinksWithinRoots(candidate, rawPath string) (string, error) {
	resolved, _, err := g.resolveLinksWithinRootsWithHops(candidate, rawPath)
	return resolved, err
}

func (g *PathGuard) resolveLinksWithinRootsWithHops(candidate, rawPath string) (string, []string, error) {
	return g.walkConfinedLinks(candidate, rawPath, false)
}

// checkUnlinkTarget checks the link's confinement without using its destination
// for I/O. Only this check may continue past a missing or non-directory
// component before "..".
func (g *PathGuard) checkUnlinkTarget(targetPath, rawPath string) error {
	if !g.confineWorkDir {
		return nil
	}
	_, _, err := g.walkConfinedLinks(targetPath, rawPath, true)
	return err
}

func (g *PathGuard) walkConfinedLinks(candidate, rawPath string, unlinkOnly bool) (string, []string, error) {
	root, ok := g.matchRoot(candidate)
	if !ok {
		return "", nil, fmt.Errorf("%w: path %q escapes workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
	}
	if canonicalPathKey(candidate) == canonicalPathKey(root) {
		return root, nil, nil
	}

	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return "", nil, fmt.Errorf("%w: path %q escapes workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
	}
	remaining := splitPathComponents(rel)
	cur := root
	hops := 0
	var hopPaths []string
	// Count suffixes from the end so nested link expansion cannot move
	// the boundary between a link target and its caller's path.
	var linkEnds []int

walk:
	for len(remaining) > 0 {
		for len(linkEnds) > 0 && len(remaining) <= linkEnds[len(linkEnds)-1] {
			linkEnds = linkEnds[:len(linkEnds)-1]
		}
		part := remaining[0]
		remaining = remaining[1:]
		// A directory suffix adds no name to confine. Unlinking the link
		// does not require its checked destination to be a directory.
		if unlinkOnly && (part == "" || part == ".") {
			continue
		}
		next, err := joinLinkComponents(rawPath, cur, part)
		if err != nil {
			return "", hopPaths, err
		}
		if _, ok := g.matchRoot(next); !ok {
			// As with a leading "../sibling", switch directly between
			// configured roots. Never probe the common parent or allow a
			// caller's suffix to rescue a link ending outside the roots.
			if part == ".." && len(linkEnds) > 0 && len(remaining) > linkEnds[len(linkEnds)-1] {
				for _, sibling := range g.roots {
					if sibling == cur || filepath.Dir(sibling) != next || filepath.Base(sibling) != remaining[0] {
						continue
					}
					// A configured root replaced by a link is no longer a
					// safe starting point, especially for a missing leaf.
					info, err := os.Lstat(sibling)
					if err != nil {
						return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, ErrPathInspection)
					}
					if !info.IsDir() || info.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
						break
					}
					hopPaths = append(hopPaths, sibling)
					cur, remaining = sibling, remaining[1:]
					continue walk
				}
			}
			return "", nil, fmt.Errorf("%w: path %q escapes workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
		}

		linfo, err := os.Lstat(next)
		if errors.Is(err, fs.ErrPermission) {
			return "", hopPaths, pathPermissionError(rawPath, err)
		}
		if unlinkOnly && (errors.Is(err, fs.ErrNotExist) ||
			(err == nil && linfo.Mode().IsRegular() && slices.Contains(remaining, ".."))) {
			// Skip just the unreachable subtree. If ".." returns to cur,
			// resume the normal link and root checks on the remaining path.
			// In particular, missing/../outside-link must still be denied.
			for depth := 1; depth > 0 && len(remaining) > 0; remaining = remaining[1:] {
				switch remaining[0] {
				case "..":
					depth--
				case "", ".":
				default:
					depth++
				}
			}
			continue
		}
		if err != nil {
			if errors.Is(err, syscall.ENOTDIR) {
				return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, syscall.ENOTDIR)
			}
			if isInvalidPathNameNotExist(err) {
				return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, fs.ErrNotExist)
			}
			if os.IsNotExist(err) {
				if slices.Contains(remaining, "..") {
					return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, fs.ErrNotExist)
				}
				finalPath, err := joinLinkComponents(rawPath, next, remaining...)
				if err != nil {
					return "", hopPaths, err
				}
				if _, ok := g.matchRoot(finalPath); !ok {
					return "", nil, fmt.Errorf("%w: path %q escapes workspace (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
				}
				return finalPath, hopPaths, nil
			}
			return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, ErrPathInspection)
		}

		if linfo.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
			hops++
			if hops > maxWorkspaceLinkHops {
				return "", nil, fmt.Errorf("%w: path %q exceeded maximum symlink depth (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
			}
			hopPaths = append(hopPaths, next)
			target, rlErr := readLinkClean(next)
			if rlErr != nil {
				return "", nil, fmt.Errorf("%w: path %q is an unresolvable symlink (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
			}
			target, guardPath, tail := splitLinkTarget(cur, target)
			hopPaths = append(hopPaths, guardPath)
			// An in-workspace target can itself be a link. Walk its remaining
			// components so every intermediate name reaches the guard.
			if _, inside := g.matchRoot(target); !inside {
				target = g.canonicalizePrefixToRoot(target)
			}
			targetRoot, inAny := g.matchRoot(target)
			if !inAny {
				return "", nil, fmt.Errorf("%w: path %q escapes workspace via symlink (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
			}
			targetRel, relErr := filepath.Rel(targetRoot, target)
			if relErr != nil {
				return "", nil, fmt.Errorf("%w: path %q escapes workspace via symlink (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
			}
			cur = targetRoot
			targetParts := splitPathComponents(targetRel)
			if len(tail) > 0 && len(g.roots) > 1 {
				linkEnds = append(linkEnds, len(remaining))
			}
			targetParts = append(targetParts, tail...)
			remaining = append(targetParts, remaining...)
			continue
		}

		if !linfo.IsDir() && slices.Contains(remaining, "..") {
			return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, syscall.ENOTDIR)
		}
		cur = next
	}

	if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
		if _, inAny := g.matchRoot(resolved); !inAny {
			return "", nil, fmt.Errorf("%w: path %q escapes workspace via symlink (rule: builtin:confine-workdir)", ErrPathGuardDenied, rawPath)
		}
		cur = resolved
	}
	return cur, hopPaths, nil
}

// resolveLinksUnconfinedWithHops walks candidate component-by-component using
// Lstat and Readlink so symlinks and Windows NTFS junctions are resolved at
// every existing component — INCLUDING dangling leaf symlinks and chained links.
// Every intermediate hop path is recorded so PathGuard catches sensitive targets
// even when a sensitive file itself is a symlink to another location.
func (g *PathGuard) resolveLinksUnconfinedWithHops(candidate, rawPath string) (string, []string, error) {
	cleaned := filepath.Clean(candidate)
	if !filepath.IsAbs(cleaned) {
		return cleaned, nil, nil
	}

	root, remaining := splitRootAndComponents(cleaned)
	if root == "" {
		return cleaned, nil, nil
	}
	cur := root
	hops := 0
	var hopPaths []string

	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]
		next, err := joinLinkComponents(rawPath, cur, part)
		if err != nil {
			return "", hopPaths, err
		}

		// ReadDir can supply a link name even when search permission is
		// missing for the very first Lstat, before we have recorded a hop.
		linfo, err := os.Lstat(next)
		if errors.Is(err, fs.ErrPermission) {
			return "", hopPaths, pathPermissionError(rawPath, err)
		}
		if err != nil {
			// Only a missing suffix can be created. Even the first lookup
			// of a link named by ReadDir can fail before a hop is recorded.
			if errors.Is(err, syscall.ENOTDIR) {
				return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, syscall.ENOTDIR)
			}
			if isInvalidPathNameNotExist(err) {
				return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, fs.ErrNotExist)
			}
			if !os.IsNotExist(err) {
				return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, ErrPathInspection)
			}
			if slices.Contains(remaining, "..") {
				return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, fs.ErrNotExist)
			}
			finalPath, err := joinLinkComponents(rawPath, next, remaining...)
			if err != nil {
				return "", hopPaths, err
			}
			return finalPath, hopPaths, nil
		}

		if linfo.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
			hops++
			if hops > maxWorkspaceLinkHops {
				return "", nil, fmt.Errorf("%w: path %q exceeded maximum symlink depth", ErrPathGuardDenied, rawPath)
			}
			hopPaths = append(hopPaths, next)
			target, rlErr := readLinkClean(next)
			if rlErr != nil {
				return "", nil, fmt.Errorf("%w: path %q is an unresolvable symlink", ErrPathGuardDenied, rawPath)
			}
			target, guardPath, tail := splitLinkTarget(cur, target)
			hopPaths = append(hopPaths, guardPath)
			targetRoot, targetParts := splitRootAndComponents(target)
			if targetRoot == "" {
				return target, hopPaths, nil
			}
			cur = targetRoot
			targetParts = append(targetParts, tail...)
			remaining = append(targetParts, remaining...)
			continue
		}

		if !linfo.IsDir() && slices.Contains(remaining, "..") {
			return "", hopPaths, fmt.Errorf("access path %q: %w", rawPath, syscall.ENOTDIR)
		}
		cur = next
	}

	if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
		cur = resolved
	}
	return cur, hopPaths, nil
}

// isInvalidPathNameNotExist reports Windows Win32 invalid-filename errors
// (ERROR_INVALID_NAME=123, ERROR_BAD_PATHNAME=161, ERROR_FILENAME_EXCED_RANGE=206)
// that Node.js/libuv maps to ENOENT (e.g. globby stat'ing glob patterns like "**/*.js").
func isInvalidPathNameNotExist(err error) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.Errno(123), syscall.Errno(161), syscall.Errno(206):
			return true
		}
	}
	return false
}

// Keep both the inspection failure used by traversal and the permission
// errno for direct operations. Wrapping os.PathError would reveal the host path.
func pathPermissionError(rawPath string, err error) error {
	cause := fs.ErrPermission
	var errno syscall.Errno
	if errors.As(err, &errno) {
		cause = errno
	}
	return fmt.Errorf("access path %q: %w: %w", rawPath, ErrPathInspection, cause)
}

// Join discards "..", "." and a trailing slash. Replay their directory
// requirements even in a missing suffix, where we normally permit creation.
// Looking up "." checks search permission (including ACLs) without requiring
// read permission or probing a parent outside the workspace.
func joinLinkComponents(rawPath, dir string, parts ...string) (string, error) {
	for _, part := range parts {
		if runtime.GOOS != "windows" && (part == ".." || part == "." || part == "") {
			probe := dir + "/"
			if part != "" {
				probe += "."
			}
			if _, err := os.Stat(probe); err != nil {
				cause := ErrPathInspection
				switch {
				case errors.Is(err, syscall.ENOTDIR):
					cause = syscall.ENOTDIR
				case errors.Is(err, fs.ErrNotExist):
					cause = fs.ErrNotExist
				case errors.Is(err, fs.ErrPermission):
					return "", pathPermissionError(rawPath, err)
				}
				return "", fmt.Errorf("access path %q: %w", rawPath, cause)
			}
		}
		dir = filepath.Join(dir, part)
	}
	return dir, nil
}

// splitLinkTarget separates the part safe to clean from parent steps that must
// wait for the directory before them to resolve. A leading ".." is relative
// to an already resolved directory. Keep the full lexical name for guard
// checks only, even when it differs from the filesystem destination.
func splitLinkTarget(dir, target string) (prefix, guardPath string, tail []string) {
	absolute := filepath.IsAbs(target)
	if absolute {
		guardPath = filepath.Clean(target)
	} else {
		guardPath = filepath.Join(dir, target)
	}
	// Keep the last directory step across nested link expansions. A bare
	// trailing slash requires a directory; an explicit dot also searches it.
	var suffix []string
	if runtime.GOOS != "windows" {
		switch {
		case strings.HasSuffix(strings.TrimRight(target, "/"), "/."):
			suffix = []string{"."}
		case strings.HasSuffix(target, "/"):
			suffix = []string{""}
		}
	}
	if !strings.Contains(target, "..") {
		return guardPath, guardPath, suffix
	}

	var parts []string
	if absolute {
		dir, parts = splitRootAndComponents(target)
	} else {
		parts = splitPathComponents(target)
	}
	for len(parts) > 0 && parts[0] == ".." {
		dir = filepath.Dir(dir)
		parts = parts[1:]
	}
	if i := slices.Index(parts, ".."); i >= 0 {
		return filepath.Join(dir, filepath.Join(parts[:i]...)), guardPath, append(parts[i:], suffix...)
	}
	return guardPath, guardPath, suffix
}

func readLinkClean(linkPath string) (string, error) {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" {
		// On Unix these prefixes are literal bytes in the target name.
		return target, nil
	}
	// Strip Windows NT object manager / extended-length prefixes (\??\ or \\?\)
	// returned by NTFS junctions so subsequent filepath operations stay clean.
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

func splitRootAndComponents(absCleaned string) (string, []string) {
	vol := filepath.VolumeName(absCleaned)
	rest := absCleaned[len(vol):]
	if strings.HasPrefix(rest, string(filepath.Separator)) || strings.HasPrefix(rest, "/") {
		root := vol + string(filepath.Separator)
		if runtime.GOOS == "windows" {
			rest = strings.TrimLeft(rest, `/\`)
		} else {
			rest = strings.TrimLeft(rest, "/")
		}
		if rest == "" {
			return root, nil
		}
		return root, splitPathComponents(rest)
	}
	return "", nil
}

func (g *PathGuard) expandTilde(p string) string {
	if g.homeDir == "" {
		return p
	}
	if p == "~" {
		return filepath.FromSlash(g.homeDir)
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		rest := p[2:]
		return filepath.Join(filepath.FromSlash(g.homeDir), filepath.FromSlash(strings.ReplaceAll(rest, `\`, `/`)))
	}
	return p
}

// matchRoot returns the most specific configured workspace root containing candidate.
func (g *PathGuard) matchRoot(candidate string) (string, bool) {
	best := ""
	for _, r := range g.roots {
		if isWithinDir(r, candidate) && len(r) > len(best) {
			best = r
		}
	}
	return best, best != ""
}

func (g *PathGuard) expandWorkspaceAlias(p, cwd string) string {
	if !g.confineWorkDir || !strings.HasPrefix(p, "workspace[") {
		return p
	}
	closeIdx := strings.IndexByte(p, ']')
	if closeIdx <= len("workspace[") {
		return p
	}
	aliasToken := p[:closeIdx+1]
	// Do not shadow a real local file or directory literally named "workspace[N]".
	if cwd != "" {
		if _, err := os.Lstat(filepath.Join(cwd, aliasToken)); err == nil {
			return p
		}
	}
	idx, err := strconv.Atoi(p[len("workspace["):closeIdx])
	if err != nil || idx < 0 || idx >= len(g.roots) {
		return p
	}
	rest := p[closeIdx+1:]
	if rest == "" {
		return g.roots[idx]
	}
	if rest[0] != '/' && rest[0] != '\\' {
		return p
	}
	return filepath.Join(g.roots[idx], filepath.FromSlash(strings.ReplaceAll(rest[1:], `\`, `/`)))
}

func (g *PathGuard) isWorkspaceRoot(p string) bool {
	normP := normalizePathForStructuralMatch(p)
	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin" || isWindowsStylePath(normP)
	for _, r := range g.roots {
		normR := normalizePathForStructuralMatch(r)
		if fold {
			if strings.EqualFold(normP, normR) {
				return true
			}
		} else if normP == normR {
			return true
		}
	}
	return false
}

func (g *PathGuard) displayPath(absPath, cwd string) string {
	if cwd == "" {
		cwd = g.roots[0]
	}
	// Prefer a path relative to the active cwd when absPath is inside cwd so
	// callers using WithCWD receive paths that resolve back to the same target.
	if isWithinDir(cwd, absPath) {
		if rel, err := filepath.Rel(cwd, absPath); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	if canonicalPathKey(cwd) == canonicalPathKey(g.roots[0]) && isWithinDir(g.roots[0], absPath) {
		if rel, err := filepath.Rel(g.roots[0], absPath); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	if g.confineWorkDir {
		// Never expose host absolute root prefixes in confined mode.
		if rel, err := filepath.Rel(cwd, absPath); err == nil && !filepath.IsAbs(rel) {
			return filepath.ToSlash(rel)
		}
		for i, r := range g.roots {
			if isWithinDir(r, absPath) {
				if rel, err := filepath.Rel(r, absPath); err == nil {
					if rel == "." {
						return fmt.Sprintf("workspace[%d]", i)
					}
					return fmt.Sprintf("workspace[%d]/%s", i, filepath.ToSlash(rel))
				}
			}
		}
		return filepath.Base(absPath)
	}
	return filepath.ToSlash(absPath)
}

func validatePathSyntax(trimmed string) error {
	// Reject Windows drive-relative paths like "C:.env" or "C:.git/config"
	// where a drive letter is followed by ':' without a slash separator.
	if isWindowsDriveRelative(trimmed) {
		return fmt.Errorf("%w: drive-relative path %q is not allowed (rule: builtin:drive-relative-path)", ErrPathGuardDenied, trimmed)
	}
	// On Windows hosts or Windows-style drive paths, reject NTFS Alternate Data
	// Streams (e.g. ".env::$DATA", "server.key:stream") where ':' appears outside
	// the leading drive-letter prefix.
	if runtime.GOOS == "windows" || isWindowsDrivePath(trimmed) {
		check := trimmed
		if isWindowsDrivePath(check) {
			check = check[2:]
		}
		if strings.ContainsRune(check, ':') {
			return fmt.Errorf("%w: NTFS stream syntax in path %q is not allowed (rule: builtin:ntfs-stream)", ErrPathGuardDenied, trimmed)
		}
	}
	return nil
}

type guardCandidate struct {
	full            string // normalized slash path
	structFull      string // structural match form
	rel             string // relative slash path from a workspace root if inside one
	base            string // basename (Win32-normalized when applicable)
	baseLower       string // strings.ToLower(base)
	isWin           bool
	segments        []string
	relSegsPlain    []string // lazily computed segments of rel (fold=false)
	relSegsPlainSet bool
	relSegsWin      []string // lazily computed segments of rel (fold=true)
	relSegsWinSet   bool
}

func (g *PathGuard) makeGuardCandidate(norm string) guardCandidate {
	rel := ""
	for _, normRoot := range g.normRoots {
		if relFromNorm, ok := relativeToPreNorm(normRoot, norm); ok {
			rel = relFromNorm
			break
		}
	}
	isWin := runtime.GOOS == "windows" || isWindowsStylePath(norm)
	segs := splitGuardSegments(norm, isWin)
	base := ""
	if len(segs) > 0 {
		base = segs[len(segs)-1]
	} else {
		base = pathBaseSlash(norm)
	}
	return guardCandidate{
		full:       norm,
		structFull: normalizePreNormForStructuralMatch(norm, isWin),
		rel:        rel,
		base:       base,
		baseLower:  asciiOrUnicodeLower(base),
		isWin:      isWin,
		segments:   segs,
	}
}

func (g *PathGuard) guardCandidates(rawPath, absPath string, hopPaths []string) []guardCandidate {
	// Fast path: single resolved path with no rawPath or symlink hops (e.g. IsSensitiveForTraversal).
	if rawPath == "" && len(hopPaths) == 0 {
		norm := normalizeForMatch(absPath)
		if norm == "" {
			return nil
		}
		return []guardCandidate{g.makeGuardCandidate(norm)}
	}

	out := make([]guardCandidate, 0, 2+len(hopPaths))
	add := func(p string) {
		norm := normalizeForMatch(p)
		if norm == "" {
			return
		}
		for i := range out {
			if out[i].full == norm {
				return
			}
		}
		out = append(out, g.makeGuardCandidate(norm))
	}

	if strings.TrimSpace(absPath) != "" {
		add(absPath)
	}
	for _, hop := range hopPaths {
		if strings.TrimSpace(hop) != "" {
			add(hop)
		}
	}
	if strings.TrimSpace(rawPath) != "" {
		// Clean ".." segments in rawPath so a path like ".git/../README.md" does
		// not falsely trigger ".git" when the resolved target is "README.md".
		cleanedRaw := cleanGuardRawPath(rawPath)
		if cleanedRaw != "" {
			add(cleanedRaw)
		}
		if strings.HasPrefix(strings.TrimSpace(rawPath), "~") {
			expanded := g.expandTilde(rawPath)
			if expanded != rawPath {
				if cleanedExp := cleanGuardRawPath(expanded); cleanedExp != "" {
					add(cleanedExp)
				}
			}
		}
	}
	return out
}

func cleanGuardRawPath(raw string) string {
	norm := normalizeForMatch(raw)
	if norm == "" {
		return ""
	}
	if isWindowsDrivePath(norm) {
		prefix := norm[:2]
		rest := norm[2:]
		if rest == "" {
			return prefix
		}
		if strings.HasPrefix(rest, "/") {
			return prefix + path.Clean(rest)
		}
		// Preserve drive-relative prefix ("C:.env") while cleaning internal "..".
		return prefix + path.Clean(rest)
	}
	if strings.HasPrefix(norm, "//") {
		return "/" + path.Clean(norm[1:])
	}
	return path.Clean(norm)
}

func splitGuardSegments(norm string, winNormalize bool) []string {
	stripped := norm
	// Strip leading drive prefix ("C:" or "C:/") so drive-relative inputs like
	// "C:.env" produce segment ".env" rather than "C:.env".
	if isWindowsDrivePath(stripped) {
		stripped = stripped[2:]
	}
	raw := splitSlashSegments(stripped)
	if !winNormalize {
		return raw
	}
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		cleanSeg := normalizeWindowsSegment(seg)
		if cleanSeg != "" {
			out = append(out, cleanSeg)
		}
	}
	return out
}

// normalizeWindowsSegment strips NTFS ADS suffixes (":$DATA" / ":stream") and
// trailing dots/spaces that Win32 silently removes when resolving filenames.
func normalizeWindowsSegment(seg string) string {
	if idx := strings.IndexByte(seg, ':'); idx >= 0 {
		seg = seg[:idx]
	}
	if seg == "." || seg == ".." {
		return seg
	}
	seg = strings.TrimRight(seg, ". ")
	return seg
}

func (g *PathGuard) matchBuiltinSensitive(c *guardCandidate) string {
	baseLower := c.baseLower

	// 1. .env and .env.* (allowing explicit template files).
	if baseLower == ".env" || strings.HasPrefix(baseLower, ".env.") {
		if !isAllowedDotEnvTemplate(baseLower) {
			return "builtin:dotenv"
		}
	}

	// 2. ~/.ssh/ and any .ssh directory internals.
	if hasPathSegmentFold(c.segments, ".ssh") || (g.homeSSH != "" && isPreNormWithin(g.homeSSH, c.full, true)) {
		return "builtin:ssh-credentials"
	}

	// 3. ~/.aws/ and any .aws directory internals.
	if hasPathSegmentFold(c.segments, ".aws") || (g.homeAWS != "" && isPreNormWithin(g.homeAWS, c.full, true)) {
		return "builtin:aws-credentials"
	}

	// 4. ~/.gnupg/ and any .gnupg directory internals.
	if hasPathSegmentFold(c.segments, ".gnupg") || (g.homeGNUPG != "" && isPreNormWithin(g.homeGNUPG, c.full, true)) {
		return "builtin:gnupg-credentials"
	}

	// 5. ~/.doro/config.json, <UserConfigDir>/doro/config.json, and .doro.json
	// at any directory depth (explicit templates like .doro.example.json or
	// .doro.json.example are allowed).
	if (strings.EqualFold(c.base, "config.json") && g.isDoroUserConfigPath(c)) ||
		strings.EqualFold(c.base, ".doro.json") {
		return "builtin:doro-config"
	}

	// 5b. Default cold session archive directory ~/.doro/sessions/ (and anything inside it).
	if g.isDoroSessionsPath(c) {
		return "builtin:doro-sessions"
	}

	// 6. Private keys and keystores (*.pem, *.key, *.p12, *.pfx, id_rsa, id_ed25519, ...).
	if isPrivateKeyBasename(baseLower) {
		return "builtin:private-key"
	}

	// 7. .netrc / _netrc.
	if baseLower == ".netrc" || baseLower == "_netrc" {
		return "builtin:netrc"
	}

	return ""
}

func (g *PathGuard) isDoroUserConfigPath(c *guardCandidate) bool {
	structFull := c.structFull
	for _, cfgPath := range g.doroConfigPaths {
		if strings.EqualFold(structFull, cfgPath) {
			return true
		}
	}
	n := len(c.segments)
	if n >= 2 && strings.EqualFold(c.segments[n-1], "config.json") {
		parent := c.segments[n-2]
		if strings.EqualFold(parent, ".doro") {
			return true
		}
		if strings.EqualFold(parent, "doro") && n >= 4 {
			grand := c.segments[n-3]
			if strings.EqualFold(grand, ".config") {
				return true
			}
			if n >= 5 && strings.EqualFold(grand, "roaming") && strings.EqualFold(c.segments[n-4], "appdata") {
				return true
			}
			if n >= 5 && strings.EqualFold(grand, "application support") && strings.EqualFold(c.segments[n-4], "library") {
				return true
			}
		}
	}
	return false
}

func (g *PathGuard) isDoroSessionsPath(c *guardCandidate) bool {
	if g.homeDoroSessions != "" && isPreNormWithin(g.homeDoroSessions, c.structFull, true) {
		return true
	}
	for i := 0; i+1 < len(c.segments); i++ {
		if strings.EqualFold(c.segments[i], ".doro") && strings.EqualFold(c.segments[i+1], "sessions") {
			return true
		}
	}
	return false
}

func (g *PathGuard) matchBuiltinWriteProtected(c *guardCandidate) string {
	// 1. .git internals (at any directory depth).
	if hasPathSegmentFold(c.segments, ".git") {
		return "builtin:git-internals"
	}

	// 2. Critical OS system directories (both Windows and POSIX styles).
	if g.isCriticalSystemPath(c) {
		return "builtin:system-dir"
	}

	return ""
}

func (g *PathGuard) isCriticalSystemPath(c *guardCandidate) bool {
	structFull := c.structFull

	// Host-reported Windows SystemRoot / WINDIR.
	for _, sr := range g.structSystemRoots {
		if isPreNormWithin(sr, structFull, true) {
			return true
		}
	}

	// Windows drive paths (e.g. C:/Windows, C:/Windows./..., C:/Program Files, C:/).
	if isWindowsDrivePath(structFull) {
		rest := structFull[2:]
		if rest == "" || rest == "/" {
			return true
		}
		for _, prefix := range []string{
			"/windows",
			"/program files",
			"/program files (x86)",
			"/system volume information",
		} {
			if hasPathPrefixFold(rest, prefix) {
				return true
			}
		}
		return false
	}

	// POSIX / macOS absolute system directories.
	if strings.HasPrefix(structFull, "/") {
		if structFull == "/" {
			return true
		}
		for _, prefix := range []string{
			"/etc",
			"/private/etc",
			"/system",
			"/bin",
			"/sbin",
			"/usr/bin",
			"/usr/sbin",
			"/usr/lib",
			"/boot",
			"/proc",
			"/sys",
			"/dev",
		} {
			if hasPathPrefixFold(structFull, prefix) {
				return true
			}
		}
	}
	return false
}

// normalizePathForStructuralMatch normalizes slashes and, on Windows hosts or
// Windows-style paths, strips Win32 trailing dots/spaces and NTFS stream
// suffixes from every segment so paths like "C:\Windows.\NewDir" or
// "C:\work\project." match "C:/Windows/NewDir" and "C:/work/project".
func normalizePathForStructuralMatch(raw string) string {
	norm := normalizeForMatch(raw)
	if norm == "" {
		return ""
	}
	winNorm := runtime.GOOS == "windows" || isWindowsStylePath(norm)
	return normalizePreNormForStructuralMatch(norm, winNorm)
}

func normalizePreNormForStructuralMatch(norm string, winNorm bool) string {
	if norm == "" || !winNorm {
		return norm
	}
	// Fast check: if no segment after an optional drive prefix contains ':' or
	// ends with '.' or ' ', norm is already in structural match form (0 allocs).
	start := 0
	if isWindowsDrivePath(norm) {
		start = 2
	}
	needsClean := false
	for i := start; i < len(norm); i++ {
		c := norm[i]
		if c == ':' {
			needsClean = true
			break
		}
		if (c == '.' || c == ' ') && (i+1 == len(norm) || norm[i+1] == '/') {
			// Skip "." and ".." segments which normalizeWindowsSegment preserves.
			segStart := i
			for segStart > start && norm[segStart-1] != '/' {
				segStart--
			}
			seg := norm[segStart : i+1]
			if seg != "." && seg != ".." {
				needsClean = true
				break
			}
		}
	}
	if !needsClean {
		return norm
	}

	var prefix string
	rest := norm
	if isWindowsDrivePath(rest) {
		prefix = rest[:2]
		rest = rest[2:]
		if strings.HasPrefix(rest, "/") {
			prefix += "/"
			rest = rest[1:]
		}
	} else if strings.HasPrefix(rest, "//") {
		prefix = "//"
		rest = rest[2:]
	} else if strings.HasPrefix(rest, "/") {
		prefix = "/"
		rest = rest[1:]
	}
	if rest == "" {
		return prefix
	}
	segs := splitSlashSegments(rest)
	cleaned := make([]string, 0, len(segs))
	for _, seg := range segs {
		s := normalizeWindowsSegment(seg)
		if s != "" {
			cleaned = append(cleaned, s)
		}
	}
	return prefix + strings.Join(cleaned, "/")
}

func isAllowedDotEnvTemplate(baseLower string) bool {
	switch baseLower {
	case ".env.example", ".env.sample", ".env.template", ".env.dist", ".env.schema", ".env.defaults":
		return true
	}
	for _, suffix := range []string{".example", ".sample", ".template", ".dist"} {
		if strings.HasSuffix(baseLower, suffix) && len(baseLower) > len(".env.")+len(suffix)-1 {
			return true
		}
	}
	return false
}

func isPrivateKeyBasename(baseLower string) bool {
	switch baseLower {
	case "id_rsa", "id_ed25519", "id_ecdsa", "id_dsa":
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx"} {
		if strings.HasSuffix(baseLower, ext) && len(baseLower) > len(ext) {
			return true
		}
	}
	return false
}

func compileGuardPattern(raw, homeDir string) (guardPattern, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return guardPattern{}, false
	}
	slashed := strings.ReplaceAll(trimmed, `\`, `/`)
	isDir := strings.HasSuffix(slashed, "/")
	if homeDir != "" {
		if slashed == "~" {
			slashed = homeDir
		} else if strings.HasPrefix(slashed, "~/") {
			slashed = homeDir + "/" + slashed[2:]
		}
	}
	norm := normalizeForMatch(slashed)
	if norm == "" {
		return guardPattern{}, false
	}
	segs := splitSlashSegments(norm)
	if len(segs) > maxGuardPatternSegments {
		return guardPattern{}, false
	}
	hasSlash := strings.Contains(norm, "/")
	isAbs := isAbsoluteNormalized(norm)
	hasWildcard := strings.ContainsAny(norm, "*?")
	isWinStyle := isWindowsStylePath(norm)
	winSegs := splitGuardSegments(norm, true)

	p := guardPattern{
		raw:         trimmed,
		normalized:  norm,
		structNorm:  normalizePathForStructuralMatch(norm),
		isDir:       isDir,
		hasSlash:    hasSlash,
		isAbs:       isAbs,
		hasWildcard: hasWildcard,
		isWinStyle:  isWinStyle,
		segs:        segs,
		winSegs:     winSegs,
	}
	if isDir && isAbs && hasWildcard {
		p.dirWildSegs = append(slices.Clone(winSegs), "**")
	}
	if isDir && !isAbs && hasSlash {
		p.relDirAnySegs = splitSlashSegments("**/" + norm + "/**")
		p.relDirEndSegs = splitSlashSegments("**/" + norm)
	}
	if !isDir && hasSlash && !isAbs && len(segs) > 0 && segs[0] != "**" {
		p.starStarSegs = append([]string{"**"}, segs...)
	}
	return p, true
}

func (g *PathGuard) matchesAnyPattern(patterns []guardPattern, c *guardCandidate) bool {
	for i := range patterns {
		if g.matchesPattern(&patterns[i], c) {
			return true
		}
	}
	return false
}

func (g *PathGuard) matchesPattern(pat *guardPattern, c *guardCandidate) bool {
	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin" || c.isWin || pat.isWinStyle

	// Directory pattern (e.g. "secrets/", "~/.kube/", "/opt/private/", "/var/*/secrets/").
	if pat.isDir {
		if pat.isAbs {
			if pat.hasWildcard {
				patSegs := pat.segs
				if fold {
					patSegs = pat.winSegs
				}
				if matchGlobSegments(patSegs, c.segments, fold) {
					return true
				}
				if fold {
					return matchGlobSegments(pat.dirWildSegs, c.segments, true)
				}
				return matchGlobSegments(append(slices.Clone(patSegs), "**"), c.segments, false)
			}
			return isPreNormWithin(pat.structNorm, c.structFull, fold)
		}
		if c.rel != "" && isPreNormWithin(pat.normalized, c.rel, fold) {
			return true
		}
		if !pat.hasSlash {
			if fold {
				return hasPathSegmentFold(c.segments, pat.normalized)
			}
			return slices.Contains(c.segments, pat.normalized)
		}
		return matchGlobSegments(pat.relDirAnySegs, c.segments, fold) ||
			matchGlobSegments(pat.relDirEndSegs, c.segments, fold)
	}

	// Basename-only pattern without slashes (e.g. "*.secret", ".env", "secrets.yaml").
	if !pat.hasSlash {
		if matchSegmentGlob(pat.normalized, c.base, fold) {
			return true
		}
		for _, seg := range c.segments {
			if matchSegmentGlob(pat.normalized, seg, fold) {
				return true
			}
		}
		return false
	}

	// Absolute path or glob pattern.
	if pat.isAbs {
		patSegs := pat.segs
		if fold {
			patSegs = pat.winSegs
		}
		if matchGlobSegments(patSegs, c.segments, fold) {
			return true
		}
		if !pat.hasWildcard && isPreNormWithin(pat.normalized, c.full, fold) {
			return true
		}
		return false
	}

	// Relative path / glob pattern (e.g. "config/*.secret", "**/tokens.json", "deploy/prod.env").
	patSegs := pat.segs
	if c.rel != "" {
		var relSegs []string
		if fold {
			if !c.relSegsWinSet {
				c.relSegsWin = splitGuardSegments(c.rel, true)
				c.relSegsWinSet = true
			}
			relSegs = c.relSegsWin
		} else {
			if !c.relSegsPlainSet {
				c.relSegsPlain = splitGuardSegments(c.rel, false)
				c.relSegsPlainSet = true
			}
			relSegs = c.relSegsPlain
		}
		if matchGlobSegments(patSegs, relSegs, fold) {
			return true
		}
		if !pat.hasWildcard && isPreNormWithin(pat.normalized, c.rel, fold) {
			return true
		}
	}
	if matchGlobSegments(patSegs, c.segments, fold) {
		return true
	}
	if len(pat.starStarSegs) > 0 {
		if matchGlobSegments(pat.starStarSegs, c.segments, fold) {
			return true
		}
	}
	return false
}

// matchGlobSegments matches path segments against glob pattern segments supporting "**"
// in guaranteed O(len(pat) * len(path)) time using dynamic programming (immune to
// catastrophic exponential backtracking from repeated "**" segments).
func matchGlobSegments(pat, path []string, fold bool) bool {
	pLen, sLen := len(pat), len(path)
	var dpBuf, nextBuf [64]bool
	var dp, next []bool
	if sLen+1 <= len(dpBuf) {
		dp = dpBuf[:sLen+1]
		next = nextBuf[:sLen+1]
	} else {
		dp = make([]bool, sLen+1)
		next = make([]bool, sLen+1)
	}
	dp[0] = true

	for i := 0; i < pLen; i++ {
		clear(next)
		if pat[i] == "**" {
			matched := false
			for j := 0; j <= sLen; j++ {
				if dp[j] {
					matched = true
				}
				next[j] = matched
			}
		} else {
			for j := 0; j < sLen; j++ {
				if dp[j] && matchSegmentGlob(pat[i], path[j], fold) {
					next[j+1] = true
				}
			}
		}
		dp, next = next, dp
	}
	return dp[sLen]
}

// matchSegmentGlob matches a single path segment against a glob supporting '*' and '?'.
func matchSegmentGlob(pattern, name string, fold bool) bool {
	if !fold {
		return wildcardMatch(pattern, name)
	}
	if isASCII(pattern) && isASCII(name) {
		return wildcardMatchASCIIFold(pattern, name)
	}
	return wildcardMatch(strings.ToLower(pattern), strings.ToLower(name))
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func asciiOrUnicodeLower(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || (c >= 'A' && c <= 'Z') {
			return strings.ToLower(s)
		}
	}
	return s
}

func wildcardMatchASCIIFold(p, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(p) && (p[pi] == '?' || asciiLowerByte(p[pi]) == asciiLowerByte(s[si])) {
			pi++
			si++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func wildcardMatch(p, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == s[si]) {
			pi++
			si++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func normalizeForMatch(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, `\`, `/`)
	isUNC := strings.HasPrefix(s, "//")
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	if isUNC {
		s = "/" + s
	}
	for len(s) > 1 && strings.HasSuffix(s, "/") {
		if len(s) == 3 && isWindowsDrivePath(s) {
			break
		}
		s = strings.TrimSuffix(s, "/")
	}
	return s
}

func isAbsoluteNormalized(norm string) bool {
	return strings.HasPrefix(norm, "/") || isWindowsDriveAbsolute(norm)
}

func isWindowsStylePath(norm string) bool {
	return isWindowsDrivePath(norm) || strings.HasPrefix(norm, "//")
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

func isWindowsDriveAbsolute(p string) bool {
	if !isWindowsDrivePath(p) {
		return false
	}
	return len(p) == 2 || p[2] == '/' || p[2] == '\\'
}

func isWindowsDriveRelative(p string) bool {
	return isWindowsDrivePath(p) && len(p) > 2 && p[2] != '/' && p[2] != '\\'
}

func isFilesystemRoot(p string) bool {
	norm := normalizeForMatch(p)
	if norm == "/" {
		return true
	}
	if isWindowsDrivePath(norm) && (len(norm) == 2 || norm[2:] == "/") {
		return true
	}
	return false
}

func pathBaseSlash(norm string) string {
	if norm == "" || norm == "/" {
		return norm
	}
	idx := strings.LastIndex(norm, "/")
	if idx < 0 {
		return norm
	}
	return norm[idx+1:]
}

func splitSlashSegments(norm string) []string {
	if norm == "" || norm == "." {
		return nil
	}
	count := 1 + strings.Count(norm, "/")
	out := make([]string, 0, count)
	for len(norm) > 0 {
		idx := strings.IndexByte(norm, '/')
		var p string
		if idx < 0 {
			p = norm
			norm = ""
		} else {
			p = norm[:idx]
			norm = norm[idx+1:]
		}
		if p != "" && p != "." {
			out = append(out, p)
		}
	}
	return out
}

func hasPathSegmentFold(segments []string, target string) bool {
	for _, seg := range segments {
		if strings.EqualFold(seg, target) {
			return true
		}
	}
	return false
}

func hasPathPrefixFold(p, prefix string) bool {
	if len(p) < len(prefix) {
		return false
	}
	if !strings.EqualFold(p[:len(prefix)], prefix) {
		return false
	}
	return len(p) == len(prefix) || p[len(prefix)] == '/'
}

func isPreNormWithin(r, c string, fold bool) bool {
	if r == "" || c == "" {
		return false
	}
	if r == "/" {
		return strings.HasPrefix(c, "/")
	}
	if len(c) < len(r) {
		return false
	}
	matchPrefix := func(a, b string) bool {
		if fold {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	if !matchPrefix(c[:len(r)], r) {
		return false
	}
	if len(c) == len(r) {
		return true
	}
	if r[len(r)-1] == '/' {
		return true
	}
	return c[len(r)] == '/'
}

func isNormWithin(root, candidate string, fold bool) bool {
	return isPreNormWithin(normalizeForMatch(root), normalizeForMatch(candidate), fold)
}

func relativeToPreNorm(r, c string) (string, bool) {
	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin" || isWindowsStylePath(r) || isWindowsStylePath(c)
	if !isPreNormWithin(r, c, fold) {
		return "", false
	}
	if len(c) == len(r) {
		return ".", true
	}
	prefixLen := len(r)
	if r[len(r)-1] != '/' {
		prefixLen++
	}
	if prefixLen >= len(c) {
		return ".", true
	}
	return c[prefixLen:], true
}

func canonicalPathKey(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(clean)
	}
	return clean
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

func isAbsolutePathLike(p string) bool {
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	if isWindowsDriveAbsolute(p) {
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

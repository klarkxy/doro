package host

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
)

// ArchiveBoundaryVersion identifies the canonical ArchiveBoundary scope derivation rule.
// Incrementing this version isolates new archives from legacy unbounded workspace scopes
// without auto-fallback.
const ArchiveBoundaryVersion = 1

// GuardrailBoundary captures the effective path guardrail rules (user-configured
// plus internal host protections such as archive dirs and explicit config files)
// contributing to an ArchiveBoundary fingerprint.
type GuardrailBoundary struct {
	ProtectedPaths      []string `json:"protected_paths,omitempty"`
	ProtectedWritePaths []string `json:"protected_write_paths,omitempty"`
	AllowedPaths        []string `json:"allowed_paths,omitempty"`

	// EffectiveHomeDir and EffectiveUserConfigDir record the canonical implicit
	// base directories compiled by PathGuard (for built-in protections such as
	// ~/.ssh, <UserConfigDir>/doro/config.json, and "~/" rule expansion). They
	// are omitted from JSON so host paths are never serialized, and hashed into
	// the ArchiveBoundary digest.
	EffectiveHomeDir       string `json:"-"`
	EffectiveUserConfigDir string `json:"-"`
}

// GuardrailBoundaryFromConfig converts a pathguard.PathGuardConfig into a
// normalized GuardrailBoundary, resolving the effective implicit HomeDir and
// UserConfigDir identically to pathguard.NewPathGuard.
func GuardrailBoundaryFromConfig(cfg pathguard.PathGuardConfig) GuardrailBoundary {
	homeDir, userCfgDir := pathguard.ResolveImplicitGuardDirs(cfg)
	return GuardrailBoundary{
		ProtectedPaths:         cfg.ProtectedPaths,
		ProtectedWritePaths:    cfg.ProtectedWritePaths,
		AllowedPaths:           cfg.AllowedPaths,
		EffectiveHomeDir:       homeDir,
		EffectiveUserConfigDir: userCfgDir,
	}.Normalize()
}

// Normalize returns a deduplicated, sorted canonical copy of g.
func (g GuardrailBoundary) Normalize() GuardrailBoundary {
	return GuardrailBoundary{
		ProtectedPaths:         normalizeGuardrailList(g.ProtectedPaths),
		ProtectedWritePaths:    normalizeGuardrailList(g.ProtectedWritePaths),
		AllowedPaths:           normalizeGuardrailList(g.AllowedPaths),
		EffectiveHomeDir:       normalizeImplicitGuardDir(g.EffectiveHomeDir),
		EffectiveUserConfigDir: normalizeImplicitGuardDir(g.EffectiveUserConfigDir),
	}
}

// IsEmpty reports whether g has no custom or internal guardrail patterns.
func (g GuardrailBoundary) IsEmpty() bool {
	return len(g.ProtectedPaths) == 0 && len(g.ProtectedWritePaths) == 0 && len(g.AllowedPaths) == 0
}

// MCPServerIdentity captures the secret-free, canonical identity of one
// downstream MCP server for ArchiveBoundary fingerprinting.
// Raw HTTP URLs (including query tokens/parameters) and stdio arguments are
// hashed into TargetDigest and never persisted in plaintext.
type MCPServerIdentity struct {
	Name         string `json:"name"`
	Transport    string `json:"transport,omitempty"`     // "http", "stdio", or "" (name-only fallback)
	TargetDigest string `json:"target_digest,omitempty"` // opaque hex sha256 digest
}

// NewHTTPMCPServerIdentity builds an opaque MCPServerIdentity for an HTTP(S)
// downstream MCP server from its full effective target URL (including path,
// query parameters, and fragment) without retaining raw URL text or tokens.
func NewHTTPMCPServerIdentity(name, rawURL string) MCPServerIdentity {
	trimmedName := strings.TrimSpace(name)
	target := strings.TrimSpace(rawURL)
	if u, err := url.Parse(target); err == nil {
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = normalizeURLHost(u.Host)
		target = u.String()
	}
	h := sha256.New()
	writeLenPrefixed(h, "mcp-target:v1")
	writeLenPrefixed(h, "http")
	writeLenPrefixed(h, target)
	return MCPServerIdentity{
		Name:         trimmedName,
		Transport:    "http",
		TargetDigest: hex.EncodeToString(h.Sum(nil)),
	}
}

// normalizeURLHost lowercases DNS names and IPv6 hex digits while preserving
// case-sensitive IPv6 link-local zone identifiers (e.g. "[fe80::1%LanA]:8000").
func normalizeURLHost(host string) string {
	if strings.HasPrefix(host, "[") {
		if end := strings.IndexByte(host, ']'); end > 1 {
			inner := host[1:end]
			if pct := strings.IndexByte(inner, '%'); pct >= 0 {
				return "[" + strings.ToLower(inner[:pct]) + inner[pct:] + strings.ToLower(host[end:])
			}
		}
	}
	return strings.ToLower(host)
}

// NewStdioMCPServerIdentity builds an opaque MCPServerIdentity for a stdio
// downstream MCP server from its command identity and ordered argument slice,
// without retaining raw arguments or embedded flags in plaintext.
// Both the invocation identity (preserving argv[0] for multi-call binaries and
// anchoring relative paths to the process working directory) and the resolved
// executable target (following symlinks before ".." and PATH lookup for bare
// commands) are hashed to match mcpbridge's exec.Command launch semantics.
func NewStdioMCPServerIdentity(name, command string, args []string) MCPServerIdentity {
	trimmedName := strings.TrimSpace(name)
	cmd := command
	if !filepath.IsAbs(cmd) {
		cmd = strings.TrimSpace(cmd)
	} else if strings.TrimSpace(cmd) == "" {
		cmd = ""
	}
	configuredCmd, resolvedCmd := resolveStdioCommandIdentity(cmd)
	h := sha256.New()
	writeLenPrefixed(h, "mcp-target:v3")
	writeLenPrefixed(h, "stdio")
	writeLenPrefixed(h, configuredCmd)
	writeLenPrefixed(h, resolvedCmd)
	writeLenPrefixed(h, strconv.Itoa(len(args)))
	for _, arg := range args {
		writeLenPrefixed(h, arg)
	}
	return MCPServerIdentity{
		Name:         trimmedName,
		Transport:    "stdio",
		TargetDigest: hex.EncodeToString(h.Sum(nil)),
	}
}

func resolveStdioCommandIdentity(cmd string) (configured, resolved string) {
	if cmd == "" {
		return "", ""
	}
	hasPathSep := filepath.IsAbs(cmd) || strings.ContainsRune(cmd, '/') || (runtime.GOOS == "windows" && strings.ContainsRune(cmd, '\\'))
	if !hasPathSep {
		configured = cmd
		if lp, err := exec.LookPath(cmd); err == nil && lp != "" {
			resolved = resolveExecTargetPath(lp)
		}
		return configured, resolved
	}

	anchored := cmd
	if !filepath.IsAbs(anchored) {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			anchored = joinWithoutClean(wd, anchored)
		}
	}
	if hasParentDotDotSegment(anchored) {
		configured = filepath.ToSlash(anchored)
		if runtime.GOOS == "windows" {
			configured = asciiLower(configured)
		}
	} else {
		configured = canonicalConfiguredPath(anchored)
	}
	resolved = resolveExecTargetPath(anchored)
	return configured, resolved
}

func joinWithoutClean(base, rel string) string {
	if base == "" {
		return rel
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(base, sep) || strings.HasSuffix(base, "/") {
		return base + rel
	}
	return base + sep + rel
}

func hasParentDotDotSegment(p string) bool {
	s := filepath.ToSlash(p)
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// resolveExecTargetPath resolves symlinks in p component-by-component BEFORE
// applying ".." (matching OS kernel execve semantics rather than filepath.Clean).
func resolveExecTargetPath(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	anchored := p
	if !filepath.IsAbs(anchored) {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			anchored = joinWithoutClean(wd, anchored)
		}
	}
	if eval, err := filepath.EvalSymlinks(anchored); err == nil {
		if abs, absErr := filepath.Abs(eval); absErr == nil {
			eval = abs
		}
		s := filepath.ToSlash(filepath.Clean(eval))
		if runtime.GOOS == "windows" {
			s = asciiLower(s)
		}
		return s
	}
	// Target may not exist on disk yet while an ancestor symlink does: walk
	// existing components left-to-right so symlink + ".." resolves accurately.
	vol := filepath.VolumeName(anchored)
	rest := anchored[len(vol):]
	cur := vol
	if strings.HasPrefix(rest, string(filepath.Separator)) || strings.HasPrefix(rest, "/") {
		cur += string(filepath.Separator)
		if runtime.GOOS == "windows" {
			rest = strings.TrimLeft(rest, `/\`)
		} else {
			rest = strings.TrimLeft(rest, "/")
		}
	}
	var segs []string
	if runtime.GOOS == "windows" {
		segs = strings.Split(strings.ReplaceAll(rest, `\`, `/`), "/")
	} else {
		segs = strings.Split(rest, "/")
	}
	for _, seg := range segs {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if cur != "" {
				cur = filepath.Dir(cur)
			}
			continue
		}
		var next string
		if cur == "" {
			next = seg
		} else {
			next = filepath.Join(cur, seg)
		}
		if eval, err := filepath.EvalSymlinks(next); err == nil {
			cur = eval
		} else {
			cur = next
		}
	}
	s := filepath.ToSlash(cur)
	if runtime.GOOS == "windows" {
		s = asciiLower(s)
	}
	return s
}

// ArchiveBoundary describes the canonical capability and resource boundary
// governing a session archive scope.
//
// Included: scope version, canonical workspace root set, PrimaryWorkDir,
// normalized HostCaps, ConfineWorkDir, effective Guardrails, canonical
// ModulesDir source identity, and opaque downstream MCP server identities.
//
// Excluded: pool/scheduling/budget/display settings (max_hot_vms, idle_ttl,
// archive_retention, timeout, max_result_bytes, max_log_bytes, max_summary_bytes,
// color/debuglog), discovery metadata (--cli, --mcp-hint), runtime cwd/env,
// equivalent flag ordering, and config file formatting.
type ArchiveBoundary struct {
	Version              int                 `json:"version"`
	WorkDirs             []string            `json:"workdirs,omitempty"`
	PrimaryWorkDir       string              `json:"primary_workdir,omitempty"`
	HostCaps             hostcap.HostCaps    `json:"host_caps"`
	ConfineWorkDir       bool                `json:"confine_workdir"`
	Guardrails           GuardrailBoundary   `json:"guardrails,omitempty"`
	ModulesDir           string              `json:"modules_dir,omitempty"`
	ModulesDirConfigured string              `json:"modules_dir_configured,omitempty"`
	MCPServers           []MCPServerIdentity `json:"mcp_servers,omitempty"`
	CustomModules        []string            `json:"custom_modules,omitempty"`
}

// Normalize returns a deterministic canonical copy of b.
//   - PrimaryWorkDir defaults to the first non-empty entry of WorkDirs before sorting.
//   - WorkDirs is resolved, slash-normalized (lowercased on Windows), deduplicated, and sorted.
//   - HostCaps is normalized (e.g. fs,exec == exec,fs == fs,exec,env).
//   - Guardrails lists are trimmed, slash-normalized, deduplicated, and sorted.
//   - ModulesDir records both the resolved real path (ModulesDir) and cleaned configured
//     absolute path without EvalSymlinks (ModulesDirConfigured) so symlinked aliases with
//     distinct protected_paths rules never share archives.
//   - MCPServers is deduplicated and sorted by Name (preserving each server's opaque TargetDigest).
//   - CustomModules is trimmed, deduplicated, and sorted.
func (b ArchiveBoundary) Normalize() ArchiveBoundary {
	version := b.Version
	if version <= 0 {
		version = ArchiveBoundaryVersion
	}

	primary := canonicalBoundaryPath(b.PrimaryWorkDir)
	seenDirs := make(map[string]struct{}, len(b.WorkDirs)+1)
	workDirs := make([]string, 0, len(b.WorkDirs)+1)
	addDir := func(raw string) {
		canon := canonicalBoundaryPath(raw)
		if canon == "" {
			return
		}
		if primary == "" {
			primary = canon
		}
		if _, dup := seenDirs[canon]; dup {
			return
		}
		seenDirs[canon] = struct{}{}
		workDirs = append(workDirs, canon)
	}
	for _, raw := range b.WorkDirs {
		addDir(raw)
	}
	if primary != "" {
		addDir(primary)
	}
	slices.Sort(workDirs)
	if len(workDirs) == 0 {
		workDirs = nil
	}

	var servers []MCPServerIdentity
	if len(b.MCPServers) > 0 {
		servers = make([]MCPServerIdentity, 0, len(b.MCPServers))
		for _, srv := range b.MCPServers {
			name := strings.TrimSpace(srv.Name)
			if name == "" {
				continue
			}
			servers = append(servers, MCPServerIdentity{
				Name:         name,
				Transport:    strings.ToLower(strings.TrimSpace(srv.Transport)),
				TargetDigest: strings.TrimSpace(srv.TargetDigest),
			})
		}
		slices.SortFunc(servers, func(a, b MCPServerIdentity) int {
			if c := strings.Compare(a.Name, b.Name); c != 0 {
				return c
			}
			if c := strings.Compare(a.Transport, b.Transport); c != 0 {
				return c
			}
			return strings.Compare(a.TargetDigest, b.TargetDigest)
		})
		servers = slices.Compact(servers)
		if len(servers) == 0 {
			servers = nil
		}
	}

	var modulesDirConfigured, modulesDirReal string
	if strings.TrimSpace(b.ModulesDirConfigured) == "" {
		// Match mcpserver.NewModuleMount's strings.TrimSpace on raw user flags
		// while preserving any trailing spaces in symlink target paths.
		rawMod := strings.TrimSpace(b.ModulesDir)
		modulesDirConfigured = canonicalConfiguredPath(rawMod)
		modulesDirReal = canonicalBoundaryPath(rawMod)
	} else {
		// Pre-normalized or pinned ModuleMount (ConfiguredRoot + RealRoot):
		// preserve exact real-path trailing spaces so Normalize is idempotent.
		modulesDirConfigured = canonicalConfiguredPath(b.ModulesDirConfigured)
		if strings.TrimSpace(b.ModulesDir) == "" {
			modulesDirReal = canonicalBoundaryPath(b.ModulesDirConfigured)
		} else {
			modulesDirReal = canonicalBoundaryPath(b.ModulesDir)
		}
	}

	var customModules []string
	if len(b.CustomModules) > 0 {
		seenCustom := make(map[string]struct{}, len(b.CustomModules))
		customModules = make([]string, 0, len(b.CustomModules))
		for _, raw := range b.CustomModules {
			m := strings.TrimSpace(raw)
			if m == "" {
				continue
			}
			if _, dup := seenCustom[m]; dup {
				continue
			}
			seenCustom[m] = struct{}{}
			customModules = append(customModules, m)
		}
		slices.Sort(customModules)
		if len(customModules) == 0 {
			customModules = nil
		}
	}

	normCaps := b.HostCaps.Normalize()
	normGuardrails := b.Guardrails.Normalize()
	if (normGuardrails.EffectiveHomeDir == "" || normGuardrails.EffectiveUserConfigDir == "") &&
		(normCaps.HasFS() || normCaps.HasWorkspace() || b.ConfineWorkDir || len(workDirs) > 0 || !normGuardrails.IsEmpty()) {
		defHome, defUserCfg := pathguard.ResolveImplicitGuardDirs(pathguard.PathGuardConfig{})
		if normGuardrails.EffectiveHomeDir == "" {
			normGuardrails.EffectiveHomeDir = normalizeImplicitGuardDir(defHome)
		}
		if normGuardrails.EffectiveUserConfigDir == "" {
			normGuardrails.EffectiveUserConfigDir = normalizeImplicitGuardDir(defUserCfg)
		}
	}

	return ArchiveBoundary{
		Version:              version,
		WorkDirs:             workDirs,
		PrimaryWorkDir:       primary,
		HostCaps:             normCaps,
		ConfineWorkDir:       b.ConfineWorkDir,
		Guardrails:           normGuardrails,
		ModulesDir:           modulesDirReal,
		ModulesDirConfigured: modulesDirConfigured,
		MCPServers:           servers,
		CustomModules:        customModules,
	}
}

func (b ArchiveBoundary) canonicalDigest() [sha256.Size]byte {
	return b.Normalize().canonicalDigestNormalized()
}

func (b ArchiveBoundary) canonicalDigestNormalized() [sha256.Size]byte {
	h := sha256.New()
	writeLenPrefixed(h, "doro-archive-boundary")
	writeLenPrefixed(h, strconv.Itoa(b.Version))
	writeLenPrefixed(h, b.PrimaryWorkDir)
	writeLenPrefixedSlice(h, b.WorkDirs)
	writeLenPrefixedSlice(h, b.HostCaps.Names())
	if b.ConfineWorkDir {
		writeLenPrefixed(h, "confine:1")
	} else {
		writeLenPrefixed(h, "confine:0")
	}
	writeLenPrefixedSlice(h, b.Guardrails.ProtectedPaths)
	writeLenPrefixedSlice(h, b.Guardrails.ProtectedWritePaths)
	writeLenPrefixedSlice(h, b.Guardrails.AllowedPaths)
	writeLenPrefixed(h, b.Guardrails.EffectiveHomeDir)
	writeLenPrefixed(h, b.Guardrails.EffectiveUserConfigDir)
	writeLenPrefixed(h, b.ModulesDir)
	writeLenPrefixed(h, b.ModulesDirConfigured)
	writeLenPrefixed(h, strconv.Itoa(len(b.MCPServers)))
	for _, srv := range b.MCPServers {
		writeLenPrefixed(h, srv.Name)
		writeLenPrefixed(h, srv.Transport)
		writeLenPrefixed(h, srv.TargetDigest)
	}
	writeLenPrefixedSlice(h, b.CustomModules)
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

// Fingerprint returns a stable, opaque 16-hex-character digest of the normalized boundary.
func (b ArchiveBoundary) Fingerprint() string {
	sum := b.canonicalDigest()
	return hex.EncodeToString(sum[:])[:16]
}

// ArchiveScope holds the resolved logical grouping namespace, opaque boundary
// digest, and final physical namespace used by ArchiveStore and host.Manager.
type ArchiveScope struct {
	// Version is the ArchiveBoundary scope rule version.
	Version int `json:"version"`

	// LogicalNamespace is the explicit caller-supplied namespace when set, or
	// the workspace-derived ws_<hash> identifier otherwise (empty only when neither is set).
	LogicalNamespace string `json:"logical_namespace,omitempty"`

	// ExplicitNamespace reports whether LogicalNamespace came from an explicit --namespace.
	ExplicitNamespace bool `json:"explicit_namespace,omitempty"`

	// BoundaryID is the stable 16-hex-character fingerprint of the normalized ArchiveBoundary.
	BoundaryID string `json:"boundary_id"`

	// ScopeID is the stable 16-hex-character digest of (Version, LogicalNamespace, Boundary).
	ScopeID string `json:"scope_id"`

	// PhysicalNamespace is the opaque namespace stored in SessionKey.Namespace and
	// used for all ArchiveStore operations (Save, Load, Delete, List, LookupSessionID,
	// ArchiveScopeDir, CountScopeArchives).
	PhysicalNamespace string `json:"physical_namespace"`

	// Boundary is the normalized ArchiveBoundary used to derive this scope.
	Boundary ArchiveBoundary `json:"-"`
}

// LogicalNamespaceDigest returns a short opaque 8-hex-character hash of an
// explicit LogicalNamespace suitable for privacy-preserving diagnostics (such as
// `doro doctor`) that must never echo user-supplied namespace strings.
func (s ArchiveScope) LogicalNamespaceDigest() string {
	if strings.TrimSpace(s.LogicalNamespace) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("logical-ns:" + s.LogicalNamespace))
	return hex.EncodeToString(sum[:])[:8]
}

// DeriveArchiveScope is the single canonical scope derivation function shared by
// host.Manager, mcpserver, doctor, and --show-config.
//
// Both default workspace namespaces and explicit --namespace values are combined
// with the normalized ArchiveBoundary so capability or resource boundary changes
// always isolate archives into a distinct physical scope, and new scope versions
// never auto-fallback to legacy unbounded workspace archives.
func DeriveArchiveScope(logicalNamespace string, boundary ArchiveBoundary) ArchiveScope {
	norm := boundary.Normalize()
	boundarySum := norm.canonicalDigestNormalized()
	boundaryID := hex.EncodeToString(boundarySum[:])[:16]

	explicitNS := strings.TrimSpace(logicalNamespace)
	var (
		logical  string
		explicit bool
	)
	if explicitNS != "" {
		logical = explicitNS
		explicit = true
	} else if len(norm.WorkDirs) > 0 {
		logical = NamespaceForWorkspaces(norm.WorkDirs...)
	}

	h := sha256.New()
	writeLenPrefixed(h, fmt.Sprintf("doro-archive-scope:v%d", norm.Version))
	if explicit {
		writeLenPrefixed(h, "explicit")
	} else {
		writeLenPrefixed(h, "default")
	}
	writeLenPrefixed(h, logical)
	h.Write(boundarySum[:])
	scopeSum := h.Sum(nil)
	scopeHex := hex.EncodeToString(scopeSum)

	return ArchiveScope{
		Version:           norm.Version,
		LogicalNamespace:  logical,
		ExplicitNamespace: explicit,
		BoundaryID:        boundaryID,
		ScopeID:           scopeHex[:16],
		PhysicalNamespace: fmt.Sprintf("scope_v%d_%s", norm.Version, scopeHex[:24]),
		Boundary:          norm,
	}
}

// RestorePolicy configures same-scope safety checks executed when waking an
// archived logical session (from ArchiveStore or in-memory StateArchived) and
// when restoring variable bindings via session.restore().
type RestorePolicy struct {
	// ExpectedNamespace, when non-empty, requires any archive loaded from
	// ArchiveStore to match this exact physical namespace before loading
	// History, manifest, bindings, CWD, or Env.
	ExpectedNamespace string

	// PathGuard, when non-nil, re-validates restored InitialCWD and CWD on wake
	// against existence, directory type, symlinks/junctions, ConfineWorkDir,
	// and sensitive-path rules. Invalid directories fall back to FallbackCWD
	// (or PathGuard.PrimaryRoot()) with a clear user-facing notice.
	PathGuard *pathguard.PathGuard

	// FallbackCWD overrides the fallback directory when PathGuard rejects a
	// restored directory (defaults to PathGuard.PrimaryRoot(), then DefaultCWD).
	FallbackCWD string

	// DiscardEnv, when true (e.g. !HostCaps.Normalize().Env), drops archived
	// Env and UnsetEnv overrides on wake so disabled env capabilities never
	// replay persisted environment mutations.
	DiscardEnv bool

	// ProtectedGlobals lists additional global names (such as mounted host
	// modules, global shortcuts, or window control objects) that session.restore()
	// must refuse to overwrite.
	ProtectedGlobals []string

	// Redactor optionally scrubs secret values from disk-reconciliation paths
	// and binding notices emitted during archive wake-up.
	Redactor *secrets.SecretScrubber
}

func cloneRestorePolicy(in *RestorePolicy) *RestorePolicy {
	if in == nil {
		return nil
	}
	cp := *in
	cp.ExpectedNamespace = strings.TrimSpace(in.ExpectedNamespace)
	if strings.TrimSpace(in.FallbackCWD) == "" {
		cp.FallbackCWD = ""
	}
	cp.ProtectedGlobals = slices.Clone(in.ProtectedGlobals)
	return &cp
}

func validateRestoredDirectory(pg *pathguard.PathGuard, candidate string) (resolved string, reason string, ok bool) {
	if pg == nil {
		return candidate, "", true
	}
	if strings.TrimSpace(candidate) == "" {
		return "", "empty directory", false
	}
	raw := candidate
	absPath, displayPath, hops, err := pg.ResolveNativePath(raw, true)
	if err != nil {
		if errors.Is(err, pathguard.ErrPathGuardDenied) {
			return "", "blocked by workspace confinement or path guardrail", false
		}
		if errors.Is(err, fs.ErrNotExist) {
			return "", "directory no longer exists", false
		}
		return "", "directory is not accessible", false
	}
	if err := pg.CheckOperationWithHops(pathguard.PathOpList, raw, absPath, displayPath, hops); err != nil {
		return "", "blocked by workspace confinement or path guardrail", false
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "directory no longer exists", false
		}
		return "", "directory is not accessible", false
	}
	if !info.IsDir() {
		return "", "path is not a directory", false
	}
	if eval, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil {
		evalClean := filepath.Clean(eval)
		if evalClean != absPath {
			if pg.Confined() {
				if _, inside := pg.MatchRoot(evalClean); !inside {
					return "", "blocked by workspace confinement or path guardrail", false
				}
			}
			evalHops := append(slices.Clone(hops), absPath)
			if err := pg.CheckOperationWithHops(pathguard.PathOpList, raw, evalClean, displayPath, evalHops); err != nil {
				return "", "blocked by workspace confinement or path guardrail", false
			}
			absPath = evalClean
		}
	}
	return absPath, "", true
}

func canonicalBoundaryPath(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	s := filepath.ToSlash(ResolveWorkspaceDir(raw))
	if runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	return s
}

func canonicalConfiguredPath(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	s := raw
	if abs, err := filepath.Abs(s); err == nil {
		s = abs
	}
	s = filepath.ToSlash(filepath.Clean(s))
	if runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	return s
}

func normalizeImplicitGuardDir(raw string) string {
	s := pathguard.CanonicalizeOptionalDir(raw)
	if runtime.GOOS == "windows" {
		s = asciiLower(s)
	}
	return s
}

func asciiLower(s string) string {
	hasUpper := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if !hasUpper {
		return s
	}
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func normalizeGuardrailList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		v = strings.ReplaceAll(v, `\`, `/`)
		if runtime.GOOS == "windows" && pathguard.IsWindowsDriveAbsolute(v) {
			// Use ASCII-only lowercasing so Unicode characters whose strings.ToLower
			// length differs from strings.EqualFold prefix checks (e.g. U+0130 'İ' vs 'i')
			// remain distinct in ArchiveBoundary fingerprints.
			v = asciiLower(v)
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	slices.Sort(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func writeLenPrefixed(h hash.Hash, s string) {
	_, _ = h.Write([]byte(strconv.Itoa(len(s))))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(s))
	_, _ = h.Write([]byte{0})
}

func writeLenPrefixedSlice(h hash.Hash, items []string) {
	writeLenPrefixed(h, strconv.Itoa(len(items)))
	for _, item := range items {
		writeLenPrefixed(h, item)
	}
}

package host

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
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
}

// GuardrailBoundaryFromConfig converts a pathguard.PathGuardConfig into a
// normalized GuardrailBoundary.
func GuardrailBoundaryFromConfig(cfg pathguard.PathGuardConfig) GuardrailBoundary {
	return GuardrailBoundary{
		ProtectedPaths:      cfg.ProtectedPaths,
		ProtectedWritePaths: cfg.ProtectedWritePaths,
		AllowedPaths:        cfg.AllowedPaths,
	}.Normalize()
}

// Normalize returns a deduplicated, sorted canonical copy of g.
func (g GuardrailBoundary) Normalize() GuardrailBoundary {
	return GuardrailBoundary{
		ProtectedPaths:      normalizeGuardrailList(g.ProtectedPaths),
		ProtectedWritePaths: normalizeGuardrailList(g.ProtectedWritePaths),
		AllowedPaths:        normalizeGuardrailList(g.AllowedPaths),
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
		u.Host = strings.ToLower(u.Host)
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

// NewStdioMCPServerIdentity builds an opaque MCPServerIdentity for a stdio
// downstream MCP server from its command identity and ordered argument slice,
// without retaining raw arguments or embedded flags in plaintext.
func NewStdioMCPServerIdentity(name, command string, args []string) MCPServerIdentity {
	trimmedName := strings.TrimSpace(name)
	cmd := strings.TrimSpace(command)
	if filepath.IsAbs(cmd) {
		cmd = canonicalBoundaryPath(cmd)
	}
	h := sha256.New()
	writeLenPrefixed(h, "mcp-target:v1")
	writeLenPrefixed(h, "stdio")
	writeLenPrefixed(h, cmd)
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
	Version        int                 `json:"version"`
	WorkDirs       []string            `json:"workdirs,omitempty"`
	PrimaryWorkDir string              `json:"primary_workdir,omitempty"`
	HostCaps       hostcap.HostCaps    `json:"host_caps"`
	ConfineWorkDir bool                `json:"confine_workdir"`
	Guardrails     GuardrailBoundary   `json:"guardrails,omitempty"`
	ModulesDir     string              `json:"modules_dir,omitempty"`
	MCPServers     []MCPServerIdentity `json:"mcp_servers,omitempty"`
}

// Normalize returns a deterministic canonical copy of b.
//   - PrimaryWorkDir defaults to the first non-empty entry of WorkDirs before sorting.
//   - WorkDirs is resolved, slash-normalized (lowercased on Windows), deduplicated, and sorted.
//   - HostCaps is normalized (e.g. fs,exec == exec,fs == fs,exec,env).
//   - Guardrails lists are trimmed, deduplicated, and sorted.
//   - ModulesDir is canonicalized via ResolveWorkspaceDir when non-empty.
//   - MCPServers is deduplicated and sorted by Name (preserving each server's opaque TargetDigest).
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

	return ArchiveBoundary{
		Version:        version,
		WorkDirs:       workDirs,
		PrimaryWorkDir: primary,
		HostCaps:       b.HostCaps.Normalize(),
		ConfineWorkDir: b.ConfineWorkDir,
		Guardrails:     b.Guardrails.Normalize(),
		ModulesDir:     canonicalBoundaryPath(b.ModulesDir),
		MCPServers:     servers,
	}
}

func (b ArchiveBoundary) canonicalDigest() [sha256.Size]byte {
	n := b.Normalize()
	h := sha256.New()
	writeLenPrefixed(h, "doro-archive-boundary")
	writeLenPrefixed(h, strconv.Itoa(n.Version))
	writeLenPrefixed(h, n.PrimaryWorkDir)
	writeLenPrefixedSlice(h, n.WorkDirs)
	writeLenPrefixedSlice(h, n.HostCaps.Names())
	if n.ConfineWorkDir {
		writeLenPrefixed(h, "confine:1")
	} else {
		writeLenPrefixed(h, "confine:0")
	}
	writeLenPrefixedSlice(h, n.Guardrails.ProtectedPaths)
	writeLenPrefixedSlice(h, n.Guardrails.ProtectedWritePaths)
	writeLenPrefixedSlice(h, n.Guardrails.AllowedPaths)
	writeLenPrefixed(h, n.ModulesDir)
	writeLenPrefixed(h, strconv.Itoa(len(n.MCPServers)))
	for _, srv := range n.MCPServers {
		writeLenPrefixed(h, srv.Name)
		writeLenPrefixed(h, srv.Transport)
		writeLenPrefixed(h, srv.TargetDigest)
	}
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
	boundarySum := norm.canonicalDigest()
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
}

func cloneRestorePolicy(in *RestorePolicy) *RestorePolicy {
	if in == nil {
		return nil
	}
	cp := *in
	cp.ExpectedNamespace = strings.TrimSpace(in.ExpectedNamespace)
	cp.FallbackCWD = strings.TrimSpace(in.FallbackCWD)
	cp.ProtectedGlobals = slices.Clone(in.ProtectedGlobals)
	return &cp
}

func validateRestoredDirectory(pg *pathguard.PathGuard, candidate string) (resolved string, reason string, ok bool) {
	if pg == nil {
		return candidate, "", true
	}
	raw := strings.TrimSpace(candidate)
	if raw == "" {
		return "", "empty directory", false
	}
	absPath, displayPath, hops, err := pg.ResolvePathFrom(pg.PrimaryRoot(), raw, true)
	if err != nil {
		if errors.Is(err, pathguard.ErrPathGuardDenied) {
			return "", "blocked by workspace confinement or path guardrail", false
		}
		if os.IsNotExist(err) {
			return "", "directory no longer exists", false
		}
		return "", "directory is not accessible", false
	}
	if err := pg.CheckOperationWithHops(pathguard.PathOpList, raw, absPath, displayPath, hops); err != nil {
		return "", "blocked by workspace confinement or path guardrail", false
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "directory no longer exists", false
		}
		return "", "directory is not accessible", false
	}
	if !info.IsDir() {
		return "", "path is not a directory", false
	}
	if eval, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil {
		absPath = filepath.Clean(eval)
		if pg.Confined() {
			if _, inside := pg.MatchRoot(absPath); !inside {
				return "", "blocked by workspace confinement or path guardrail", false
			}
		}
	}
	return absPath, "", true
}

func canonicalBoundaryPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = filepath.ToSlash(ResolveWorkspaceDir(s))
	if runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	return s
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
		if runtime.GOOS == "windows" {
			v = strings.ReplaceAll(v, `\`, `/`)
			if pathguard.IsWindowsDriveAbsolute(v) {
				v = strings.ToLower(v)
			}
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

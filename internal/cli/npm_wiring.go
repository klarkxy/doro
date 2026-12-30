package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const (
	// EnvNPMCacheDir optionally overrides the default cross-window npm cache directory.
	EnvNPMCacheDir = "DORO_NPM_CACHE_DIR"

	// ActionNPMInstall identifies dispatch-time approval actions for npm installs/mounts.
	ActionNPMInstall approval.ActionKind = "npm.install"
)

// ErrWorkspaceNPMConfigNotAllowed indicates an untrusted workspace .doro.json
// attempted to configure npm registries, auto_fetch, auth tokens, or compat_legacy_fs.
var ErrWorkspaceNPMConfigNotAllowed = errors.New("workspace .doro.json must not configure npm settings, auto_fetch, registries, auth tokens, or compat_legacy_fs")

// NPMConfig holds validated, credential-free npm package acquisition and replay
// configuration shared across CLI, TUI, REPL, Run, MCP, ACP, and Desktop.
type NPMConfig struct {
	Configured      bool                    `json:"-"`
	CacheDir        string                  `json:"cache_dir,omitempty"`
	Lockfile        string                  `json:"lockfile,omitempty"`
	RegistryURL     string                  `json:"registry,omitempty"`
	Registries      []npmpkg.RegistryConfig `json:"registries,omitempty"`
	PrivatePatterns []string                `json:"private_patterns,omitempty"`
	Offline         bool                    `json:"offline,omitempty"`
	AutoFetch       string                  `json:"auto_fetch,omitempty"` // disabled | prompt | allowed
	AllowPackages   []string                `json:"allow_packages,omitempty"`
	DenyPackages    []string                `json:"deny_packages,omitempty"`
}

// NPMUserConfigJSON is the strict JSON schema accepted in trusted user-level
// config files (`~/.doro/config.json`) and `doro mcp --config <path>`.
// Literal auth tokens or passwords are never permitted; only `auth_token_env`
// (an env var name read at request time) is accepted on private registries.
type NPMUserConfigJSON struct {
	CacheDir        string                  `json:"cache_dir,omitempty"`
	Lockfile        string                  `json:"lockfile,omitempty"`
	Registry        string                  `json:"registry,omitempty"`
	Registries      []NPMRegistryConfigJSON `json:"registries,omitempty"`
	PrivatePatterns []string                `json:"private_patterns,omitempty"`
	Offline         *bool                   `json:"offline,omitempty"`
	AutoFetch       string                  `json:"auto_fetch,omitempty"`
	AllowPackages   []string                `json:"allow_packages,omitempty"`
	DenyPackages    []string                `json:"deny_packages,omitempty"`
}

// NPMRegistryConfigJSON configures one private or scoped registry entry in JSON config.
type NPMRegistryConfigJSON struct {
	ID              string   `json:"id"`
	URL             string   `json:"url"`
	Scopes          []string `json:"scopes,omitempty"`
	PrivatePatterns []string `json:"private_patterns,omitempty"`
	AuthTokenEnv    string   `json:"auth_token_env,omitempty"`
	Private         bool     `json:"private,omitempty"`
}

// EffectiveNPMConfig is the secret-free npm summary surfaced in `--show-config`.
type EffectiveNPMConfig struct {
	Enabled             bool     `json:"enabled"`
	CacheDir            string   `json:"cache_dir,omitempty"`
	Lockfile            string   `json:"lockfile,omitempty"`
	Registry            string   `json:"registry,omitempty"`
	PrivateRegistryIDs  []string `json:"private_registry_ids,omitempty"`
	PrivatePatternCount int      `json:"private_pattern_count,omitempty"`
	Offline             bool     `json:"offline,omitempty"`
	AutoFetch           string   `json:"auto_fetch,omitempty"`
	BoundaryDigest      string   `json:"boundary_digest,omitempty"`
}

// Enabled reports whether any npm runtime option was configured via CLI, env, or trusted config.
func (c NPMConfig) Enabled() bool {
	return c.Configured ||
		strings.TrimSpace(c.CacheDir) != "" ||
		strings.TrimSpace(c.Lockfile) != "" ||
		strings.TrimSpace(c.RegistryURL) != "" ||
		len(c.Registries) > 0 ||
		len(c.PrivatePatterns) > 0 ||
		c.Offline ||
		strings.TrimSpace(c.AutoFetch) != "" ||
		len(c.AllowPackages) > 0 ||
		len(c.DenyPackages) > 0
}

// npmAuthTokenEnvVars returns all distinct non-empty auth_token_env names
// declared on configured private registries so they are hidden from --cap env
// and registered into SecretScrubber across all surfaces.
func npmAuthTokenEnvVars(cfg NPMConfig) []string {
	if len(cfg.Registries) == 0 {
		return nil
	}
	var out []string
	for _, r := range cfg.Registries {
		if envName := strings.TrimSpace(r.AuthTokenEnv); envName != "" {
			out = appendUniqueStrings(out, envName)
		}
	}
	return out
}

func effectiveSecretEnvVars(common CommonFlags) []string {
	extra := append([]string(nil), common.ExtraSecretEnvVars...)
	return appendUniqueStrings(extra, npmAuthTokenEnvVars(common.NPM)...)
}

// Clone returns a deep copy of c.
func (c NPMConfig) Clone() NPMConfig {
	out := c
	out.PrivatePatterns = slices.Clone(c.PrivatePatterns)
	out.AllowPackages = slices.Clone(c.AllowPackages)
	out.DenyPackages = slices.Clone(c.DenyPackages)
	if len(c.Registries) > 0 {
		out.Registries = make([]npmpkg.RegistryConfig, len(c.Registries))
		for i, r := range c.Registries {
			cp := r
			cp.Scopes = slices.Clone(r.Scopes)
			cp.PrivatePatterns = slices.Clone(r.PrivatePatterns)
			out.Registries[i] = cp
		}
	}
	return out
}

// ParseAutoFetchPolicy validates and parses an `--npm-auto-fetch` mode string.
func ParseAutoFetchPolicy(raw string) (npmpkg.AutoFetchPolicy, string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "disabled":
		return npmpkg.AutoFetchDisabled, "disabled", nil
	case "prompt":
		return npmpkg.AutoFetchPrompt, "prompt", nil
	case "allowed":
		return npmpkg.AutoFetchAllowed, "allowed", nil
	default:
		return npmpkg.AutoFetchDisabled, "", fmt.Errorf("invalid --npm-auto-fetch %q (valid: disabled, prompt, allowed)", strings.TrimSpace(raw))
	}
}

// ValidateNPMConfig checks registry URLs (rejecting embedded credentials),
// auto-fetch enum values, auth_token_env syntax, and lockfile path sanity.
func ValidateNPMConfig(cfg NPMConfig) error {
	if !cfg.Enabled() {
		return nil
	}
	if _, _, err := ParseAutoFetchPolicy(cfg.AutoFetch); err != nil {
		return err
	}
	if regURL := strings.TrimSpace(cfg.RegistryURL); regURL != "" {
		rc := npmpkg.RegistryConfig{ID: "default", URL: regURL}
		if _, err := rc.NormalizedURL(); err != nil {
			return fmt.Errorf("--npm-registry: %s", redactSecretErrorText(err.Error()))
		}
	}
	seenID := make(map[string]struct{}, len(cfg.Registries))
	for i, r := range cfg.Registries {
		id := strings.TrimSpace(r.ID)
		if id == "" {
			return fmt.Errorf("npm.registries[%d]: id must not be empty", i)
		}
		if _, dup := seenID[id]; dup {
			return fmt.Errorf("npm.registries[%d]: duplicate registry id %q", i, id)
		}
		seenID[id] = struct{}{}
		if _, err := r.NormalizedURL(); err != nil {
			return fmt.Errorf("npm.registries[%d] (%s): %s", i, id, redactSecretErrorText(err.Error()))
		}
		if envName := strings.TrimSpace(r.AuthTokenEnv); envName != "" {
			if strings.ContainsAny(envName, "=\x00 \t\r\n") {
				return fmt.Errorf("npm.registries[%d] (%s): auth_token_env must be a bare environment variable name", i, id)
			}
		}
	}
	if lf := strings.TrimSpace(cfg.Lockfile); lf != "" && strings.ContainsRune(lf, '\x00') {
		return errors.New("--npm-lockfile: invalid NUL byte in path")
	}
	if cd := strings.TrimSpace(cfg.CacheDir); cd != "" && strings.ContainsRune(cd, '\x00') {
		return errors.New("--npm-cache-dir: invalid NUL byte in path")
	}
	return nil
}

// ResolveNPMCacheDir resolves the effective cross-window npm cache directory:
// explicit flag/config > DORO_NPM_CACHE_DIR > os.UserCacheDir()/doro/npm > temp fallback.
func ResolveNPMCacheDir(cfg NPMConfig, getenv func(string) string) string {
	if d := strings.TrimSpace(cfg.CacheDir); d != "" {
		if abs, err := filepath.Abs(d); err == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(d)
	}
	if getenv != nil {
		if envDir := strings.TrimSpace(getenv(EnvNPMCacheDir)); envDir != "" {
			if abs, err := filepath.Abs(envDir); err == nil {
				return filepath.Clean(abs)
			}
			return filepath.Clean(envDir)
		}
	}
	if userCache, err := os.UserCacheDir(); err == nil && strings.TrimSpace(userCache) != "" {
		return filepath.Join(userCache, "doro", "npm")
	}
	return filepath.Join(os.TempDir(), "doro-npm-cache")
}

// EffectiveNPMRegistryURL returns the normalized default registry URL.
func EffectiveNPMRegistryURL(cfg NPMConfig) string {
	if u := strings.TrimSpace(cfg.RegistryURL); u != "" {
		rc := npmpkg.RegistryConfig{ID: "default", URL: u}
		if norm, err := rc.NormalizedURL(); err == nil {
			return norm
		}
		return strings.TrimRight(u, "/")
	}
	return npmpkg.DefaultRegistryURL
}

// NPMBoundaryDigest computes a deterministic, credential-free SHA-256 digest
// capturing npm registries, offline mode, auto-fetch policy, package allow/deny
// rules, cache directory, and lockfile identity (canonical path + content hash)
// so windows with different npm lockfiles or registries never share archives.
func NPMBoundaryDigest(cfg NPMConfig, getenv func(string) string) string {
	if !cfg.Enabled() {
		return ""
	}
	_, autoFetchName, _ := ParseAutoFetchPolicy(cfg.AutoFetch)
	type regFP struct {
		ID              string   `json:"id"`
		URL             string   `json:"url"`
		Scopes          []string `json:"scopes,omitempty"`
		PrivatePatterns []string `json:"private_patterns,omitempty"`
		AuthTokenEnv    string   `json:"auth_token_env,omitempty"` // env var NAME only, never value
		Private         bool     `json:"private,omitempty"`
	}
	regs := make([]regFP, 0, len(cfg.Registries))
	for _, r := range cfg.Registries {
		u := strings.TrimRight(strings.TrimSpace(r.URL), "/")
		if norm, err := r.NormalizedURL(); err == nil {
			u = norm
		}
		regs = append(regs, regFP{
			ID:              strings.TrimSpace(r.ID),
			URL:             u,
			Scopes:          normalizeSortedUnique(r.Scopes),
			PrivatePatterns: normalizeSortedUnique(r.PrivatePatterns),
			AuthTokenEnv:    strings.TrimSpace(r.AuthTokenEnv),
			Private:         r.IsPrivate(),
		})
	}
	slices.SortFunc(regs, func(a, b regFP) int {
		return strings.Compare(a.ID, b.ID)
	})

	lockPath := strings.TrimSpace(cfg.Lockfile)
	lockHash := ""
	if lockPath != "" {
		if abs, err := filepath.Abs(lockPath); err == nil {
			lockPath = filepath.ToSlash(filepath.Clean(abs))
		}
		if raw, err := os.ReadFile(strings.TrimSpace(cfg.Lockfile)); err == nil {
			sum := sha256.Sum256(raw)
			lockHash = hex.EncodeToString(sum[:16])
		}
	}

	payload, _ := json.Marshal(struct {
		Version         int      `json:"v"`
		Registry        string   `json:"registry"`
		Registries      []regFP  `json:"registries,omitempty"`
		PrivatePatterns []string `json:"private_patterns,omitempty"`
		Offline         bool     `json:"offline,omitempty"`
		AutoFetch       string   `json:"auto_fetch"`
		AllowPackages   []string `json:"allow_packages,omitempty"`
		DenyPackages    []string `json:"deny_packages,omitempty"`
		CacheDir        string   `json:"cache_dir"`
		LockfilePath    string   `json:"lockfile_path,omitempty"`
		LockfileHash    string   `json:"lockfile_hash,omitempty"`
	}{
		Version:         1,
		Registry:        EffectiveNPMRegistryURL(cfg),
		Registries:      regs,
		PrivatePatterns: normalizeSortedUnique(cfg.PrivatePatterns),
		Offline:         cfg.Offline,
		AutoFetch:       autoFetchName,
		AllowPackages:   normalizeSortedUnique(cfg.AllowPackages),
		DenyPackages:    normalizeSortedUnique(cfg.DenyPackages),
		CacheDir:        filepath.ToSlash(ResolveNPMCacheDir(cfg, getenv)),
		LockfilePath:    lockPath,
		LockfileHash:    lockHash,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}

// NPMArchiveCustomModules returns the canonical custom_modules entries to include
// in host.ArchiveBoundary so different npm configs/lockfiles isolate archives and
// mcpserver.validateExplicitArchiveBoundary accounts for the mounted `npm` module.
func NPMArchiveCustomModules(cfg NPMConfig, compatLegacyFS bool, getenv func(string) string) []string {
	var out []string
	if cfg.Enabled() {
		out = append(out, "native:npm")
		if d := NPMBoundaryDigest(cfg, getenv); d != "" {
			out = append(out, "npm:"+d)
		}
	}
	if compatLegacyFS {
		out = append(out, "compat:legacy-fs")
	}
	return out
}

// CompatLegacyFSEnabled returns the effective `--compat-legacy-fs` flag value
// for downstream hostcap.ApplyOptions integration.
func CompatLegacyFSEnabled(common CommonFlags) bool {
	return common.CompatLegacyFS
}

func effectiveNPMConfigSummary(cfg NPMConfig, getenv func(string) string) *EffectiveNPMConfig {
	if !cfg.Enabled() {
		return nil
	}
	_, autoFetchName, _ := ParseAutoFetchPolicy(cfg.AutoFetch)
	privIDs := make([]string, 0, len(cfg.Registries))
	for _, r := range cfg.Registries {
		if id := strings.TrimSpace(r.ID); id != "" {
			privIDs = append(privIDs, id)
		}
	}
	slices.Sort(privIDs)
	return &EffectiveNPMConfig{
		Enabled:             true,
		CacheDir:            ResolveNPMCacheDir(cfg, getenv),
		Lockfile:            strings.TrimSpace(cfg.Lockfile),
		Registry:            EffectiveNPMRegistryURL(cfg),
		PrivateRegistryIDs:  privIDs,
		PrivatePatternCount: len(cfg.PrivatePatterns),
		Offline:             cfg.Offline,
		AutoFetch:           autoFetchName,
		BoundaryDigest:      NPMBoundaryDigest(cfg, getenv),
	}
}

// parseNPMUserConfigJSON strictly decodes and validates a trusted user-level
// `npm` JSON block, rejecting unknown fields (such as literal `token`/`auth_token`
// /`password` credentials) and resolving relative paths against cfgDir.
func parseNPMUserConfigJSON(raw json.RawMessage, cfgPath, cfgDir string) (NPMConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return NPMConfig{}, nil
	}
	var parsed NPMUserConfigJSON
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return NPMConfig{}, fmt.Errorf("config %q: field \"npm\": %s", cfgPath, redactSecretErrorText(err.Error()))
	}
	cfg := NPMConfig{
		Configured:      true,
		RegistryURL:     strings.TrimSpace(parsed.Registry),
		PrivatePatterns: appendUniqueStrings(nil, parsed.PrivatePatterns...),
		AutoFetch:       strings.TrimSpace(parsed.AutoFetch),
		AllowPackages:   appendUniqueStrings(nil, parsed.AllowPackages...),
		DenyPackages:    appendUniqueStrings(nil, parsed.DenyPackages...),
	}
	if parsed.Offline != nil {
		cfg.Offline = *parsed.Offline
	}
	if cd := strings.TrimSpace(parsed.CacheDir); cd != "" {
		cfg.CacheDir = resolveConfigPath(cd, cfgDir)
	}
	if lf := strings.TrimSpace(parsed.Lockfile); lf != "" {
		cfg.Lockfile = resolveConfigPath(lf, cfgDir)
	}
	for _, r := range parsed.Registries {
		cfg.Registries = append(cfg.Registries, npmpkg.RegistryConfig{
			ID:              strings.TrimSpace(r.ID),
			URL:             strings.TrimSpace(r.URL),
			Scopes:          appendUniqueStrings(nil, r.Scopes...),
			PrivatePatterns: appendUniqueStrings(nil, r.PrivatePatterns...),
			AuthTokenEnv:    strings.TrimSpace(r.AuthTokenEnv),
			Private:         r.Private,
		})
	}
	if err := ValidateNPMConfig(cfg); err != nil {
		return NPMConfig{}, fmt.Errorf("config %q: %w", cfgPath, err)
	}
	return cfg, nil
}

func mergeNPMConfig(dst *NPMConfig, src NPMConfig) {
	if dst == nil || !src.Enabled() {
		return
	}
	dst.Configured = dst.Configured || src.Configured
	if strings.TrimSpace(src.CacheDir) != "" {
		dst.CacheDir = src.CacheDir
	}
	if strings.TrimSpace(src.Lockfile) != "" {
		dst.Lockfile = src.Lockfile
	}
	if strings.TrimSpace(src.RegistryURL) != "" {
		dst.RegistryURL = src.RegistryURL
	}
	if len(src.Registries) > 0 {
		// Merge registries by ID so higher-priority config overrides matching IDs.
		byID := make(map[string]int, len(dst.Registries))
		for i, r := range dst.Registries {
			byID[r.ID] = i
		}
		for _, r := range src.Registries {
			cp := r
			cp.Scopes = slices.Clone(r.Scopes)
			cp.PrivatePatterns = slices.Clone(r.PrivatePatterns)
			if idx, ok := byID[r.ID]; ok {
				dst.Registries[idx] = cp
			} else {
				byID[r.ID] = len(dst.Registries)
				dst.Registries = append(dst.Registries, cp)
			}
		}
	}
	dst.PrivatePatterns = appendUniqueStrings(dst.PrivatePatterns, src.PrivatePatterns...)
	if src.Offline {
		dst.Offline = true
	}
	if strings.TrimSpace(src.AutoFetch) != "" {
		dst.AutoFetch = src.AutoFetch
	}
	dst.AllowPackages = appendUniqueStrings(dst.AllowPackages, src.AllowPackages...)
	dst.DenyPackages = appendUniqueStrings(dst.DenyPackages, src.DenyPackages...)
}

// NPMBridgeBuildOptions supplies runtime hooks when constructing a window's npm Bridge.
type NPMBridgeBuildOptions struct {
	Getenv   func(string) string
	Approval *approval.Engine
	Scrubber *secrets.SecretScrubber
}

// BuildNPMBridge creates a window-scoped *npmpkg.Bridge (and optional seeded
// *mode.PackageContext when cfg.Lockfile is set) wired to approval.Engine,
// receipts.Collector, and secrets.SecretScrubber.
//
// Approving npm.install never escalates HostCaps (fs/exec/env).
func BuildNPMBridge(ctx context.Context, cfg NPMConfig, opts NPMBridgeBuildOptions) (*npmpkg.Bridge, *mode.PackageContext, error) {
	if !cfg.Enabled() {
		return nil, nil, nil
	}
	if err := ValidateNPMConfig(cfg); err != nil {
		return nil, nil, err
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	autoFetchPolicy, _, err := ParseAutoFetchPolicy(cfg.AutoFetch)
	if err != nil {
		return nil, nil, err
	}

	// Register any configured private registry auth token values into the window
	// scrubber so tokens can never leak into JS output, errors, or receipts.
	if opts.Scrubber != nil {
		for _, reg := range cfg.Registries {
			if envName := strings.TrimSpace(reg.AuthTokenEnv); envName != "" {
				if tok := strings.TrimSpace(getenv(envName)); tok != "" {
					opts.Scrubber.RegisterValue(tok)
				}
			}
		}
	}

	router := &npmpkg.RegistryRouter{
		DefaultRegistry: &npmpkg.RegistryConfig{
			ID:  "default",
			URL: EffectiveNPMRegistryURL(cfg),
		},
		Registries:      slices.Clone(cfg.Registries),
		PrivatePatterns: slices.Clone(cfg.PrivatePatterns),
	}
	regClient := &npmpkg.RegistryClient{
		Router:  router,
		Getenv:  getenv,
		Offline: cfg.Offline,
	}
	cacheDir := ResolveNPMCacheDir(cfg, getenv)
	cache := npmpkg.NewCache(cacheDir, npmpkg.DefaultUnpackLimits())

	baseEng := opts.Approval
	approveFn := func(aCtx context.Context, req npmpkg.InstallApprovalRequest) error {
		eng := approval.FromContext(aCtx)
		if eng == nil {
			eng = baseEng
		}
		if eng == nil {
			return nil
		}
		detail := fmt.Sprintf("phase=%s registry=%s cache_hit=%t", req.Phase, req.RegistryID, req.CacheHit)
		act := approval.Action{
			Kind:     ActionNPMInstall,
			Mutating: true,
			Target:   req.Package + "@" + req.Version,
			Detail:   detail,
		}
		return eng.Check(aCtx, act, nil)
	}

	receiptFn := func(rCtx context.Context, ev npmpkg.ReceiptEvent) {
		col := receipts.FromContext(rCtx)
		if col == nil {
			return
		}
		if ev.Status == "started" {
			return
		}
		kind := receipts.Kind("npm." + ev.Action)
		mutating := ev.Action == "install" || ev.Action == "prepare"
		target := ev.Package
		if ev.Version != "" {
			target = ev.Package + "@" + ev.Version
		}
		h := col.Attempt(kind, mutating, target)
		switch ev.Status {
		case "completed":
			h.MarkCompleted(nil, nil)
		case "denied":
			h.MarkDenied("npm_denied", ev.Error)
		default:
			h.MarkFailed("npm_error", ev.Error, nil)
		}
	}

	var redactFn npmpkg.Redactor
	if opts.Scrubber != nil {
		redactFn = opts.Scrubber.RedactOverlapping
	}

	installer := &npmpkg.Installer{
		Registry: regClient,
		Cache:    cache,
		Approve:  approveFn,
	}
	bridge, err := npmpkg.NewBridge(npmpkg.BridgeOptions{
		Installer:     installer,
		AutoFetch:     autoFetchPolicy,
		AllowPackages: cfg.AllowPackages,
		DenyPackages:  cfg.DenyPackages,
		Receipts:      receiptFn,
		Redact:        redactFn,
	})
	if err != nil {
		return nil, nil, err
	}

	var pkgCtx *mode.PackageContext
	if lfPath := strings.TrimSpace(cfg.Lockfile); lfPath != "" {
		raw, rErr := os.ReadFile(lfPath)
		if rErr != nil {
			return nil, nil, fmt.Errorf("read --npm-lockfile %q: %w", lfPath, rErr)
		}
		lock, pErr := npmpkg.ParseLockfile(raw)
		if pErr != nil {
			return nil, nil, fmt.Errorf("parse --npm-lockfile %q: %w", lfPath, pErr)
		}
		if _, sErr := bridge.SeedLockfile(ctx, lock); sErr != nil {
			return nil, nil, fmt.Errorf("replay --npm-lockfile %q: %w", lfPath, sErr)
		}
		pkgCtx = BridgePackageContext(bridge.Lockfile())
	}

	return bridge, pkgCtx, nil
}

// BridgePackageContext projects a validated *npmpkg.Lockfile into `#430`'s
// immutable *mode.PackageContext so multi-version `/pkg/<reg>/<name>@<ver>-<sri>`
// packages coexist cleanly across both `require()` and `import`/`import()`.
func BridgePackageContext(lock *npmpkg.Lockfile) *mode.PackageContext {
	if lock == nil || len(lock.Packages) == 0 {
		return nil
	}
	ctx := &mode.PackageContext{
		RootDependencies: make(map[string]string, len(lock.Roots)),
		Packages:         make(map[string]*mode.PackageInstance, len(lock.Packages)),
	}
	for rootName, instID := range lock.Roots {
		if pkg, ok := lock.Packages[instID]; ok {
			ctx.RootDependencies[rootName] = pkg.VirtualRoot
		}
	}
	for _, pkg := range lock.Packages {
		deps := make(map[string]string, len(pkg.Dependencies)+len(pkg.OptionalDependencies)+len(pkg.PeerDependencies))
		for depName, childID := range pkg.OptionalDependencies {
			if child, ok := lock.Packages[childID]; ok {
				deps[depName] = child.VirtualRoot
			}
		}
		for depName, childID := range pkg.PeerDependencies {
			if child, ok := lock.Packages[childID]; ok {
				deps[depName] = child.VirtualRoot
			}
		}
		for depName, childID := range pkg.Dependencies {
			if child, ok := lock.Packages[childID]; ok {
				deps[depName] = child.VirtualRoot
			}
		}
		ctx.Packages[pkg.VirtualRoot] = &mode.PackageInstance{
			Root:         pkg.VirtualRoot,
			RegistryID:   pkg.RegistryID,
			Name:         pkg.Name,
			Version:      pkg.Version,
			Integrity:    pkg.Integrity,
			Dependencies: deps,
		}
	}
	return ctx
}

type compositeNPMSourceLoader struct {
	local  mode.SourceLoader
	bridge *npmpkg.Bridge
}

var (
	_ mode.SourceLoader  = (*compositeNPMSourceLoader)(nil)
	_ mode.OriginLoader  = (*compositeNPMSourceLoader)(nil)
	_ mode.PackageLister = (*compositeNPMSourceLoader)(nil)
)

// ComposeSourceLoader layers an optional local `--modules-dir` SourceLoader with
// a live `*npmpkg.Bridge`, supporting canonical `/pkg/...` multi-version roots,
// root `/node_modules/<pkg>/...`, and nested `/node_modules/<parent>/node_modules/<dep>/...`.
func ComposeSourceLoader(local mode.SourceLoader, bridge *npmpkg.Bridge) mode.SourceLoader {
	if bridge == nil {
		return local
	}
	return &compositeNPMSourceLoader{local: local, bridge: bridge}
}

func (c *compositeNPMSourceLoader) Load(virtualPath string) ([]byte, error) {
	if strings.HasPrefix(path.Clean(virtualPath), "/pkg/") {
		return c.bridge.Load(virtualPath)
	}
	if c.local != nil {
		data, err := c.local.Load(virtualPath)
		if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
			return data, err
		}
	}
	if data, err := c.bridge.Load(virtualPath); err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
		return data, err
	}
	return c.loadNestedNodeModules(virtualPath)
}

func (c *compositeNPMSourceLoader) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	if strings.HasPrefix(path.Clean(virtualPath), "/pkg/") {
		data, err := c.bridge.Load(virtualPath)
		return data, "", err
	}
	if c.local != nil {
		if ol, ok := c.local.(mode.OriginLoader); ok {
			data, origin, err := ol.LoadSourceWithOrigin(virtualPath)
			if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
				return data, origin, err
			}
		} else {
			data, err := c.local.Load(virtualPath)
			if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
				return data, "", err
			}
		}
	}
	data, err := c.Load(virtualPath)
	return data, "", err
}

func (c *compositeNPMSourceLoader) ListPackages() []string {
	var out []string
	if c.local != nil {
		if pl, ok := c.local.(mode.PackageLister); ok {
			out = append(out, pl.ListPackages()...)
		}
	}
	if c.bridge != nil {
		out = append(out, c.bridge.ListPackages()...)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// loadNestedNodeModules resolves nested `/node_modules/<parent>/node_modules/<child>/<rel>`
// chains through the bridge's live VirtualFSView dependency edges so dynamically
// installed transitive & multi-version dependencies resolve cleanly even when
// PackageContext was not pre-seeded before VM startup.
func (c *compositeNPMSourceLoader) loadNestedNodeModules(virtualPath string) ([]byte, error) {
	if c.bridge == nil {
		return nil, mode.ErrModuleNotFound
	}
	if strings.ContainsRune(virtualPath, '\x00') || strings.ContainsRune(virtualPath, '\\') {
		return nil, fmt.Errorf("%w: invalid virtual path", mode.ErrInvalidSpecifier)
	}
	for _, seg := range strings.Split(virtualPath, "/") {
		if seg == ".." {
			return nil, fmt.Errorf("%w: path traversal forbidden", mode.ErrInvalidSpecifier)
		}
	}
	clean := path.Clean(virtualPath)
	if !strings.HasPrefix(clean, "/node_modules/") {
		return nil, mode.ErrModuleNotFound
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/node_modules/"), "/node_modules/")
	if len(parts) < 2 {
		return nil, mode.ErrModuleNotFound
	}
	vfs := c.bridge.VirtualView()
	if vfs == nil {
		return nil, mode.ErrModuleNotFound
	}
	cur, ok := vfs.RootInstance(parts[0])
	if !ok {
		return nil, mode.ErrModuleNotFound
	}
	for i := 1; i < len(parts)-1; i++ {
		next, found := vfs.ResolveDependency(cur.InstanceID, parts[i])
		if !found {
			return nil, mode.ErrModuleNotFound
		}
		cur = next
	}
	lastSeg := parts[len(parts)-1]
	depName, relPath, ok := splitNPMNodeModulesRel(lastSeg)
	if !ok {
		return nil, mode.ErrModuleNotFound
	}
	target, found := vfs.ResolveDependency(cur.InstanceID, depName)
	if !found {
		return nil, mode.ErrModuleNotFound
	}
	return c.bridge.Load(target.VirtualRoot + "/" + relPath)
}

func splitNPMNodeModulesRel(rest string) (pkgName, relPath string, ok bool) {
	if rest == "" {
		return "", "", false
	}
	if strings.HasPrefix(rest, "@") {
		parts := strings.SplitN(rest, "/", 3)
		if len(parts) < 3 || parts[2] == "" {
			return "", "", false
		}
		return parts[0] + "/" + parts[1], parts[2], true
	}
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) < 2 || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// sanitizeNPMRegistryURLForError redacts any embedded userinfo or query tokens in URLs.
func sanitizeNPMRegistryURLForError(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "[REDACTED_URL]"
	}
	u.User = nil
	u.RawQuery = ""
	return u.String()
}

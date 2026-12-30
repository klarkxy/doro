package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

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

	// ActionNPMNetwork identifies dispatch-time approval actions for outbound npm registry requests.
	ActionNPMNetwork approval.ActionKind = "npm.network"
)

// ErrWorkspaceNPMConfigNotAllowed indicates an untrusted workspace .doro.json
// attempted to configure npm registries, auto_fetch, auth tokens, or compat_legacy_fs.
var ErrWorkspaceNPMConfigNotAllowed = errors.New("workspace .doro.json must not configure npm settings, auto_fetch, registries, auth tokens, or compat_legacy_fs")

// NPMConfig holds validated, credential-free npm package acquisition and replay
// configuration shared across CLI, TUI, REPL, Run, MCP, ACP, and Desktop.
type NPMConfig struct {
	Configured         bool                    `json:"-"`
	CacheDir           string                  `json:"cache_dir,omitempty"`
	CacheDirSet        bool                    `json:"-"`
	Lockfile           string                  `json:"lockfile,omitempty"`
	LockfileSet        bool                    `json:"-"`
	RegistryURL        string                  `json:"registry,omitempty"`
	RegistryURLSet     bool                    `json:"-"`
	Registries         []npmpkg.RegistryConfig `json:"registries,omitempty"`
	RegistriesSet      bool                    `json:"-"`
	PrivatePatterns    []string                `json:"private_patterns,omitempty"`
	PrivatePatternsSet bool                    `json:"-"`
	Offline            bool                    `json:"offline,omitempty"`
	OfflineSet         bool                    `json:"-"`
	AutoFetch          string                  `json:"auto_fetch,omitempty"` // disabled | prompt | allowed
	AutoFetchSet       bool                    `json:"-"`
	AllowPackages      []string                `json:"allow_packages,omitempty"`
	AllowPackagesSet   bool                    `json:"-"`
	DenyPackages       []string                `json:"deny_packages,omitempty"`
	DenyPackagesSet    bool                    `json:"-"`
	PinnedLockfileRaw  []byte                  `json:"-"`
	SkipLockfileSeed   bool                    `json:"-"`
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
	out.PinnedLockfileRaw = slices.Clone(c.PinnedLockfileRaw)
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

// validateNPMRegistryBaseURL strictly validates a registry base URL, rejecting
// embedded credentials, query strings, and fragments so tokens can never be
// passed via URL parameters or printed in diagnostics.
func validateNPMRegistryBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("registry URL must not be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid registry URL %q", sanitizeNPMRegistryURLForError(trimmed))
	}
	if u.User != nil {
		return "", errors.New("registry URL must not embed credentials; use auth_token_env")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(trimmed, "?#") {
		return "", errors.New("registry URL must not contain query parameters or fragments; use auth_token_env")
	}
	rc := npmpkg.RegistryConfig{ID: "default", URL: trimmed}
	norm, err := rc.NormalizedURL()
	if err != nil {
		return "", errors.New(redactSecretErrorText(err.Error()))
	}
	return norm, nil
}

// ValidateNPMConfig checks registry URLs (rejecting embedded credentials,
// query strings, and fragments), auto-fetch enum values, auth_token_env
// syntax, and lockfile path sanity.
func ValidateNPMConfig(cfg NPMConfig) error {
	if !cfg.Enabled() {
		return nil
	}
	if _, _, err := ParseAutoFetchPolicy(cfg.AutoFetch); err != nil {
		return err
	}
	if regURL := strings.TrimSpace(cfg.RegistryURL); regURL != "" {
		if _, err := validateNPMRegistryBaseURL(regURL); err != nil {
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
		if _, err := validateNPMRegistryBaseURL(r.URL); err != nil {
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

// EffectiveNPMRegistryURL returns the normalized, sanitized default registry URL
// (stripping any userinfo, query parameters, or fragments as defense-in-depth).
func EffectiveNPMRegistryURL(cfg NPMConfig) string {
	if u := strings.TrimSpace(cfg.RegistryURL); u != "" {
		if norm, err := validateNPMRegistryBaseURL(u); err == nil {
			return norm
		}
		return sanitizeNPMRegistryURLForError(u)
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
		u := sanitizeNPMRegistryURLForError(r.URL)
		if norm, err := validateNPMRegistryBaseURL(r.URL); err == nil {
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
	// Preserve exact registry declaration order because RegistryRouter.Route
	// resolves overlapping scopes/patterns by first match.

	lockPath := strings.TrimSpace(cfg.Lockfile)
	lockHash := ""
	if lockPath != "" {
		if abs, err := filepath.Abs(lockPath); err == nil {
			lockPath = filepath.ToSlash(filepath.Clean(abs))
		}
		if len(cfg.PinnedLockfileRaw) > 0 {
			sum := sha256.Sum256(cfg.PinnedLockfileRaw)
			lockHash = hex.EncodeToString(sum[:16])
		} else if raw, err := os.ReadFile(strings.TrimSpace(cfg.Lockfile)); err == nil {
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
	if err := checkNoDuplicateJSONKeysCI(trimmed); err != nil {
		return NPMConfig{}, fmt.Errorf("config %q: field \"npm\": %s", cfgPath, redactSecretErrorText(err.Error()))
	}
	var parsed NPMUserConfigJSON
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return NPMConfig{}, fmt.Errorf("config %q: field \"npm\": %s", cfgPath, redactSecretErrorText(err.Error()))
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawFields); err != nil {
		return NPMConfig{}, fmt.Errorf("config %q: field \"npm\": %s", cfgPath, redactSecretErrorText(err.Error()))
	}
	hasField := func(k string) bool {
		for rawKey, v := range rawFields {
			if strings.EqualFold(rawKey, k) {
				return !bytes.Equal(bytes.TrimSpace(v), []byte("null"))
			}
		}
		return false
	}
	cfg := NPMConfig{
		Configured:         true,
		RegistryURL:        strings.TrimSpace(parsed.Registry),
		RegistryURLSet:     hasField("registry"),
		PrivatePatterns:    appendUniqueStrings(nil, parsed.PrivatePatterns...),
		PrivatePatternsSet: hasField("private_patterns"),
		AutoFetch:          strings.TrimSpace(parsed.AutoFetch),
		AutoFetchSet:       hasField("auto_fetch"),
		AllowPackages:      appendUniqueStrings(nil, parsed.AllowPackages...),
		AllowPackagesSet:   hasField("allow_packages"),
		DenyPackages:       appendUniqueStrings(nil, parsed.DenyPackages...),
		DenyPackagesSet:    hasField("deny_packages"),
		RegistriesSet:      hasField("registries"),
	}
	if parsed.Offline != nil {
		cfg.Offline = *parsed.Offline
		cfg.OfflineSet = true
	}
	if cd := strings.TrimSpace(parsed.CacheDir); cd != "" {
		cfg.CacheDir = resolveConfigPath(cd, cfgDir)
		cfg.CacheDirSet = true
	}
	if lf := strings.TrimSpace(parsed.Lockfile); lf != "" {
		cfg.Lockfile = resolveConfigPath(lf, cfgDir)
		cfg.LockfileSet = true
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

// overlayNPMConfig merges higher-priority npm settings (over) onto lower-priority
// settings (base), preserving explicit field presence so explicit MCP config and
// CLI flags always take precedence over user defaults without losing offline mode,
// private registries, or allow/deny package restrictions.
func overlayNPMConfig(base, over NPMConfig) NPMConfig {
	if !over.Enabled() {
		return base.Clone()
	}
	if !base.Enabled() {
		return over.Clone()
	}
	out := base.Clone()
	out.Configured = out.Configured || over.Configured
	if over.CacheDirSet || strings.TrimSpace(over.CacheDir) != "" {
		out.CacheDir = over.CacheDir
		out.CacheDirSet = true
	}
	if over.LockfileSet || strings.TrimSpace(over.Lockfile) != "" {
		out.Lockfile = over.Lockfile
		out.LockfileSet = true
	}
	if over.RegistryURLSet || strings.TrimSpace(over.RegistryURL) != "" {
		out.RegistryURL = over.RegistryURL
		out.RegistryURLSet = true
	}
	if over.RegistriesSet || len(over.Registries) > 0 {
		if over.RegistriesSet {
			out.Registries = make([]npmpkg.RegistryConfig, len(over.Registries))
			for i, r := range over.Registries {
				cp := r
				cp.Scopes = slices.Clone(r.Scopes)
				cp.PrivatePatterns = slices.Clone(r.PrivatePatterns)
				out.Registries[i] = cp
			}
			out.RegistriesSet = true
		} else {
			byID := make(map[string]int, len(out.Registries))
			for i, r := range out.Registries {
				byID[r.ID] = i
			}
			for _, r := range over.Registries {
				cp := r
				cp.Scopes = slices.Clone(r.Scopes)
				cp.PrivatePatterns = slices.Clone(r.PrivatePatterns)
				if idx, ok := byID[r.ID]; ok {
					out.Registries[idx] = cp
				} else {
					byID[r.ID] = len(out.Registries)
					out.Registries = append(out.Registries, cp)
				}
			}
		}
	}
	if len(over.PrivatePatterns) > 0 || over.PrivatePatternsSet {
		out.PrivatePatterns = appendUniqueStrings(out.PrivatePatterns, over.PrivatePatterns...)
		out.PrivatePatternsSet = out.PrivatePatternsSet || over.PrivatePatternsSet
	}
	if over.OfflineSet || over.Offline {
		out.Offline = over.Offline
		out.OfflineSet = true
	}
	if over.AutoFetchSet || strings.TrimSpace(over.AutoFetch) != "" {
		out.AutoFetch = over.AutoFetch
		out.AutoFetchSet = true
	}
	if over.AllowPackagesSet || len(over.AllowPackages) > 0 {
		out.AllowPackages = slices.Clone(over.AllowPackages)
		out.AllowPackagesSet = true
	}
	if len(over.DenyPackages) > 0 || over.DenyPackagesSet {
		out.DenyPackages = appendUniqueStrings(out.DenyPackages, over.DenyPackages...)
		out.DenyPackagesSet = out.DenyPackagesSet || over.DenyPackagesSet
	}
	return out
}

func mergeNPMConfig(dst *NPMConfig, src NPMConfig) {
	if dst == nil || !src.Enabled() {
		return
	}
	*dst = overlayNPMConfig(*dst, src)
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
	allowCopy := slices.Clone(cfg.AllowPackages)
	denyCopy := slices.Clone(cfg.DenyPackages)
	baseEng := opts.Approval

	regClient := &npmpkg.RegistryClient{
		Router: router,
		HTTPClient: &http.Client{
			Timeout: npmpkg.DefaultRegistryBudgets().RequestTimeout,
			Transport: &npmPolicyTransport{
				base:         http.DefaultTransport,
				router:       router,
				allow:        allowCopy,
				deny:         denyCopy,
				baseApproval: baseEng,
			},
		},
		Getenv:  getenv,
		Offline: cfg.Offline,
	}
	cacheDir := ResolveNPMCacheDir(cfg, getenv)
	cache := npmpkg.NewCache(cacheDir, npmpkg.DefaultUnpackLimits())

	type npmReceiptKey struct {
		col    *receipts.Collector
		action string
		pkg    string
	}
	var activePrepare atomic.Int32
	var receiptMu sync.Mutex
	activeHandles := make(map[npmReceiptKey][]*receipts.Handle)

	peekActiveHandle := func(col *receipts.Collector, action, pkg string) *receipts.Handle {
		if col == nil {
			return nil
		}
		receiptMu.Lock()
		defer receiptMu.Unlock()
		if q := activeHandles[npmReceiptKey{col: col, action: action, pkg: pkg}]; len(q) > 0 {
			return q[0]
		}
		// Match multi-spec or transitive installs for the active action on this collector.
		for k, q := range activeHandles {
			if k.col == col && k.action == action && len(q) > 0 {
				return q[0]
			}
		}
		return nil
	}
	pushActiveHandle := func(col *receipts.Collector, action, pkg string, h *receipts.Handle) {
		if col == nil || h == nil {
			return
		}
		key := npmReceiptKey{col: col, action: action, pkg: pkg}
		receiptMu.Lock()
		activeHandles[key] = append(activeHandles[key], h)
		receiptMu.Unlock()
	}
	popActiveHandle := func(col *receipts.Collector, action, pkg string) *receipts.Handle {
		if col == nil {
			return nil
		}
		key := npmReceiptKey{col: col, action: action, pkg: pkg}
		receiptMu.Lock()
		defer receiptMu.Unlock()
		q := activeHandles[key]
		if len(q) == 0 {
			return nil
		}
		h := q[0]
		if len(q) == 1 {
			delete(activeHandles, key)
		} else {
			activeHandles[key] = q[1:]
		}
		return h
	}

	approveFn := func(aCtx context.Context, req npmpkg.InstallApprovalRequest) error {
		// Enforce allow_packages / deny_packages for EVERY direct, transitive,
		// optional, and replayed package regardless of approval mode (even yolo).
		if err := checkCLIPackagePolicy(req.Package, allowCopy, denyCopy); err != nil {
			return err
		}
		eng := approval.FromContext(aCtx)
		if eng == nil {
			eng = baseEng
		}
		// Under --npm-auto-fetch=prompt, on-demand import() preparation must NEVER
		// auto-install silently without an interactive approval policy.
		if autoFetchPolicy == npmpkg.AutoFetchPrompt && (isAutoFetchPrepare(aCtx) || activePrepare.Load() > 0) {
			if eng == nil || eng.Mode == approval.ModeYOLO {
				return fmt.Errorf("%w: --npm-auto-fetch=prompt requires an interactive approval engine", npmpkg.ErrApprovalDenied)
			}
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
		rh := peekActiveHandle(receipts.FromContext(aCtx), req.Phase, req.Package)
		return eng.Check(aCtx, act, rh)
	}

	receiptFn := func(rCtx context.Context, ev npmpkg.ReceiptEvent) {
		if ev.Action == "prepare" {
			switch ev.Status {
			case "started":
				activePrepare.Add(1)
			case "completed", "failed":
				if activePrepare.Add(-1) < 0 {
					activePrepare.Store(0)
				}
			}
		}
		col := receipts.FromContext(rCtx)
		if col == nil {
			return
		}
		kind := receipts.Kind("npm." + ev.Action)
		mutating := ev.Action == "install" || ev.Action == "prepare"
		target := ev.Package
		if ev.Version != "" {
			target = ev.Package + "@" + ev.Version
		}
		if ev.Status == "started" {
			h := col.Attempt(kind, mutating, target)
			h.MarkStarted(nil)
			pushActiveHandle(col, ev.Action, ev.Package, h)
			return
		}
		h := popActiveHandle(col, ev.Action, ev.Package)
		if h == nil {
			h = col.Attempt(kind, mutating, target)
		}
		switch ev.Status {
		case "completed":
			h.MarkCompleted(nil, nil)
		case "denied":
			// If approval.Engine already marked this handle with readonly_policy
			// or approval_unavailable, MarkDenied is a no-op (first terminal wins).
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
	if lfPath := strings.TrimSpace(cfg.Lockfile); lfPath != "" || len(cfg.PinnedLockfileRaw) > 0 {
		raw := cfg.PinnedLockfileRaw
		if len(raw) == 0 {
			var rErr error
			raw, rErr = os.ReadFile(lfPath)
			if rErr != nil {
				return nil, nil, fmt.Errorf("read --npm-lockfile %q: %w", lfPath, rErr)
			}
		}
		lock, pErr := npmpkg.ParseLockfile(raw)
		if pErr != nil {
			return nil, nil, fmt.Errorf("parse --npm-lockfile %q: %w", lfPath, pErr)
		}
		if vErr := validateLockfileAgainstPolicy(lock, cfg, router); vErr != nil {
			return nil, nil, fmt.Errorf("replay --npm-lockfile %q: %w", lfPath, vErr)
		}
		if !cfg.SkipLockfileSeed {
			if _, sErr := bridge.SeedLockfile(ctx, lock); sErr != nil {
				return nil, nil, fmt.Errorf("replay --npm-lockfile %q: %w", lfPath, sErr)
			}
			pkgCtx = BridgePackageContext(bridge.Lockfile())
		}
	}

	return bridge, pkgCtx, nil
}

// PinNPMLockfile reads and validates cfg.Lockfile once at startup and stores
// its immutable bytes in cfg.PinnedLockfileRaw so boundary digests and all
// subsequent VM generations / cold wakes / session.reset() calls use the exact
// same lockfile snapshot regardless of later on-disk replacements.
func PinNPMLockfile(cfg *NPMConfig) error {
	if cfg == nil {
		return nil
	}
	lfPath := strings.TrimSpace(cfg.Lockfile)
	if lfPath == "" || len(cfg.PinnedLockfileRaw) > 0 {
		return nil
	}
	raw, err := os.ReadFile(lfPath)
	if err != nil {
		return fmt.Errorf("read --npm-lockfile %q: %w", lfPath, err)
	}
	if _, err := npmpkg.ParseLockfile(raw); err != nil {
		return fmt.Errorf("parse --npm-lockfile %q: %w", lfPath, err)
	}
	cfg.PinnedLockfileRaw = slices.Clone(raw)
	return nil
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
		// Match npmpkg.MountedGraph.ResolveDependency priority:
		// Dependencies > OptionalDependencies > PeerDependencies.
		for depName, childID := range pkg.PeerDependencies {
			if child, ok := lock.Packages[childID]; ok {
				deps[depName] = child.VirtualRoot
			}
		}
		for depName, childID := range pkg.OptionalDependencies {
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

type autoFetchPrepareCtxKey struct{}

func withAutoFetchPrepare(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, autoFetchPrepareCtxKey{}, true)
}

func isAutoFetchPrepare(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(autoFetchPrepareCtxKey{}).(bool)
	return v
}

// LivePackageContextProvider returns a race-free provider yielding immutable
// *mode.PackageContext snapshots synchronized to bridge's live VirtualView so
// dynamically installed packages and shared transitive dependencies always
// resolve to their canonical /pkg/... VirtualRoot (initCount == 1).
func LivePackageContextProvider(bridge *npmpkg.Bridge, fallback *mode.PackageContext) func() *mode.PackageContext {
	if bridge == nil {
		if fallback == nil {
			return nil
		}
		return func() *mode.PackageContext { return fallback }
	}
	var (
		mu       sync.Mutex
		lastView npmpkg.VirtualFSView
		lastCtx  = fallback
	)
	if cur := bridge.VirtualView(); cur != nil {
		lastView = cur
		if built := BridgePackageContext(bridge.Lockfile()); built != nil {
			lastCtx = built
		}
	}
	return func() *mode.PackageContext {
		mu.Lock()
		defer mu.Unlock()
		cur := bridge.VirtualView()
		if cur == lastView {
			return lastCtx
		}
		lastView = cur
		if built := BridgePackageContext(bridge.Lockfile()); built != nil {
			lastCtx = built
		} else {
			lastCtx = fallback
		}
		return lastCtx
	}
}

// PrepareDynamicImportHook adapts a window-scoped *npmpkg.Bridge into
// mode.Options.PrepareDynamicImport for cancelable, policy-gated async import().
// Undeclared phantom imports originating inside locked /pkg/... packages are
// never auto-installed into window root.
func wrapPrepareDynamicImportErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, npmpkg.ErrNotFound):
		return errors.Join(mode.ErrModuleNotFound, err)
	case errors.Is(err, npmpkg.ErrApprovalDenied), errors.Is(err, npmpkg.ErrRevoked), errors.Is(err, npmpkg.ErrPrivateBlocked):
		return errors.Join(mode.ErrModuleAccessDenied, err)
	case errors.Is(err, npmpkg.ErrInvalidSpec):
		return errors.Join(mode.ErrInvalidSpecifier, err)
	default:
		return err
	}
}

func PrepareDynamicImportHook(bridge *npmpkg.Bridge) func(ctx context.Context, specifier, referrer string) error {
	if bridge == nil {
		return nil
	}
	return func(ctx context.Context, specifier, referrer string) error {
		if cleanRef := path.Clean(strings.TrimSpace(referrer)); strings.HasPrefix(cleanRef, "/pkg/") {
			pkgName, ok := npmpkg.ParseBarePackageName(specifier)
			if !ok {
				pkgName = specifier
			}
			return wrapPrepareDynamicImportErr(bridge.FormatMissingPackageError(pkgName, specifier, referrer))
		}
		_, err := bridge.PrepareForImport(withAutoFetchPrepare(ctx), specifier, referrer)
		return wrapPrepareDynamicImportErr(err)
	}
}

// ApplyNPMModeOptions attaches the static fallback PackageContext, live
// race-free PackageContextProvider, and async PrepareDynamicImport hook for a
// window's npm bridge onto opts.
func ApplyNPMModeOptions(opts mode.Options, bridge *npmpkg.Bridge, pkgCtx *mode.PackageContext) mode.Options {
	if pkgCtx != nil {
		opts.PackageContext = pkgCtx
	}
	if bridge != nil {
		opts.PackageContextProvider = LivePackageContextProvider(bridge, pkgCtx)
		opts.PrepareDynamicImport = PrepareDynamicImportHook(bridge)
	}
	return opts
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

func (c *compositeNPMSourceLoader) localOwnsRootPackage(virtualPath string) bool {
	if c.local == nil {
		return false
	}
	clean := path.Clean(virtualPath)
	if !strings.HasPrefix(clean, "/node_modules/") {
		return false
	}
	rest := strings.TrimPrefix(clean, "/node_modules/")
	firstSeg := rest
	if idx := strings.Index(rest, "/node_modules/"); idx >= 0 {
		firstSeg = rest[:idx]
	}
	pkgName, _, ok := splitNPMNodeModulesRel(firstSeg)
	if !ok {
		if npmpkg.ValidatePackageName(firstSeg) == nil {
			pkgName = firstSeg
			ok = true
		}
	}
	if !ok || pkgName == "" {
		return false
	}
	// Check whether c.local provides a package manifest or lists this package so
	// a local package's manifest or nested /node_modules/ probes can never mix
	// with files or dependencies from a same-named npm package.
	if _, err := c.local.Load("/node_modules/" + pkgName + "/package.json"); err == nil {
		return true
	}
	if pl, ok := c.local.(mode.PackageLister); ok {
		if slices.Contains(pl.ListPackages(), pkgName) {
			return true
		}
	}
	return false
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
		if c.localOwnsRootPackage(virtualPath) {
			return nil, mode.ErrModuleNotFound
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
		if c.localOwnsRootPackage(virtualPath) {
			return nil, "", mode.ErrModuleNotFound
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

// sanitizeNPMRegistryURLForError redacts any embedded userinfo, query tokens,
// or URL fragments before emitting URLs in errors or config summaries.
func sanitizeNPMRegistryURLForError(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "[REDACTED_URL]"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return strings.TrimRight(u.String(), "/")
}

func cliPkgScope(name string) string {
	if !strings.HasPrefix(name, "@") {
		return ""
	}
	if idx := strings.IndexByte(name, '/'); idx > 1 {
		return strings.ToLower(name[:idx])
	}
	return ""
}

func matchCLIPackagePattern(pattern, pkgName string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	n := strings.ToLower(strings.TrimSpace(pkgName))
	if p == "" || n == "" {
		return false
	}
	if strings.HasPrefix(p, "@") && !strings.Contains(p, "/") {
		return cliPkgScope(n) == p
	}
	if strings.HasSuffix(p, "/*") && strings.HasPrefix(p, "@") {
		scopePat := strings.TrimSuffix(p, "/*")
		if strings.ContainsAny(scopePat, "*?[") {
			ok, err := path.Match(scopePat, cliPkgScope(n))
			return err == nil && ok
		}
		return cliPkgScope(n) == scopePat
	}
	ok, err := path.Match(p, n)
	return err == nil && ok
}

func checkCLIPackagePolicy(pkgName string, allow, deny []string) error {
	for _, pat := range deny {
		if matchCLIPackagePattern(pat, pkgName) {
			return fmt.Errorf("%w: package %q blocked by deny policy %q", npmpkg.ErrApprovalDenied, pkgName, pat)
		}
	}
	if len(allow) > 0 {
		allowed := false
		for _, pat := range allow {
			if matchCLIPackagePattern(pat, pkgName) {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("%w: package %q not matched by allow policy", npmpkg.ErrApprovalDenied, pkgName)
		}
	}
	return nil
}

func checkCLISearchNotPrivateForDefault(router *npmpkg.RegistryRouter, query string) error {
	if router == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var candidates []string
	addCand := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		candidates = append(candidates, s)
	}
	addCand(query)
	for _, tok := range strings.Fields(query) {
		trimmed := strings.Trim(tok, `"'(),;[]{}<>`)
		addCand(trimmed)
		if strings.HasPrefix(strings.ToLower(trimmed), "scope:") {
			sc := strings.TrimSpace(trimmed[len("scope:"):])
			if sc != "" {
				if !strings.HasPrefix(sc, "@") {
					sc = "@" + sc
				}
				addCand(sc)
			}
		}
		for _, sub := range strings.FieldsFunc(trimmed, func(r rune) bool {
			switch r {
			case ',', ';', '(', ')', '[', ']', '{', '}', '"', '\'', '<', '>':
				return true
			}
			return false
		}) {
			addCand(sub)
		}
	}

	matchesScope := func(scope, cand string) bool {
		norm := strings.ToLower(strings.TrimSpace(scope))
		if norm == "" {
			return false
		}
		if !strings.HasPrefix(norm, "@") {
			norm = "@" + norm
		}
		lc := strings.ToLower(strings.TrimSpace(cand))
		if strings.ContainsAny(norm, "*?[") {
			if ok, err := path.Match(norm, lc); err == nil && ok {
				return true
			}
			if idx := strings.IndexByte(lc, '/'); idx > 1 {
				if ok, err := path.Match(norm, lc[:idx]); err == nil && ok {
					return true
				}
			}
			return false
		}
		return lc == norm || strings.HasPrefix(lc, norm+"/")
	}

	for _, cand := range candidates {
		for i := range router.Registries {
			reg := &router.Registries[i]
			for _, sc := range reg.Scopes {
				if matchesScope(sc, cand) {
					return fmt.Errorf("%w: search query matches private scope %q and cannot query default registry", npmpkg.ErrPrivateBlocked, sc)
				}
			}
			for _, pat := range reg.PrivatePatterns {
				if matchCLIPackagePattern(pat, cand) || (strings.HasPrefix(strings.TrimSpace(pat), "@") && matchesScope(strings.TrimSuffix(strings.TrimSpace(pat), "/*"), cand)) {
					return fmt.Errorf("%w: search query matches private pattern %q and cannot query default registry", npmpkg.ErrPrivateBlocked, pat)
				}
			}
		}
		for _, pat := range router.PrivatePatterns {
			if matchCLIPackagePattern(pat, cand) || (strings.HasPrefix(strings.TrimSpace(pat), "@") && matchesScope(strings.TrimSuffix(strings.TrimSpace(pat), "/*"), cand)) {
				return fmt.Errorf("%w: search query matches private pattern %q and cannot query default registry", npmpkg.ErrPrivateBlocked, pat)
			}
		}
	}
	return nil
}

// validateLockfileAgainstPolicy re-validates every locked package against the
// window's current allow/deny rules and private registry routing/cache domains
// strictly offline (zero network) before mounting cached bytes.
func validateLockfileAgainstPolicy(lock *npmpkg.Lockfile, cfg NPMConfig, router *npmpkg.RegistryRouter) error {
	if lock == nil {
		return nil
	}
	ids := make([]string, 0, len(lock.Packages))
	for id := range lock.Packages {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	explicitDefaultRegistry := strings.TrimSpace(cfg.RegistryURL) != ""
	for _, id := range ids {
		pkg := lock.Packages[id]
		if err := checkCLIPackagePolicy(pkg.Name, cfg.AllowPackages, cfg.DenyPackages); err != nil {
			return err
		}
		routed, err := router.Route(pkg.Name)
		if err != nil {
			return fmt.Errorf("%w: locked package %s@%s is not authorized by current registry routing", npmpkg.ErrPrivateBlocked, pkg.Name, pkg.Version)
		}
		if routed == nil {
			return fmt.Errorf("%w: locked package %s@%s has no authorized registry", npmpkg.ErrPrivateBlocked, pkg.Name, pkg.Version)
		}
		lockedPrivate := strings.HasPrefix(pkg.CacheDomain, "priv_") || pkg.RegistryID != "default"
		if lockedPrivate || routed.IsPrivate() {
			if routed.ID != pkg.RegistryID || npmpkg.CacheDomainKey(routed) != pkg.CacheDomain {
				return fmt.Errorf("%w: locked package %s@%s (registry %q) is not authorized by current private registry configuration", npmpkg.ErrRevoked, pkg.Name, pkg.Version, pkg.RegistryID)
			}
			continue
		}
		// Public default registry entry.
		if !strings.HasPrefix(pkg.CacheDomain, "pub_") {
			return fmt.Errorf("%w: locked package %s@%s has invalid public cache domain", npmpkg.ErrRevoked, pkg.Name, pkg.Version)
		}
		if explicitDefaultRegistry && npmpkg.CacheDomainKey(routed) != pkg.CacheDomain {
			return fmt.Errorf("%w: locked package %s@%s does not match configured default registry", npmpkg.ErrRevoked, pkg.Name, pkg.Version)
		}
	}
	return nil
}

type npmPolicyTransport struct {
	base         http.RoundTripper
	router       *npmpkg.RegistryRouter
	allow        []string
	deny         []string
	baseApproval *approval.Engine
}

func (t *npmPolicyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("invalid npm HTTP request")
	}
	isDefault, relEscaped := t.classifyTarget(req.URL)

	// 1. Block private search queries sent to the default public registry (even
	// when JS explicitly passed registryId: "default").
	if isDefault && relEscaped == "/-/v1/search" {
		if err := checkCLISearchNotPrivateForDefault(t.router, req.URL.Query().Get("text")); err != nil {
			return nil, err
		}
	}

	// 2. Enforce allow/deny package policies and private routing BEFORE any
	// packument or tarball request leaves the host (covers transitive deps).
	if pkgName := extractPackageFromRegistryPath(relEscaped); pkgName != "" {
		if err := checkCLIPackagePolicy(pkgName, t.allow, t.deny); err != nil {
			return nil, err
		}
		if isDefault && t.router != nil {
			routed, err := t.router.Route(pkgName)
			if err != nil || routed == nil || routed != t.router.DefaultRegistry {
				return nil, fmt.Errorf("%w: package %q cannot query default public registry", npmpkg.ErrPrivateBlocked, pkgName)
			}
		}
	}

	// 3. Enforce approval policy on outbound network requests for ModeReadOnly
	// (always deny outbound network) and ModeAll (prompt on every host action).
	eng := approval.FromContext(req.Context())
	if eng == nil {
		eng = t.baseApproval
	}
	if eng != nil && (eng.Mode == approval.ModeReadOnly || eng.Mode == approval.ModeAll) {
		act := approval.Action{
			Kind:           ActionNPMNetwork,
			Mutating:       false,
			OutOfWorkspace: true,
			Target:         sanitizeNPMRegistryURLForError(req.URL.String()),
			Detail:         fmt.Sprintf("%s %s", req.Method, sanitizeNPMRegistryURLForError(req.URL.String())),
		}
		if err := eng.Check(req.Context(), act, nil); err != nil {
			return nil, fmt.Errorf("%w: %v", npmpkg.ErrApprovalDenied, err)
		}
	}

	rt := t.base
	if rt == nil {
		rt = http.DefaultTransport
	}
	return rt.RoundTrip(req)
}

func canonicalURLOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else if scheme == "http" {
			port = "80"
		}
	}
	return scheme + "://" + host + ":" + port
}

func (t *npmPolicyTransport) classifyTarget(u *url.URL) (isDefault bool, relEscaped string) {
	if u == nil || t.router == nil {
		return false, ""
	}
	reqOrigin := canonicalURLOrigin(u)
	reqEscPath := u.EscapedPath()
	matchBase := func(rawBase string) (string, bool) {
		bu, err := url.Parse(strings.TrimRight(strings.TrimSpace(rawBase), "/"))
		if err != nil {
			return "", false
		}
		if reqOrigin != canonicalURLOrigin(bu) {
			return "", false
		}
		bPath := strings.TrimRight(bu.EscapedPath(), "/")
		if bPath == "" {
			return reqEscPath, true
		}
		if reqEscPath == bPath {
			return "/", true
		}
		if strings.HasPrefix(reqEscPath, bPath+"/") {
			return reqEscPath[len(bPath):], true
		}
		return "", false
	}

	// Check configured private/named registries first (longest path match).
	bestPrivLen := -1
	bestPrivRel := ""
	for i := range t.router.Registries {
		if rel, ok := matchBase(t.router.Registries[i].URL); ok {
			if l := len(t.router.Registries[i].URL); l > bestPrivLen {
				bestPrivLen = l
				bestPrivRel = rel
			}
		}
	}
	if bestPrivLen >= 0 {
		return false, bestPrivRel
	}
	if t.router.DefaultRegistry != nil {
		if rel, ok := matchBase(t.router.DefaultRegistry.URL); ok {
			return true, rel
		}
	}
	return false, reqEscPath
}

func extractPackageFromRegistryPath(relEscaped string) string {
	if !strings.HasPrefix(relEscaped, "/") || strings.HasPrefix(relEscaped, "/-/") {
		return ""
	}
	trimmed := strings.TrimPrefix(relEscaped, "/")
	if idx := strings.Index(trimmed, "/-/"); idx > 0 {
		trimmed = trimmed[:idx]
	}
	if trimmed == "" {
		return ""
	}
	unescaped, err := url.PathUnescape(trimmed)
	if err != nil || unescaped == "" {
		return ""
	}
	if npmpkg.ValidatePackageName(unescaped) != nil {
		return ""
	}
	return unescaped
}

// checkNoDuplicateJSONKeysCI recursively verifies that no JSON object inside raw
// contains duplicate keys (case-insensitive), preventing silent override of
// security-sensitive npm fields such as offline, private_patterns, or registries.
func checkNoDuplicateJSONKeysCI(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	return scanJSONValueNoDupKeys(dec)
}

func scanJSONValueNoDupKeys(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		seen := make(map[string]string)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("expected string object key")
			}
			lc := strings.ToLower(key)
			if prev, dup := seen[lc]; dup {
				return fmt.Errorf("duplicate JSON key %q (conflicts with %q)", key, prev)
			}
			seen[lc] = key
			if err := scanJSONValueNoDupKeys(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token() // closing '}'
		return err
	case '[':
		for dec.More() {
			if err := scanJSONValueNoDupKeys(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token() // closing ']'
		return err
	}
	return nil
}

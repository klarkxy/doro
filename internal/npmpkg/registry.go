package npmpkg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultRegistryURL is the standard public npm registry endpoint.
	DefaultRegistryURL = "https://registry.npmjs.org"

	abbreviatedAcceptHeader = "application/vnd.npm.install-v1+json, application/json;q=0.9"
)

// RegistryConfig configures a single npm registry endpoint and its routing rules.
// AuthTokenEnv names an environment variable read at request time; the token
// value is never stored in configs, caches, lockfiles, or errors.
type RegistryConfig struct {
	ID              string   `json:"id"`
	URL             string   `json:"url"`
	Scopes          []string `json:"scopes,omitempty"`           // e.g. ["@corp", "@internal"]
	PrivatePatterns []string `json:"private_patterns,omitempty"` // glob patterns e.g. "corp-*", "@secret/*"
	AuthTokenEnv    string   `json:"auth_token_env,omitempty"`   // env var name (never literal secret)
	Private         bool     `json:"private,omitempty"`
}

// NormalizedURL returns the trimmed, scheme-validated registry base URL.
func (c RegistryConfig) NormalizedURL() (string, error) {
	raw := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if raw == "" {
		return "", newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", c.ID, "empty registry URL")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", c.ID, fmt.Sprintf("invalid registry URL %q", c.URL))
	}
	if u.User != nil {
		return "", newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", c.ID, "registry URL must not embed credentials; use AuthTokenEnv")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// IsPrivate reports whether this registry carries private/authenticated scope.
func (c RegistryConfig) IsPrivate() bool {
	return c.Private || strings.TrimSpace(c.AuthTokenEnv) != "" || len(c.PrivatePatterns) > 0
}

// RegistryRouter deterministically maps package names to registries while
// guaranteeing private package names and scopes never leak to a public registry.
type RegistryRouter struct {
	DefaultRegistry *RegistryConfig
	Registries      []RegistryConfig
	// PrivatePatterns lists global package name patterns (e.g. "@corp/*", "internal-*")
	// that are strictly forbidden from querying or falling back to DefaultRegistry.
	PrivatePatterns []string
}

// ValidatePackageName validates an npm package name (unscoped or @scope/name),
// rejecting path traversal, backslashes, URL-injection characters, and whitespace.
func ValidatePackageName(name string) error {
	if name == "" || len(name) > 214 {
		return newPkgErr(CodeInvalidSpec, ErrInvalidSpec, name, "", "", "package name must be 1..214 characters")
	}
	if strings.TrimSpace(name) != name || strings.ContainsAny(name, " \t\r\n\\?#%:") {
		return newPkgErr(CodeInvalidSpec, ErrInvalidSpec, name, "", "", "package name contains invalid characters")
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || strings.Contains(name, "..") {
		return newPkgErr(CodeInvalidSpec, ErrInvalidSpec, name, "", "", "invalid package name prefix or traversal")
	}
	if strings.HasPrefix(name, "@") {
		parts := strings.Split(name, "/")
		if len(parts) != 2 || len(parts[0]) < 2 || parts[1] == "" {
			return newPkgErr(CodeInvalidSpec, ErrInvalidSpec, name, "", "", "scoped package must be @scope/name")
		}
		if !isSafePkgSegment(parts[0][1:]) || !isSafePkgSegment(parts[1]) {
			return newPkgErr(CodeInvalidSpec, ErrInvalidSpec, name, "", "", "scoped package contains unsafe characters")
		}
		return nil
	}
	if strings.Contains(name, "/") || !isSafePkgSegment(name) {
		return newPkgErr(CodeInvalidSpec, ErrInvalidSpec, name, "", "", "unscoped package contains unsafe characters")
	}
	return nil
}

func isSafePkgSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			continue
		}
		return false
	}
	return true
}

func pkgScope(name string) string {
	if !strings.HasPrefix(name, "@") {
		return ""
	}
	if idx := strings.IndexByte(name, '/'); idx > 1 {
		return strings.ToLower(name[:idx])
	}
	return ""
}

func matchPrivatePattern(pattern, pkgName string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	n := strings.ToLower(strings.TrimSpace(pkgName))
	if p == "" || n == "" {
		return false
	}
	if strings.HasPrefix(p, "@") && !strings.Contains(p, "/") {
		return pkgScope(n) == p
	}
	if strings.HasSuffix(p, "/*") && strings.HasPrefix(p, "@") {
		return pkgScope(n) == strings.TrimSuffix(p, "/*")
	}
	ok, err := path.Match(p, n)
	return err == nil && ok
}

// Route returns the RegistryConfig that owns pkgName. Private package names or
// scopes never fall back to DefaultRegistry.
func (r *RegistryRouter) Route(pkgName string) (*RegistryConfig, error) {
	if err := ValidatePackageName(pkgName); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, pkgName, "", "", "no registry router configured")
	}
	scope := pkgScope(pkgName)

	// 1. Explicit private pattern match in configured registries.
	for i := range r.Registries {
		reg := &r.Registries[i]
		for _, pat := range reg.PrivatePatterns {
			if matchPrivatePattern(pat, pkgName) {
				return reg, nil
			}
		}
	}
	// 2. Explicit scope match in configured registries.
	if scope != "" {
		for i := range r.Registries {
			reg := &r.Registries[i]
			for _, sc := range reg.Scopes {
				norm := strings.ToLower(strings.TrimSpace(sc))
				if norm != "" && !strings.HasPrefix(norm, "@") {
					norm = "@" + norm
				}
				if norm == scope {
					return reg, nil
				}
			}
		}
	}
	// 3. Global private patterns must fail closed (never hit default/public registry).
	for _, pat := range r.PrivatePatterns {
		if matchPrivatePattern(pat, pkgName) {
			return nil, newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, pkgName, "", "", fmt.Sprintf("package matches private pattern %q with no configured private registry", pat))
		}
	}
	// 4. Default/public registry.
	if r.DefaultRegistry == nil {
		return nil, newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, pkgName, "", "", "no default registry configured")
	}
	return r.DefaultRegistry, nil
}

// RegistryBudgets bounds metadata and download sizes to protect host memory/bandwidth.
type RegistryBudgets struct {
	MaxPackumentBytes int64
	MaxSearchBytes    int64
	MaxReadmeBytes    int64
	MaxTarballBytes   int64
	MaxSearchLimit    int
	MaxVersionsLimit  int
	RequestTimeout    time.Duration
}

// DefaultRegistryBudgets returns conservative production budgets.
func DefaultRegistryBudgets() RegistryBudgets {
	return RegistryBudgets{
		MaxPackumentBytes: 16 << 20, // 16 MiB
		MaxSearchBytes:    2 << 20,  // 2 MiB
		MaxReadmeBytes:    256 << 10,
		MaxTarballBytes:   32 << 20, // 32 MiB
		MaxSearchLimit:    50,
		MaxVersionsLimit:  200,
		RequestTimeout:    30 * time.Second,
	}
}

func (b RegistryBudgets) withDefaults() RegistryBudgets {
	d := DefaultRegistryBudgets()
	if b.MaxPackumentBytes <= 0 {
		b.MaxPackumentBytes = d.MaxPackumentBytes
	}
	if b.MaxSearchBytes <= 0 {
		b.MaxSearchBytes = d.MaxSearchBytes
	}
	if b.MaxReadmeBytes <= 0 {
		b.MaxReadmeBytes = d.MaxReadmeBytes
	}
	if b.MaxTarballBytes <= 0 {
		b.MaxTarballBytes = d.MaxTarballBytes
	}
	if b.MaxSearchLimit <= 0 {
		b.MaxSearchLimit = d.MaxSearchLimit
	}
	if b.MaxVersionsLimit <= 0 {
		b.MaxVersionsLimit = d.MaxVersionsLimit
	}
	if b.RequestTimeout <= 0 {
		b.RequestTimeout = d.RequestTimeout
	}
	return b
}

// RegistryClient performs controlled metadata-only discovery and tarball fetches.
type RegistryClient struct {
	Router     *RegistryRouter
	HTTPClient *http.Client
	Getenv     func(string) string
	Offline    bool
	Budgets    RegistryBudgets

	etagMu sync.RWMutex
	etags  map[string]cachedPackument
}

type cachedPackument struct {
	etag string
	doc  *Packument
}

// Packument represents an abbreviated or full npm package manifest document.
type Packument struct {
	Name        string                       `json:"name"`
	Description string                       `json:"description,omitempty"`
	DistTags    map[string]string            `json:"dist-tags,omitempty"`
	Versions    map[string]*PackumentVersion `json:"versions,omitempty"`
	Readme      string                       `json:"readme,omitempty"`
}

// PackumentVersion represents a single version entry in a packument.
type PackumentVersion struct {
	Name                 string            `json:"name"`
	Version              string            `json:"version"`
	Description          string            `json:"description,omitempty"`
	License              any               `json:"license,omitempty"`
	Type                 string            `json:"type,omitempty"`
	Main                 string            `json:"main,omitempty"`
	Exports              json.RawMessage   `json:"exports,omitempty"`
	Dependencies         map[string]string `json:"dependencies,omitempty"`
	OptionalDependencies map[string]string `json:"optionalDependencies,omitempty"`
	PeerDependencies     map[string]string `json:"peerDependencies,omitempty"`
	Scripts              map[string]string `json:"scripts,omitempty"`
	HasInstallScript     bool              `json:"hasInstallScript,omitempty"`
	Gypfile              bool              `json:"gypfile,omitempty"`
	Deprecated           any               `json:"deprecated,omitempty"`
	Dist                 PackumentDist     `json:"dist"`
}

// PackumentDist holds download and SRI metadata for a tarball.
type PackumentDist struct {
	Tarball   string `json:"tarball"`
	Integrity string `json:"integrity,omitempty"`
	Shasum    string `json:"shasum,omitempty"`
	FileCount int    `json:"fileCount,omitempty"`
	Unpacked  int64  `json:"unpackedSize,omitempty"`
}

// EffectiveSRI returns the preferred SRI string (dist.integrity, falling back
// to sha1-<base64> derived from dist.shasum when integrity is absent).
func (d PackumentDist) EffectiveSRI() (string, error) {
	if s := strings.TrimSpace(d.Integrity); s != "" {
		return s, nil
	}
	if hexSum := strings.TrimSpace(d.Shasum); hexSum != "" {
		return hexSHA1ToSRI(hexSum)
	}
	return "", newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", "package dist metadata missing integrity and shasum")
}

// ForbiddenLifecycleScripts lists npm scripts that doro refuses to execute or install.
var ForbiddenLifecycleScripts = []string{
	"preinstall",
	"install",
	"postinstall",
	"prepare",
}

// CheckVersionSupported enforces doro's pure-JS, zero-lifecycle-script policy.
func CheckVersionSupported(pkgName string, ver *PackumentVersion) error {
	if ver == nil {
		return newPkgErr(CodeNotFound, ErrNotFound, pkgName, "", "", "missing version metadata")
	}
	if ver.Gypfile {
		return newPkgErr(CodeUnsupportedNative, ErrUnsupportedNative, pkgName, ver.Version, "", "package declares gypfile: true (native build not supported)")
	}
	if ver.HasInstallScript {
		return newPkgErr(CodeUnsupportedLifecycle, ErrUnsupportedLifecycle, pkgName, ver.Version, "", "package declares hasInstallScript: true (lifecycle scripts are not executed)")
	}
	for _, scriptName := range ForbiddenLifecycleScripts {
		if cmd := strings.TrimSpace(ver.Scripts[scriptName]); cmd != "" {
			return newPkgErr(CodeUnsupportedLifecycle, ErrUnsupportedLifecycle, pkgName, ver.Version, "", fmt.Sprintf("package defines forbidden lifecycle script %q", scriptName))
		}
	}
	return nil
}

// SearchOptions configures metadata-only npm search pagination.
type SearchOptions struct {
	Size       int
	From       int
	RegistryID string // optional explicit registry ID; defaults to DefaultRegistry
}

// SearchItem is a compact metadata summary returned by Search.
type SearchItem struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description,omitempty"`
}

// SearchResult holds paginated search output.
type SearchResult struct {
	Query     string       `json:"query"`
	Total     int          `json:"total"`
	From      int          `json:"from"`
	Size      int          `json:"size"`
	Truncated bool         `json:"truncated,omitempty"`
	Items     []SearchItem `json:"items"`
}

// PackageInfo is a metadata-only package summary returned by Info.
type PackageInfo struct {
	Name          string            `json:"name"`
	RegistryID    string            `json:"registry_id"`
	Description   string            `json:"description,omitempty"`
	LatestVersion string            `json:"latest_version,omitempty"`
	DistTags      map[string]string `json:"dist_tags,omitempty"`
	VersionCount  int               `json:"version_count"`
	License       string            `json:"license,omitempty"`
	Type          string            `json:"type,omitempty"`
	Dependencies  map[string]string `json:"dependencies,omitempty"`
	Supported     bool              `json:"supported"`
	Unsupported   string            `json:"unsupported_reason,omitempty"`
}

// VersionsOptions configures paginated version listing.
type VersionsOptions struct {
	Limit  int
	Offset int
}

// VersionsResult holds paginated sorted package versions and dist-tags.
type VersionsResult struct {
	Name       string            `json:"name"`
	RegistryID string            `json:"registry_id"`
	DistTags   map[string]string `json:"dist_tags,omitempty"`
	Total      int               `json:"total"`
	Offset     int               `json:"offset"`
	Limit      int               `json:"limit"`
	Truncated  bool              `json:"truncated,omitempty"`
	Versions   []string          `json:"versions"`
}

// ReadmeResult holds bounded README text returned by Readme.
type ReadmeResult struct {
	Name       string `json:"name"`
	RegistryID string `json:"registry_id"`
	Content    string `json:"content"`
	Truncated  bool   `json:"truncated,omitempty"`
}

func (c *RegistryClient) budgets() RegistryBudgets {
	return c.Budgets.withDefaults()
}

func (c *RegistryClient) lookupToken(reg *RegistryConfig) string {
	if reg == nil || strings.TrimSpace(reg.AuthTokenEnv) == "" {
		return ""
	}
	if c.Getenv != nil {
		return strings.TrimSpace(c.Getenv(reg.AuthTokenEnv))
	}
	return ""
}

func (c *RegistryClient) buildHTTPClient(forPrivate bool) *http.Client {
	b := c.budgets()
	var client http.Client
	if c.HTTPClient != nil {
		client = *c.HTTPClient
	} else {
		client = http.Client{Timeout: b.RequestTimeout}
	}
	origCheck := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameURLOrigin(via[0].URL, req.URL) {
			req.Header.Del("Authorization")
			if forPrivate {
				return errors.New("cross-origin redirect rejected for private registry")
			}
		}
		if origCheck != nil {
			return origCheck(req, via)
		}
		if len(via) >= 5 {
			return errors.New("stopped after 5 redirects")
		}
		return nil
	}
	return &client
}

func sameURLOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	sa, sb := strings.ToLower(a.Scheme), strings.ToLower(b.Scheme)
	ha, hb := strings.ToLower(a.Hostname()), strings.ToLower(b.Hostname())
	pa, pb := a.Port(), b.Port()
	if pa == "" {
		if sa == "https" {
			pa = "443"
		} else {
			pa = "80"
		}
	}
	if pb == "" {
		if sb == "https" {
			pb = "443"
		} else {
			pb = "80"
		}
	}
	return sa == sb && ha == hb && pa == pb
}

func encodePackagePathSegment(pkgName string) string {
	// npm registry convention: scoped packages are encoded as `@scope%2Fname`.
	if strings.HasPrefix(pkgName, "@") {
		parts := strings.SplitN(pkgName, "/", 2)
		return url.PathEscape(parts[0]) + "%2F" + url.PathEscape(parts[1])
	}
	return url.PathEscape(pkgName)
}

func (c *RegistryClient) selectSearchRegistry(registryID string) (*RegistryConfig, error) {
	if c.Router == nil {
		return nil, newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, "", "", registryID, "no registry router configured")
	}
	if id := strings.TrimSpace(registryID); id != "" {
		for i := range c.Router.Registries {
			if c.Router.Registries[i].ID == id {
				return &c.Router.Registries[i], nil
			}
		}
		if c.Router.DefaultRegistry != nil && c.Router.DefaultRegistry.ID == id {
			return c.Router.DefaultRegistry, nil
		}
		return nil, newPkgErr(CodeNotFound, ErrNotFound, "", "", id, "registry not configured")
	}
	if c.Router.DefaultRegistry == nil {
		return nil, newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, "", "", "", "no default registry configured for search")
	}
	return c.Router.DefaultRegistry, nil
}

func (r *RegistryRouter) checkSearchQueryNotPrivate(query string) error {
	if r == nil {
		return nil
	}
	candidates := []string{strings.TrimSpace(query)}
	for _, tok := range strings.Fields(query) {
		tok = strings.Trim(tok, `"'(),;`)
		if tok != "" {
			candidates = append(candidates, tok)
			if strings.HasPrefix(strings.ToLower(tok), "scope:") {
				sc := strings.TrimSpace(tok[len("scope:"):])
				if sc != "" {
					if !strings.HasPrefix(sc, "@") {
						sc = "@" + sc
					}
					candidates = append(candidates, sc)
				}
			}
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
		return lc == norm || strings.HasPrefix(lc, norm+"/")
	}
	for _, cand := range candidates {
		for i := range r.Registries {
			reg := &r.Registries[i]
			for _, sc := range reg.Scopes {
				if matchesScope(sc, cand) {
					return newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, cand, "", "", fmt.Sprintf("search query %q matches private scope %q; specify registryId explicitly", query, sc))
				}
			}
			for _, pat := range reg.PrivatePatterns {
				if matchPrivatePattern(pat, cand) || matchesScope(strings.TrimSuffix(pat, "/*"), cand) {
					return newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, cand, "", "", fmt.Sprintf("search query %q matches private pattern %q; specify registryId explicitly", query, pat))
				}
			}
		}
		for _, pat := range r.PrivatePatterns {
			if matchPrivatePattern(pat, cand) || (strings.HasPrefix(pat, "@") && matchesScope(strings.TrimSuffix(pat, "/*"), cand)) {
				return newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, cand, "", "", fmt.Sprintf("search query %q matches private pattern %q; cannot query public registry", query, pat))
			}
		}
	}
	return nil
}

// Search executes a metadata-only paginated search query against a configured registry.
func (c *RegistryClient) Search(ctx context.Context, query string, opts SearchOptions) (SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return SearchResult{}, newPkgErr(CodeCanceled, err, "", "", "", "search canceled")
	}
	if c.Offline {
		return SearchResult{}, newPkgErr(CodeOffline, ErrOffline, "", "", opts.RegistryID, "search requires network access")
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return SearchResult{}, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", opts.RegistryID, "search query must not be empty")
	}
	if strings.TrimSpace(opts.RegistryID) == "" && c.Router != nil {
		if err := c.Router.checkSearchQueryNotPrivate(q); err != nil {
			return SearchResult{}, err
		}
	}
	reg, err := c.selectSearchRegistry(opts.RegistryID)
	if err != nil {
		return SearchResult{}, err
	}
	baseURL, err := reg.NormalizedURL()
	if err != nil {
		return SearchResult{}, err
	}
	b := c.budgets()
	size := opts.Size
	if size <= 0 {
		size = 10
	}
	if size > b.MaxSearchLimit {
		size = b.MaxSearchLimit
	}
	from := max(0, opts.From)

	reqURL := fmt.Sprintf("%s/-/v1/search?text=%s&size=%d&from=%d", baseURL, url.QueryEscape(q), size, from)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return SearchResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	if tok := c.lookupToken(reg); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := c.buildHTTPClient(reg.IsPrivate()).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return SearchResult{}, newPkgErr(CodeCanceled, ctx.Err(), "", "", reg.ID, "search canceled")
		}
		return SearchResult{}, newPkgErr(CodeRegistryHTTP, err, "", "", reg.ID, "registry search request failed")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SearchResult{}, newPkgErr(CodeRegistryHTTP, nil, "", "", reg.ID, fmt.Sprintf("registry search HTTP %d", resp.StatusCode))
	}
	body, err := readBounded(resp.Body, b.MaxSearchBytes)
	if err != nil {
		return SearchResult{}, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, "", "", reg.ID, "search response exceeded size budget")
	}

	var payload struct {
		Objects []struct {
			Package struct {
				Name        string `json:"name"`
				Version     string `json:"version"`
				Description string `json:"description"`
			} `json:"package"`
		} `json:"objects"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return SearchResult{}, newPkgErr(CodeRegistryHTTP, err, "", "", reg.ID, "invalid search JSON response")
	}
	items := make([]SearchItem, 0, min(len(payload.Objects), size))
	for _, obj := range payload.Objects {
		if len(items) >= size {
			break
		}
		items = append(items, SearchItem{
			Name:        obj.Package.Name,
			Version:     obj.Package.Version,
			Description: truncateUTF8(obj.Package.Description, 240),
		})
	}
	return SearchResult{
		Query:     q,
		Total:     payload.Total,
		From:      from,
		Size:      size,
		Truncated: from+len(items) < payload.Total,
		Items:     items,
	}, nil
}

// FetchPackument fetches a package's abbreviated (or full) packument from its routed registry.
func (c *RegistryClient) FetchPackument(ctx context.Context, pkgName string) (*Packument, *RegistryConfig, error) {
	return c.fetchPackumentWithAccept(ctx, pkgName, abbreviatedAcceptHeader, true)
}

func (c *RegistryClient) fetchPackumentWithAccept(ctx context.Context, pkgName, accept string, allowETag bool) (*Packument, *RegistryConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, newPkgErr(CodeCanceled, err, pkgName, "", "", "packument fetch canceled")
	}
	reg, err := c.Router.Route(pkgName)
	if err != nil {
		return nil, nil, err
	}
	if c.Offline {
		return nil, reg, newPkgErr(CodeOffline, ErrOffline, pkgName, "", reg.ID, "packument fetch disabled in offline mode")
	}
	baseURL, err := reg.NormalizedURL()
	if err != nil {
		return nil, reg, err
	}
	b := c.budgets()
	reqURL := baseURL + "/" + encodePackagePathSegment(pkgName)
	cacheKey := reg.ID + "|" + reqURL + "|" + accept

	var cached cachedPackument
	var hasCached bool
	if allowETag {
		c.etagMu.RLock()
		cached, hasCached = c.etags[cacheKey]
		c.etagMu.RUnlock()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, reg, err
	}
	req.Header.Set("Accept", accept)
	if hasCached && cached.etag != "" {
		req.Header.Set("If-None-Match", cached.etag)
	}
	if tok := c.lookupToken(reg); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := c.buildHTTPClient(reg.IsPrivate()).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, reg, newPkgErr(CodeCanceled, ctx.Err(), pkgName, "", reg.ID, "packument fetch canceled")
		}
		return nil, reg, newPkgErr(CodeRegistryHTTP, err, pkgName, "", reg.ID, "registry request failed")
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && hasCached && cached.doc != nil {
		return cached.doc, reg, nil
	}
	if (resp.StatusCode == http.StatusNotAcceptable || resp.StatusCode == http.StatusUnsupportedMediaType) && accept != "application/json" {
		return c.fetchPackumentWithAccept(ctx, pkgName, "application/json", allowETag)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, reg, newPkgErr(CodeNotFound, ErrNotFound, pkgName, "", reg.ID, "package not found in registry")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, reg, newPkgErr(CodeRegistryHTTP, nil, pkgName, "", reg.ID, fmt.Sprintf("registry HTTP %d", resp.StatusCode))
	}

	body, err := readBounded(resp.Body, b.MaxPackumentBytes)
	if err != nil {
		return nil, reg, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, "", reg.ID, fmt.Sprintf("packument exceeds %d byte budget", b.MaxPackumentBytes))
	}
	var doc Packument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, reg, newPkgErr(CodeRegistryHTTP, err, pkgName, "", reg.ID, "invalid packument JSON")
	}
	if doc.Name == "" {
		doc.Name = pkgName
	}
	if etag := strings.TrimSpace(resp.Header.Get("ETag")); allowETag && etag != "" {
		c.etagMu.Lock()
		if c.etags == nil {
			c.etags = make(map[string]cachedPackument)
		}
		c.etags[cacheKey] = cachedPackument{etag: etag, doc: &doc}
		c.etagMu.Unlock()
	}
	return &doc, reg, nil
}

// Info returns metadata-only package details without installing or initializing anything.
func (c *RegistryClient) Info(ctx context.Context, pkgName string) (PackageInfo, error) {
	doc, reg, err := c.FetchPackument(ctx, pkgName)
	if err != nil {
		return PackageInfo{}, err
	}
	latest := ""
	if doc.DistTags != nil {
		latest = doc.DistTags["latest"]
	}
	if latest == "" && len(doc.Versions) > 0 {
		keys := make([]string, 0, len(doc.Versions))
		for k := range doc.Versions {
			keys = append(keys, k)
		}
		SortVersionsDesc(keys)
		latest = keys[0]
	}
	info := PackageInfo{
		Name:          doc.Name,
		RegistryID:    reg.ID,
		Description:   truncateUTF8(doc.Description, 512),
		LatestVersion: latest,
		DistTags:      cloneStringMap(doc.DistTags),
		VersionCount:  len(doc.Versions),
		Supported:     true,
	}
	if v := doc.Versions[latest]; v != nil {
		if info.Description == "" {
			info.Description = truncateUTF8(v.Description, 512)
		}
		info.Type = v.Type
		info.Dependencies = cloneStringMap(v.Dependencies)
		if lic, ok := v.License.(string); ok {
			info.License = lic
		}
		if err := CheckVersionSupported(doc.Name, v); err != nil {
			info.Supported = false
			info.Unsupported = err.Error()
		}
	}
	return info, nil
}

// Versions returns paginated SemVer-descending versions and dist-tags without downloading tarballs.
func (c *RegistryClient) Versions(ctx context.Context, pkgName string, opts VersionsOptions) (VersionsResult, error) {
	doc, reg, err := c.FetchPackument(ctx, pkgName)
	if err != nil {
		return VersionsResult{}, err
	}
	all := make([]string, 0, len(doc.Versions))
	for v := range doc.Versions {
		all = append(all, v)
	}
	SortVersionsDesc(all)

	b := c.budgets()
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > b.MaxVersionsLimit {
		limit = b.MaxVersionsLimit
	}
	offset := max(0, opts.Offset)
	var page []string
	if offset < len(all) {
		end := min(offset+limit, len(all))
		page = slices.Clone(all[offset:end])
	}
	return VersionsResult{
		Name:       doc.Name,
		RegistryID: reg.ID,
		DistTags:   cloneStringMap(doc.DistTags),
		Total:      len(all),
		Offset:     offset,
		Limit:      limit,
		Truncated:  offset+len(page) < len(all),
		Versions:   page,
	}, nil
}

// Readme fetches bounded package README text (using full JSON packument, never installing).
func (c *RegistryClient) Readme(ctx context.Context, pkgName string, maxBytes int) (ReadmeResult, error) {
	doc, reg, err := c.fetchPackumentWithAccept(ctx, pkgName, "application/json", true)
	if err != nil {
		return ReadmeResult{}, err
	}
	b := c.budgets()
	limit := int(b.MaxReadmeBytes)
	if maxBytes > 0 && maxBytes < limit {
		limit = maxBytes
	}
	content := doc.Readme
	truncated := false
	if len(content) > limit {
		content = truncateUTF8(content, limit)
		truncated = true
	}
	return ReadmeResult{
		Name:       doc.Name,
		RegistryID: reg.ID,
		Content:    content,
		Truncated:  truncated,
	}, nil
}

// DownloadTarball opens a bounded tarball response stream. Auth headers are ONLY
// sent when tarballURL matches the configured registry origin, and private
// registries reject cross-origin tarball URLs outright.
func (c *RegistryClient) DownloadTarball(ctx context.Context, reg *RegistryConfig, pkgName, ver, tarballURL string) (io.ReadCloser, error) {
	if reg == nil {
		return nil, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, pkgName, ver, "", "registry config is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, newPkgErr(CodeCanceled, err, pkgName, ver, reg.ID, "tarball download canceled")
	}
	if c.Offline {
		return nil, newPkgErr(CodeOffline, ErrOffline, pkgName, ver, reg.ID, "tarball download disabled in offline mode")
	}
	u, err := url.Parse(strings.TrimSpace(tarballURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, pkgName, ver, reg.ID, fmt.Sprintf("invalid tarball URL %q", tarballURL))
	}
	regURLStr, err := reg.NormalizedURL()
	if err != nil {
		return nil, err
	}
	regURL, _ := url.Parse(regURLStr)

	sameOrigin := sameURLOrigin(regURL, u)
	if reg.IsPrivate() && !sameOrigin {
		return nil, newPkgErr(CodePrivateBlocked, ErrPrivateBlocked, pkgName, ver, reg.ID, "cross-origin tarball URL rejected for private registry")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if tok := c.lookupToken(reg); tok != "" && sameOrigin {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.buildHTTPClient(reg.IsPrivate()).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, newPkgErr(CodeCanceled, ctx.Err(), pkgName, ver, reg.ID, "tarball download canceled")
		}
		return nil, newPkgErr(CodeRegistryHTTP, err, pkgName, ver, reg.ID, "tarball download failed")
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, newPkgErr(CodeNotFound, ErrNotFound, pkgName, ver, reg.ID, "tarball not found")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, newPkgErr(CodeRegistryHTTP, nil, pkgName, ver, reg.ID, fmt.Sprintf("tarball HTTP %d", resp.StatusCode))
	}
	return resp.Body, nil
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrBudgetExceeded
	}
	return data, nil
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	// Back off to a valid UTF-8 rune boundary.
	n := maxBytes
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// sanitizeTarballURL removes any embedded credentials or query string before
// writing a tarball URL into lockfiles or logs.
func sanitizeTarballURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

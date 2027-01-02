package modules

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
)

// ResolveMode selects CommonJS require() vs ESM import/import() resolution rules.
type ResolveMode string

const (
	// ModeRequire applies CommonJS resolution rules: active conditions
	// ["node", "require", "default"] and extension/directory probing when
	// package.json "exports" is absent.
	ModeRequire ResolveMode = "require"

	// ModeImport applies ESM resolution rules: active conditions
	// ["node", "import", "default"] and exact-path resolution (no extension
	// guessing or directory index probing outside legacy package "main").
	ModeImport ResolveMode = "import"
)

// ModuleFormat identifies the resolved module's runtime format.
type ModuleFormat string

const (
	FormatCJS     ModuleFormat = "commonjs"
	FormatESM     ModuleFormat = "module"
	FormatTS      ModuleFormat = "typescript"
	FormatJSON    ModuleFormat = "json"
	FormatBuiltin ModuleFormat = "builtin"
	FormatNative  ModuleFormat = "native"
)

// CanonicalVirtualURLScheme prefixes canonical virtual URLs for source modules.
const CanonicalVirtualURLScheme = "doro-pkg://"

// Node.js-compatible structured resolution error codes.
const (
	CodePackagePathNotExported  = "ERR_PACKAGE_PATH_NOT_EXPORTED"
	CodePackageImportNotDefined = "ERR_PACKAGE_IMPORT_NOT_DEFINED"
	CodeModuleNotFound          = "ERR_MODULE_NOT_FOUND"
	CodeInvalidModuleSpecifier  = "ERR_INVALID_MODULE_SPECIFIER"
	CodeUnsupportedDirImport    = "ERR_UNSUPPORTED_DIR_IMPORT"
	CodeInvalidPackageConfig    = "ERR_INVALID_PACKAGE_CONFIG"
	CodeInvalidPackageTarget    = "ERR_INVALID_PACKAGE_TARGET"
	CodeUnsupportedFormat       = "ERR_UNSUPPORTED_FORMAT"
)

var (
	// ErrPackageImportNotDefined indicates a "#..." private package import was not matched in package.json "imports".
	ErrPackageImportNotDefined = errors.New("package import specifier is not defined")

	// ErrUnsupportedDirImport indicates an ESM import targeted a directory without an explicit file path.
	ErrUnsupportedDirImport = errors.New("directory import is not supported in ESM")

	// ErrInvalidPackageConfig indicates a malformed package.json manifest or mixed exports keys.
	ErrInvalidPackageConfig = errors.New("invalid package configuration")

	// ErrInvalidPackageTarget indicates an invalid or escaping target in package.json "exports" or "imports".
	ErrInvalidPackageTarget = fmt.Errorf("%w: invalid package target", ErrInvalidSpecifier)
)

// ResolveError carries a Node-style error code alongside the requested specifier
// and referrer without ever leaking host OS filesystem paths.
type ResolveError struct {
	Code      string
	Specifier string
	Referrer  string
	Message   string
	Cause     error
}

func (e *ResolveError) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	if e.Code != "" {
		b.WriteString(e.Code)
		b.WriteString(": ")
	}
	b.WriteString(e.Message)
	if e.Referrer != "" {
		b.WriteString(" (imported from ")
		b.WriteString(e.Referrer)
		b.WriteByte(')')
	}
	return b.String()
}

func (e *ResolveError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ResolveErrorCode extracts the Node-style error code from err, or "" if none.
func ResolveErrorCode(err error) string {
	var re *ResolveError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

func newResolveError(code string, cause error, spec, referrer, msg string) error {
	return &ResolveError{
		Code:      code,
		Specifier: spec,
		Referrer:  referrer,
		Message:   msg,
		Cause:     cause,
	}
}

// PackageInstance describes one locked/prepared package instance in a virtual
// dependency graph, allowing multiple versions of the same package name to
// coexist cleanly inside one window without flat /node_modules collisions.
type PackageInstance struct {
	// Root is the canonical virtual POSIX root directory, e.g.
	// "/pkg/npm/foo@1.2.3-abcd1234" or "/node_modules/foo".
	Root string
	// RegistryID identifies the origin registry (e.g. "npm", "corp").
	RegistryID string
	// Name is the npm package name (e.g. "zod" or "@nodelib/fs.scandir").
	Name string
	// Version is the resolved package version (e.g. "3.25.76").
	Version string
	// Integrity is the optional SRI hash or prefix.
	Integrity string
	// Dependencies maps direct dependency package names to target PackageInstance.Root paths.
	Dependencies map[string]string
}

// PackageContext describes the prepared virtual dependency graph visible to a
// resolution call. It is read-only during resolution and performs zero I/O.
type PackageContext struct {
	// RootDependencies maps top-level (window/root) bare package names to PackageInstance.Root.
	RootDependencies map[string]string
	// Packages maps cleaned PackageInstance.Root -> *PackageInstance.
	Packages map[string]*PackageInstance
}

// FormatMultiVersionPackageRoot builds and validates a canonical virtual root
// of the form /pkg/<registry-id>/<name>@<version>-<sri-prefix> (or
// /pkg/<registry-id>/@<scope>/<pkg>@<version>-<sri-prefix> for scoped packages).
func FormatMultiVersionPackageRoot(registryID, pkgName, version, sriPrefix string) (string, error) {
	registryID = strings.TrimSpace(registryID)
	pkgName = strings.TrimSpace(pkgName)
	version = strings.TrimSpace(version)
	sriPrefix = strings.TrimSpace(sriPrefix)

	if !isSafeSingleVirtualSegment(registryID) {
		return "", fmt.Errorf("%w: invalid registry id %q", ErrInvalidSpecifier, registryID)
	}
	if !isValidPackageName(pkgName) {
		return "", fmt.Errorf("%w: invalid package name %q", ErrInvalidModuleName, pkgName)
	}
	if !isSafeSingleVirtualSegment(version) {
		return "", fmt.Errorf("%w: invalid package version %q", ErrInvalidSpecifier, version)
	}
	if !isSafeSingleVirtualSegment(sriPrefix) {
		return "", fmt.Errorf("%w: invalid sri prefix %q", ErrInvalidSpecifier, sriPrefix)
	}
	return "/pkg/" + registryID + "/" + pkgName + "@" + version + "-" + sriPrefix, nil
}

func isSafeSingleVirtualSegment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\\x00:") {
		return false
	}
	return true
}

// ResolveRequest configures a unified require/import virtual resolution call.
type ResolveRequest struct {
	// Referrer is the importing module's virtual path or canonical URL
	// (e.g. "/pkg/npm/a@1.0.0-abc/index.mjs" or "doro-pkg:///app/main.mjs").
	// Empty means top-level window evaluation rooted at "/".
	Referrer string

	// ReferrerPkgRoot optionally overrides the referrer's enclosing package root.
	// When empty, it is inferred from PackageContext or /node_modules/ structure.
	ReferrerPkgRoot string

	// Specifier is the requested module specifier (relative, bare, "#...", "node:...").
	Specifier string

	// Mode selects ModeRequire or ModeImport. Empty defaults to ModeRequire.
	Mode ResolveMode

	// Conditions optionally overrides the active export/import condition set.
	// When nil, defaults to ["node", "import", "default"] for ModeImport and
	// ["node", "require", "default"] for ModeRequire.
	Conditions []string

	// PackageContext optionally supplies a multi-version virtual dependency graph.
	PackageContext *PackageContext

	// Builtins optionally overrides the recognized Node.js built-in module names
	// (without "node:" prefix). When nil, the default Node.js built-in set is used.
	// Pass an explicit empty slice ([]string{}) to disable built-in matching.
	Builtins []string
}

// DefaultConditions returns the standard production Node.js condition list for mode
// (intentionally excluding "development", "types", and "browser").
func DefaultConditions(mode ResolveMode) []string {
	if mode == ModeImport {
		return []string{"node", "import", "default"}
	}
	return []string{"node", "require", "default"}
}

var defaultBareNodeBuiltins = []string{
	"assert",
	"assert/strict",
	"async_hooks",
	"buffer",
	"child_process",
	"cluster",
	"console",
	"constants",
	"crypto",
	"dgram",
	"diagnostics_channel",
	"dns",
	"dns/promises",
	"domain",
	"events",
	"fs",
	"fs/promises",
	"http",
	"http2",
	"https",
	"inspector",
	"inspector/promises",
	"module",
	"net",
	"os",
	"path",
	"path/posix",
	"path/win32",
	"perf_hooks",
	"process",
	"punycode",
	"querystring",
	"readline",
	"readline/promises",
	"repl",
	"stream",
	"stream/consumers",
	"stream/promises",
	"stream/web",
	"string_decoder",
	"sys",
	"timers",
	"timers/promises",
	"tls",
	"trace_events",
	"tty",
	"url",
	"util",
	"util/types",
	"v8",
	"vm",
	"wasi",
	"worker_threads",
	"zlib",
}

// nodeSchemeOnlyBuiltins match ONLY with an explicit "node:" prefix (per Node.js).
var nodeSchemeOnlyBuiltins = map[string]struct{}{
	"sea":    {},
	"sqlite": {},
	"test":   {},
}

// defaultBareBuiltinSet and defaultSchemeBuiltinSet are read-only sets
// precomputed once at package load so ResolveUnified can reuse them without
// per-call map allocations when req.Builtins == nil. Never mutate these maps.
var (
	defaultBareBuiltinSet   = newDefaultBareBuiltinSet()
	defaultSchemeBuiltinSet = newDefaultSchemeBuiltinSet()
)

func newDefaultBareBuiltinSet() map[string]bool {
	m := make(map[string]bool, len(defaultBareNodeBuiltins))
	for _, b := range defaultBareNodeBuiltins {
		m[b] = true
	}
	return m
}

func newDefaultSchemeBuiltinSet() map[string]bool {
	m := make(map[string]bool, len(defaultBareNodeBuiltins)+len(nodeSchemeOnlyBuiltins))
	for _, b := range defaultBareNodeBuiltins {
		m[b] = true
	}
	for b := range nodeSchemeOnlyBuiltins {
		m[b] = true
	}
	return m
}

// CanonicalVirtualURL converts a virtual POSIX module path into its canonical
// doro-pkg:// URL identity, percent-encoding URL-reserved characters (such as
// '#', '?', '%', and spaces) while preserving '/' path separators.
func CanonicalVirtualURL(virtualPath string) string {
	clean := path.Clean("/" + strings.TrimPrefix(virtualPath, "/"))
	return CanonicalVirtualURLScheme + (&url.URL{Path: clean}).EscapedPath()
}

// StripCanonicalVirtualURL strips the doro-pkg:// prefix if present and returns
// the cleaned virtual POSIX path. For canonical URLs, each segment is decoded
// once while refusing encoded path separators, NUL bytes, or encoded dot
// segments; raw virtual paths without the scheme are never URL-decoded.
func StripCanonicalVirtualURL(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(ref, CanonicalVirtualURLScheme); ok {
		segs := strings.Split(strings.TrimPrefix(rest, "/"), "/")
		decoded := make([]string, 0, len(segs))
		for _, seg := range segs {
			u, err := url.PathUnescape(seg)
			if err != nil || strings.ContainsAny(u, "/\\\x00") || ((u == "." || u == "..") && seg != u) {
				decoded = append(decoded, seg)
				continue
			}
			decoded = append(decoded, u)
		}
		return path.Clean("/" + strings.Join(decoded, "/"))
	}
	return path.Clean("/" + strings.TrimPrefix(ref, "/"))
}

func isWithinVirtualRoot(p, root string) bool {
	if root == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == root || strings.HasPrefix(p, root+"/")
}

const maxImportChainDepth = 16

type unifiedResolver struct {
	reg                     Registry
	mode                    ResolveMode
	condSet                 map[string]bool
	pkgCtx                  *PackageContext
	pkgByRoot               map[string]*PackageInstance
	bareBuiltins            map[string]bool
	schemeBuiltins          map[string]bool
	pkgCache                map[string]*parsedPkgJSON
	skipExtensionlessDirect bool
}

type parsedPkgJSON struct {
	exists  bool
	name    string
	version string
	pkgType string
	main    string
	exports *orderedJSONValue
	imports *orderedJSONValue
	err     error
}

// ResolveUnified resolves a CommonJS require() or ESM import/import() request
// purely in virtual space against reg and optional PackageContext, never probing
// the host OS filesystem or performing network I/O.
func ResolveUnified(reg Registry, req ResolveRequest) (*ResolvedModule, error) {
	return resolveUnified(reg, req, false)
}

func resolveUnified(reg Registry, req ResolveRequest, skipExtensionlessDirect bool) (*ResolvedModule, error) {
	mode := req.Mode
	if mode == "" {
		mode = ModeRequire
	}
	if mode != ModeRequire && mode != ModeImport {
		return nil, newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, req.Specifier, req.Referrer, fmt.Sprintf("unsupported resolve mode %q", mode))
	}

	conds := req.Conditions
	if conds == nil {
		conds = DefaultConditions(mode)
	}
	condSet := make(map[string]bool, len(conds)+1)
	for _, c := range conds {
		if c != "" {
			condSet[c] = true
		}
	}

	var bareBuiltins, schemeBuiltins map[string]bool
	if req.Builtins == nil {
		bareBuiltins = defaultBareBuiltinSet
		schemeBuiltins = defaultSchemeBuiltinSet
	} else if len(req.Builtins) > 0 {
		custom := make(map[string]bool, len(req.Builtins))
		for _, b := range req.Builtins {
			norm := strings.TrimPrefix(strings.TrimSpace(b), "node:")
			if norm != "" {
				custom[norm] = true
			}
		}
		bareBuiltins = custom
		schemeBuiltins = custom
	}

	r := &unifiedResolver{
		reg:                     reg,
		mode:                    mode,
		condSet:                 condSet,
		pkgCtx:                  req.PackageContext,
		bareBuiltins:            bareBuiltins,
		schemeBuiltins:          schemeBuiltins,
		pkgCache:                make(map[string]*parsedPkgJSON),
		skipExtensionlessDirect: skipExtensionlessDirect,
	}
	if req.PackageContext != nil && len(req.PackageContext.Packages) > 0 {
		r.pkgByRoot = make(map[string]*PackageInstance, len(req.PackageContext.Packages))
		for rootKey, inst := range req.PackageContext.Packages {
			if inst == nil {
				continue
			}
			cleanKey := StripCanonicalVirtualURL(rootKey)
			if cleanKey != "" {
				r.pkgByRoot[cleanKey] = inst
			}
			if inst.Root != "" {
				if instClean := StripCanonicalVirtualURL(inst.Root); instClean != "" {
					r.pkgByRoot[instClean] = inst
				}
			}
		}
	}

	refPath := StripCanonicalVirtualURL(req.Referrer)
	refPkgRoot := strings.TrimSpace(req.ReferrerPkgRoot)
	if refPkgRoot != "" {
		refPkgRoot = StripCanonicalVirtualURL(refPkgRoot)
	} else {
		refPkgRoot = r.inferPackageRoot(refPath)
	}
	// If the caller's actual virtual file path resides inside a locked
	// PackageInstance, always pin refPkgRoot to that locked instance root so
	// nested package.json subdirectories or relative-load "/" referrers can
	// never bypass the locked dependency table.
	if lockedRoot, inst := r.lockedInstanceForPath(refPath); inst != nil {
		refPkgRoot = lockedRoot
	}

	return r.resolve(req.Specifier, refPath, refPkgRoot, 0)
}

func (r *unifiedResolver) resolve(specifier, refPath, refPkgRoot string, depth int) (*ResolvedModule, error) {
	if depth > maxImportChainDepth {
		return nil, newResolveError(CodePackageImportNotDefined, ErrPackageImportNotDefined, specifier, refPath, fmt.Sprintf("package import cycle or depth limit exceeded for %q", specifier))
	}

	spec := strings.TrimSpace(specifier)
	if spec == "" {
		return nil, newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, specifier, refPath, "empty module specifier")
	}

	// Reject control/host/URL escapes before any lookup.
	if err := validateUnifiedSpecifierSyntax(spec, refPath); err != nil {
		return nil, err
	}

	// 1. Explicit "node:" built-in specifier.
	if rest, isNode := strings.CutPrefix(spec, "node:"); isNode {
		return r.resolveNodeBuiltin(rest, spec, refPath, true)
	}

	// 2. Private package "#..." import specifier.
	if strings.HasPrefix(spec, "#") {
		return r.resolvePackageImports(spec, refPath, refPkgRoot, depth)
	}

	// 3. Relative specifier ("./...", "../...", ".", "..").
	if isRelativeSpecifier(spec) {
		return r.resolveRelative(spec, refPath, refPkgRoot)
	}

	// 4. Bare built-in specifier (e.g. "fs", "path", "stream/promises").
	if r.bareBuiltins[spec] {
		return r.resolveNodeBuiltin(spec, spec, refPath, false)
	}

	// 5. Bare package or host native module specifier.
	return r.resolveBare(spec, refPath, refPkgRoot)
}

func validateUnifiedSpecifierSyntax(spec, refPath string) error {
	if strings.ContainsRune(spec, '\x00') {
		return newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, "specifier contains NUL byte")
	}
	if strings.Contains(spec, `\`) {
		return newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("backslashes and Windows paths are not allowed (%q)", spec))
	}
	if hasDrivePrefix(spec) {
		return newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("host drive paths are not allowed (%q)", spec))
	}
	if strings.HasPrefix(spec, "//") {
		return newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("UNC/network paths are not allowed (%q)", spec))
	}
	if strings.HasPrefix(spec, "/") {
		return newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("absolute filesystem paths are not allowed (%q)", spec))
	}
	if idx := strings.IndexByte(spec, ':'); idx > 0 {
		scheme := strings.ToLower(spec[:idx])
		if scheme == "node" {
			// Require lowercase "node:" per Node.js spec.
			if spec[:idx] != "node" {
				return newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("invalid node scheme casing (%q)", spec))
			}
			return nil
		}
		return newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("URL/scheme specifiers are not allowed (%q)", spec))
	}
	return nil
}

func (r *unifiedResolver) resolveNodeBuiltin(builtinName, origSpec, refPath string, explicitScheme bool) (*ResolvedModule, error) {
	if builtinName == "" || strings.HasPrefix(builtinName, "/") || strings.Contains(builtinName, "..") {
		return nil, newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, origSpec, refPath, fmt.Sprintf("invalid built-in module specifier %q", origSpec))
	}
	allowed := r.bareBuiltins[builtinName]
	if explicitScheme {
		allowed = r.schemeBuiltins[builtinName]
	}
	if !allowed {
		return nil, newResolveError(CodeModuleNotFound, ErrModuleNotFound, origSpec, refPath, fmt.Sprintf("unknown Node.js built-in module %q", origSpec))
	}

	canonical := "node:" + builtinName
	if src, ok := LookupBuiltinSource(r.reg, builtinName); ok {
		return &ResolvedModule{
			Kind:         KindJS,
			ID:           canonical,
			VirtualPath:  canonical,
			CanonicalURL: canonical,
			PackageRoot:  "/",
			Format:       FormatBuiltin,
			BuiltinName:  builtinName,
			Source:       src,
		}, nil
	}

	var nativeMod *NativeModule
	if r.reg != nil {
		if m, ok := r.reg.LookupNative("node:" + builtinName); ok {
			nativeMod = m
		} else if m, ok := r.reg.LookupNative(builtinName); ok {
			nativeMod = m
		}
	}

	return &ResolvedModule{
		Kind:         KindNative,
		ID:           canonical,
		CanonicalURL: canonical,
		Format:       FormatBuiltin,
		BuiltinName:  builtinName,
		Native:       nativeMod,
	}, nil
}

func (r *unifiedResolver) lockedInstanceForPath(p string) (string, *PackageInstance) {
	if len(r.pkgByRoot) == 0 || p == "" || p == "/" {
		return "", nil
	}
	clean := StripCanonicalVirtualURL(p)
	bestRoot := ""
	for cleanRoot := range r.pkgByRoot {
		if clean == cleanRoot || strings.HasPrefix(clean, cleanRoot+"/") {
			if len(cleanRoot) > len(bestRoot) {
				bestRoot = cleanRoot
			}
		}
	}
	if bestRoot == "" {
		return "", nil
	}
	return bestRoot, r.pkgByRoot[bestRoot]
}

func (r *unifiedResolver) lockedInstanceForCaller(refPath, refPkgRoot string) (string, *PackageInstance) {
	if root, inst := r.lockedInstanceForPath(refPath); inst != nil {
		return root, inst
	}
	return r.lockedInstanceForPath(refPkgRoot)
}

func (r *unifiedResolver) effectivePackageRoot(virtualPath, fallbackRoot string) string {
	if lockedRoot, inst := r.lockedInstanceForPath(virtualPath); inst != nil {
		return lockedRoot
	}
	return fallbackRoot
}

func (r *unifiedResolver) inferPackageRoot(refPath string) string {
	if refPath == "" || refPath == "/" {
		return "/"
	}
	if bestRoot, inst := r.lockedInstanceForPath(refPath); inst != nil {
		return bestRoot
	}
	// Infer from /node_modules/<pkg> or /node_modules/@scope/<pkg>.
	if idx := strings.LastIndex(refPath, "/node_modules/"); idx >= 0 {
		prefix := refPath[:idx+len("/node_modules/")]
		rest := refPath[idx+len("/node_modules/"):]
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 && strings.HasPrefix(parts[0], "@") {
			if len(parts) == 2 && path.Ext(parts[1]) != "" {
				return strings.TrimSuffix(prefix+parts[0], "/")
			}
			return prefix + parts[0] + "/" + parts[1]
		}
		if len(parts) >= 1 {
			if len(parts) == 1 && path.Ext(parts[0]) != "" {
				return strings.TrimSuffix(prefix, "/")
			}
			return prefix + parts[0]
		}
	}
	return "/"
}

func (r *unifiedResolver) loadParsedPackageJSON(dir string) *parsedPkgJSON {
	cleanDir := path.Clean("/" + strings.TrimPrefix(dir, "/"))
	if cached, ok := r.pkgCache[cleanDir]; ok {
		return cached
	}
	res := &parsedPkgJSON{}
	if r.reg == nil {
		r.pkgCache[cleanDir] = res
		return res
	}

	pkgPath := path.Join(cleanDir, "package.json")
	if view, _ := r.reg.(*StaticRegistry); view != nil && view.probeManifests != nil {
		if src := view.sources[pkgPath]; src != nil {
			res = view.scanParsedManifest(pkgPath, src)
			r.pkgCache[cleanDir] = res
			return res
		}
	}
	raw, err := r.reg.LoadSource(pkgPath)
	if err != nil {
		if errors.Is(err, ErrModuleNotFound) {
			r.pkgCache[cleanDir] = res
			return res
		}
		res.err = err
		r.pkgCache[cleanDir] = res
		return res
	}

	res = parseUnifiedPackageJSON(pkgPath, raw)
	r.pkgCache[cleanDir] = res
	return res
}

func parseUnifiedPackageJSON(pkgPath string, raw []byte) *parsedPkgJSON {
	res := &parsedPkgJSON{}
	val, err := parseOrderedJSON(raw)
	if err != nil {
		res.err = newResolveError(CodeInvalidPackageConfig, ErrInvalidPackageConfig, pkgPath, "", fmt.Sprintf("invalid %s: %v", pkgPath, err))
		return res
	}
	if val.Kind != jsonObject {
		res.err = newResolveError(CodeInvalidPackageConfig, ErrInvalidPackageConfig, pkgPath, "", fmt.Sprintf("invalid %s: root must be a JSON object", pkgPath))
		return res
	}

	res.exists = true
	res.name, _ = val.getString("name")
	res.version, _ = val.getString("version")
	res.pkgType, _ = val.getString("type")
	res.main, _ = val.getString("main")
	if exp, ok := val.get("exports"); ok {
		res.exports = exp
	}
	if imp, ok := val.get("imports"); ok {
		res.imports = imp
	}
	return res
}

// The discovery view snapshots immutable registrations. Charge and parse
// each memory manifest once, including malformed parents and offline rechecks.
func (view *StaticRegistry) scanParsedManifest(pkgPath string, src *registeredSource) *parsedPkgJSON {
	if hit, ok := view.probeManifests[src]; ok {
		return hit
	}
	budget, limited := view.loader.(manifestBudget)
	if limited && !budget.ChargeManifest(len(src.data)) {
		res := &parsedPkgJSON{err: ErrModuleLimitExceeded}
		view.probeManifests[src] = res
		return res
	}
	res := parseUnifiedPackageJSON(pkgPath, src.data)
	view.probeManifests[src] = res
	return res
}

// resolveScopePackageType walks upward from path.Dir(virtualPath) to pkgRoot
// looking for the nearest package.json that specifies "type" ("module" or "commonjs").
func (r *unifiedResolver) resolveScopePackageType(virtualPath, pkgRoot string) (string, error) {
	cleanRoot := path.Clean("/" + strings.TrimPrefix(pkgRoot, "/"))
	cur := path.Dir(path.Clean("/" + strings.TrimPrefix(virtualPath, "/")))
	for {
		pkg := r.loadParsedPackageJSON(cur)
		if pkg.err != nil {
			return "", pkg.err
		}
		if pkg.exists {
			if pkg.pkgType == "module" || pkg.pkgType == "commonjs" {
				return pkg.pkgType, nil
			}
			// Per Node.js READ_PACKAGE_SCOPE, the nearest package.json defines
			// the scope even when "type" is omitted (defaults to commonjs).
			return "commonjs", nil
		}
		if cur == cleanRoot || cur == "/" {
			break
		}
		parent := path.Dir(cur)
		if parent == cur || !isWithinVirtualRoot(parent, cleanRoot) {
			break
		}
		cur = parent
	}
	return "commonjs", nil
}

func (r *unifiedResolver) resolveRelative(spec, refPath, refPkgRoot string) (*ResolvedModule, error) {
	if r.reg == nil {
		return nil, newResolveError(CodeModuleNotFound, ErrModuleNotFound, spec, refPath, fmt.Sprintf("cannot find module %q", spec))
	}
	root := refPkgRoot
	if root == "" {
		root = "/"
	}
	fromDir := "/"
	if refPath != "" {
		fromDir = path.Dir(refPath)
	}

	target, err := joinWithinRoot(root, fromDir, spec)
	if err != nil {
		return nil, newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, err.Error())
	}

	pkgName, pkgVer := r.packageIdentity(root)
	dirOnly := strings.HasSuffix(spec, "/") || spec == "." || spec == ".."
	if r.mode == ModeImport {
		if dirOnly {
			return nil, newResolveError(CodeUnsupportedDirImport, ErrUnsupportedDirImport, spec, refPath, fmt.Sprintf("directory import %q is not supported in ESM", spec))
		}
		mod, loadErr := r.loadExactUnified(target, root, pkgName, pkgVer, "", spec, refPath)
		if loadErr != nil {
			if errors.Is(loadErr, ErrModuleNotFound) && r.looksLikeVirtualDir(target) {
				return nil, newResolveError(CodeUnsupportedDirImport, ErrUnsupportedDirImport, spec, refPath, fmt.Sprintf("directory import %q is not supported in ESM", spec))
			}
			return nil, loadErr
		}
		return mod, nil
	}

	mod, loadErr := r.resolveCJSFileOrDir(target, root, pkgName, pkgVer, "", spec, refPath, nil, dirOnly)
	if loadErr != nil {
		return nil, loadErr
	}
	return mod, nil
}

func (r *unifiedResolver) resolvePackageImports(spec, refPath, refPkgRoot string, depth int) (*ResolvedModule, error) {
	if spec == "#" || strings.HasPrefix(spec, "#/") {
		return nil, newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("invalid package import specifier %q", spec))
	}
	if r.reg == nil {
		return nil, newResolveError(CodePackageImportNotDefined, ErrPackageImportNotDefined, spec, refPath, fmt.Sprintf("package import specifier %q is not defined", spec))
	}

	scopeDir, pkg, err := r.findEnclosingPackageJSON(refPath, refPkgRoot)
	if err != nil {
		return nil, err
	}
	if pkg == nil || pkg.imports == nil || pkg.imports.Kind != jsonObject {
		return nil, newResolveError(CodePackageImportNotDefined, ErrPackageImportNotDefined, spec, refPath, fmt.Sprintf("package import specifier %q is not defined in package %q", spec, scopeDir))
	}

	targetStr, status, tErr := r.resolveSubpathMap(pkg.imports, spec, true, spec, refPath)
	if tErr != nil {
		return nil, tErr
	}
	if status != targetResolved {
		return nil, newResolveError(CodePackageImportNotDefined, ErrPackageImportNotDefined, spec, refPath, fmt.Sprintf("package import specifier %q is not defined in package %q", spec, pkg.name))
	}

	if strings.HasPrefix(targetStr, "./") {
		if err := validateExportTargetPath(targetStr, spec, refPath, true); err != nil {
			return nil, err
		}
		if strings.HasSuffix(targetStr, "/") {
			return nil, newResolveError(CodeUnsupportedDirImport, ErrUnsupportedDirImport, spec, refPath, fmt.Sprintf("directory import %q is not supported", spec))
		}
		targetPath, err := joinWithinRoot(scopeDir, scopeDir, targetStr)
		if err != nil {
			return nil, newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, spec, refPath, fmt.Sprintf("imports target %q escapes package root %q", targetStr, scopeDir))
		}
		effectiveRoot := r.effectivePackageRoot(targetPath, scopeDir)
		pkgName, pkgVer := r.packageIdentity(effectiveRoot)
		return r.loadExactUnified(targetPath, effectiveRoot, pkgName, pkgVer, spec, spec, refPath)
	}

	// Non-relative target in "imports" (e.g. bare built-in "path" or external dependency "dep")
	// must be a valid bare package/built-in specifier (Node.js rejects URL schemes such as
	// "node:path" or relative "../" in package.json "imports" with ERR_INVALID_PACKAGE_TARGET).
	if err := validateExportTargetPath(targetStr, spec, refPath, true); err != nil {
		return nil, err
	}
	effectiveCallerRoot := r.effectivePackageRoot(scopeDir, scopeDir)
	return r.resolve(targetStr, path.Join(scopeDir, "package.json"), effectiveCallerRoot, depth+1)
}

func (r *unifiedResolver) findEnclosingPackageJSON(refPath, refPkgRoot string) (string, *parsedPkgJSON, error) {
	if refPath == "" || refPath == "/" {
		return "", nil, nil
	}
	cleanRoot := path.Clean("/" + strings.TrimPrefix(refPkgRoot, "/"))
	cur := cleanRoot
	if refPath != "" && refPath != "/" {
		cur = path.Dir(refPath)
	}
	for {
		pkg := r.loadParsedPackageJSON(cur)
		if pkg.err != nil {
			return "", nil, pkg.err
		}
		if pkg.exists {
			return cur, pkg, nil
		}
		if cur == cleanRoot || cur == "/" {
			break
		}
		parent := path.Dir(cur)
		if parent == cur || !isWithinVirtualRoot(parent, cleanRoot) {
			break
		}
		cur = parent
	}
	return "", nil, nil
}

func (r *unifiedResolver) resolveBare(spec, refPath, refPkgRoot string) (*ResolvedModule, error) {
	pkgName, subpath, err := parseUnifiedBareSpecifier(spec, refPath)
	if err != nil {
		return nil, err
	}

	if r.reg == nil {
		return nil, newResolveError(CodeModuleNotFound, ErrModuleNotFound, spec, refPath, fmt.Sprintf("cannot find module %q", spec))
	}

	// 1. Host-registered native modules (non-built-in) take precedence for exact registered names.
	if mod, ok := r.reg.LookupNative(spec); ok {
		canonical := "native:" + mod.Name
		return &ResolvedModule{
			Kind:         KindNative,
			ID:           canonical,
			CanonicalURL: canonical,
			Format:       FormatNative,
			Native:       mod,
		}, nil
	}

	// 2. Package self-referencing (Node.js PACKAGE_SELF_RESOLVE):
	//    only applies when the enclosing package.json has matching "name" AND "exports".
	if selfDir, selfPkg, sErr := r.findEnclosingPackageJSON(refPath, refPkgRoot); sErr != nil {
		return nil, sErr
	} else if selfPkg != nil && selfPkg.name == pkgName && selfPkg.exports != nil && selfPkg.exports.Kind != jsonNull {
		mod, _, err := r.resolveInPackageDir(selfDir, pkgName, subpath, spec, refPath)
		return mod, err
	}

	// 3. Locked multi-version PackageContext routing (strictly scoped to caller's declared dependencies).
	if r.pkgCtx != nil {
		if _, callerInst := r.lockedInstanceForCaller(refPath, refPkgRoot); callerInst != nil {
			if targetRoot, depOK := callerInst.Dependencies[pkgName]; depOK && targetRoot != "" {
				cleanTarget := StripCanonicalVirtualURL(targetRoot)
				mod, _, err := r.resolveInPackageDir(cleanTarget, pkgName, subpath, spec, refPath)
				return mod, err
			}
			// Caller is a locked package instance in PackageContext: do NOT leak
			// undeclared phantom dependencies from other packages or root.
			return nil, newResolveError(CodeModuleNotFound, ErrModuleNotFound, spec, refPath, fmt.Sprintf("cannot find package %q in dependencies of %q", pkgName, callerInst.Name))
		}
		if targetRoot, ok := r.pkgCtx.RootDependencies[pkgName]; ok && targetRoot != "" {
			cleanTarget := StripCanonicalVirtualURL(targetRoot)
			mod, _, err := r.resolveInPackageDir(cleanTarget, pkgName, subpath, spec, refPath)
			return mod, err
		}
	}

	// 4. Virtual /node_modules/ upward search.
	searchDirs := nodeModulesSearchDirs(refPkgRoot, pkgName)
	for _, pkgDir := range searchDirs {
		mod, matchedExports, pErr := r.resolveInPackageDir(pkgDir, pkgName, subpath, spec, refPath)
		if pErr == nil {
			return mod, nil
		}
		if !matchedExports && errors.Is(pErr, ErrModuleNotFound) {
			continue
		}
		return nil, pErr
	}

	return nil, newResolveError(CodeModuleNotFound, ErrModuleNotFound, spec, refPath, fmt.Sprintf("cannot find module %q", spec))
}

func parseUnifiedBareSpecifier(spec, refPath string) (pkgName, subpath string, err error) {
	hasTrailingSlash := strings.HasSuffix(spec, "/")
	trimmed := strings.TrimSuffix(spec, "/")
	parts := strings.Split(trimmed, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("malformed module specifier %q", spec))
		}
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) < 2 || len(parts[0]) <= 1 {
			return "", "", newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("incomplete scoped package %q", spec))
		}
		pkgName = parts[0] + "/" + parts[1]
		if len(parts) > 2 {
			subpath = strings.Join(parts[2:], "/")
		}
	} else {
		pkgName = parts[0]
		if len(parts) > 1 {
			subpath = strings.Join(parts[1:], "/")
		}
	}
	if hasTrailingSlash {
		if subpath == "" {
			return "", "", newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, spec, refPath, fmt.Sprintf("trailing slash in package specifier %q", spec))
		}
		subpath += "/"
	}
	return pkgName, subpath, nil
}

func (r *unifiedResolver) packageIdentity(pkgDir string) (name, version string) {
	cleanDir := path.Clean("/" + strings.TrimPrefix(pkgDir, "/"))
	if inst, ok := r.pkgByRoot[cleanDir]; ok && inst != nil {
		name = inst.Name
		version = inst.Version
	}
	pkg := r.loadParsedPackageJSON(cleanDir)
	if pkg.exists {
		if name == "" {
			name = pkg.name
		}
		if version == "" {
			version = pkg.version
		}
	}
	return name, version
}

func (r *unifiedResolver) resolveInPackageDir(pkgDir, pkgName, subpath, origSpec, refPath string) (*ResolvedModule, bool, error) {
	cleanPkgDir := path.Clean("/" + strings.TrimPrefix(pkgDir, "/"))
	pkg := r.loadParsedPackageJSON(cleanPkgDir)
	if pkg.err != nil {
		return nil, false, pkg.err
	}

	resolvedPkgName, resolvedPkgVer := r.packageIdentity(cleanPkgDir)
	if resolvedPkgName == "" {
		resolvedPkgName = pkgName
	}

	subpathKey := "."
	if subpath != "" {
		subpathKey = "./" + subpath
	}

	// 1. package.json "exports" takes strict precedence over "main" and encapsulates internals.
	if pkg.exists && pkg.exports != nil && pkg.exports.Kind != jsonNull {
		targetRel, err := r.resolvePackageExportsOrdered(pkg.exports, subpathKey, resolvedPkgName, origSpec, refPath)
		if err != nil {
			return nil, true, err
		}
		if err := validateExportTargetPath(targetRel, origSpec, refPath, false); err != nil {
			return nil, true, err
		}
		// Never strip a trailing '/' into a plain file load (prevents bypassing
		// exact null exclusions like {"./secret.js": null, "./*": "./*"} via "p/secret.js/").
		if strings.HasSuffix(targetRel, "/") {
			return nil, true, newResolveError(CodeUnsupportedDirImport, ErrUnsupportedDirImport, origSpec, refPath, fmt.Sprintf("directory import %q is not supported", origSpec))
		}
		targetPath, err := joinWithinRoot(cleanPkgDir, cleanPkgDir, targetRel)
		if err != nil {
			return nil, true, newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, fmt.Sprintf("exports target %q escapes package %q", targetRel, resolvedPkgName))
		}
		mod, loadErr := r.loadExactUnified(targetPath, cleanPkgDir, resolvedPkgName, resolvedPkgVer, subpathKey, origSpec, refPath)
		return mod, true, loadErr
	}

	// 2. Explicit subpath when "exports" is absent.
	if subpath != "" {
		dirOnly := strings.HasSuffix(subpath, "/")
		if r.mode == ModeImport && dirOnly {
			return nil, false, newResolveError(CodeUnsupportedDirImport, ErrUnsupportedDirImport, origSpec, refPath, fmt.Sprintf("directory import %q is not supported in ESM", origSpec))
		}
		targetPath, err := joinWithinRoot(cleanPkgDir, cleanPkgDir, subpath)
		if err != nil {
			return nil, false, newResolveError(CodeInvalidModuleSpecifier, ErrInvalidSpecifier, origSpec, refPath, err.Error())
		}
		if r.mode == ModeImport {
			mod, loadErr := r.loadExactUnified(targetPath, cleanPkgDir, resolvedPkgName, resolvedPkgVer, subpathKey, origSpec, refPath)
			if loadErr != nil {
				if errors.Is(loadErr, ErrModuleNotFound) && r.looksLikeVirtualDir(targetPath) {
					return nil, false, newResolveError(CodeUnsupportedDirImport, ErrUnsupportedDirImport, origSpec, refPath, fmt.Sprintf("directory import %q is not supported in ESM", origSpec))
				}
				return nil, false, loadErr
			}
			return mod, false, nil
		}
		mod, loadErr := r.resolveCJSFileOrDir(targetPath, cleanPkgDir, resolvedPkgName, resolvedPkgVer, subpathKey, origSpec, refPath, nil, dirOnly)
		return mod, false, loadErr
	}

	// 3. Package root without "exports": check package.json "main" (both CJS and Node LEGACY_MAIN_RESOLVE for ESM).
	if pkg.exists && strings.TrimSpace(pkg.main) != "" {
		mainTarget, err := joinWithinRoot(cleanPkgDir, cleanPkgDir, strings.TrimSpace(pkg.main))
		if err != nil {
			return nil, false, newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, fmt.Sprintf("package %q main %q escapes package root", resolvedPkgName, pkg.main))
		}
		if mainTarget != cleanPkgDir {
			visited := map[string]struct{}{cleanPkgDir: {}}
			mod, mErr := r.resolveLegacyMain(mainTarget, cleanPkgDir, resolvedPkgName, resolvedPkgVer, subpathKey, origSpec, refPath, visited, strings.HasSuffix(strings.TrimSpace(pkg.main), "/"))
			if mErr == nil || !errors.Is(mErr, ErrModuleNotFound) {
				return mod, false, mErr
			}
		}
	}

	// 4. Fallback: direct single-file module (e.g. /node_modules/cyc_a.js) or directory index.
	mod, deferredDenied, fErr := r.resolveDirectSingleFile(cleanPkgDir, path.Dir(cleanPkgDir), resolvedPkgName, resolvedPkgVer, subpathKey, origSpec, refPath)
	if fErr == nil {
		return mod, false, nil
	}
	if !errors.Is(fErr, ErrModuleNotFound) {
		return nil, false, fErr
	}
	mod, idxErr := r.resolveDirIndexUnified(cleanPkgDir, cleanPkgDir, resolvedPkgName, resolvedPkgVer, subpathKey, origSpec, refPath)
	if idxErr == nil {
		return mod, false, nil
	}
	if deferredDenied != nil && errors.Is(idxErr, ErrModuleNotFound) {
		return nil, false, deferredDenied
	}
	return nil, false, idxErr
}

type targetMatchStatus uint8

const (
	targetNotMatched targetMatchStatus = iota
	targetNullBlocked
	targetResolved
)

type targetPatternKind uint8

const (
	patternNone targetPatternKind = iota
	patternStar
	patternSlash
)

func (r *unifiedResolver) resolvePackageExportsOrdered(exp *orderedJSONValue, subpathKey, pkgName, origSpec, refPath string) (string, error) {
	switch exp.Kind {
	case jsonString:
		if subpathKey == "." {
			return exp.Str, nil
		}
		return "", newResolveError(CodePackagePathNotExported, ErrSubpathNotExported, origSpec, refPath, fmt.Sprintf("package subpath %q (%q) is not defined by \"exports\" in package %q", subpathKey, origSpec, pkgName))

	case jsonArray:
		if subpathKey != "." {
			return "", newResolveError(CodePackagePathNotExported, ErrSubpathNotExported, origSpec, refPath, fmt.Sprintf("package subpath %q (%q) is not defined by \"exports\" in package %q", subpathKey, origSpec, pkgName))
		}
		res, status, err := r.resolveOrderedTarget(exp, "", patternNone, false, origSpec, refPath)
		if err != nil {
			return "", err
		}
		if status != targetResolved {
			return "", newResolveError(CodePackagePathNotExported, ErrSubpathNotExported, origSpec, refPath, fmt.Sprintf("no matching export target for %q (%q) in package %q", subpathKey, origSpec, pkgName))
		}
		return res, nil

	case jsonObject:
		if len(exp.Entries) == 0 {
			return "", newResolveError(CodePackagePathNotExported, ErrSubpathNotExported, origSpec, refPath, fmt.Sprintf("empty \"exports\" for %q in package %q", origSpec, pkgName))
		}
		hasDot := false
		hasNonDot := false
		for _, e := range exp.Entries {
			if strings.HasPrefix(e.Key, ".") {
				hasDot = true
			} else {
				hasNonDot = true
			}
		}
		if hasDot && hasNonDot {
			return "", newResolveError(CodeInvalidPackageConfig, ErrInvalidPackageConfig, origSpec, refPath, fmt.Sprintf("package %q \"exports\" cannot mix subpath keys and condition keys (%q)", pkgName, origSpec))
		}
		if !hasDot {
			if subpathKey != "." {
				return "", newResolveError(CodePackagePathNotExported, ErrSubpathNotExported, origSpec, refPath, fmt.Sprintf("package subpath %q (%q) is not defined by \"exports\" in package %q", subpathKey, origSpec, pkgName))
			}
			res, status, err := r.resolveOrderedTarget(exp, "", patternNone, false, origSpec, refPath)
			if err != nil {
				return "", err
			}
			if status != targetResolved {
				return "", newResolveError(CodePackagePathNotExported, ErrSubpathNotExported, origSpec, refPath, fmt.Sprintf("no matching condition for %q (%q) in package %q", subpathKey, origSpec, pkgName))
			}
			return res, nil
		}

		res, status, err := r.resolveSubpathMap(exp, subpathKey, false, origSpec, refPath)
		if err != nil {
			return "", err
		}
		if status != targetResolved {
			return "", newResolveError(CodePackagePathNotExported, ErrSubpathNotExported, origSpec, refPath, fmt.Sprintf("package subpath %q (%q) is not defined by \"exports\" in package %q", subpathKey, origSpec, pkgName))
		}
		return res, nil

	default:
		return "", newResolveError(CodeInvalidPackageConfig, ErrInvalidPackageConfig, origSpec, refPath, fmt.Sprintf("unsupported \"exports\" value for %q in package %q", origSpec, pkgName))
	}
}

type patternCandidate struct {
	key        string
	val        *orderedJSONValue
	isStar     bool
	isSlash    bool
	prefix     string
	suffix     string
	baseLength int
}

// resolveSubpathMap implements Node.js PACKAGE_IMPORTS_EXPORTS_RESOLVE with
// exact match first, then PATTERN_KEY_COMPARE precedence across '*' wildcard
// keys and deprecated trailing-slash prefix keys (e.g. "./lib/").
func (r *unifiedResolver) resolveSubpathMap(obj *orderedJSONValue, matchKey string, isImports bool, origSpec, refPath string) (string, targetMatchStatus, error) {
	// 1. Exact key match (excluding '*' patterns and trailing-slash prefix keys).
	if !strings.Contains(matchKey, "*") && !strings.HasSuffix(matchKey, "/") {
		if exactVal, ok := obj.get(matchKey); ok {
			return r.resolveOrderedTarget(exactVal, "", patternNone, isImports, origSpec, refPath)
		}
	}

	// 2. Collect expansion candidates: single-'*' patterns and deprecated trailing-slash prefixes.
	var candidates []patternCandidate
	for _, e := range obj.Entries {
		k := e.Key
		star := strings.IndexByte(k, '*')
		if star >= 0 {
			if strings.IndexByte(k[star+1:], '*') >= 0 {
				// Multiple '*' in one pattern key is invalid/ignored per Node spec.
				continue
			}
			candidates = append(candidates, patternCandidate{
				key:        k,
				val:        e.Value,
				isStar:     true,
				prefix:     k[:star],
				suffix:     k[star+1:],
				baseLength: star,
			})
			continue
		}
		if strings.HasSuffix(k, "/") {
			candidates = append(candidates, patternCandidate{
				key:        k,
				val:        e.Value,
				isSlash:    true,
				prefix:     k,
				baseLength: len(k),
			})
		}
	}

	// Node.js PATTERN_KEY_COMPARE: longer baseLength wins; tie breaks by longer total key length.
	slices.SortStableFunc(candidates, func(a, b patternCandidate) int {
		if a.baseLength != b.baseLength {
			if a.baseLength > b.baseLength {
				return -1
			}
			return 1
		}
		if len(a.key) != len(b.key) {
			if len(a.key) > len(b.key) {
				return -1
			}
			return 1
		}
		return 0
	})

	for _, c := range candidates {
		if c.isStar {
			// Per Node.js PATTERN_MATCH, single-'*' wildcard must capture >= 1 char.
			if len(matchKey) > len(c.prefix)+len(c.suffix) &&
				strings.HasPrefix(matchKey, c.prefix) &&
				strings.HasSuffix(matchKey, c.suffix) {
				submatch := matchKey[len(c.prefix) : len(matchKey)-len(c.suffix)]
				return r.resolveOrderedTarget(c.val, submatch, patternStar, isImports, origSpec, refPath)
			}
		} else if c.isSlash {
			if strings.HasPrefix(matchKey, c.prefix) {
				submatch := matchKey[len(c.prefix):]
				return r.resolveOrderedTarget(c.val, submatch, patternSlash, isImports, origSpec, refPath)
			}
		}
	}

	return "", targetNotMatched, nil
}

// isJSArrayIndex reports whether key is a canonical ECMAScript array index
// ("0" .. "4294967294"), which Node.js rejects in conditional exports/imports
// objects with ERR_INVALID_PACKAGE_CONFIG.
func isJSArrayIndex(key string) bool {
	if key == "" {
		return false
	}
	if key == "0" {
		return true
	}
	if key[0] < '1' || key[0] > '9' || len(key) > 10 {
		return false
	}
	var n uint64
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + uint64(c-'0')
	}
	return n < 0xffffffff
}

// resolveOrderedTarget evaluates an exports/imports target respecting exact JSON
// key declaration order in conditional objects.
func (r *unifiedResolver) resolveOrderedTarget(target *orderedJSONValue, patternMatch string, pKind targetPatternKind, isImports bool, origSpec, refPath string) (string, targetMatchStatus, error) {
	if target == nil || target.Kind == jsonNull {
		return "", targetNullBlocked, nil
	}

	switch target.Kind {
	case jsonString:
		s := target.Str
		switch pKind {
		case patternSlash:
			if !strings.HasSuffix(s, "/") {
				return "", targetNotMatched, newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, fmt.Sprintf("trailing-slash export target %q must end with '/'", s))
			}
			s = s + patternMatch
		case patternStar:
			s = strings.ReplaceAll(s, "*", patternMatch)
		}
		return s, targetResolved, nil

	case jsonArray:
		if len(target.Arr) == 0 {
			return "", targetNullBlocked, nil
		}
		var lastErr error
		lastWasNull := false
		for _, item := range target.Arr {
			res, status, err := r.resolveOrderedTarget(item, patternMatch, pKind, isImports, origSpec, refPath)
			if err != nil {
				// Invalid package configuration (e.g. numeric condition keys) must
				// propagate immediately rather than being swallowed by fallback arrays.
				if errors.Is(err, ErrInvalidPackageConfig) {
					return "", targetNotMatched, err
				}
				// Per Node.js PACKAGE_TARGET_RESOLVE, fallback array skips invalid targets and tries next.
				lastErr = err
				lastWasNull = false
				continue
			}
			if status == targetResolved {
				// Validate EVERY matched string target inside fallback arrays (including
				// non-relative imports targets like "node:path") so invalid targets fall back.
				if vErr := validateExportTargetPath(res, origSpec, refPath, isImports); vErr != nil {
					lastErr = vErr
					lastWasNull = false
					continue
				}
				return res, targetResolved, nil
			}
			if status == targetNullBlocked {
				// A subsequent explicit null supersedes any earlier invalid-target error.
				lastErr = nil
				lastWasNull = true
			}
		}
		if lastErr != nil {
			return "", targetNotMatched, lastErr
		}
		if lastWasNull {
			return "", targetNullBlocked, nil
		}
		return "", targetNotMatched, nil

	case jsonObject:
		// Per Node.js, condition objects containing numeric array-index keys are
		// invalid package configurations regardless of which conditions are active.
		for _, entry := range target.Entries {
			if isJSArrayIndex(entry.Key) {
				return "", targetNotMatched, newResolveError(CodeInvalidPackageConfig, ErrInvalidPackageConfig, origSpec, refPath, fmt.Sprintf("invalid numeric condition key %q in package.json", entry.Key))
			}
		}
		// Iterate entries in EXACT JSON source declaration order!
		for _, entry := range target.Entries {
			if entry.Key == "default" || r.condSet[entry.Key] {
				res, status, err := r.resolveOrderedTarget(entry.Value, patternMatch, pKind, isImports, origSpec, refPath)
				if err != nil {
					return "", targetNotMatched, err
				}
				if status == targetResolved {
					return res, targetResolved, nil
				}
				if status == targetNullBlocked {
					// Explicit null target under a matched condition blocks fallback to later conditions.
					return "", targetNullBlocked, nil
				}
				// status == targetNotMatched (nested object had no matching condition): continue!
			}
		}
		return "", targetNotMatched, nil

	default:
		return "", targetNotMatched, newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, "unsupported target type in package.json")
	}
}

func validateExportTargetPath(target, origSpec, refPath string, isImports bool) error {
	if !strings.HasPrefix(target, "./") {
		if isImports {
			// Per Node.js PACKAGE_TARGET_RESOLVE, non-relative "imports" targets must
			// be valid bare package/built-in specifiers — never starting with "/",
			// "../", ".", "#", or containing a URL scheme (including "node:").
			if target == "" || strings.HasPrefix(target, "/") || strings.HasPrefix(target, "../") ||
				target == "." || target == ".." || strings.HasPrefix(target, "#") ||
				strings.ContainsRune(target, '\x00') || strings.Contains(target, `\`) ||
				strings.Contains(target, ":") {
				return newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, fmt.Sprintf("invalid \"imports\" target %q", target))
			}
			return nil
		}
		return newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, fmt.Sprintf("exports target %q must start with \"./\"", target))
	}
	if strings.ContainsRune(target, '\x00') || strings.Contains(target, `\`) {
		return newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, fmt.Sprintf("invalid characters in target %q", target))
	}
	lower := strings.ToLower(target)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, fmt.Sprintf("encoded path separator not allowed in target %q", target))
	}
	// Per Node.js spec, segments after "./" must not be ".", "..", or "node_modules" (case-insensitive).
	rest := strings.TrimPrefix(target, "./")
	for _, seg := range strings.Split(rest, "/") {
		if seg == "." || seg == ".." || strings.EqualFold(seg, "node_modules") {
			return newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, fmt.Sprintf("forbidden path segment %q in target %q", seg, target))
		}
	}
	return nil
}

func (r *unifiedResolver) loadExactUnified(virtualPath, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath string) (*ResolvedModule, error) {
	if strings.EqualFold(path.Ext(virtualPath), ".node") {
		return nil, newResolveError(CodeUnsupportedFormat, ErrUnsupportedFormat, origSpec, refPath, fmt.Sprintf("native addon %q (.node) is not supported", virtualPath))
	}

	// Always associate resolved files inside a locked PackageInstance with that
	// locked instance's root (separating nested manifest scope from locked
	// dependency identity, and preventing relative-path aliases from retaining "/").
	if lockedRoot, inst := r.lockedInstanceForPath(virtualPath); inst != nil && lockedRoot != pkgRoot {
		pkgRoot = lockedRoot
		if inst.Name != "" {
			pkgName = inst.Name
		}
		if inst.Version != "" {
			pkgVer = inst.Version
		}
	}

	sourceReg := moduleSourceRegistry(r.reg)
	mod := &ResolvedModule{
		ID:             virtualPath,
		VirtualPath:    virtualPath,
		CanonicalURL:   CanonicalVirtualURL(virtualPath),
		PackageRoot:    pkgRoot,
		PackageName:    pkgName,
		PackageVersion: pkgVer,
		Subpath:        subpath,
	}

	var err error
	if sr, ok := sourceReg.(*StaticRegistry); ok {
		mod.Source, mod.Origin, err = sr.loadSourceWithOrigin(virtualPath, mod)
	} else {
		mod.Source, mod.Origin, err = LoadSourceWithOrigin(sourceReg, virtualPath)
	}
	if err != nil {
		if errors.Is(err, ErrModuleNotFound) {
			return nil, newResolveError(CodeModuleNotFound, ErrModuleNotFound, origSpec, refPath, fmt.Sprintf("cannot find module %q (resolved to %q)", origSpec, virtualPath))
		}
		return nil, err
	}

	ext := strings.ToLower(path.Ext(virtualPath))
	switch ext {
	case ".json":
		mod.Kind = KindJSON
		mod.Format = FormatJSON
	case ".mjs":
		mod.Kind = KindJS
		mod.Format = FormatESM
	case ".cjs":
		mod.Kind = KindJS
		mod.Format = FormatCJS
	case ".js", "":
		scopeType, tErr := r.resolveScopePackageType(virtualPath, pkgRoot)
		if tErr != nil {
			return nil, tErr
		}
		mod.Kind = KindJS
		if scopeType == "module" {
			mod.Format = FormatESM
		} else {
			mod.Format = FormatCJS
		}
	case ".ts", ".mts":
		if r.mode == ModeImport && !strings.HasSuffix(strings.ToLower(virtualPath), ".d.ts") {
			mod.Kind = KindJS
			mod.Format = FormatTS
		} else {
			return nil, newResolveError(CodeUnsupportedFormat, ErrUnsupportedFormat, origSpec, refPath, fmt.Sprintf("unsupported extension %q on %q", ext, virtualPath))
		}
	default:
		return nil, newResolveError(CodeUnsupportedFormat, ErrUnsupportedFormat, origSpec, refPath, fmt.Sprintf("unsupported extension %q on %q", ext, virtualPath))
	}
	return mod, nil
}

func (r *unifiedResolver) resolveLegacyMain(mainTarget, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath string, visited map[string]struct{}, dirOnly bool) (*ResolvedModule, error) {
	if r.mode == ModeRequire {
		return r.resolveCJSFileOrDir(mainTarget, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath, visited, dirOnly)
	}
	// Node.js LEGACY_MAIN_RESOLVE for ESM importing a package without "exports".
	var candidates []string
	if !dirOnly {
		candidates = append(candidates,
			mainTarget,
			mainTarget+".js",
			mainTarget+".json",
			mainTarget+".mjs",
			mainTarget+".cjs",
		)
	}
	candidates = append(candidates,
		path.Join(mainTarget, "index.js"),
		path.Join(mainTarget, "index.json"),
		path.Join(mainTarget, "index.mjs"),
		path.Join(mainTarget, "index.cjs"),
	)
	for _, cand := range candidates {
		mod, err := r.loadExactUnified(cand, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath)
		if err == nil || !errors.Is(err, ErrModuleNotFound) {
			return mod, err
		}
	}
	return nil, newResolveError(CodeModuleNotFound, ErrModuleNotFound, origSpec, refPath, fmt.Sprintf("cannot find main entry %q for package %q", mainTarget, pkgName))
}

func (r *unifiedResolver) resolveDirectSingleFile(targetPath, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath string) (*ResolvedModule, error, error) {
	if strings.EqualFold(path.Ext(targetPath), ".node") {
		return nil, nil, newResolveError(CodeUnsupportedFormat, ErrUnsupportedFormat, origSpec, refPath, fmt.Sprintf("native addon %q (.node) is not supported", targetPath))
	}
	var deferredDenied error
	ext := strings.ToLower(path.Ext(targetPath))
	if ext == "" && !r.skipExtensionlessDirect {
		// Allow extensionless single-file bare packages while deferring directory-level
		// ErrModuleAccessDenied so allowed extensioned siblings or package/index.js
		// entries inside a protected directory can still resolve.
		mod, err := r.loadExactUnified(targetPath, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath)
		if err == nil {
			return mod, nil, nil
		}
		if errors.Is(err, ErrModuleAccessDenied) {
			deferredDenied = err
		} else if !errors.Is(err, ErrModuleNotFound) {
			return nil, nil, err
		}
	}
	var candidates []string
	switch ext {
	case ".js", ".cjs", ".json", ".mjs":
		candidates = append(candidates, targetPath)
	}
	exts := cjsProbeExts
	if r.mode == ModeImport {
		exts = []string{".js", ".mjs", ".cjs", ".json"}
	}
	for _, probeExt := range exts {
		candidates = append(candidates, targetPath+probeExt)
	}
	for _, cand := range candidates {
		mod, err := r.loadExactUnified(cand, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath)
		if err == nil {
			return mod, nil, nil
		}
		if !errors.Is(err, ErrModuleNotFound) {
			return nil, nil, err
		}
	}
	return nil, deferredDenied, newResolveError(CodeModuleNotFound, ErrModuleNotFound, origSpec, refPath, fmt.Sprintf("cannot find module %q", origSpec))
}

func (r *unifiedResolver) resolveDirIndexUnified(targetPath, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath string) (*ResolvedModule, error) {
	indexes := cjsIndexFiles
	if r.mode == ModeImport {
		indexes = []string{"index.js", "index.json", "index.mjs", "index.cjs"}
	}
	for _, idx := range indexes {
		mod, err := r.loadExactUnified(path.Join(targetPath, idx), pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath)
		if err == nil || !errors.Is(err, ErrModuleNotFound) {
			return mod, err
		}
	}
	return nil, newResolveError(CodeModuleNotFound, ErrModuleNotFound, origSpec, refPath, fmt.Sprintf("cannot find module %q", origSpec))
}

func (r *unifiedResolver) resolveCJSFileOrDir(targetPath, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath string, visited map[string]struct{}, dirOnly bool) (*ResolvedModule, error) {
	if strings.EqualFold(path.Ext(targetPath), ".node") {
		return nil, newResolveError(CodeUnsupportedFormat, ErrUnsupportedFormat, origSpec, refPath, fmt.Sprintf("native addon %q (.node) is not supported", targetPath))
	}

	// Skip file and extension probing when targetPath is "/" or equals pkgRoot
	// (e.g. require(".") inside a package) or explicitly requested a directory
	// (trailing "/"), so appending an extension can never probe sibling files
	// outside pkgRoot.
	var deferredDenied error
	if !dirOnly && targetPath != "/" && targetPath != pkgRoot && isWithinVirtualRoot(targetPath, pkgRoot) {
		ext := strings.ToLower(path.Ext(targetPath))
		switch ext {
		case "", ".js", ".cjs", ".json", ".mjs":
			mod, err := r.loadExactUnified(targetPath, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath)
			if err == nil {
				return mod, nil
			}
			if ext == "" && errors.Is(err, ErrModuleAccessDenied) {
				deferredDenied = err
			} else if !errors.Is(err, ErrModuleNotFound) {
				return nil, err
			}
		}

		// CJS extension probing order: .js, .cjs, .json (matching legacy Resolve; never .mjs implicitly).
		for _, probeExt := range cjsProbeExts {
			cand := targetPath + probeExt
			if !isWithinVirtualRoot(cand, pkgRoot) {
				continue
			}
			mod, err := r.loadExactUnified(cand, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath)
			if err == nil || !errors.Is(err, ErrModuleNotFound) {
				return mod, err
			}
		}
	}

	// Directory package.json "main" (nested subdirs or require(".") at pkgRoot) or index.{js,cjs,json}.
	if _, alreadyVisited := visited[targetPath]; !alreadyVisited {
		subPkg := r.loadParsedPackageJSON(targetPath)
		if subPkg.err != nil {
			return nil, subPkg.err
		}
		if subPkg.exists && strings.TrimSpace(subPkg.main) != "" {
			rawMain := strings.TrimSpace(subPkg.main)
			subMain, err := joinWithinRoot(pkgRoot, targetPath, rawMain)
			if err != nil {
				return nil, newResolveError(CodeInvalidPackageTarget, ErrInvalidPackageTarget, origSpec, refPath, err.Error())
			}
			if visited == nil {
				visited = make(map[string]struct{})
			}
			visited[targetPath] = struct{}{}
			if _, seen := visited[subMain]; !seen {
				mod, err := r.resolveCJSFileOrDir(subMain, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath, visited, strings.HasSuffix(rawMain, "/"))
				if err == nil || !errors.Is(err, ErrModuleNotFound) {
					return mod, err
				}
			}
		}
	}

	mod, idxErr := r.resolveDirIndexUnified(targetPath, pkgRoot, pkgName, pkgVer, subpath, origSpec, refPath)
	if idxErr == nil {
		return mod, nil
	}
	if deferredDenied != nil && errors.Is(idxErr, ErrModuleNotFound) {
		return nil, deferredDenied
	}
	return nil, idxErr
}

func (r *unifiedResolver) looksLikeVirtualDir(dirPath string) bool {
	if r.reg == nil {
		return false
	}
	probes := []string{"package.json", "index.js", "index.mjs", "index.cjs", "index.json"}
	for _, name := range probes {
		if _, err := r.reg.LoadSource(path.Join(dirPath, name)); err == nil {
			return true
		}
	}
	return false
}

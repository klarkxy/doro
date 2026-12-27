package modules

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// MaxSummaryBytes bounds the searchable portion of a catalog entry.
	MaxSummaryBytes = 1024

	// DefaultMaxModuleDepth is the default maximum nested require() call depth per session.
	DefaultMaxModuleDepth = 64

	// DefaultMaxModules is the default maximum number of distinct modules loaded per session.
	DefaultMaxModules = 512

	// DefaultMaxTotalBytes is the default maximum total source bytes loaded across all modules in a session (32 MiB).
	DefaultMaxTotalBytes = 32 * 1024 * 1024
)

var (
	// ErrModuleNotFound indicates that a requested module or virtual file is not registered.
	ErrModuleNotFound = errors.New("module not found")

	// ErrInvalidModuleName indicates an empty or malformed registered module name.
	ErrInvalidModuleName = errors.New("invalid module name")

	// ErrInvalidSpecifier indicates a forbidden or malformed require() specifier
	// (such as host OS paths, drive letters, UNC paths, or package-escaping traversals).
	ErrInvalidSpecifier = errors.New("invalid module specifier")

	// ErrModuleLimitExceeded indicates that a module loading limit (depth, count, or total bytes) was exceeded.
	ErrModuleLimitExceeded = errors.New("module limit exceeded")

	// ErrUnsupportedFormat indicates an unsupported module format such as ESM (.mjs / "type":"module") or native addons (.node).
	ErrUnsupportedFormat = errors.New("unsupported module format")

	// ErrSubpathNotExported indicates that a package's package.json "exports" blocks the requested subpath or lacks a CommonJS entry.
	ErrSubpathNotExported = errors.New("package subpath is not exported for CommonJS")
)

// Limits bounds CommonJS module loading within a single session.
// Zero or negative values fall back to the corresponding DefaultMax* constant.
type Limits struct {
	MaxDepth      int
	MaxModules    int
	MaxTotalBytes int
}

// Normalize returns a copy of l with zero/negative fields replaced by defaults.
func (l Limits) Normalize() Limits {
	if l.MaxDepth <= 0 {
		l.MaxDepth = DefaultMaxModuleDepth
	}
	if l.MaxModules <= 0 {
		l.MaxModules = DefaultMaxModules
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultMaxTotalBytes
	}
	return l
}

// SourceLoader resolves virtual CommonJS source files without direct host filesystem access.
// Implementations must return ErrModuleNotFound when a virtual path does not exist.
type SourceLoader interface {
	Load(virtualPath string) ([]byte, error)
}

// OriginLoader is an optional SourceLoader or Registry extension. A non-empty
// origin opts a file into explicit reload. It must identify the same source
// across edits, and distinguish different backing files for one virtual path.
// The origin is opaque to the engine and is never exposed to JavaScript.
type OriginLoader interface {
	LoadSourceWithOrigin(virtualPath string) (source []byte, origin string, err error)
}

// LoadSourceWithOrigin preserves the source identity across registry overlays.
// Legacy registries can still load files but cannot opt them into reload.
func LoadSourceWithOrigin(reg Registry, virtualPath string) ([]byte, string, error) {
	if reg == nil {
		return nil, "", ErrModuleNotFound
	}
	// Keep the origin method private on StaticRegistry. Otherwise embedding
	// it would silently opt legacy LoadSource overrides into origin dispatch.
	if r, ok := reg.(*StaticRegistry); ok {
		return r.loadSourceWithOrigin(virtualPath, nil)
	}
	if loader, ok := reg.(OriginLoader); ok {
		return loader.LoadSourceWithOrigin(virtualPath)
	}
	src, err := reg.LoadSource(virtualPath)
	return src, "", err
}

// SourceLoaderFunc adapts a function to the SourceLoader interface.
type SourceLoaderFunc func(virtualPath string) ([]byte, error)

// Load invokes f(virtualPath).
func (f SourceLoaderFunc) Load(virtualPath string) ([]byte, error) {
	return f(virtualPath)
}

// NativeModule describes a host-registered module with Go-typed exports.
// Values in Exports must be plain Go values or HostFuncs (never goja types).
type NativeModule struct {
	Name        string
	Description string
	Exports     map[string]any
	// Discover returns current, public operation metadata for this module.
	// The host supplies an in-memory snapshot. It must never perform I/O,
	// initialize a module or invoke a business operation on the JS loop.
	// Keep (Source, Name) unique and the order stable across calls for
	// unchanged data, especially when a provider spans multiple raw scans.
	// Do not mutate a returned snapshot while callers are reading it.
	Discover func() []Operation
}

// ModuleInfo describes a module exposed by a Registry for introspection
// (such as help() and require.available()). It never contains host OS paths.
type ModuleInfo struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"` // "native" or "package"
	Description string `json:"description,omitempty"`
	// Help is opt-in documentation for a virtual package's entry point.
	// Only help from RegisterSourceWithHelp carries a verified entry identity.
	// Other listings provide static help by name and ID only.
	// It is never included in a serialized module listing.
	Help *PackageHelp `json:"-"`
}

// Published records are immutable. Replacing a file always allocates a new
// record, even if it has identical bytes and documentation.
type registeredSource struct {
	data []byte
	help *PackageHelp
}

// PackageHelp describes a callable JavaScript export and its own members.
// The summary is searchable. Longer notes are only shown on explicit lookup.
type PackageHelp struct {
	Summary string
	Detail  string
	Members map[string]string

	// Preserve the catalog's partial signal unless an overlay replaces the description.
	clippedDescription string
	fullDescription    string
	summaryAtClip      string

	// A snapshot should never label a different, nested or replaced export.
	entryID      string
	registration *registeredSource
}

// HelpEntryID returns the canonical virtual entry, or "" for static-only
// documentation supplied by an AvailableLister without a verified source.
func HelpEntryID(h *PackageHelp) string { return h.entryID }

// MatchesEntry checks the exact in-memory entry selected for this snapshot.
func (h *PackageHelp) MatchesEntry(entry *ResolvedModule) bool {
	return h.registration != nil && h.registration == entry.registration && h.entryID == entry.ID && entry.Origin == ""
}

// SameHelpEntry compares registrations, not the per-name copies of their docs.
func SameHelpEntry(a, b *PackageHelp) bool {
	return a != nil && b != nil && a.registration != nil && a.registration == b.registration && a.entryID == b.entryID
}

func (h *PackageHelp) clone() *PackageHelp {
	if h == nil {
		return nil
	}
	return &PackageHelp{Summary: h.Summary, Detail: h.Detail, Members: maps.Clone(h.Members)}
}

// SnapshotListing detaches a host-owned listing, retaining any verified
// entry identity. Registration, in contrast, copies only public help fields.
func SnapshotListing(in []ModuleInfo) []ModuleInfo {
	// Only packages with a top-level name can be advertised. Native
	// registrations may have exact names containing slashes (e.g. mcp/x).
	out := slices.DeleteFunc(slices.Clone(in), func(info ModuleInfo) bool {
		return info.Kind == "package" && !isValidPackageName(info.Name)
	})
	for i := range out {
		if h := out[i].Help; h != nil {
			copied := *h
			copied.Members = maps.Clone(h.Members)
			out[i].Help = &copied
			if out[i].Kind == "package" {
				out[i].setPackageDescription()
			}
		}
	}
	return out
}

func (info *ModuleInfo) setPackageDescription() {
	// An overlay can narrow Summary to the visible prefix without changing
	// Description. Never recover text from an earlier version of either field.
	h := info.Help
	if h.clippedDescription != info.Description || h.summaryAtClip != h.Summary {
		h.clippedDescription, h.fullDescription, h.summaryAtClip = "", "", ""
	}
	if info.Description == "" {
		info.Description = info.Help.Summary
	}
	if len(info.Description) > MaxSummaryBytes {
		n := MaxSummaryBytes - len("…")
		for n > 0 && !utf8.RuneStart(info.Description[n]) {
			n--
		}
		h.fullDescription, h.summaryAtClip = info.Description, h.Summary
		info.Description = info.Description[:n] + "…"
		h.clippedDescription = info.Description
	}
}

// DescriptionClipped reports whether search sees only a summary prefix.
func DescriptionClipped(info ModuleInfo) bool {
	return info.Help != nil && info.Description != "" && info.Description == info.Help.clippedDescription
}

// FullDescription recovers the public text before listing truncation so that
// redaction sees a complete value. An overlay's replacement takes precedence.
func FullDescription(info ModuleInfo) string {
	if DescriptionClipped(info) {
		return info.Help.fullDescription
	}
	return info.Description
}

// Registry defines the controlled CommonJS module boundary consumed by the engine.
// An overlay that only adds native modules may implement UnwrapModuleSources()
// Registry to delegate virtual file resolution, including registration identity,
// to its base. Overlays that change source bytes or origins must not unwrap.
//
// CatalogNativeSource(owner Registry, name string) Registry optionally delegates
// read-only inspection of a native registration. Return nil unless owner is the
// exact receiver and LookupNative forwards that name unchanged to the returned
// registry. Source delegation alone never opts into native delegation.
type Registry interface {
	LookupNative(name string) (*NativeModule, bool)
	LoadSource(virtualPath string) ([]byte, error)
	ListNative() []string
}

// AvailableLister is an optional Registry extension that reports all loadable
// native modules and virtual packages (without leaking host filesystem paths).
// It may publish both kinds for the same name. The engine resolves the
// candidates against LookupNative without reading package sources on the VM.
type AvailableLister interface {
	ListAvailable() []ModuleInfo
}

// PackageLister is an optional SourceLoader extension that advertises virtual
// package names loadable via require("<pkg>") without exposing host OS paths.
type PackageLister interface {
	ListPackages() []string
}

// StaticRegistry is a concurrency-safe in-memory Registry implementation.
// It never touches the host OS filesystem unless a caller explicitly supplies a SourceLoader.
// Importantly, LoadSource never holds StaticRegistry's mutex while invoking an external SourceLoader,
// so a blocking loader in one session cannot stall another session.
type StaticRegistry struct {
	mu              sync.RWMutex
	initHostContext func(context.Context)
	native          map[string]NativeModule
	sources         map[string]*registeredSource
	loader          SourceLoader
}

// NewStaticRegistry creates an empty StaticRegistry with an optional virtual SourceLoader.
func NewStaticRegistry(loader SourceLoader) *StaticRegistry {
	return &StaticRegistry{
		native:  make(map[string]NativeModule),
		sources: make(map[string]*registeredSource),
		loader:  loader,
	}
}

// SetHostContextInitializer installs an optional Go-side initializer for
// the registry's shared host state. It is never exposed as a JS export.
func (r *StaticRegistry) SetHostContextInitializer(init func(context.Context)) {
	r.mu.Lock()
	r.initHostContext = init
	r.mu.Unlock()
}

// HostContextInitializer snapshots the initializer when binding a VM.
func (r *StaticRegistry) HostContextInitializer() func(context.Context) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.initHostContext
}

// RegisterNative registers or replaces a host-provided native module by name.
func (r *StaticRegistry) RegisterNative(name string, exports map[string]any) error {
	return r.RegisterNativeWithDescription(name, "", exports)
}

// RegisterNativeWithDescription registers or replaces a host-provided native module
// along with a concise one-line description surfaced by help().
func (r *StaticRegistry) RegisterNativeWithDescription(name, description string, exports map[string]any) error {
	return r.RegisterModule(NativeModule{Name: name, Description: description, Exports: exports})
}

// RegisterModule atomically replaces the exports and discovery metadata together.
func (r *StaticRegistry) RegisterModule(m NativeModule) error {
	m.Name = strings.TrimSpace(m.Name)
	if !isValidRegisteredName(m.Name) {
		return fmt.Errorf("%w: %q", ErrInvalidModuleName, m.Name)
	}
	m.Description = strings.TrimSpace(m.Description)
	if m.Exports == nil {
		m.Exports = map[string]any{}
	} else {
		m.Exports = maps.Clone(m.Exports)
	}
	r.mu.Lock()
	r.native[m.Name] = m
	r.mu.Unlock()
	return nil
}

// RegisterSource registers an in-memory virtual source file at virtualPath (e.g. "/node_modules/mod-a/index.js").
func (r *StaticRegistry) RegisterSource(virtualPath string, source []byte) error {
	return r.RegisterSourceWithHelp(virtualPath, source, nil)
}

// RegisterSourceWithHelp replaces source and documentation atomically. Only
// help on the file selected as a package entry point is advertised.
func (r *StaticRegistry) RegisterSourceWithHelp(virtualPath string, source []byte, help *PackageHelp) error {
	cleaned, err := cleanRegisteredVirtualPath(virtualPath)
	if err != nil {
		return err
	}
	copied := make([]byte, len(source))
	copy(copied, source)

	r.mu.Lock()
	r.sources[cleaned] = &registeredSource{data: copied, help: help.clone()}
	r.mu.Unlock()
	return nil
}

// RegisterPackage registers a virtual CommonJS package under /node_modules/<pkgName>/
// with relative file paths (such as "package.json", "index.js", "lib/helper.js").
func (r *StaticRegistry) RegisterPackage(pkgName string, files map[string]string) error {
	pkgName = strings.TrimSpace(pkgName)
	if !isValidPackageName(pkgName) {
		return fmt.Errorf("%w: %q", ErrInvalidModuleName, pkgName)
	}
	pkgRoot := "/node_modules/" + pkgName

	prepared := make(map[string][]byte, len(files))
	for rel, content := range files {
		if strings.ContainsRune(rel, '\x00') || strings.Contains(rel, `\`) || hasDrivePrefix(rel) || strings.HasPrefix(rel, "/") {
			return fmt.Errorf("%w: invalid package file path %q", ErrInvalidSpecifier, rel)
		}
		joined, err := joinWithinRoot(pkgRoot, pkgRoot, rel)
		if err != nil || joined == pkgRoot {
			return fmt.Errorf("%w: package file %q escapes package %q", ErrInvalidSpecifier, rel, pkgName)
		}
		prepared[joined] = []byte(content)
	}

	r.mu.Lock()
	for p, b := range prepared {
		r.sources[p] = &registeredSource{data: b}
	}
	r.mu.Unlock()
	return nil
}

// LookupNative returns a shallow copy of the registered native module's exports.
func (r *StaticRegistry) LookupNative(name string) (*NativeModule, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	m, ok := r.native[name]
	r.mu.RUnlock()
	if !ok {
		return nil, false
	}
	m.Exports = maps.Clone(m.Exports)
	return &m, true
}

// LoadSource loads virtual CommonJS source bytes from registered in-memory sources
// or, on miss, via the configured SourceLoader WITHOUT holding StaticRegistry's lock.
func (r *StaticRegistry) LoadSource(virtualPath string) ([]byte, error) {
	src, _, err := r.loadSourceWithOrigin(virtualPath, nil)
	return src, err
}

// loadSourceWithOrigin only forwards reload support for an actual loader hit.
// An in-memory source shadowing a local file is still an in-memory source.
// Capture the immutable registration with the bytes under the same lock.
func (r *StaticRegistry) loadSourceWithOrigin(virtualPath string, resolved *ResolvedModule) ([]byte, string, error) {
	if r == nil {
		return nil, "", ErrModuleNotFound
	}
	cleaned, err := cleanRegisteredVirtualPath(virtualPath)
	if err != nil {
		return nil, "", err
	}

	r.mu.RLock()
	if src, ok := r.sources[cleaned]; ok {
		if resolved != nil {
			resolved.registration = src
		}
		copied := slices.Clone(src.data)
		r.mu.RUnlock()
		return copied, "", nil
	}
	loader := r.loader
	r.mu.RUnlock()

	if loader == nil {
		return nil, "", ErrModuleNotFound
	}
	if withOrigin, ok := loader.(OriginLoader); ok {
		return withOrigin.LoadSourceWithOrigin(cleaned)
	}
	src, err := loader.Load(cleaned)
	return src, "", err
}

// ListNative returns the sorted names of all registered native modules.
func (r *StaticRegistry) ListNative() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	names := make([]string, 0, len(r.native))
	for name := range r.native {
		names = append(names, name)
	}
	r.mu.RUnlock()
	slices.Sort(names)
	return names
}

// ListSourcePackages reports only names advertised by the configured loader,
// keeping local module discovery separate from in-memory preset packages.
func (r *StaticRegistry) ListSourcePackages() []string {
	if r == nil {
		return nil
	}
	pl, ok := r.loader.(PackageLister)
	if !ok {
		return nil
	}
	var names []string
	for _, raw := range pl.ListPackages() {
		if name := strings.TrimSpace(raw); isValidPackageName(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// CanResolvePackage checks a top-level require without initializing the module.
// Resolution can call the source loader, including for package.json metadata.
func (r *StaticRegistry) CanResolvePackage(name string) bool {
	return r.resolvePackage(name) != nil
}

func (r *StaticRegistry) resolvePackage(name string) *ResolvedModule {
	if r == nil || !isValidPackageName(name) || name != strings.TrimSpace(name) {
		return nil
	}
	entry, err := Resolve(r, "", "", name)
	if err != nil {
		return nil
	}
	return entry
}

// ListAvailable returns the sorted list of all loadable native modules and virtual
// packages registered in this registry (never exposing host OS filesystem paths).
// Note: PackageLister implementations should be non-blocking and in-memory.
func (r *StaticRegistry) ListAvailable() []ModuleInfo {
	if r == nil {
		return nil
	}
	seen := make(map[string]ModuleInfo)
	var candidatePkgs []string

	r.mu.RLock()
	for name := range r.native {
		seen[name] = ModuleInfo{
			Name:        name,
			Kind:        "native",
			Description: r.native[name].Description,
		}
	}
	pkgSet := make(map[string]struct{})
	for vp := range r.sources {
		if pkg, ok := virtualPackageNameFromPath(vp); ok {
			if _, exists := seen[pkg]; !exists {
				pkgSet[pkg] = struct{}{}
			}
		}
	}
	for pkg := range pkgSet {
		candidatePkgs = append(candidatePkgs, pkg)
	}
	r.mu.RUnlock()

	// Verify each in-memory candidate package actually resolves via CommonJS rules
	// (avoiding advertising .txt-only, ESM-only, or broken-exports packages).
	for _, pkg := range candidatePkgs {
		if entry := r.resolvePackage(pkg); entry != nil {
			info := ModuleInfo{Name: pkg, Kind: "package"}
			if source := entry.registration; source != nil && source.help != nil {
				info.Help = source.help.clone()
				info.Help.entryID, info.Help.registration = entry.ID, source
				info.setPackageDescription()
			}
			seen[pkg] = info
		}
	}

	for _, pkg := range r.ListSourcePackages() {
		if _, exists := seen[pkg]; !exists {
			seen[pkg] = ModuleInfo{Name: pkg, Kind: "package"}
		}
	}

	out := make([]ModuleInfo, 0, len(seen))
	for _, info := range seen {
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b ModuleInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func virtualPackageNameFromPath(vp string) (string, bool) {
	const prefix = "/node_modules/"
	if !strings.HasPrefix(vp, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(vp, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) == 1 {
		// Support single-file virtual modules like /node_modules/foo.js or /node_modules/foo.json.
		file := parts[0]
		for _, ext := range []string{".js", ".cjs", ".json"} {
			if strings.HasSuffix(file, ext) {
				pkg := strings.TrimSuffix(file, ext)
				return pkg, isValidPackageName(pkg)
			}
		}
		return "", false
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) == 2 {
			file := parts[1]
			for _, ext := range []string{".js", ".cjs", ".json"} {
				if strings.HasSuffix(file, ext) {
					pkg := parts[0] + "/" + strings.TrimSuffix(file, ext)
					return pkg, isValidPackageName(pkg)
				}
			}
			return "", false
		}
		pkg := parts[0] + "/" + parts[1]
		return pkg, isValidPackageName(pkg)
	}
	return parts[0], isValidPackageName(parts[0])
}

// ResolveVirtualPath resolves a CommonJS path in pure POSIX virtual space rooted at "/".
// It normalizes backslashes and clamps ".." segments at "/" so paths cannot escape the virtual root.
func ResolveVirtualPath(base, target string) string {
	target = strings.ReplaceAll(target, `\`, `/`)
	base = strings.ReplaceAll(base, `\`, `/`)
	if path.IsAbs(target) {
		return path.Clean(target)
	}
	if base == "" || base == "." {
		return path.Clean("/" + target)
	}
	return path.Clean("/" + path.Join(base, target))
}

func isValidRegisteredName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "/") ||
		strings.Contains(name, `\`) || strings.Contains(name, `:`) ||
		strings.ContainsRune(name, '\x00') || hasDrivePrefix(name) {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func isValidPackageName(name string) bool {
	if !isValidRegisteredName(name) {
		return false
	}
	parts := strings.Split(name, "/")
	if strings.HasPrefix(name, "@") {
		return len(parts) == 2 && len(parts[0]) > 1 && len(parts[1]) > 0
	}
	return len(parts) == 1
}

func cleanRegisteredVirtualPath(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, '\x00') || strings.Contains(p, `\`) || hasDrivePrefix(p) || strings.HasPrefix(p, "//") {
		return "", fmt.Errorf("%w: %q", ErrInvalidSpecifier, p)
	}
	// Reject any ".." segment escaping "/"
	rel := strings.TrimPrefix(p, "/")
	joined, err := joinWithinRoot("/", "/", rel)
	if err != nil || joined == "/" {
		return "", fmt.Errorf("%w: %q", ErrInvalidSpecifier, p)
	}
	return joined, nil
}

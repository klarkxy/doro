package modules

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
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

	// ErrModuleAccessDenied identifies refused reads without disclosing the
	// loader's diagnostic. Keep the existing ErrInvalidSpecifier category.
	ErrModuleAccessDenied = fmt.Errorf("%w: module access denied", ErrInvalidSpecifier)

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

// BuiltinSourceLookup is an optional Registry extension that serves trusted
// host-registered JavaScript source modules for canonical Node.js built-ins
// (e.g. "fs", "fs/promises", "path", "stream/promises", "child_process").
// Built-in sources live in a dedicated namespace isolated from /node_modules/
// so untrusted npm packages can never hijack "node:<name>" imports.
type BuiltinSourceLookup interface {
	LookupBuiltinSource(bareName string) (source []byte, ok bool)
}

const maxRegistryUnwrapDepth = 4096

// walkRegistryOverlays walks reg and any delegated overlays safely without
// panicking on non-comparable value types (e.g. structs containing slices) and
// bounding multi-node or NaN-containing cycles. visit returns true to stop.
func walkRegistryOverlays(reg Registry, includeHelpOverlay bool, visit func(Registry) bool) {
	var seen map[any]struct{}
	for cur, steps := reg, 0; cur != nil && steps < maxRegistryUnwrapDepth; steps++ {
		if visit(cur) {
			return
		}
		if reflect.ValueOf(cur).Comparable() && cur == cur {
			if seen == nil {
				seen = make(map[any]struct{})
			}
			if _, dup := seen[cur]; dup {
				return
			}
			seen[cur] = struct{}{}
		}
		var next Registry
		if overlay, ok := cur.(interface{ UnwrapModuleSources() Registry }); ok {
			next = overlay.UnwrapModuleSources()
		} else if includeHelpOverlay {
			if helpOverlay, ok := cur.(interface{ UnwrapInMemoryHelp() Registry }); ok {
				next = helpOverlay.UnwrapInMemoryHelp()
			} else {
				return
			}
		} else {
			return
		}
		cur = next
	}
}

// LookupBuiltinSource searches reg (and any unwrapped source registries) for a
// host-registered JavaScript built-in source matching bareName (without "node:").
func LookupBuiltinSource(reg Registry, bareName string) ([]byte, bool) {
	bareName = strings.TrimPrefix(strings.TrimSpace(bareName), "node:")
	if reg == nil || bareName == "" {
		return nil, false
	}
	var out []byte
	var found bool
	walkRegistryOverlays(reg, false, func(cur Registry) bool {
		if l, ok := cur.(BuiltinSourceLookup); ok {
			if src, ok := l.LookupBuiltinSource(bareName); ok {
				out, found = src, true
				return true
			}
		}
		return false
	})
	return out, found
}

// LookupInMemorySourceHelp resolves spec strictly against in-memory registered
// package sources and built-in sources on reg (unwrapping overlays, never
// touching external disk SourceLoaders or private native modules). It returns
// any verified PackageHelp attached via RegisterSourceWithHelp alongside the
// resolved entry ID.
func LookupInMemorySourceHelp(reg Registry, spec string) (*PackageHelp, string, bool) {
	bare := strings.TrimPrefix(strings.TrimSpace(spec), "node:")
	if reg == nil || bare == "" || !isValidRegisteredName(bare) {
		return nil, "", false
	}
	var sr *StaticRegistry
	walkRegistryOverlays(reg, true, func(cur Registry) bool {
		if s, ok := cur.(*StaticRegistry); ok {
			sr = s
			return true
		}
		return false
	})
	if sr == nil {
		return nil, "", false
	}

	sr.mu.RLock()
	sourcesCopy := make(map[string]*registeredSource, len(sr.sources))
	for k, v := range sr.sources {
		sourcesCopy[k] = v
	}
	builtinsCopy := make(map[string][]byte, len(sr.builtinSources))
	for k, v := range sr.builtinSources {
		builtinsCopy[k] = v
	}
	sr.mu.RUnlock()

	// Resolve against an in-memory-only StaticRegistry (no external loader, no
	// native modules, and no builtinSources short-circuit first so package.json
	// exports pointing at RegisterSourceWithHelp entries are discovered).
	memPkgView := &StaticRegistry{sources: sourcesCopy}
	if entry, err := resolveRequireCJS(memPkgView, "", "", bare); err == nil && entry != nil {
		var h *PackageHelp
		if entry.registration != nil && entry.registration.help != nil {
			h = entry.registration.help.clone()
		}
		return h, entry.ID, true
	}

	// Check host-registered built-in source (e.g. node:fs/promises under
	// --compat-legacy-fs where /node_modules/fs/package.json is absent).
	if _, isBuiltin := builtinsCopy[bare]; isBuiltin {
		directVP := "/node_modules/" + bare + ".js"
		if src := sourcesCopy[directVP]; src != nil && src.help != nil {
			return src.help.clone(), directVP, true
		}
		return nil, "node:" + bare, true
	}

	return nil, "", false
}

// SourceLoaderFunc adapts a function to the SourceLoader interface.
type SourceLoaderFunc func(virtualPath string) ([]byte, error)

// Load invokes f(virtualPath).
func (f SourceLoaderFunc) Load(virtualPath string) ([]byte, error) {
	return f(virtualPath)
}

// NativeModule describes a host-registered module with Go-typed exports.
// Values in Exports must be plain Go values or HostFuncs (never JS engine types).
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
	clippedDescription  string
	fullDescription     string
	derivedDescription  string
	summaryAtDerivation string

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
	// An overlay can replace Summary without touching an auto-derived
	// Description, or replace Description directly. Rebuild derived
	// descriptions from the new Summary so a stale clipped prefix is never
	// published, while keeping full text intact for explicit Descriptions.
	h := info.Help
	if h.derivedDescription != "" && info.Description == h.derivedDescription && h.Summary != h.summaryAtDerivation {
		info.Description = h.Summary
		h.clippedDescription, h.fullDescription, h.derivedDescription, h.summaryAtDerivation = "", "", "", ""
	} else if (h.clippedDescription != "" && h.clippedDescription != info.Description) ||
		(h.derivedDescription != "" && h.derivedDescription != info.Description) {
		h.clippedDescription, h.fullDescription, h.derivedDescription, h.summaryAtDerivation = "", "", "", ""
	}
	fromSummary := false
	if info.Description == "" {
		info.Description = h.Summary
		fromSummary = true
	} else if info.Description == h.Summary && h.clippedDescription == "" {
		fromSummary = true
	}
	if len(info.Description) > MaxSummaryBytes {
		n := MaxSummaryBytes - len("…")
		for n > 0 && !utf8.RuneStart(info.Description[n]) {
			n--
		}
		h.fullDescription = info.Description
		info.Description = info.Description[:n] + "…"
		h.clippedDescription = info.Description
	}
	if fromSummary {
		h.derivedDescription, h.summaryAtDerivation = info.Description, h.Summary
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
	builtinSources  map[string][]byte
	versionedDeps   map[string]string
	loader          SourceLoader
	mutVersion      uint64
	availableCache  []ModuleInfo
	// Non-nil only on the private, synchronous discovery view.
	probeManifests map[*registeredSource]*parsedPkgJSON
}

// NewStaticRegistry creates an empty StaticRegistry with an optional virtual SourceLoader.
func NewStaticRegistry(loader SourceLoader) *StaticRegistry {
	return &StaticRegistry{
		native:         make(map[string]NativeModule),
		sources:        make(map[string]*registeredSource),
		builtinSources: make(map[string][]byte),
		loader:         loader,
	}
}

// SetHostContextInitializer installs an optional Go-side initializer for
// the registry's shared host state. It is never exposed as a JS export.
func (r *StaticRegistry) SetHostContextInitializer(init func(context.Context)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.initHostContext = init
	r.mu.Unlock()
}

// HostContextInitializer snapshots the initializer when binding a VM.
func (r *StaticRegistry) HostContextInitializer() func(context.Context) {
	if r == nil {
		return nil
	}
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
	r.mutVersion++
	r.availableCache = nil
	r.mu.Unlock()
	return nil
}

// RegisterBuiltinSource registers a trusted host-provided JavaScript source
// module for a canonical Node.js built-in (e.g. "fs", "fs/promises", "path",
// "stream/promises", "child_process"). Both "node:<name>" and bare "<name>"
// resolve to this single canonical instance without allowing untrusted
// /node_modules/<name> packages to hijack "node:<name>".
func (r *StaticRegistry) RegisterBuiltinSource(name string, source []byte) error {
	if r == nil {
		return fmt.Errorf("%w: nil StaticRegistry", ErrInvalidModuleName)
	}
	bare := strings.TrimPrefix(strings.TrimSpace(name), "node:")
	if !isValidRegisteredName(bare) {
		return fmt.Errorf("%w: %q", ErrInvalidModuleName, name)
	}
	r.mu.Lock()
	if r.builtinSources == nil {
		r.builtinSources = make(map[string][]byte)
	}
	r.builtinSources[bare] = bytes.Clone(source)
	r.mu.Unlock()
	return nil
}

// LookupBuiltinSource returns a copy of the registered JS source for bareName.
func (r *StaticRegistry) LookupBuiltinSource(bareName string) ([]byte, bool) {
	if r == nil {
		return nil, false
	}
	bare := strings.TrimPrefix(strings.TrimSpace(bareName), "node:")
	r.mu.RLock()
	src, ok := r.builtinSources[bare]
	r.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return bytes.Clone(src), true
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
	r.mutVersion++
	r.availableCache = nil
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
	r.mutVersion++
	r.availableCache = nil
	r.mu.Unlock()
	return nil
}

func canonicalDepContextKey(deps map[string]string) string {
	if len(deps) == 0 {
		return ""
	}
	names := make([]string, 0, len(deps))
	for name := range deps {
		names = append(names, name)
	}
	slices.Sort(names)
	var b strings.Builder
	for _, name := range names {
		target := StripCanonicalVirtualURL(deps[name])
		fmt.Fprintf(&b, "%d:%s=%d:%s;", len(name), name, len(target), target)
	}
	return b.String()
}

func depContextDigest(depKey string) string {
	sum := sha256.Sum256([]byte(depKey))
	return hex.EncodeToString(sum[:8])
}

// RegisterVersionedPackage registers a locked multi-version package under its
// canonical virtual root (either inst.Root if provided, or
// /pkg/<registry-id>/<name>@<version>-<sri-prefix>[-ctx-<dep-digest>]) and
// returns that root. Instances with identical (RegistryID, Name, Version,
// Integrity) but distinct inst.Dependencies receive distinct default roots;
// explicitly reusing the same Root for a different dependency context is rejected.
func (r *StaticRegistry) RegisterVersionedPackage(inst PackageInstance, files map[string]string) (string, error) {
	depKey := canonicalDepContextKey(inst.Dependencies)
	pkgRoot := strings.TrimSpace(inst.Root)
	var err error
	if pkgRoot == "" {
		pkgRoot, err = FormatMultiVersionPackageRoot(inst.RegistryID, inst.Name, inst.Version, inst.Integrity)
		if err != nil {
			return "", err
		}
		if depKey != "" {
			pkgRoot += "-ctx-" + depContextDigest(depKey)
		}
	} else {
		pkgRoot, err = cleanRegisteredVirtualPath(pkgRoot)
		if err != nil {
			return "", err
		}
	}

	prepared := make(map[string][]byte, len(files))
	for rel, content := range files {
		if strings.ContainsRune(rel, '\x00') || strings.Contains(rel, `\`) || hasDrivePrefix(rel) || strings.HasPrefix(rel, "/") {
			return "", fmt.Errorf("%w: invalid package file path %q", ErrInvalidSpecifier, rel)
		}
		joined, err := joinWithinRoot(pkgRoot, pkgRoot, rel)
		if err != nil || joined == pkgRoot {
			return "", fmt.Errorf("%w: package file %q escapes package root %q", ErrInvalidSpecifier, rel, pkgRoot)
		}
		prepared[joined] = []byte(content)
	}

	r.mu.Lock()
	if r.versionedDeps == nil {
		r.versionedDeps = make(map[string]string)
	}
	if prevKey, exists := r.versionedDeps[pkgRoot]; exists && prevKey != depKey {
		r.mu.Unlock()
		return "", fmt.Errorf("%w: package root %q is already registered with a different dependency context; supply a distinct Root", ErrInvalidSpecifier, pkgRoot)
	}
	r.versionedDeps[pkgRoot] = depKey
	for p, b := range prepared {
		r.sources[p] = &registeredSource{data: b}
	}
	r.mutVersion++
	r.availableCache = nil
	r.mu.Unlock()
	return pkgRoot, nil
}

// MatchRegisteredSources reports whether every virtual path in want is currently
// registered in memory on r with exact matching bytes (never invoking any
// external SourceLoader) and none of excludedNatives is registered as a native
// module — evaluated atomically under a single read lock.
func (r *StaticRegistry) MatchRegisteredSources(want map[string][]byte, excludedNatives ...string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, name := range excludedNatives {
		if _, shadowed := r.native[name]; shadowed {
			return false
		}
	}
	for vp, expected := range want {
		cleaned, err := cleanRegisteredVirtualPath(vp)
		if err != nil {
			return false
		}
		src := r.sources[cleaned]
		if src == nil || !bytes.Equal(src.data, expected) {
			return false
		}
	}
	return true
}

// LookupNative returns a shallow copy of the registered native module's exports.
func (r *StaticRegistry) LookupNative(name string) (*NativeModule, bool) {
	m, ok := ReadOnlyNative(r, name)
	if ok {
		m.Exports = maps.Clone(m.Exports)
	}
	return m, ok
}

// ReadOnlyNative avoids copying all exports for internal metadata lookups.
// RegisterModule replaces whole maps. Never mutate or expose the returned map.
func ReadOnlyNative(reg Registry, name string) (*NativeModule, bool) {
	r, ok := reg.(*StaticRegistry)
	if !ok {
		return reg.LookupNative(name)
	}
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	m, ok := r.native[name]
	r.mu.RUnlock()
	if !ok {
		return nil, false
	}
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
func (r *StaticRegistry) loadSourceWithOrigin(virtualPath string, resolved *ResolvedModule) ([]byte, string, error) {
	return r.readSource(virtualPath, func(src *registeredSource) ([]byte, error) {
		if resolved != nil {
			resolved.registration = src
		}
		// Listing reads registered manifests directly through scanManifest.
		if r.probeManifests != nil {
			return nil, nil
		}
		return slices.Clone(src.data), nil
	})
}

// Snapshot the immutable registration before calling out. A nil read function
// only checks the existence of a registered entry.
func (r *StaticRegistry) readSource(virtualPath string, read func(*registeredSource) ([]byte, error)) ([]byte, string, error) {
	if r == nil {
		return nil, "", ErrModuleNotFound
	}
	cleaned, err := cleanRegisteredVirtualPath(virtualPath)
	if err != nil {
		return nil, "", err
	}

	r.mu.RLock()
	registered, loader := r.sources[cleaned], r.loader
	r.mu.RUnlock()
	if registered != nil {
		if read == nil {
			return nil, "", nil
		}
		data, err := read(registered)
		return data, "", err
	}

	if loader == nil {
		return nil, "", ErrModuleNotFound
	}
	// A package.json entry still needs the loader's path and file checks,
	// but it is not a request to read and charge manifest bytes.
	if read == nil {
		if probe, ok := loader.(interface{ CheckModuleEntry(string) error }); ok {
			return nil, "", probe.CheckModuleEntry(cleaned)
		}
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

// ListSourcePackages reports names provided solely by the loader. A native
// or in-memory package owns its name in the registry. ListAvailable resolves
// those packages separately, including their export and fallback rules.
func (r *StaticRegistry) ListSourcePackages() []string {
	if r == nil {
		return nil
	}
	return r.listSourcePackages(nil)
}

// A bounded loader supplies one synchronous probe for the entire listing.
// prepare checks memory candidates first and returns the directory filter.
// A scanner that loses its mount can repeat prepare with an offline probe.
type packageScanner interface {
	ListPackagesWithProbe(prepare func(SourceLoader) func(string) bool) []string
}

// When available is non-nil, also collect native and memory packages for
// ListAvailable. Both lists must agree on ownership before any directory I/O.
func (r *StaticRegistry) listSourcePackages(available map[string]ModuleInfo) []string {
	pl, _ := r.loader.(PackageLister)
	if pl == nil && available == nil {
		return nil
	}
	scanner, bounded := pl.(packageScanner)
	var candidates []string
	var view *StaticRegistry
	if bounded || available != nil {
		view = NewStaticRegistry(nil)
		view.probeManifests = make(map[*registeredSource]*parsedPkgJSON)
	}
	r.mu.RLock()
	owned := make(map[string]bool, len(r.native))
	for name, m := range r.native {
		owned[name] = true
		if available != nil {
			available[name] = ModuleInfo{Name: name, Kind: "native", Description: m.Description}
		}
	}
	for vp, src := range r.sources {
		if view != nil {
			// Share immutable registrations so help can match the exact
			// entry later loaded by the live registry.
			view.sources[vp] = src
		}
		if name, ok := virtualPackageNameFromPath(vp); ok {
			if available != nil && !owned[name] {
				candidates = append(candidates, name)
			}
			owned[name] = true
		}
	}
	r.mu.RUnlock()

	verifyMemory := func(reg *StaticRegistry) {
		for _, name := range candidates {
			delete(available, name) // discard an earlier scan's mixed-source result
			if entry := reg.resolvePackage(name); entry != nil {
				info := ModuleInfo{Name: name, Kind: "package"}
				if source := entry.registration; source != nil && source.help != nil {
					info.Help = source.help.clone()
					info.Help.entryID, info.Help.registration = entry.ID, source
					info.setPackageDescription()
				}
				available[name] = info
			}
		}
	}
	include := func(name string) bool { return !owned[name] && isValidPackageName(name) }
	var raw []string
	if bounded {
		// Make budget exhaustion independent of map iteration order.
		slices.Sort(candidates)
		raw = scanner.ListPackagesWithProbe(func(probe SourceLoader) func(string) bool {
			view.loader = probe
			verifyMemory(view)
			return func(name string) bool {
				if !include(name) {
					return false
				}
				// A directory named foo.js can resolve to the registered
				// file for foo. Only advertise actual loader entries here.
				entry := view.resolvePackage(name)
				return entry != nil && entry.registration == nil
			}
		})
	} else {
		if available != nil && len(candidates) > 0 {
			view.loader = r.loader
			verifyMemory(view)
		}
		if filtered, ok := pl.(interface {
			ListPackagesMatching(func(string) bool) []string
		}); ok {
			raw = filtered.ListPackagesMatching(include)
		} else if pl != nil {
			raw = pl.ListPackages()
		}
	}
	var names []string
	for _, candidate := range raw {
		if name := strings.TrimSpace(candidate); include(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

type manifestBudget interface {
	ChargeManifest(int) bool
}

// An exact check can use a budgeted loader without the listing snapshot.
// Keep its budget local to the check so explicit loads still see full sources.
type specifierProbe struct {
	*StaticRegistry
	budget manifestBudget
}

// Resolve uses LoadSource for package metadata and LoadSourceWithOrigin
// for entries. An entry can itself be package.json.
func (p specifierProbe) LoadSource(virtualPath string) ([]byte, error) {
	src, _, err := p.readSource(virtualPath, func(src *registeredSource) ([]byte, error) {
		if !p.budget.ChargeManifest(len(src.data)) {
			return nil, ErrModuleLimitExceeded
		}
		return src.data, nil
	})
	return src, err
}

func (p specifierProbe) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return p.readSource(virtualPath, nil)
}

// CheckBareSpecifier resolves an exact bare name or package subpath without
// initializing the module. Supply a discovery loader to avoid reading scripts.
func (r *StaticRegistry) CheckBareSpecifier(name string) error {
	if !ValidCatalogName(name) {
		return ErrInvalidSpecifier
	}
	if r == nil {
		return ErrModuleNotFound
	}
	var reg Registry = r
	if budget, ok := r.loader.(manifestBudget); ok {
		reg = specifierProbe{r, budget}
	}
	_, err := resolveRequireCJS(reg, "", "", name)
	return err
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
	entry, err := resolveRequireCJS(r, "", "", name)
	if err != nil {
		return nil
	}
	return entry
}

// ListAvailable returns the sorted list of all loadable native modules and virtual
// packages registered in this registry (never exposing host OS filesystem paths).
// Directory scans may omit packages when their discovery budget is exhausted.
func (r *StaticRegistry) ListAvailable() []ModuleInfo {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	canCache := r.loader == nil
	if canCache && r.availableCache != nil {
		cached := r.availableCache
		r.mu.RUnlock()
		return SnapshotListing(cached)
	}
	ver := r.mutVersion
	r.mu.RUnlock()

	seen := make(map[string]ModuleInfo)
	for _, name := range r.listSourcePackages(seen) {
		seen[name] = ModuleInfo{Name: name, Kind: "package"}
	}

	out := make([]ModuleInfo, 0, len(seen))
	for _, info := range seen {
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b ModuleInfo) int {
		return strings.Compare(a.Name, b.Name)
	})

	if canCache {
		r.mu.Lock()
		stored := r.loader == nil && r.mutVersion == ver
		if stored {
			r.availableCache = out
		}
		r.mu.Unlock()
		if stored {
			return SnapshotListing(out)
		}
	}
	return out
}

func virtualPackageNameFromPath(vp string) (string, bool) {
	const prefix = "/node_modules/"
	if !strings.HasPrefix(vp, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(vp, prefix)
	parts := strings.Split(rest, "/")
	scoped := strings.HasPrefix(parts[0], "@")
	if len(parts) == 1 || scoped && len(parts) == 2 {
		switch ext := path.Ext(rest); ext {
		case ".js", ".cjs", ".json":
			pkg := strings.TrimSuffix(rest, ext)
			if checkUnsupportedExt(pkg) != nil {
				pkg = rest
			}
			return pkg, isValidPackageName(pkg)
		}
		return "", false
	}
	if scoped {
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

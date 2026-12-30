package npmpkg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// LockfileVersion is the current doro-lock.json schema version.
const LockfileVersion = 1

// Lockfile is the deterministic, multi-version lockfile (`doro-lock.json` v1).
// Packages are keyed by canonical InstanceID (never flattened by package name),
// allowing conflicting versions of the same package to coexist in one window.
// Zero credentials or auth tokens are ever stored in a Lockfile.
type Lockfile struct {
	Version  int                      `json:"version"`
	Roots    map[string]string        `json:"roots"`    // direct package name -> InstanceID
	Packages map[string]LockedPackage `json:"packages"` // InstanceID -> LockedPackage
}

// LockedPackage identifies one verified package instance in a dependency graph.
type LockedPackage struct {
	InstanceID           string            `json:"instance_id"`
	RegistryID           string            `json:"registry_id"`
	CacheDomain          string            `json:"cache_domain"`
	Name                 string            `json:"name"`
	Version              string            `json:"version"`
	Integrity            string            `json:"integrity"`
	TarballURL           string            `json:"tarball_url,omitempty"`
	VirtualRoot          string            `json:"virtual_root"`
	Dependencies         map[string]string `json:"dependencies,omitempty"`          // dep name -> child InstanceID
	OptionalDependencies map[string]string `json:"optional_dependencies,omitempty"` // dep name -> child InstanceID
	PeerDependencies     map[string]string `json:"peer_dependencies,omitempty"`     // dep name -> child InstanceID
	HasPackageJSON       bool              `json:"has_package_json"`
}

// LockfileSummary provides a compact, human/agent-readable view of a Lockfile.
type LockfileSummary struct {
	Version      int                `json:"version"`
	DirectCount  int                `json:"direct_count"`
	PackageCount int                `json:"package_count"`
	Packages     []LockSummaryEntry `json:"packages"`
}

// LockSummaryEntry summarizes a single locked package instance.
type LockSummaryEntry struct {
	InstanceID string `json:"instance_id"`
	Name       string `json:"name"`
	Version    string `json:"version"`
	RegistryID string `json:"registry_id"`
	Integrity  string `json:"integrity"`
	Direct     bool   `json:"direct"`
}

// CanonicalInstanceID builds a deterministic canonical identifier from
// (registryID, name, version, integrity, depContextHash).
func CanonicalInstanceID(registryID, name, version, integrity, depContext string) string {
	base := fmt.Sprintf("%s:%s@%s#%s", strings.TrimSpace(registryID), name, version, SRIPrefix(integrity))
	if strings.TrimSpace(depContext) != "" {
		sum := sha256.Sum256([]byte(depContext))
		base += ":" + hex.EncodeToString(sum[:4])
	}
	return base
}

// CanonicalVirtualRoot builds the `#430`-compatible virtual package root path:
// `/pkg/<registry-id>/<name>@<version>-<sri-prefix>`.
func CanonicalVirtualRoot(registryID, name, version, integrity string) string {
	reg := sanitizeVirtualSegment(registryID)
	return fmt.Sprintf("/pkg/%s/%s@%s-%s", reg, name, version, SRIPrefix(integrity))
}

func sanitizeVirtualSegment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

// NewLockfile creates an empty v1 Lockfile.
func NewLockfile() *Lockfile {
	return &Lockfile{
		Version:  LockfileVersion,
		Roots:    make(map[string]string),
		Packages: make(map[string]LockedPackage),
	}
}

func cloneLockedPackage(pkg LockedPackage) LockedPackage {
	cp := pkg
	cp.Dependencies = cloneStringMap(pkg.Dependencies)
	cp.OptionalDependencies = cloneStringMap(pkg.OptionalDependencies)
	cp.PeerDependencies = cloneStringMap(pkg.PeerDependencies)
	return cp
}

// Clone returns a deep copy of l.
func (l *Lockfile) Clone() *Lockfile {
	if l == nil {
		return NewLockfile()
	}
	out := &Lockfile{
		Version:  l.Version,
		Roots:    cloneStringMap(l.Roots),
		Packages: make(map[string]LockedPackage, len(l.Packages)),
	}
	if out.Roots == nil {
		out.Roots = make(map[string]string)
	}
	for k, pkg := range l.Packages {
		out.Packages[k] = cloneLockedPackage(pkg)
	}
	return out
}

// Summary produces a deterministic lightweight summary of the lockfile.
func (l *Lockfile) Summary() LockfileSummary {
	if l == nil {
		return LockfileSummary{Version: LockfileVersion}
	}
	directIDs := make(map[string]bool, len(l.Roots))
	for _, id := range l.Roots {
		directIDs[id] = true
	}
	entries := make([]LockSummaryEntry, 0, len(l.Packages))
	for _, p := range l.Packages {
		entries = append(entries, LockSummaryEntry{
			InstanceID: p.InstanceID,
			Name:       p.Name,
			Version:    p.Version,
			RegistryID: p.RegistryID,
			Integrity:  p.Integrity,
			Direct:     directIDs[p.InstanceID],
		})
	}
	slices.SortFunc(entries, func(a, b LockSummaryEntry) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		if a.Version != b.Version {
			return strings.Compare(a.Version, b.Version)
		}
		return strings.Compare(a.InstanceID, b.InstanceID)
	})
	return LockfileSummary{
		Version:      l.Version,
		DirectCount:  len(l.Roots),
		PackageCount: len(entries),
		Packages:     entries,
	}
}

func isValidCanonicalInstanceID(pkg LockedPackage) bool {
	base := CanonicalInstanceID(pkg.RegistryID, pkg.Name, pkg.Version, pkg.Integrity, "")
	if pkg.InstanceID == base {
		return true
	}
	if suffix, ok := strings.CutPrefix(pkg.InstanceID, base+":"); ok && len(suffix) == 8 {
		_, err := hex.DecodeString(suffix)
		return err == nil
	}
	return false
}

// Validate checks schema version, package names, SRI format, canonical instance IDs,
// canonical unique virtual roots, and referential integrity of all edges.
func (l *Lockfile) Validate() error {
	if l == nil {
		return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", "lockfile is nil")
	}
	if l.Version != LockfileVersion {
		return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("unsupported lockfile version %d (want %d)", l.Version, LockfileVersion))
	}
	for rootName, id := range l.Roots {
		if err := ValidatePackageName(rootName); err != nil {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, rootName, "", "", "invalid root package name")
		}
		pkg, ok := l.Packages[id]
		if !ok {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, rootName, "", "", fmt.Sprintf("dangling root reference %q", id))
		}
		if pkg.Name != rootName {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, rootName, pkg.Version, pkg.RegistryID, fmt.Sprintf("root %q references package %q", rootName, pkg.Name))
		}
	}
	seenRoots := make(map[string]string, len(l.Packages))
	for id, pkg := range l.Packages {
		if id == "" || pkg.InstanceID != id {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, "package key/instance_id mismatch")
		}
		if err := ValidatePackageName(pkg.Name); err != nil {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, err.Error())
		}
		if _, err := ParseVersion(pkg.Version); err != nil {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, "invalid locked semver version")
		}
		if _, _, err := ParseSRI(pkg.Integrity); err != nil {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, "invalid locked SRI integrity")
		}
		if pkg.CacheDomain == "" || pkg.RegistryID == "" {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, "missing registry_id or cache_domain")
		}
		if !isValidCanonicalInstanceID(pkg) {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("non-canonical instance_id %q", pkg.InstanceID))
		}
		wantRoot := CanonicalVirtualRoot(pkg.RegistryID, pkg.Name, pkg.Version, pkg.Integrity)
		cleanRoot := strings.TrimRight(pkg.VirtualRoot, "/")
		if !strings.HasPrefix(cleanRoot, "/pkg/") || strings.Contains(cleanRoot, "..") || cleanRoot != wantRoot {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("non-canonical virtual_root %q (want %q)", pkg.VirtualRoot, wantRoot))
		}
		if prevID, dup := seenRoots[cleanRoot]; dup {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("duplicate virtual_root %q shared by %q and %q", cleanRoot, prevID, id))
		}
		seenRoots[cleanRoot] = id
		for depName, childID := range pkg.Dependencies {
			if err := ValidatePackageName(depName); err != nil {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("invalid dependency name %q", depName))
			}
			child, ok := l.Packages[childID]
			if !ok {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("dangling dependency %q -> %q", depName, childID))
			}
			if child.Name != depName {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("dependency %q references package %q", depName, child.Name))
			}
		}
		for depName, childID := range pkg.OptionalDependencies {
			if err := ValidatePackageName(depName); err != nil {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("invalid optional dependency name %q", depName))
			}
			child, ok := l.Packages[childID]
			if !ok {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("dangling optional dependency %q -> %q", depName, childID))
			}
			if child.Name != depName {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("optional dependency %q references package %q", depName, child.Name))
			}
		}
		for depName, childID := range pkg.PeerDependencies {
			if err := ValidatePackageName(depName); err != nil {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("invalid peer dependency name %q", depName))
			}
			child, ok := l.Packages[childID]
			if !ok {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("dangling peer dependency %q -> %q", depName, childID))
			}
			if child.Name != depName {
				return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("peer dependency %q references package %q", depName, child.Name))
			}
		}
	}
	// Reject any overlapping/shadowing virtual roots.
	roots := make([]string, 0, len(seenRoots))
	for r := range seenRoots {
		roots = append(roots, r)
	}
	slices.Sort(roots)
	for i := 0; i < len(roots)-1; i++ {
		if strings.HasPrefix(roots[i+1], roots[i]+"/") {
			return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("overlapping virtual_root %q and %q", roots[i], roots[i+1]))
		}
	}
	return nil
}

// MarshalLockfile serializes a validated Lockfile as deterministic indented JSON.
func MarshalLockfile(l *Lockfile) ([]byte, error) {
	if err := l.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// ParseLockfile decodes and strictly validates a JSON lockfile.
func ParseLockfile(data []byte) (*Lockfile, error) {
	var l Lockfile
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("invalid lockfile JSON: %v", err))
	}
	if l.Roots == nil {
		l.Roots = make(map[string]string)
	}
	if l.Packages == nil {
		l.Packages = make(map[string]LockedPackage)
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	return &l, nil
}

// VirtualFileInfo describes a file or directory inside a mounted VirtualFSView.
type VirtualFileInfo struct {
	Path  string
	IsDir bool
	Size  int64
}

// VirtualFSView exposes a read-only, immutable snapshot of verified npm packages
// ready for `#430`'s unified virtual module resolver and `#437`'s runtime bridge.
// Full `package.json` manifests are preserved verbatim so `#430` resolves
// conditional `exports`/`imports` dynamically per caller and load mode.
type VirtualFSView interface {
	RootInstance(pkgName string) (LockedPackage, bool)
	ResolveDependency(parentInstanceID, depName string) (LockedPackage, bool)
	PackageByID(instanceID string) (LockedPackage, bool)
	PackageByVirtualRoot(virtualRoot string) (LockedPackage, bool)
	ReadFile(virtualPath string) ([]byte, error)
	Stat(virtualPath string) (VirtualFileInfo, error)
	ListPackages() []LockedPackage
}

// MountedGraph implements VirtualFSView over verified cached package directories.
type MountedGraph struct {
	lock          *Lockfile
	filesByRoot   map[string]string            // VirtualRoot -> verified cache FilesDir
	verifiedFiles map[string]map[string]string // VirtualRoot -> rel slash path -> expected hex SHA-256
	pkgByRoot     map[string]LockedPackage     // VirtualRoot -> LockedPackage
	sortedRoots   []string                     // longest-first for unambiguous prefix matching
}

func verifyCachedPackageIdentity(pkg LockedPackage, cp *CachedPackage) error {
	if cp == nil || cp.FilesDir == "" {
		return newPkgErr(CodeCacheMissing, ErrCacheMissing, pkg.Name, pkg.Version, pkg.RegistryID, "missing verified cache directory for mounted package")
	}
	if cp.Meta.Name != pkg.Name ||
		cp.Meta.Version != pkg.Version ||
		cp.Meta.RegistryID != pkg.RegistryID ||
		cp.Meta.CacheDomain != pkg.CacheDomain ||
		cp.Meta.Integrity != pkg.Integrity {
		return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, "lockfile package identity does not match verified cache metadata")
	}
	return nil
}

// NewMountedGraph constructs an immutable VirtualFSView from a validated Lockfile
// and its verified cached package directories (keyed by InstanceID).
func NewMountedGraph(lock *Lockfile, cached map[string]*CachedPackage) (*MountedGraph, error) {
	if err := lock.Validate(); err != nil {
		return nil, err
	}
	mg := &MountedGraph{
		lock:          lock.Clone(),
		filesByRoot:   make(map[string]string, len(lock.Packages)),
		verifiedFiles: make(map[string]map[string]string, len(lock.Packages)),
		pkgByRoot:     make(map[string]LockedPackage, len(lock.Packages)),
		sortedRoots:   make([]string, 0, len(lock.Packages)),
	}
	for id, pkg := range mg.lock.Packages {
		cp, ok := cached[id]
		if !ok {
			return nil, newPkgErr(CodeCacheMissing, ErrCacheMissing, pkg.Name, pkg.Version, pkg.RegistryID, "missing verified cache directory for mounted package")
		}
		if err := verifyCachedPackageIdentity(pkg, cp); err != nil {
			return nil, err
		}
		vroot := strings.TrimRight(pkg.VirtualRoot, "/")
		if _, dup := mg.filesByRoot[vroot]; dup {
			return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("duplicate virtual_root %q", vroot))
		}
		mg.filesByRoot[vroot] = cp.FilesDir
		vmap := make(map[string]string, len(cp.Meta.FileHashes))
		for rel, digest := range cp.Meta.FileHashes {
			vmap[rel] = digest
		}
		mg.verifiedFiles[vroot] = vmap
		mg.pkgByRoot[vroot] = pkg
		mg.sortedRoots = append(mg.sortedRoots, vroot)
	}
	// Longest prefix first so scoped or nested virtual roots never shadow each other.
	slices.SortFunc(mg.sortedRoots, func(a, b string) int {
		if len(a) != len(b) {
			return cmpInt(len(b), len(a))
		}
		return strings.Compare(a, b)
	})
	return mg, nil
}

// Lockfile returns a defensive copy of the mounted lockfile.
func (g *MountedGraph) Lockfile() *Lockfile {
	if g == nil {
		return NewLockfile()
	}
	return g.lock.Clone()
}

func (g *MountedGraph) RootInstance(pkgName string) (LockedPackage, bool) {
	if g == nil || g.lock == nil {
		return LockedPackage{}, false
	}
	id, ok := g.lock.Roots[pkgName]
	if !ok {
		return LockedPackage{}, false
	}
	pkg, ok := g.lock.Packages[id]
	if !ok {
		return LockedPackage{}, false
	}
	return cloneLockedPackage(pkg), true
}

func (g *MountedGraph) ResolveDependency(parentInstanceID, depName string) (LockedPackage, bool) {
	if g == nil || g.lock == nil {
		return LockedPackage{}, false
	}
	parent, ok := g.lock.Packages[parentInstanceID]
	if !ok {
		return LockedPackage{}, false
	}
	if childID, ok := parent.Dependencies[depName]; ok {
		if child, exists := g.lock.Packages[childID]; exists {
			return cloneLockedPackage(child), true
		}
	}
	if childID, ok := parent.OptionalDependencies[depName]; ok {
		if child, exists := g.lock.Packages[childID]; exists {
			return cloneLockedPackage(child), true
		}
	}
	if childID, ok := parent.PeerDependencies[depName]; ok {
		if child, exists := g.lock.Packages[childID]; exists {
			return cloneLockedPackage(child), true
		}
	}
	return LockedPackage{}, false
}

func (g *MountedGraph) PackageByID(instanceID string) (LockedPackage, bool) {
	if g == nil || g.lock == nil {
		return LockedPackage{}, false
	}
	pkg, ok := g.lock.Packages[instanceID]
	if !ok {
		return LockedPackage{}, false
	}
	return cloneLockedPackage(pkg), true
}

func (g *MountedGraph) PackageByVirtualRoot(virtualRoot string) (LockedPackage, bool) {
	if g == nil {
		return LockedPackage{}, false
	}
	pkg, ok := g.pkgByRoot[strings.TrimRight(virtualRoot, "/")]
	if !ok {
		return LockedPackage{}, false
	}
	return cloneLockedPackage(pkg), true
}

func (g *MountedGraph) ListPackages() []LockedPackage {
	if g == nil || g.lock == nil {
		return nil
	}
	out := make([]LockedPackage, 0, len(g.lock.Packages))
	for _, p := range g.lock.Packages {
		out = append(out, cloneLockedPackage(p))
	}
	slices.SortFunc(out, func(a, b LockedPackage) int {
		return strings.Compare(a.InstanceID, b.InstanceID)
	})
	return out
}

func (g *MountedGraph) mapVirtualPath(virtualPath string) (vroot string, filesDir string, diskPath string, relPath string, err error) {
	if g == nil {
		return "", "", "", "", fs.ErrNotExist
	}
	if strings.ContainsRune(virtualPath, '\x00') || strings.ContainsRune(virtualPath, '\\') {
		return "", "", "", "", newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, "", "", "", "invalid virtual path characters")
	}
	// Reject explicit traversal segments before path.Clean.
	for _, seg := range strings.Split(virtualPath, "/") {
		if seg == ".." {
			return "", "", "", "", newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, "", "", "", "virtual path traversal forbidden")
		}
	}
	clean := path.Clean(virtualPath)
	for _, vr := range g.sortedRoots {
		if clean == vr {
			dir := g.filesByRoot[vr]
			return vr, dir, dir, "", nil
		}
		if strings.HasPrefix(clean, vr+"/") {
			rel := strings.TrimPrefix(clean, vr+"/")
			dir := g.filesByRoot[vr]
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if !isPathWithinDir(dir, full) {
				return "", "", "", "", newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, "", "", "", "virtual path escapes cache root")
			}
			return vr, dir, full, rel, nil
		}
	}
	return "", "", "", "", fs.ErrNotExist
}

var errIsDirectory = errors.New("cannot read directory as file")

func (g *MountedGraph) ReadFile(virtualPath string) ([]byte, error) {
	vroot, filesDir, _, rel, err := g.mapVirtualPath(virtualPath)
	if err != nil {
		return nil, err
	}
	if rel == "" {
		return nil, errIsDirectory
	}
	root, err := os.OpenRoot(filesDir)
	if err != nil {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("open mounted cache root: %v", err))
	}
	defer root.Close()

	wantHash, recorded := g.verifiedFiles[vroot][rel]
	if !recorded {
		if lfi, statErr := root.Lstat(rel); statErr == nil {
			if lfi.IsDir() && lfi.Mode()&(os.ModeSymlink|fs.ModeIrregular) == 0 {
				return nil, errIsDirectory
			}
			return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("unverified file %q present in mounted package", rel))
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, "", "", "", fmt.Sprintf("unsafe cached path %q: %v", rel, statErr))
		}
		return nil, fs.ErrNotExist
	}
	lfi, err := root.Lstat(rel)
	if err != nil {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("verified cached file %q unavailable: %v", rel, err))
	}
	if !lfi.Mode().IsRegular() {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("verified cached file %q is no longer regular", rel))
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("read verified mounted path %q: %v", rel, err))
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != wantHash {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("mounted file %q failed SHA-256 verification (modified after mount)", rel))
	}
	return data, nil
}

func (g *MountedGraph) Stat(virtualPath string) (VirtualFileInfo, error) {
	vroot, filesDir, _, rel, err := g.mapVirtualPath(virtualPath)
	if err != nil {
		return VirtualFileInfo{}, err
	}
	if rel == "" {
		lfi, err := os.Lstat(filesDir)
		if err != nil {
			return VirtualFileInfo{}, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("mounted cache root missing: %v", err))
		}
		if lfi.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 || !lfi.IsDir() {
			return VirtualFileInfo{}, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, "", "", "", "symlink/irregular root directory forbidden in mounted package")
		}
		return VirtualFileInfo{
			Path:  path.Clean(virtualPath),
			IsDir: true,
			Size:  lfi.Size(),
		}, nil
	}
	root, err := os.OpenRoot(filesDir)
	if err != nil {
		return VirtualFileInfo{}, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("open mounted cache root: %v", err))
	}
	defer root.Close()

	_, recorded := g.verifiedFiles[vroot][rel]
	lfi, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if recorded {
				return VirtualFileInfo{}, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("verified cached file %q missing after mount", rel))
			}
			return VirtualFileInfo{}, err
		}
		return VirtualFileInfo{}, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, "", "", "", fmt.Sprintf("unsafe cached path %q: %v", rel, err))
	}
	if lfi.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		return VirtualFileInfo{}, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, "", "", "", "symlink/irregular file forbidden in mounted package")
	}
	if lfi.Mode().IsRegular() {
		if !recorded {
			return VirtualFileInfo{}, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("unverified file %q present in mounted package", rel))
		}
	} else if recorded {
		return VirtualFileInfo{}, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("verified cached file %q changed file type after mount", rel))
	}
	return VirtualFileInfo{
		Path:  path.Clean(virtualPath),
		IsDir: lfi.IsDir(),
		Size:  lfi.Size(),
	}, nil
}

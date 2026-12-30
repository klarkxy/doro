package npmpkg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// PackageSpec identifies a direct package installation request (e.g. `ms@^2.1.0`,
// `@scope/pkg@1.2.3`, or `zod` defaulting to `latest`).
type PackageSpec struct {
	Name  string
	Range string // semver range or dist-tag (empty defaults to "latest")
}

// ParsePackageSpec parses strings like "ms@^2.1.0", "@scope/pkg@1.0.0", or "zod".
func ParsePackageSpec(raw string) (PackageSpec, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return PackageSpec{}, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", "empty package spec")
	}
	var name, rangeExpr string
	if strings.HasPrefix(s, "@") {
		slash := strings.IndexByte(s, '/')
		if slash < 2 {
			return PackageSpec{}, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, s, "", "", "invalid scoped package spec")
		}
		rest := s[slash+1:]
		if at := strings.IndexByte(rest, '@'); at >= 0 {
			name = s[:slash+1+at]
			rangeExpr = strings.TrimSpace(rest[at+1:])
		} else {
			name = s
		}
	} else {
		if at := strings.IndexByte(s, '@'); at >= 0 {
			name = s[:at]
			rangeExpr = strings.TrimSpace(s[at+1:])
		} else {
			name = s
		}
	}
	if err := ValidatePackageName(name); err != nil {
		return PackageSpec{}, err
	}
	return PackageSpec{Name: name, Range: rangeExpr}, nil
}

// InstallApprovalRequest describes a package acquisition or offline mount for
// per-window approval enforcement (#40, #41).
type InstallApprovalRequest struct {
	Phase      string // "install" | "replay"
	Package    string
	Version    string
	RegistryID string
	Integrity  string
	Direct     bool
	CacheHit   bool
}

// ApprovalFunc authorizes an individual package acquisition or offline mount.
// Returning a non-nil error aborts installation/mount with ErrApprovalDenied.
type ApprovalFunc func(ctx context.Context, req InstallApprovalRequest) error

// Installer coordinates controlled semver resolution, multi-version dependency
// locking, SRI-verified singleflight caching, and strict offline replay.
type Installer struct {
	Registry      *RegistryClient
	Cache         *Cache
	PackagePolicy func(pkgName string) error
	Approve       ApprovalFunc
	PrePublish    func(ctx context.Context, pkg, ver, regID string) error
	MaxPackages   int
	MaxDepth      int
}

// InstallOptions tunes a single Install invocation.
type InstallOptions struct {
	IncludeOptional bool
}

// InstallStats reports download vs cache-hit counts for observability & testing.
type InstallStats struct {
	ResolvedPackages int
	CacheHits        int
	Downloads        int
}

// InstallResult holds the newly resolved Lockfile, immutable MountedGraph, and stats.
type InstallResult struct {
	Lockfile *Lockfile
	Graph    *MountedGraph
	Stats    InstallStats
}

func (in *Installer) maxPackages() int {
	if in.MaxPackages > 0 {
		return in.MaxPackages
	}
	return 512
}

func (in *Installer) maxDepth() int {
	if in.MaxDepth > 0 {
		return in.MaxDepth
	}
	return 32
}

func (in *Installer) verifyRouterOrigin(pkg LockedPackage) error {
	if in == nil || in.Registry == nil || in.Registry.Router == nil {
		return nil
	}
	reg, err := in.Registry.Router.Route(pkg.Name)
	if err != nil {
		return err
	}
	if reg.ID != pkg.RegistryID || CacheDomainKey(reg) != pkg.CacheDomain {
		return newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkg.Name, pkg.Version, pkg.RegistryID, "locked package origin/cache domain does not match active registry router")
	}
	return nil
}

// Install resolves specs (and all transitive dependencies) into a deterministic
// multi-version Lockfile and immutable MountedGraph. Existing locked roots in
// existingLock are preserved when not explicitly replaced by specs.
func (in *Installer) Install(ctx context.Context, existingLock *Lockfile, specs []PackageSpec, opts InstallOptions) (*InstallResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, newPkgErr(CodeCanceled, err, "", "", "", "install canceled")
	}
	if in.Registry == nil || in.Cache == nil {
		return nil, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", "installer requires Registry and Cache")
	}
	if len(specs) == 0 && existingLock == nil {
		return nil, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", "no packages specified")
	}

	replacedRoots := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if err := ValidatePackageName(spec.Name); err != nil {
			return nil, err
		}
		replacedRoots[spec.Name] = true
	}

	lock := NewLockfile()
	var reuseCandidates *Lockfile
	if existingLock != nil {
		if err := existingLock.Validate(); err != nil {
			return nil, err
		}
		reuseCandidates = existingLock.Clone()
		// Retain only roots NOT replaced by the explicit install specs (and their
		// reachable subgraph) so obsolete/replaced roots never block upgrades via
		// stale cache misses or MaxPackages budget.
		for rootName, rootID := range existingLock.Roots {
			if replacedRoots[rootName] {
				continue
			}
			lock.Roots[rootName] = rootID
		}
		var copySubgraph func(id string)
		copySubgraph = func(id string) {
			if _, already := lock.Packages[id]; already {
				return
			}
			pkg, ok := existingLock.Packages[id]
			if !ok {
				return
			}
			lock.Packages[id] = cloneLockedPackage(pkg)
			for _, cid := range pkg.Dependencies {
				copySubgraph(cid)
			}
			for _, cid := range pkg.OptionalDependencies {
				copySubgraph(cid)
			}
			for _, cid := range pkg.PeerDependencies {
				copySubgraph(cid)
			}
		}
		for _, rootID := range lock.Roots {
			copySubgraph(rootID)
		}
	}

	st := &resolveState{
		in:                 in,
		opts:               opts,
		lock:               lock,
		reuseCandidates:    reuseCandidates,
		cached:             make(map[string]*CachedPackage),
		packuments:         make(map[string]packumentEntry),
		visiting:           make(map[string]bool),
		approvedDirect:     make(map[string]bool),
		approvedTransitive: make(map[string]bool),
		prePublished:       make(map[string]bool),
		maxPackages:        in.maxPackages(),
		maxDepth:           in.maxDepth(),
	}

	// Ensure any retained existing locked packages pass cache, identity, and router checks.
	retainedIDs := make([]string, 0, len(st.lock.Packages))
	for id := range st.lock.Packages {
		retainedIDs = append(retainedIDs, id)
	}
	slices.Sort(retainedIDs)
	for _, id := range retainedIDs {
		pkg := st.lock.Packages[id]
		if err := in.verifyRouterOrigin(pkg); err != nil {
			return nil, err
		}
		cp, err := in.Cache.LookupVerified(pkg.CacheDomain, pkg.Integrity)
		if err != nil {
			return nil, err
		}
		if err := verifyCachedPackageIdentity(pkg, cp); err != nil {
			return nil, err
		}
		st.cached[id] = cp
	}

	for _, spec := range specs {
		id, err := st.resolvePackage(ctx, spec.Name, spec.Range, true, 0)
		if err != nil {
			return nil, err
		}
		st.lock.Roots[spec.Name] = id
	}

	// Prune unreachable packages if a root was upgraded or replaced.
	pruneUnreachable(st.lock, st.cached)

	// Re-verify window policy, approval, and prePublish for any preserved existing
	// locked packages that remain reachable so passing a foreign lockfile can never
	// bypass the current window's policy or authorization.
	directIDs := make(map[string]bool, len(st.lock.Roots))
	for _, id := range st.lock.Roots {
		directIDs[id] = true
	}
	survivingIDs := make([]string, 0, len(st.lock.Packages))
	for id := range st.lock.Packages {
		survivingIDs = append(survivingIDs, id)
	}
	slices.Sort(survivingIDs)
	for _, id := range survivingIDs {
		pkg := st.lock.Packages[id]
		if in.PackagePolicy != nil {
			if err := in.PackagePolicy(pkg.Name); err != nil {
				return nil, err
			}
		}
		if err := st.authorizeInstance(ctx, pkg, directIDs[id], true); err != nil {
			return nil, err
		}
	}
	for _, rootID := range st.lock.Roots {
		if err := st.verifySubgraphDepth(rootID, 0, make(map[string]bool)); err != nil {
			return nil, err
		}
	}

	graph, err := NewMountedGraph(st.lock, st.cached)
	if err != nil {
		return nil, err
	}
	st.stats.ResolvedPackages = len(st.lock.Packages)
	return &InstallResult{
		Lockfile: st.lock,
		Graph:    graph,
		Stats:    st.stats,
	}, nil
}

// ReplayOffline verifies and mounts an existing Lockfile with ZERO network access.
// Every locked package must satisfy window policy, router origin (if configured),
// cache SHA-256 & identity verification, per-window approval, and PrePublish.
func (in *Installer) ReplayOffline(ctx context.Context, lock *Lockfile) (*MountedGraph, error) {
	if err := ctx.Err(); err != nil {
		return nil, newPkgErr(CodeCanceled, err, "", "", "", "offline replay canceled")
	}
	if in.Cache == nil {
		return nil, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", "installer requires Cache for offline replay")
	}
	if err := lock.Validate(); err != nil {
		return nil, err
	}
	directIDs := make(map[string]bool, len(lock.Roots))
	for _, id := range lock.Roots {
		directIDs[id] = true
	}

	ids := make([]string, 0, len(lock.Packages))
	for id := range lock.Packages {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	cached := make(map[string]*CachedPackage, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, newPkgErr(CodeCanceled, err, "", "", "", "offline replay canceled")
		}
		pkg := lock.Packages[id]
		if in.PackagePolicy != nil {
			if err := in.PackagePolicy(pkg.Name); err != nil {
				return nil, err
			}
		}
		if err := in.verifyRouterOrigin(pkg); err != nil {
			return nil, err
		}
		cp, err := in.Cache.LookupVerified(pkg.CacheDomain, pkg.Integrity)
		if err != nil {
			return nil, err
		}
		if err := verifyCachedPackageIdentity(pkg, cp); err != nil {
			return nil, err
		}
		if in.Approve != nil {
			if err := in.Approve(ctx, InstallApprovalRequest{
				Phase:      "replay",
				Package:    pkg.Name,
				Version:    pkg.Version,
				RegistryID: pkg.RegistryID,
				Integrity:  pkg.Integrity,
				Direct:     directIDs[id],
				CacheHit:   true,
			}); err != nil {
				return nil, newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkg.Name, pkg.Version, pkg.RegistryID, err.Error())
			}
		}
		if in.PrePublish != nil {
			if err := in.PrePublish(ctx, pkg.Name, pkg.Version, pkg.RegistryID); err != nil {
				return nil, newPkgErr(CodeRevoked, ErrRevoked, pkg.Name, pkg.Version, pkg.RegistryID, err.Error())
			}
		}
		cached[id] = cp
	}
	return NewMountedGraph(lock, cached)
}

type packumentEntry struct {
	doc *Packument
	reg *RegistryConfig
}

type resolveState struct {
	in                 *Installer
	opts               InstallOptions
	lock               *Lockfile
	reuseCandidates    *Lockfile
	cached             map[string]*CachedPackage
	packuments         map[string]packumentEntry
	visiting           map[string]bool
	approvedDirect     map[string]bool
	approvedTransitive map[string]bool
	prePublished       map[string]bool
	stats              InstallStats
	maxPackages        int
	maxDepth           int
}

func (s *resolveState) authorizeInstance(ctx context.Context, pkg LockedPackage, direct, cacheHit bool) error {
	needsApproval := false
	if direct {
		needsApproval = !s.approvedDirect[pkg.InstanceID]
	} else {
		needsApproval = !s.approvedDirect[pkg.InstanceID] && !s.approvedTransitive[pkg.InstanceID]
	}
	if needsApproval && s.in.Approve != nil {
		if err := s.in.Approve(ctx, InstallApprovalRequest{
			Phase:      "install",
			Package:    pkg.Name,
			Version:    pkg.Version,
			RegistryID: pkg.RegistryID,
			Integrity:  pkg.Integrity,
			Direct:     direct,
			CacheHit:   cacheHit,
		}); err != nil {
			return newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkg.Name, pkg.Version, pkg.RegistryID, err.Error())
		}
	}
	if direct {
		s.approvedDirect[pkg.InstanceID] = true
	} else {
		s.approvedTransitive[pkg.InstanceID] = true
	}
	if !s.prePublished[pkg.InstanceID] && s.in.PrePublish != nil {
		if err := s.in.PrePublish(ctx, pkg.Name, pkg.Version, pkg.RegistryID); err != nil {
			return newPkgErr(CodeRevoked, ErrRevoked, pkg.Name, pkg.Version, pkg.RegistryID, err.Error())
		}
	}
	s.prePublished[pkg.InstanceID] = true
	return nil
}

func (s *resolveState) verifySubgraphDepth(id string, depth int, pathSeen map[string]bool) error {
	if depth > s.maxDepth {
		pkg := s.lock.Packages[id]
		return newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("dependency depth exceeds max (%d)", s.maxDepth))
	}
	if pathSeen[id] {
		return nil
	}
	pkg, ok := s.lock.Packages[id]
	if !ok {
		return nil
	}
	pathSeen[id] = true
	defer delete(pathSeen, id)
	for _, cid := range pkg.Dependencies {
		if err := s.verifySubgraphDepth(cid, depth+1, pathSeen); err != nil {
			return err
		}
	}
	for _, cid := range pkg.OptionalDependencies {
		if err := s.verifySubgraphDepth(cid, depth+1, pathSeen); err != nil {
			return err
		}
	}
	return nil
}

func (s *resolveState) importCandidateSubgraph(rootID string) bool {
	if s.reuseCandidates == nil {
		return false
	}
	if _, already := s.lock.Packages[rootID]; already && s.cached[rootID] != nil {
		return true
	}
	toAdd := make(map[string]LockedPackage)
	toCache := make(map[string]*CachedPackage)
	seen := make(map[string]bool)
	var collect func(id string) bool
	collect = func(id string) bool {
		if seen[id] {
			return true
		}
		seen[id] = true
		if _, already := s.lock.Packages[id]; already && s.cached[id] != nil {
			return true
		}
		pkg, ok := s.reuseCandidates.Packages[id]
		if !ok {
			return false
		}
		if err := s.in.verifyRouterOrigin(pkg); err != nil {
			return false
		}
		cp, err := s.in.Cache.LookupVerified(pkg.CacheDomain, pkg.Integrity)
		if err != nil {
			return false
		}
		if err := verifyCachedPackageIdentity(pkg, cp); err != nil {
			return false
		}
		toAdd[id] = cloneLockedPackage(pkg)
		toCache[id] = cp
		for _, cid := range pkg.Dependencies {
			if !collect(cid) {
				return false
			}
		}
		for _, cid := range pkg.OptionalDependencies {
			if !collect(cid) {
				return false
			}
		}
		for _, cid := range pkg.PeerDependencies {
			if !collect(cid) {
				return false
			}
		}
		return true
	}
	if !collect(rootID) {
		return false
	}
	if len(s.lock.Packages)+len(toAdd) > s.maxPackages {
		return false
	}
	for id, pkg := range toAdd {
		s.lock.Packages[id] = pkg
		s.cached[id] = toCache[id]
	}
	return true
}

func (s *resolveState) findSatisfyingLockedInstance(pkgName, rangeExpr string) (LockedPackage, bool) {
	expr := strings.TrimSpace(rangeExpr)
	var expectedRegID, expectedDomain string
	if s.in.Registry != nil && s.in.Registry.Router != nil {
		reg, rErr := s.in.Registry.Router.Route(pkgName)
		if rErr != nil {
			return LockedPackage{}, false
		}
		expectedRegID = reg.ID
		expectedDomain = CacheDomainKey(reg)
	}
	matchesOrigin := func(pkg LockedPackage) bool {
		return expectedRegID == "" || (pkg.RegistryID == expectedRegID && pkg.CacheDomain == expectedDomain)
	}
	// Unspecified version ("") prefers an already-locked instance (existing root
	// first, then highest locked version from the same origin), whereas explicit
	// dist-tags like "latest"/"next" always re-resolve against the registry.
	if expr == "" {
		if rootID, ok := s.lock.Roots[pkgName]; ok {
			if pkg, exists := s.lock.Packages[rootID]; exists && s.cached[rootID] != nil && matchesOrigin(pkg) {
				return pkg, true
			}
		}
		if s.reuseCandidates != nil {
			if rootID, ok := s.reuseCandidates.Roots[pkgName]; ok {
				if pkg, exists := s.reuseCandidates.Packages[rootID]; exists && matchesOrigin(pkg) && s.importCandidateSubgraph(rootID) {
					return s.lock.Packages[rootID], true
				}
			}
		}
		var bestPkg LockedPackage
		var bestVer Version
		found := false
		for id, pkg := range s.lock.Packages {
			if pkg.Name != pkgName || s.cached[id] == nil || !matchesOrigin(pkg) {
				continue
			}
			v, vErr := ParseVersion(pkg.Version)
			if vErr != nil {
				continue
			}
			cmp := CompareVersions(v, bestVer)
			if !found || cmp > 0 || (cmp == 0 && strings.Compare(pkg.Version, bestPkg.Version) < 0) {
				bestPkg = pkg
				bestVer = v
				found = true
			}
		}
		if found {
			return bestPkg, true
		}
		if s.reuseCandidates != nil {
			var cands []LockedPackage
			for _, pkg := range s.reuseCandidates.Packages {
				if pkg.Name == pkgName && matchesOrigin(pkg) {
					if _, vErr := ParseVersion(pkg.Version); vErr == nil {
						cands = append(cands, pkg)
					}
				}
			}
			slices.SortFunc(cands, func(a, b LockedPackage) int {
				va, _ := ParseVersion(a.Version)
				vb, _ := ParseVersion(b.Version)
				if c := CompareVersions(vb, va); c != 0 {
					return c
				}
				return strings.Compare(a.Version, b.Version)
			})
			for _, cand := range cands {
				if s.importCandidateSubgraph(cand.InstanceID) {
					return s.lock.Packages[cand.InstanceID], true
				}
			}
		}
		return LockedPackage{}, false
	}
	r, err := ParseRange(expr)
	if err != nil {
		// Explicit dist-tags like "latest"/"next" resolve against the registry.
		return LockedPackage{}, false
	}
	var bestPkg LockedPackage
	var bestVer Version
	found := false
	for id, pkg := range s.lock.Packages {
		if pkg.Name != pkgName || s.cached[id] == nil || !matchesOrigin(pkg) {
			continue
		}
		v, vErr := ParseVersion(pkg.Version)
		if vErr != nil || !r.Match(v) {
			continue
		}
		cmp := CompareVersions(v, bestVer)
		if !found || cmp > 0 || (cmp == 0 && strings.Compare(pkg.Version, bestPkg.Version) < 0) {
			bestPkg = pkg
			bestVer = v
			found = true
		}
	}
	if s.reuseCandidates != nil {
		var cands []LockedPackage
		for _, pkg := range s.reuseCandidates.Packages {
			if pkg.Name != pkgName || !matchesOrigin(pkg) {
				continue
			}
			if _, inLock := s.lock.Packages[pkg.InstanceID]; inLock {
				continue
			}
			v, vErr := ParseVersion(pkg.Version)
			if vErr != nil || !r.Match(v) {
				continue
			}
			if found {
				cmp := CompareVersions(v, bestVer)
				if cmp < 0 || (cmp == 0 && strings.Compare(pkg.Version, bestPkg.Version) >= 0) {
					continue
				}
			}
			cands = append(cands, pkg)
		}
		slices.SortFunc(cands, func(a, b LockedPackage) int {
			va, _ := ParseVersion(a.Version)
			vb, _ := ParseVersion(b.Version)
			if c := CompareVersions(vb, va); c != 0 {
				return c
			}
			return strings.Compare(a.Version, b.Version)
		})
		for _, cand := range cands {
			if s.importCandidateSubgraph(cand.InstanceID) {
				return s.lock.Packages[cand.InstanceID], true
			}
		}
	}
	return bestPkg, found
}

func (s *resolveState) authorizeLockedSubgraph(ctx context.Context, id string, direct bool, depth int, visited map[string]bool) error {
	if depth > s.maxDepth {
		pkg := s.lock.Packages[id]
		return newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkg.Name, pkg.Version, pkg.RegistryID, fmt.Sprintf("dependency depth exceeds max (%d)", s.maxDepth))
	}
	pkg, ok := s.lock.Packages[id]
	if !ok {
		return nil
	}
	if s.in.PackagePolicy != nil {
		if err := s.in.PackagePolicy(pkg.Name); err != nil {
			return err
		}
	}
	if err := s.authorizeInstance(ctx, pkg, direct, true); err != nil {
		return err
	}
	if visited[id] {
		return nil
	}
	visited[id] = true
	for _, cid := range pkg.Dependencies {
		if err := s.authorizeLockedSubgraph(ctx, cid, false, depth+1, visited); err != nil {
			return err
		}
	}
	for _, cid := range pkg.OptionalDependencies {
		if err := s.authorizeLockedSubgraph(ctx, cid, false, depth+1, visited); err != nil {
			return err
		}
	}
	return nil
}

func (s *resolveState) getPackument(ctx context.Context, pkgName string) (*Packument, *RegistryConfig, error) {
	if entry, ok := s.packuments[pkgName]; ok {
		return entry.doc, entry.reg, nil
	}
	doc, reg, err := s.in.Registry.FetchPackument(ctx, pkgName)
	if err != nil {
		return nil, nil, err
	}
	s.packuments[pkgName] = packumentEntry{doc: doc, reg: reg}
	return doc, reg, nil
}

func (s *resolveState) resolvePackage(ctx context.Context, pkgName, rangeExpr string, direct bool, depth int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", newPkgErr(CodeCanceled, err, pkgName, rangeExpr, "", "resolution canceled")
	}
	if depth > s.maxDepth {
		return "", newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, rangeExpr, "", fmt.Sprintf("dependency depth exceeds max (%d)", s.maxDepth))
	}
	if s.in.PackagePolicy != nil {
		if err := s.in.PackagePolicy(pkgName); err != nil {
			return "", err
		}
	}

	// Prefer an already-locked verified instance satisfying a concrete semver range
	// without hitting the network (prevents silent drift and supports offline incremental reuse).
	if !s.opts.IncludeOptional {
		if lockedPkg, ok := s.findSatisfyingLockedInstance(pkgName, rangeExpr); ok {
			if err := s.authorizeLockedSubgraph(ctx, lockedPkg.InstanceID, direct, depth, make(map[string]bool)); err != nil {
				return "", err
			}
			return lockedPkg.InstanceID, nil
		}
	}

	doc, reg, err := s.getPackument(ctx, pkgName)
	if err != nil {
		return "", err
	}

	selectedVerStr, verMeta, err := selectPackumentVersion(doc, rangeExpr, reg.ID)
	if err != nil {
		return "", err
	}
	if err := CheckVersionSupported(pkgName, verMeta); err != nil {
		return "", err
	}

	integrity, err := verMeta.Dist.EffectiveSRI()
	if err != nil {
		return "", newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, pkgName, selectedVerStr, reg.ID, err.Error())
	}

	cacheDomain := CacheDomainKey(reg)
	instanceID := CanonicalInstanceID(reg.ID, pkgName, selectedVerStr, integrity, "")

	// If currently visiting (dependency cycle), authorize and reuse canonical instance!
	if s.visiting[instanceID] {
		if existingPkg, ok := s.lock.Packages[instanceID]; ok {
			if err := s.authorizeInstance(ctx, existingPkg, direct, true); err != nil {
				return "", err
			}
		}
		return instanceID, nil
	}

	// If already in lock/cache, separate content dedup from window authorization:
	// enforce approval (including Direct promotion), subgraph depth, and optional deps if requested.
	if existingPkg, exists := s.lock.Packages[instanceID]; exists && s.cached[instanceID] != nil {
		if err := s.authorizeLockedSubgraph(ctx, instanceID, direct, depth, make(map[string]bool)); err != nil {
			return "", err
		}
		if s.opts.IncludeOptional && len(verMeta.OptionalDependencies) > 0 {
			optNames := make([]string, 0, len(verMeta.OptionalDependencies))
			for dep := range verMeta.OptionalDependencies {
				optNames = append(optNames, dep)
			}
			slices.Sort(optNames)
			updated := cloneLockedPackage(existingPkg)
			for _, dep := range optNames {
				if _, already := updated.OptionalDependencies[dep]; already {
					continue
				}
				s.lock.Packages[instanceID] = cloneLockedPackage(updated)
				snapLock := s.lock.Clone()
				snapCached := maps.Clone(s.cached)
				snapApprovedDirect := maps.Clone(s.approvedDirect)
				snapApprovedTransitive := maps.Clone(s.approvedTransitive)
				snapPrePublished := maps.Clone(s.prePublished)

				childID, optErr := s.resolvePackage(ctx, dep, verMeta.OptionalDependencies[dep], false, depth+1)
				if optErr != nil {
					s.lock = snapLock
					s.cached = snapCached
					s.approvedDirect = snapApprovedDirect
					s.approvedTransitive = snapApprovedTransitive
					s.prePublished = snapPrePublished
					if ctx.Err() != nil || errors.Is(optErr, ErrApprovalDenied) || errors.Is(optErr, ErrRevoked) {
						return "", optErr
					}
					continue
				}
				if updated.OptionalDependencies == nil {
					updated.OptionalDependencies = make(map[string]string)
				}
				updated.OptionalDependencies[dep] = childID
			}
			s.lock.Packages[instanceID] = updated
		}
		return instanceID, nil
	}
	if len(s.lock.Packages) >= s.maxPackages {
		return "", newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, selectedVerStr, reg.ID, fmt.Sprintf("package count exceeds max (%d)", s.maxPackages))
	}

	// Check if bytes are already verified in cache (before approval so UI knows CacheHit).
	_, lookupErr := s.in.Cache.LookupVerified(cacheDomain, integrity)
	alreadyCached := lookupErr == nil

	if s.in.Approve != nil {
		if err := s.in.Approve(ctx, InstallApprovalRequest{
			Phase:      "install",
			Package:    pkgName,
			Version:    selectedVerStr,
			RegistryID: reg.ID,
			Integrity:  integrity,
			Direct:     direct,
			CacheHit:   alreadyCached,
		}); err != nil {
			return "", newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkgName, selectedVerStr, reg.ID, err.Error())
		}
	}
	if direct {
		s.approvedDirect[instanceID] = true
	} else {
		s.approvedTransitive[instanceID] = true
	}

	var prePub PublishCheckFunc
	if s.in.PrePublish != nil {
		prePub = func(pCtx context.Context) error {
			return s.in.PrePublish(pCtx, pkgName, selectedVerStr, reg.ID)
		}
	}
	cp, err := s.in.Cache.Ensure(
		ctx,
		cacheDomain, reg.ID, pkgName, selectedVerStr, integrity,
		func(fCtx context.Context) (io.ReadCloser, error) {
			return s.in.Registry.DownloadTarball(fCtx, reg, pkgName, selectedVerStr, verMeta.Dist.Tarball)
		},
		prePub,
	)
	if err != nil {
		return "", err
	}
	s.prePublished[instanceID] = true
	if cp.CacheHit {
		s.stats.CacheHits++
	} else {
		s.stats.Downloads++
	}

	pkgRec := LockedPackage{
		InstanceID:     instanceID,
		RegistryID:     reg.ID,
		CacheDomain:    cacheDomain,
		Name:           pkgName,
		Version:        selectedVerStr,
		Integrity:      integrity,
		TarballURL:     sanitizeTarballURL(verMeta.Dist.Tarball),
		VirtualRoot:    CanonicalVirtualRoot(reg.ID, pkgName, selectedVerStr, integrity),
		HasPackageJSON: cp.Meta.HasPackageJSON,
	}
	s.lock.Packages[instanceID] = pkgRec
	s.cached[instanceID] = cp
	s.visiting[instanceID] = true
	defer delete(s.visiting, instanceID)

	// Resolve transitive dependencies deterministically in sorted key order.
	// Per npm semantics, optionalDependencies overrides dependencies when the
	// same package name appears in both maps.
	if len(verMeta.Dependencies) > 0 {
		depNames := make([]string, 0, len(verMeta.Dependencies))
		for dep := range verMeta.Dependencies {
			if _, isOpt := verMeta.OptionalDependencies[dep]; isOpt {
				continue
			}
			depNames = append(depNames, dep)
		}
		slices.Sort(depNames)
		if len(depNames) > 0 {
			pkgRec.Dependencies = make(map[string]string, len(depNames))
			for _, dep := range depNames {
				childID, err := s.resolvePackage(ctx, dep, verMeta.Dependencies[dep], false, depth+1)
				if err != nil {
					delete(s.lock.Packages, instanceID)
					delete(s.cached, instanceID)
					return "", err
				}
				pkgRec.Dependencies[dep] = childID
			}
		}
	}

	if s.opts.IncludeOptional && len(verMeta.OptionalDependencies) > 0 {
		optNames := make([]string, 0, len(verMeta.OptionalDependencies))
		for dep := range verMeta.OptionalDependencies {
			optNames = append(optNames, dep)
		}
		slices.Sort(optNames)
		for _, dep := range optNames {
			s.lock.Packages[instanceID] = cloneLockedPackage(pkgRec)
			snapLock := s.lock.Clone()
			snapCached := maps.Clone(s.cached)
			snapApprovedDirect := maps.Clone(s.approvedDirect)
			snapApprovedTransitive := maps.Clone(s.approvedTransitive)
			snapPrePublished := maps.Clone(s.prePublished)

			childID, err := s.resolvePackage(ctx, dep, verMeta.OptionalDependencies[dep], false, depth+1)
			if err != nil {
				s.lock = snapLock
				s.cached = snapCached
				s.approvedDirect = snapApprovedDirect
				s.approvedTransitive = snapApprovedTransitive
				s.prePublished = snapPrePublished
				// Optional dependency failures are non-fatal unless canceled or explicitly denied/revoked.
				if ctx.Err() != nil || errors.Is(err, ErrApprovalDenied) || errors.Is(err, ErrRevoked) {
					delete(s.lock.Packages, instanceID)
					delete(s.cached, instanceID)
					return "", err
				}
				continue
			}
			if pkgRec.OptionalDependencies == nil {
				pkgRec.OptionalDependencies = make(map[string]string)
			}
			pkgRec.OptionalDependencies[dep] = childID
		}
	}

	s.lock.Packages[instanceID] = pkgRec
	return instanceID, nil
}

func selectPackumentVersion(doc *Packument, rangeExpr, regID string) (string, *PackumentVersion, error) {
	if doc == nil || len(doc.Versions) == 0 {
		return "", nil, newPkgErr(CodeNotFound, ErrNotFound, "", rangeExpr, regID, "packument has no versions")
	}
	expr := strings.TrimSpace(rangeExpr)
	if expr == "" {
		expr = "latest"
	}
	// 1. Check dist-tag match (e.g. "latest", "next", "beta").
	if doc.DistTags != nil {
		if tagged, ok := doc.DistTags[expr]; ok && tagged != "" {
			if vm, exists := doc.Versions[tagged]; exists && vm != nil {
				return tagged, vm, nil
			}
			return "", nil, newPkgErr(CodeNotFound, ErrNotFound, doc.Name, tagged, regID, fmt.Sprintf("dist-tag %q points to missing version %q", expr, tagged))
		}
	}
	// 2. Semver range matching.
	allVers := make([]string, 0, len(doc.Versions))
	for v := range doc.Versions {
		allVers = append(allVers, v)
	}
	best, found, err := MaxSatisfyingStrings(allVers, expr)
	if err != nil {
		return "", nil, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, doc.Name, expr, regID, err.Error())
	}
	if !found {
		return "", nil, newPkgErr(CodeNotFound, ErrNotFound, doc.Name, expr, regID, fmt.Sprintf("no version satisfies range %q", expr))
	}
	return best, doc.Versions[best], nil
}

func pruneUnreachable(lock *Lockfile, cached map[string]*CachedPackage) {
	reachable := make(map[string]bool)
	var walk func(id string)
	walk = func(id string) {
		if reachable[id] {
			return
		}
		pkg, ok := lock.Packages[id]
		if !ok {
			return
		}
		reachable[id] = true
		for _, cid := range pkg.Dependencies {
			walk(cid)
		}
		for _, cid := range pkg.OptionalDependencies {
			walk(cid)
		}
		for _, cid := range pkg.PeerDependencies {
			walk(cid)
		}
	}
	for _, id := range lock.Roots {
		walk(id)
	}
	for id := range lock.Packages {
		if !reachable[id] {
			delete(lock.Packages, id)
			delete(cached, id)
		}
	}
}

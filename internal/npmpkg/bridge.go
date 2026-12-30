package npmpkg

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/mode"
)

// AutoFetchPolicy controls whether async `import()` can trigger policy-gated
// on-demand package installation via PrepareForImport (#437).
type AutoFetchPolicy uint8

const (
	// AutoFetchDisabled requires explicit `await npm.install("<pkg>")` (default).
	AutoFetchDisabled AutoFetchPolicy = iota
	// AutoFetchPrompt allows PrepareForImport to run cancelable async approval + install.
	AutoFetchPrompt
	// AutoFetchAllowed allows PrepareForImport to install (still honoring Installer.Approve if set).
	AutoFetchAllowed
)

// ReceiptEvent records structured observability for every npm discovery, install,
// prepare, and offline-replay operation. All fields are secret-redacted.
type ReceiptEvent struct {
	Action     string `json:"action"` // search | info | versions | readme | install | prepare | replay
	Package    string `json:"package,omitempty"`
	Version    string `json:"version,omitempty"`
	RegistryID string `json:"registry_id,omitempty"`
	Status     string `json:"status"` // started | completed | denied | failed
	CacheHit   bool   `json:"cache_hit,omitempty"`
	Downloads  int    `json:"downloads,omitempty"`
	Error      string `json:"error,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// ReceiptRecorder receives structured npm lifecycle receipts.
type ReceiptRecorder func(ctx context.Context, ev ReceiptEvent)

// Redactor scrubs secrets/credentials from any string before it leaves Go.
type Redactor func(string) string

// MissingPackageError is an actionable diagnostic returned when a package is not
// yet mounted in the window and on-demand auto-fetch is disabled or declined.
type MissingPackageError struct {
	Package    string
	Specifier  string
	Referrer   string
	Suggestion string
}

func (e *MissingPackageError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "npm package %q is not installed in this window", e.Package)
	if e.Specifier != "" && e.Specifier != e.Package {
		fmt.Fprintf(&b, " (specifier %q", e.Specifier)
		if e.Referrer != "" {
			fmt.Fprintf(&b, ", imported from %q", e.Referrer)
		}
		b.WriteByte(')')
	} else if e.Referrer != "" {
		fmt.Fprintf(&b, " (imported from %q)", e.Referrer)
	}
	if e.Suggestion != "" {
		fmt.Fprintf(&b, "; run `%s` first", e.Suggestion)
	}
	return b.String()
}

func (e *MissingPackageError) Unwrap() error { return ErrNotFound }

// PrepareResult reports the outcome of an async on-demand PrepareForImport call.
type PrepareResult struct {
	PackageName    string
	Specifier      string
	AlreadyMounted bool
	Mounted        bool
	Instance       LockedPackage
	Stats          InstallStats
}

// BridgeOptions configures a window-scoped runtime install-loader Bridge (#437).
type BridgeOptions struct {
	Installer      *Installer
	AutoFetch      AutoFetchPolicy
	AllowPackages  []string // optional glob allowlist (empty = allow all not denied)
	DenyPackages   []string // optional glob denylist (takes precedence over allowlist)
	Receipts       ReceiptRecorder
	Redact         Redactor
	OnGraphUpdated func(lock *Lockfile, graph *MountedGraph)
}

// Bridge connects controlled npm package discovery/installation (#40/#41) to a
// window's live module loader (`mode.SourceLoader`, `mode.PackageLister`, and
// `#430`-compatible `VirtualFSView`) without ever granting runtime host caps.
type Bridge struct {
	installer      *Installer
	autoFetch      AutoFetchPolicy
	allowPatterns  []string
	denyPatterns   []string
	receipts       ReceiptRecorder
	redactFn       Redactor
	onGraphUpdated func(lock *Lockfile, graph *MountedGraph)

	installSem chan struct{} // cancelable semaphore serializing lockfile mutations per window

	mu    sync.RWMutex
	lock  *Lockfile
	graph *MountedGraph
}

// Compile-time checks: Bridge directly satisfies mode.SourceLoader & mode.PackageLister.
var (
	_ mode.SourceLoader  = (*Bridge)(nil)
	_ mode.PackageLister = (*Bridge)(nil)
)

// NewBridge constructs a window-scoped runtime install-loader Bridge.
func NewBridge(opts BridgeOptions) (*Bridge, error) {
	if opts.Installer == nil {
		return nil, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", "bridge requires non-nil Installer")
	}
	switch opts.AutoFetch {
	case AutoFetchDisabled, AutoFetchAllowed:
	case AutoFetchPrompt:
		if opts.Installer.Approve == nil {
			return nil, newPkgErr(CodeApprovalDenied, ErrApprovalDenied, "", "", "", "AutoFetchPrompt requires an Installer.Approve callback")
		}
	default:
		return nil, newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", fmt.Sprintf("unknown AutoFetchPolicy %d", opts.AutoFetch))
	}
	emptyLock := NewLockfile()
	emptyGraph, err := NewMountedGraph(emptyLock, map[string]*CachedPackage{})
	if err != nil {
		return nil, err
	}
	return &Bridge{
		installer:      opts.Installer,
		autoFetch:      opts.AutoFetch,
		allowPatterns:  slices.Clone(opts.AllowPackages),
		denyPatterns:   slices.Clone(opts.DenyPackages),
		receipts:       opts.Receipts,
		redactFn:       opts.Redact,
		onGraphUpdated: opts.OnGraphUpdated,
		installSem:     make(chan struct{}, 1),
		lock:           emptyLock,
		graph:          emptyGraph,
	}, nil
}

func (b *Bridge) acquireInstallLock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case b.installSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-b.installSem
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Bridge) releaseInstallLock() {
	<-b.installSem
}

func (b *Bridge) redact(s string) string {
	if b != nil && b.redactFn != nil {
		return b.redactFn(s)
	}
	return s
}

func (b *Bridge) redactErr(err error) error {
	if err == nil {
		return nil
	}
	if b == nil || b.redactFn == nil {
		return err
	}
	var pe *PackageError
	if errors.As(err, &pe) {
		cp := *pe
		cp.Package = b.redactFn(pe.Package)
		cp.Version = b.redactFn(pe.Version)
		cp.RegistryID = b.redactFn(pe.RegistryID)
		cp.Detail = b.redactFn(pe.Detail)
		if pe.Err != nil {
			// Keep sentinel unwrapping while avoiding raw secret leakage in Err text.
			cp.Err = unwrapSentinel(pe.Err)
			if cp.Detail == "" {
				cp.Detail = b.redactFn(pe.Err.Error())
			}
		}
		if cp.Package == pe.Package && cp.Version == pe.Version && cp.RegistryID == pe.RegistryID && cp.Detail == pe.Detail && b.redactFn(err.Error()) == err.Error() {
			return err
		}
		return &cp
	}
	redacted := b.redactFn(err.Error())
	if redacted == err.Error() {
		return err
	}
	if sentinel := unwrapSentinel(err); sentinel != nil {
		return fmt.Errorf("%w: %s", sentinel, redacted)
	}
	return errors.New(redacted)
}

func unwrapSentinel(err error) error {
	sentinels := []error{
		ErrInvalidSpec,
		ErrSemverInvalid,
		ErrNotFound,
		ErrPrivateBlocked,
		ErrIntegrityMismatch,
		ErrTarballUnsafe,
		ErrUnsupportedNative,
		ErrUnsupportedLifecycle,
		ErrBudgetExceeded,
		ErrApprovalDenied,
		ErrRevoked,
		ErrOffline,
		ErrCacheMissing,
		ErrLockCorrupt,
		context.Canceled,
		context.DeadlineExceeded,
	}
	for _, s := range sentinels {
		if errors.Is(err, s) {
			return s
		}
	}
	return nil
}

func (b *Bridge) emitReceipt(ctx context.Context, ev ReceiptEvent) {
	if b == nil || b.receipts == nil {
		return
	}
	ev.Package = b.redact(ev.Package)
	ev.Version = b.redact(ev.Version)
	ev.RegistryID = b.redact(ev.RegistryID)
	ev.Error = b.redact(ev.Error)
	ev.Detail = b.redact(ev.Detail)
	b.receipts(ctx, ev)
}

func (b *Bridge) checkPackagePolicy(pkgName string) error {
	for _, pat := range b.denyPatterns {
		matched, err := matchPrivatePatternWithErr(pat, pkgName)
		if err != nil {
			return newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkgName, "", "", fmt.Sprintf("invalid deny policy pattern %q", pat))
		}
		if matched {
			return newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkgName, "", "", fmt.Sprintf("package %q blocked by deny policy %q", pkgName, pat))
		}
	}
	if len(b.allowPatterns) > 0 {
		allowed := false
		for _, pat := range b.allowPatterns {
			matched, err := matchPrivatePatternWithErr(pat, pkgName)
			if err != nil {
				return newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkgName, "", "", fmt.Sprintf("invalid allow policy pattern %q", pat))
			}
			if matched {
				allowed = true
				break
			}
		}
		if !allowed {
			return newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkgName, "", "", fmt.Sprintf("package %q not matched by allow policy", pkgName))
		}
	}
	return nil
}

func (b *Bridge) scopedInstaller() *Installer {
	inst := *b.installer
	basePolicy := inst.PackagePolicy
	inst.PackagePolicy = func(pkgName string) error {
		if err := b.checkPackagePolicy(pkgName); err != nil {
			return err
		}
		if basePolicy != nil {
			return basePolicy(pkgName)
		}
		return nil
	}
	return &inst
}

// SeedLockfile verifies and mounts an existing lockfile strictly offline (zero network).
func (b *Bridge) SeedLockfile(ctx context.Context, lock *Lockfile) (*MountedGraph, error) {
	if err := b.acquireInstallLock(ctx); err != nil {
		redErr := b.redactErr(newPkgErr(CodeCanceled, err, "", "", "", "offline replay canceled"))
		b.emitReceipt(ctx, ReceiptEvent{Action: "replay", Status: "failed", Error: redErr.Error()})
		return nil, redErr
	}
	released := false
	release := func() {
		if !released {
			released = true
			b.releaseInstallLock()
		}
	}
	defer release()

	b.emitReceipt(ctx, ReceiptEvent{Action: "replay", Status: "started"})
	graph, err := b.scopedInstaller().ReplayOffline(ctx, lock)
	if err != nil {
		redErr := b.redactErr(err)
		status := "failed"
		if errors.Is(err, ErrApprovalDenied) || errors.Is(err, ErrRevoked) || errors.Is(err, ErrPrivateBlocked) {
			status = "denied"
		}
		release()
		b.emitReceipt(ctx, ReceiptEvent{Action: "replay", Status: status, Error: redErr.Error()})
		return nil, redErr
	}
	cloned := lock.Clone()
	b.mu.Lock()
	b.lock = cloned
	b.graph = graph
	b.mu.Unlock()

	release()

	if b.onGraphUpdated != nil {
		b.onGraphUpdated(cloned.Clone(), graph)
	}
	b.emitReceipt(ctx, ReceiptEvent{
		Action:   "replay",
		Status:   "completed",
		CacheHit: true,
		Detail:   fmt.Sprintf("mounted %d locked packages", len(cloned.Packages)),
	})
	return graph, nil
}

// Search performs metadata-only package search (zero downloads, zero package init).
func (b *Bridge) Search(ctx context.Context, query string, opts SearchOptions) (SearchResult, error) {
	if b.installer.Registry == nil {
		return SearchResult{}, b.redactErr(newPkgErr(CodeOffline, ErrOffline, "", "", opts.RegistryID, "registry client not configured"))
	}
	b.emitReceipt(ctx, ReceiptEvent{Action: "search", Status: "started", Detail: query})
	res, err := b.installer.Registry.searchWithRedact(ctx, query, opts, b.redactFn)
	if err != nil {
		redErr := b.redactErr(err)
		b.emitReceipt(ctx, ReceiptEvent{Action: "search", Status: "failed", Error: redErr.Error()})
		return SearchResult{}, redErr
	}
	b.emitReceipt(ctx, ReceiptEvent{Action: "search", Status: "completed", Detail: fmt.Sprintf("%d items", len(res.Items))})
	return res, nil
}

// Info fetches metadata-only package details (zero downloads, zero package init).
func (b *Bridge) Info(ctx context.Context, pkgName string) (PackageInfo, error) {
	if b.installer.Registry == nil {
		return PackageInfo{}, b.redactErr(newPkgErr(CodeOffline, ErrOffline, pkgName, "", "", "registry client not configured"))
	}
	b.emitReceipt(ctx, ReceiptEvent{Action: "info", Package: pkgName, Status: "started"})
	info, err := b.installer.Registry.infoWithRedact(ctx, pkgName, b.redactFn)
	if err != nil {
		redErr := b.redactErr(err)
		b.emitReceipt(ctx, ReceiptEvent{Action: "info", Package: pkgName, Status: "failed", Error: redErr.Error()})
		return PackageInfo{}, redErr
	}
	b.emitReceipt(ctx, ReceiptEvent{Action: "info", Package: info.Name, Version: info.LatestVersion, RegistryID: info.RegistryID, Status: "completed"})
	return info, nil
}

// Versions fetches paginated version metadata (zero downloads, zero package init).
func (b *Bridge) Versions(ctx context.Context, pkgName string, opts VersionsOptions) (VersionsResult, error) {
	if b.installer.Registry == nil {
		return VersionsResult{}, b.redactErr(newPkgErr(CodeOffline, ErrOffline, pkgName, "", "", "registry client not configured"))
	}
	b.emitReceipt(ctx, ReceiptEvent{Action: "versions", Package: pkgName, Status: "started"})
	res, err := b.installer.Registry.Versions(ctx, pkgName, opts)
	if err != nil {
		redErr := b.redactErr(err)
		b.emitReceipt(ctx, ReceiptEvent{Action: "versions", Package: pkgName, Status: "failed", Error: redErr.Error()})
		return VersionsResult{}, redErr
	}
	b.emitReceipt(ctx, ReceiptEvent{Action: "versions", Package: res.Name, RegistryID: res.RegistryID, Status: "completed", Detail: fmt.Sprintf("%d versions", res.Total)})
	return res, nil
}

// Readme fetches bounded package README text (zero downloads, zero package init).
func (b *Bridge) Readme(ctx context.Context, pkgName string, maxBytes int) (ReadmeResult, error) {
	if b.installer.Registry == nil {
		return ReadmeResult{}, b.redactErr(newPkgErr(CodeOffline, ErrOffline, pkgName, "", "", "registry client not configured"))
	}
	b.emitReceipt(ctx, ReceiptEvent{Action: "readme", Package: pkgName, Status: "started"})
	res, err := b.installer.Registry.readmeWithRedact(ctx, pkgName, maxBytes, b.redactFn)
	if err != nil {
		redErr := b.redactErr(err)
		b.emitReceipt(ctx, ReceiptEvent{Action: "readme", Package: pkgName, Status: "failed", Error: redErr.Error()})
		return ReadmeResult{}, redErr
	}
	b.emitReceipt(ctx, ReceiptEvent{Action: "readme", Package: res.Name, RegistryID: res.RegistryID, Status: "completed"})
	return res, nil
}

// Install resolves, approves, SRI-verifies, caches, and atomically mounts specs
// into this window's live VirtualFSView & SourceLoader. On any error (denial,
// revocation, SRI mismatch, cancel, private block), existing state is untouched.
func (b *Bridge) Install(ctx context.Context, specs []PackageSpec, opts InstallOptions) (*InstallResult, error) {
	if err := b.acquireInstallLock(ctx); err != nil {
		redErr := b.redactErr(newPkgErr(CodeCanceled, err, "", "", "", "install canceled"))
		b.emitReceipt(ctx, ReceiptEvent{Action: "install", Status: "failed", Error: redErr.Error()})
		return nil, redErr
	}
	released := false
	release := func() {
		if !released {
			released = true
			b.releaseInstallLock()
		}
	}
	defer release()

	res, postNotify, err := b.installLocked(ctx, specs, opts)
	release()
	if postNotify != nil {
		postNotify()
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (b *Bridge) installLocked(ctx context.Context, specs []PackageSpec, opts InstallOptions) (*InstallResult, func(), error) {
	if len(specs) == 0 {
		return nil, nil, b.redactErr(newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", "install requires at least one package spec"))
	}
	pkgNames := make([]string, 0, len(specs))
	for _, sp := range specs {
		if err := ValidatePackageName(sp.Name); err != nil {
			return nil, nil, b.redactErr(err)
		}
		if err := b.checkPackagePolicy(sp.Name); err != nil {
			redErr := b.redactErr(err)
			pkg := sp.Name
			return nil, func() {
				b.emitReceipt(ctx, ReceiptEvent{Action: "install", Package: pkg, Status: "denied", Error: redErr.Error()})
			}, redErr
		}
		pkgNames = append(pkgNames, sp.Name)
	}

	joined := strings.Join(pkgNames, ",")
	b.emitReceipt(ctx, ReceiptEvent{
		Action:  "install",
		Package: joined,
		Status:  "started",
	})

	b.mu.RLock()
	curLock := b.lock.Clone()
	b.mu.RUnlock()

	res, err := b.scopedInstaller().Install(ctx, curLock, specs, opts)
	if err != nil {
		redErr := b.redactErr(err)
		status := "failed"
		if errors.Is(err, ErrApprovalDenied) || errors.Is(err, ErrRevoked) || errors.Is(err, ErrPrivateBlocked) {
			status = "denied"
		}
		return nil, func() {
			b.emitReceipt(ctx, ReceiptEvent{
				Action:  "install",
				Package: joined,
				Status:  status,
				Error:   redErr.Error(),
			})
		}, redErr
	}

	cloned := res.Lockfile.Clone()
	b.mu.Lock()
	b.lock = cloned
	b.graph = res.Graph
	b.mu.Unlock()

	notifyLock := cloned.Clone()
	notifyGraph := res.Graph
	notifyStats := res.Stats
	postNotify := func() {
		if b.onGraphUpdated != nil {
			b.onGraphUpdated(notifyLock, notifyGraph)
		}
		b.emitReceipt(ctx, ReceiptEvent{
			Action:    "install",
			Package:   joined,
			Status:    "completed",
			CacheHit:  notifyStats.Downloads == 0 && notifyStats.CacheHits > 0,
			Downloads: notifyStats.Downloads,
			Detail:    fmt.Sprintf("resolved=%d downloads=%d cache_hits=%d", notifyStats.ResolvedPackages, notifyStats.Downloads, notifyStats.CacheHits),
		})
	}
	return res, postNotify, nil
}

// ParseBarePackageName extracts the npm package name from a bare module specifier
// (e.g. "zod/v3" -> "zod", "@scope/pkg/sub" -> "@scope/pkg"). Returns ("", false)
// for relative paths, absolute paths, and `node:` built-ins.
func ParseBarePackageName(specifier string) (string, bool) {
	s := strings.TrimSpace(specifier)
	if s == "" || strings.HasPrefix(s, ".") || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "node:") {
		return "", false
	}
	if strings.HasPrefix(s, "@") {
		parts := strings.Split(s, "/")
		if len(parts) < 2 || len(parts[0]) < 2 || parts[1] == "" {
			return "", false
		}
		name := parts[0] + "/" + parts[1]
		if err := ValidatePackageName(name); err != nil {
			return "", false
		}
		return name, true
	}
	name := s
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		name = s[:idx]
	}
	if err := ValidatePackageName(name); err != nil {
		return "", false
	}
	return name, true
}

// FormatMissingPackageError builds an actionable diagnostic for an uninstalled package.
func (b *Bridge) FormatMissingPackageError(pkgName, specifier, referrer string) error {
	redPkg := b.redact(pkgName)
	suggestion := fmt.Sprintf("await npm.install(%q)", redPkg)
	if redPkg != pkgName {
		suggestion = `await npm.install("<package>")`
	}
	return &MissingPackageError{
		Package:    redPkg,
		Specifier:  b.redact(specifier),
		Referrer:   b.redact(referrer),
		Suggestion: suggestion,
	}
}

// PrepareForImport is the policy-gated async on-demand prepare hook (#437) called
// OFF the synchronous module resolver when an async `await import(specifier)`
// encounters a missing bare package.
//
// When AutoFetchDisabled (default), it returns an actionable MissingPackageError
// naming the package, referrer, and `await npm.install("<pkg>")`.
// When AutoFetchPrompt/AutoFetchAllowed, it performs cancelable async approval +
// SRI-verified install and atomically publishes the locked graph so ONLY the
// pending `import()` Promise resumes without re-running the turn script.
func (b *Bridge) PrepareForImport(ctx context.Context, specifier, referrer string) (*PrepareResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, b.redactErr(newPkgErr(CodeCanceled, err, "", "", "", "prepare for import canceled"))
	}
	pkgName, ok := ParseBarePackageName(specifier)
	if !ok {
		return nil, b.redactErr(newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", specifier, "", fmt.Sprintf("specifier %q is not a bare npm package", specifier)))
	}

	// Fast path: already mounted in current graph (either via referrer's dependency edge or root).
	if inst, found := b.lookupMountedForReferrer(pkgName, referrer); found {
		return &PrepareResult{
			PackageName:    pkgName,
			Specifier:      specifier,
			AlreadyMounted: true,
			Mounted:        true,
			Instance:       inst,
		}, nil
	}

	switch b.autoFetch {
	case AutoFetchDisabled:
		diag := b.FormatMissingPackageError(pkgName, specifier, referrer)
		b.emitReceipt(ctx, ReceiptEvent{
			Action:  "prepare",
			Package: pkgName,
			Status:  "denied",
			Error:   diag.Error(),
			Detail:  "auto-fetch disabled",
		})
		return nil, diag
	case AutoFetchPrompt:
		if b.installer == nil || b.installer.Approve == nil {
			err := b.redactErr(newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkgName, "", "", "AutoFetchPrompt requires an approval callback"))
			b.emitReceipt(ctx, ReceiptEvent{
				Action:  "prepare",
				Package: pkgName,
				Status:  "denied",
				Error:   err.Error(),
				Detail:  "missing approval callback",
			})
			return nil, err
		}
	case AutoFetchAllowed:
		// Proceed to Install (which still honors Installer.Approve if configured).
	default:
		err := b.redactErr(newPkgErr(CodeApprovalDenied, ErrApprovalDenied, pkgName, "", "", "unsupported auto-fetch policy"))
		b.emitReceipt(ctx, ReceiptEvent{
			Action:  "prepare",
			Package: pkgName,
			Status:  "denied",
			Error:   err.Error(),
		})
		return nil, err
	}

	if err := b.acquireInstallLock(ctx); err != nil {
		redErr := b.redactErr(newPkgErr(CodeCanceled, err, pkgName, "", "", "prepare for import canceled"))
		b.emitReceipt(ctx, ReceiptEvent{
			Action:  "prepare",
			Package: pkgName,
			Status:  "failed",
			Error:   redErr.Error(),
		})
		return nil, redErr
	}
	released := false
	release := func() {
		if !released {
			released = true
			b.releaseInstallLock()
		}
	}
	defer release()

	// Re-check mounted state under the install semaphore so a concurrent
	// explicit install (e.g. shared@1.2.0) is honored without hitting the
	// registry or overwriting the newly mounted version with `latest`.
	if inst, found := b.lookupMountedForReferrer(pkgName, referrer); found {
		release()
		return &PrepareResult{
			PackageName:    pkgName,
			Specifier:      specifier,
			AlreadyMounted: true,
			Mounted:        true,
			Instance:       inst,
		}, nil
	}

	b.emitReceipt(ctx, ReceiptEvent{
		Action:  "prepare",
		Package: pkgName,
		Status:  "started",
		Detail:  referrer,
	})
	res, postNotify, err := b.installLocked(ctx, []PackageSpec{{Name: pkgName}}, InstallOptions{})
	release()
	if postNotify != nil {
		postNotify()
	}
	if err != nil {
		b.emitReceipt(ctx, ReceiptEvent{
			Action:  "prepare",
			Package: pkgName,
			Status:  "failed",
			Error:   err.Error(),
		})
		return nil, err
	}
	inst, _ := res.Graph.RootInstance(pkgName)
	b.emitReceipt(ctx, ReceiptEvent{
		Action:     "prepare",
		Package:    pkgName,
		Version:    inst.Version,
		RegistryID: inst.RegistryID,
		Status:     "completed",
		CacheHit:   res.Stats.Downloads == 0 && res.Stats.CacheHits > 0,
		Downloads:  res.Stats.Downloads,
	})
	return &PrepareResult{
		PackageName: pkgName,
		Specifier:   specifier,
		Mounted:     true,
		Instance:    inst,
		Stats:       res.Stats,
	}, nil
}

func (b *Bridge) lookupMountedForReferrer(pkgName, referrer string) (LockedPackage, bool) {
	b.mu.RLock()
	g := b.graph
	b.mu.RUnlock()
	if g == nil {
		return LockedPackage{}, false
	}
	if parent, hasParent := findEnclosingLockedPackage(g, referrer); hasParent {
		// Locked packages resolve dependencies strictly via their declared edges
		// (never silently falling back to an unrelated root version).
		return g.ResolveDependency(parent.InstanceID, pkgName)
	}
	return g.RootInstance(pkgName)
}

func findEnclosingLockedPackage(g *MountedGraph, referrer string) (LockedPackage, bool) {
	if g == nil || strings.TrimSpace(referrer) == "" {
		return LockedPackage{}, false
	}
	cleanRef := path.Clean(strings.TrimPrefix(strings.TrimSpace(referrer), "doro-pkg://"))
	// 1. Canonical `/pkg/...` virtual roots (longest prefix first via g.sortedRoots).
	for _, vr := range g.sortedRoots {
		if cleanRef == vr || strings.HasPrefix(cleanRef, vr+"/") {
			if pkg, ok := g.PackageByVirtualRoot(vr); ok {
				return pkg, true
			}
		}
	}
	// 2. Compatibility `/node_modules/<pkg>/...` (including workspace-prefixed,
	// scoped, and nested `/node_modules/<parent>/node_modules/<child>/...` chains).
	nmRest := ""
	if idx := strings.Index(cleanRef, "/node_modules/"); idx >= 0 {
		nmRest = cleanRef[idx+len("/node_modules/"):]
	} else if strings.HasPrefix(cleanRef, "node_modules/") {
		nmRest = strings.TrimPrefix(cleanRef, "node_modules/")
	}
	if nmRest != "" {
		parts := strings.Split(nmRest, "/node_modules/")
		firstName, _, ok := splitNodeModulesPath(parts[0])
		if !ok {
			if ValidatePackageName(parts[0]) == nil {
				firstName = parts[0]
				ok = true
			}
		}
		if !ok {
			return LockedPackage{}, false
		}
		cur, found := g.RootInstance(firstName)
		if !found {
			return LockedPackage{}, false
		}
		for i := 1; i < len(parts); i++ {
			segName, _, ok := splitNodeModulesPath(parts[i])
			if !ok {
				if ValidatePackageName(parts[i]) == nil {
					segName = parts[i]
					ok = true
				}
			}
			if !ok {
				return LockedPackage{}, false
			}
			next, found := g.ResolveDependency(cur.InstanceID, segName)
			if !found {
				return LockedPackage{}, false
			}
			cur = next
		}
		return cur, true
	}
	return LockedPackage{}, false
}

// VirtualView returns the current immutable VirtualFSView snapshot for `#430`.
func (b *Bridge) VirtualView() VirtualFSView {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.graph
}

// Lockfile returns a defensive copy of the window's current lockfile.
func (b *Bridge) Lockfile() *Lockfile {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.lock.Clone()
}

// ListInstalled returns a deterministic summary of mounted packages (no network, no init).
func (b *Bridge) ListInstalled() LockfileSummary {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.lock.Summary()
}

// ListPackages implements mode.PackageLister, returning sorted direct root package names.
func (b *Bridge) ListPackages() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.lock == nil || len(b.lock.Roots) == 0 {
		return nil
	}
	out := make([]string, 0, len(b.lock.Roots))
	for name := range b.lock.Roots {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// Load implements mode.SourceLoader, serving verified bytes for BOTH:
//   - Canonical `#430` multi-version virtual paths (`/pkg/<reg>/<name>@<ver>-<sri>/...`)
//   - Root package paths (`/node_modules/<name>/...`) mapped to RootInstance(name)
func (b *Bridge) Load(virtualPath string) ([]byte, error) {
	if strings.ContainsRune(virtualPath, '\x00') || strings.ContainsRune(virtualPath, '\\') {
		return nil, fmt.Errorf("%w: invalid virtual path", mode.ErrInvalidSpecifier)
	}
	for _, seg := range strings.Split(virtualPath, "/") {
		if seg == ".." {
			return nil, fmt.Errorf("%w: path traversal forbidden", mode.ErrInvalidSpecifier)
		}
	}
	clean := path.Clean(virtualPath)

	b.mu.RLock()
	g := b.graph
	b.mu.RUnlock()
	if g == nil {
		return nil, mode.ErrModuleNotFound
	}

	// 1. Canonical multi-version virtual root (`/pkg/...`).
	if strings.HasPrefix(clean, "/pkg/") {
		data, err := g.ReadFile(clean)
		return mapBridgeLoadError(data, err)
	}

	// 2. Root `/node_modules/<pkgName>/<subpath>` compatibility mapping.
	if strings.HasPrefix(clean, "/node_modules/") {
		rest := strings.TrimPrefix(clean, "/node_modules/")
		pkgName, relPath, ok := splitNodeModulesPath(rest)
		if !ok {
			return nil, mode.ErrModuleNotFound
		}
		inst, found := g.RootInstance(pkgName)
		if !found {
			return nil, mode.ErrModuleNotFound
		}
		data, err := g.ReadFile(inst.VirtualRoot + "/" + relPath)
		return mapBridgeLoadError(data, err)
	}

	return nil, mode.ErrModuleNotFound
}

func splitNodeModulesPath(rest string) (pkgName, relPath string, ok bool) {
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

func mapBridgeLoadError(data []byte, err error) ([]byte, error) {
	if err == nil {
		return data, nil
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errIsDirectory) {
		return nil, mode.ErrModuleNotFound
	}
	if errors.Is(err, ErrTarballUnsafe) {
		return nil, fmt.Errorf("%w: %v", mode.ErrInvalidSpecifier, err)
	}
	return nil, err
}

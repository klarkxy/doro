// Package mode exposes the minimal host-facing runtime interface for doro mode.
//
// Stability: 0.x / unstable. This package currently exists as the narrow module
// boundary between the root doro CLI module (github.com/klarkxy/doro) and the
// internal runtime implementation (mode/internal/...). It does not yet provide
// a stable public Go SDK compatibility guarantee; signatures and types may
// evolve across 0.x releases.
//
// No JS engine types (moejs/moego) cross this package boundary.
package mode

import (
	"context"

	"github.com/klarkxy/doro/mode/internal/engine"
	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

// Status classifies the outcome of a Session.Submit call.
type Status = session.Status

const (
	StatusCompleted    Status = session.StatusCompleted
	StatusInvalidInput Status = session.StatusInvalidInput
	StatusSyntaxError  Status = session.StatusSyntaxError
	StatusRuntimeError Status = session.StatusRuntimeError
	StatusInterrupted  Status = session.StatusInterrupted
	StatusTimeout      Status = session.StatusTimeout
	StatusCanceled     Status = session.StatusCanceled
	StatusClosed       Status = session.StatusClosed
	StatusBusy         Status = session.StatusBusy
)

// Sentinel errors returned (wrapped in *Error) by Session.Submit and module registry helpers.
var (
	ErrSyntax              = session.ErrSyntax
	ErrRuntime             = session.ErrRuntime
	ErrInterrupted         = session.ErrInterrupted
	ErrTimeout             = session.ErrTimeout
	ErrCanceled            = session.ErrCanceled
	ErrClosed              = session.ErrClosed
	ErrBusy                = session.ErrBusy
	ErrAskCycle            = session.ErrAskCycle
	ErrMaxFloorDepth       = session.ErrMaxFloorDepth
	ErrModuleNotFound      = modules.ErrModuleNotFound
	ErrInvalidModuleName   = modules.ErrInvalidModuleName
	ErrInvalidSpecifier    = modules.ErrInvalidSpecifier
	ErrModuleAccessDenied  = modules.ErrModuleAccessDenied
	ErrModuleLimitExceeded = modules.ErrModuleLimitExceeded
	ErrUnsupportedFormat   = modules.ErrUnsupportedFormat
	ErrSubpathNotExported  = modules.ErrSubpathNotExported
)

// Default session physical safety valves, snapshot bounds, and output limits.
// Execution deadlines are owned by callers/frontends rather than Session.
const (
	DefaultInterruptGrace        = session.DefaultInterruptGrace
	DefaultMaxResultBytes        = session.DefaultMaxResultBytes
	DefaultMaxCallStackSize      = session.DefaultMaxCallStackSize
	DefaultMaxLogBytes           = session.DefaultMaxLogBytes
	DefaultMaxBackgroundLogBytes = session.DefaultMaxBackgroundLogBytes
	DefaultMaxFloorDepth         = session.DefaultMaxFloorDepth
	DefaultMaxVarSnapshotBytes   = session.DefaultMaxVarSnapshotBytes
	DefaultMaxTotalSnapshotBytes = session.DefaultMaxTotalSnapshotBytes
)

// Default CommonJS module loading limits per session.
const (
	DefaultMaxModuleDepth = modules.DefaultMaxModuleDepth
	DefaultMaxModules     = modules.DefaultMaxModules
	DefaultMaxTotalBytes  = modules.DefaultMaxTotalBytes
)

// Host-facing session, floor stack, introspection, snapshot, and diagnostic types (zero engine-type exposure).
type (
	StackFrame            = session.StackFrame
	Error                 = session.Error
	LogEntry              = session.LogEntry
	BackgroundActivity    = session.BackgroundActivity
	BorrowOptions         = session.BorrowOptions
	FloorFrameInfo        = session.FloorFrameInfo
	TurnEventKind         = session.TurnEventKind
	TurnEvent             = session.TurnEvent
	UnavailableCapability = session.UnavailableCapability
	MisuseHint            = session.MisuseHint
	SnapshotOptions       = session.SnapshotOptions
	BindingSnapshot       = session.BindingSnapshot
	LiveSnapshot          = session.LiveSnapshot
	Options               = session.Options
	Request               = session.Request
	Result                = session.Result
	Session               = session.Session
)

// Turn lifecycle event kinds emitted by Options.OnTurnEvent.
const (
	TurnEventStart TurnEventKind = session.TurnEventStart
	TurnEventEnd   TurnEventKind = session.TurnEventEnd
)

// Controlled module registry boundary types.
type (
	SourceLoader     = modules.SourceLoader
	OriginLoader     = modules.OriginLoader
	SourceLoaderFunc = modules.SourceLoaderFunc
	PackageLister    = modules.PackageLister
	PackageHelp      = modules.PackageHelp
	NativeModule     = modules.NativeModule
	Operation        = modules.Operation
	Capability       = modules.Capability
	ModuleInfo       = modules.ModuleInfo
	ModuleRegistry   = modules.Registry
	AvailableLister  = modules.AvailableLister
	StaticRegistry   = modules.StaticRegistry
	ModuleLimits     = modules.Limits
)

// New creates a new persistent JS Session.
func New(opts Options) (*Session, error) {
	return session.New(opts)
}

// Run executes one turn in an ephemeral Session (New -> Submit -> Close).
func Run(ctx context.Context, opts Options, req Request) (Result, error) {
	return session.Run(ctx, opts, req)
}

// ModuleCandidates returns an owned snapshot for host registry overlays.
// It preserves separate public native and package candidates for a name.
// Run off the VM loop: listing packages may do I/O. Use Capabilities for
// the resolved view. Neither function initializes CommonJS modules.
func ModuleCandidates(reg ModuleRegistry) []ModuleInfo {
	return engine.ModuleCandidates(reg)
}

// Capabilities lists public, host-supplied metadata without importing packages
// or invoking tools. Call off the VM loop, as enumerating packages may do I/O.
func Capabilities(reg ModuleRegistry) []Capability {
	return engine.Capabilities(reg)
}

// VisibleModuleName checks the syntax and redaction policy used by ordinary
// window help. It does not check registration or the separate search ID budget.
func VisibleModuleName(name string, redact func(string) string) bool {
	return engine.VisibleModuleName(name, redact)
}

// VisibleCapabilityID checks a static operation using the same visibility
// rules as help.search, without calling a module's Discover callback.
func VisibleCapabilityID(module string, op Operation, redact func(string) string) (string, bool) {
	return engine.VisibleCapabilityID(module, op, redact)
}

// VisibleModuleID checks whether a selected public candidate has a usable
// window help ID. The caller remains responsible for registry visibility.
func VisibleModuleID(info ModuleInfo, redact func(string) string) (string, bool) {
	return engine.VisibleModuleID(info, redact)
}

// HasNative checks current registration without copying static exports.
// Like LookupNative it does not enforce a public listing. For discovery,
// check only names already published by ModuleCandidates.
func HasNative(reg ModuleRegistry, name string) bool {
	mod, ok := modules.LookupCatalogNative(reg, name)
	return ok && mod != nil
}

// NewStaticRegistry creates an empty in-memory controlled module registry.
func NewStaticRegistry(loader SourceLoader) *StaticRegistry {
	return modules.NewStaticRegistry(loader)
}

// LoadSourceWithOrigin lets registry overlays forward optional reload support
// without changing the source identity or granting it to ordinary loaders.
func LoadSourceWithOrigin(reg ModuleRegistry, virtualPath string) ([]byte, string, error) {
	return modules.LoadSourceWithOrigin(reg, virtualPath)
}

// HasInMemoryPackage reports whether bare require(pkgName) on reg resolves to
// an in-memory package registered on an underlying *StaticRegistry reached only
// via explicit UnwrapModuleSources() delegation, never touching external loaders.
func HasInMemoryPackage(reg ModuleRegistry, pkgName string) bool {
	return modules.HasInMemoryPackage(reg, pkgName)
}

// ResolveVirtualPath resolves a CommonJS path inside pure POSIX virtual space rooted at "/".
func ResolveVirtualPath(base, target string) string {
	return modules.ResolveVirtualPath(base, target)
}

// Package npmpkg implements controlled npm registry discovery, zero-dependency
// semver range resolution, SRI-verified tarball extraction, cross-window
// content-addressed caching, and deterministic multi-version lockfiles (#40, #41).
//
// Security invariants:
//   - Zero external node/npm subprocesses; 100% pure Go (CGO_ENABLED=0).
//   - Lifecycle scripts (preinstall/install/postinstall/prepare), gypfile, and
//     native .node addons are rejected before installation.
//   - Private package names/scopes never query or fall back to public registries.
//   - Auth tokens are read from configured environment variables at request time
//     and are never written to disk caches, lockfiles, or error messages.
package npmpkg

import (
	"errors"
	"fmt"
)

// Machine-readable error codes for npm discovery, resolution, caching, and replay.
const (
	CodeInvalidSpec          = "ERR_NPM_INVALID_SPEC"
	CodePrivateBlocked       = "ERR_NPM_PRIVATE_BLOCKED"
	CodeOffline              = "ERR_NPM_OFFLINE"
	CodeNotFound             = "ERR_NPM_NOT_FOUND"
	CodeUnsupportedLifecycle = "ERR_NPM_UNSUPPORTED_LIFECYCLE"
	CodeUnsupportedNative    = "ERR_NPM_UNSUPPORTED_NATIVE"
	CodeIntegrityMismatch    = "ERR_NPM_INTEGRITY_MISMATCH"
	CodeTarballUnsafe        = "ERR_NPM_TARBALL_UNSAFE"
	CodeBudgetExceeded       = "ERR_NPM_BUDGET_EXCEEDED"
	CodeLockCorrupt          = "ERR_NPM_LOCK_CORRUPT"
	CodeCacheMissing         = "ERR_NPM_CACHE_MISSING"
	CodeApprovalDenied       = "ERR_NPM_APPROVAL_DENIED"
	CodeRevoked              = "ERR_NPM_REVOKED"
	CodeSemverInvalid        = "ERR_NPM_SEMVER_INVALID"
	CodeCanceled             = "ERR_NPM_CANCELED"
	CodeRegistryHTTP         = "ERR_NPM_REGISTRY_HTTP"
)

// Sentinel errors for errors.Is checks across host/runtime boundaries.
var (
	ErrInvalidSpec          = errors.New("npmpkg: invalid package specifier")
	ErrPrivateBlocked       = errors.New("npmpkg: private package blocked from public registry")
	ErrOffline              = errors.New("npmpkg: network access disabled in offline mode")
	ErrNotFound             = errors.New("npmpkg: package or version not found")
	ErrUnsupportedLifecycle = errors.New("npmpkg: package requires unsupported lifecycle scripts")
	ErrUnsupportedNative    = errors.New("npmpkg: package contains unsupported native addon or gypfile")
	ErrIntegrityMismatch    = errors.New("npmpkg: SRI integrity verification failed")
	ErrTarballUnsafe        = errors.New("npmpkg: unsafe tarball archive entry")
	ErrBudgetExceeded       = errors.New("npmpkg: resource or size budget exceeded")
	ErrLockCorrupt          = errors.New("npmpkg: lockfile or cached artifact is invalid or corrupted")
	ErrCacheMissing         = errors.New("npmpkg: locked package missing from local cache")
	ErrApprovalDenied       = errors.New("npmpkg: package install or mount denied by approval policy")
	ErrRevoked              = errors.New("npmpkg: package authorization revoked before publication")
	ErrSemverInvalid        = errors.New("npmpkg: invalid semver version or range")
)

// PackageError carries structured, credential-free diagnostics for npmpkg failures.
type PackageError struct {
	Code       string
	Package    string
	Version    string
	RegistryID string
	Detail     string
	Err        error
}

func (e *PackageError) Error() string {
	if e == nil {
		return "<nil>"
	}
	target := e.Package
	if target != "" && e.Version != "" {
		target += "@" + e.Version
	}
	switch {
	case target != "" && e.Detail != "":
		return fmt.Sprintf("%s (%s): %s", e.Code, target, e.Detail)
	case target != "" && e.Err != nil:
		return fmt.Sprintf("%s (%s): %v", e.Code, target, e.Err)
	case e.Detail != "":
		return fmt.Sprintf("%s: %s", e.Code, e.Detail)
	case e.Err != nil:
		return fmt.Sprintf("%s: %v", e.Code, e.Err)
	default:
		return e.Code
	}
}

func (e *PackageError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func newPkgErr(code string, sentinel error, pkg, ver, regID, detail string) *PackageError {
	return &PackageError{
		Code:       code,
		Package:    pkg,
		Version:    ver,
		RegistryID: regID,
		Detail:     detail,
		Err:        sentinel,
	}
}

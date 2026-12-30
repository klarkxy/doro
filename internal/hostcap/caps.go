// Package hostcap defines doro's orthogonal host capability model (HostCaps)
// and builds neutral, positively registered host modules (fs, node:fs,
// node:fs/promises, doro/edit, doro/grep, workspace, exec, $, process, and
// Node.js stdlib built-ins) and their global convenience shortcuts.
package hostcap

import "github.com/klarkxy/doro/internal/hostcap/capstate"

var (
	// ErrInvalidHostCap indicates a malformed, empty, unknown, or invalid host
	// capability specification (including unsupported names such as "all" or
	// combining "none" with other capabilities).
	ErrInvalidHostCap = capstate.ErrInvalidHostCap

	// ErrHostCapRequiresTrustMode indicates requested host capabilities cannot
	// be built without --trust-mode.
	ErrHostCapRequiresTrustMode = capstate.ErrHostCapRequiresTrustMode
)

// FSAccess selects the filesystem capability level mounted into a window.
type FSAccess = capstate.FSAccess

const (
	// FSNone mounts no filesystem module.
	FSNone = capstate.FSNone
	// FSRead mounts read-only filesystem inspection (fs:read).
	FSRead = capstate.FSRead
	// FSReadWrite mounts full filesystem operations (fs).
	FSReadWrite = capstate.FSReadWrite
)

// HostCaps describes the optional built-in host capabilities granted to a window.
type HostCaps = capstate.HostCaps

// None returns the zero HostCaps (no optional built-in host capabilities).
func None() HostCaps { return capstate.None() }

// ReadOnly returns HostCaps with read-only filesystem inspection (fs:read).
func ReadOnly() HostCaps { return capstate.ReadOnly() }

// FullLocal returns the standard local host capability set (fs, exec, env).
func FullLocal() HostCaps { return capstate.FullLocal() }

// CanonicalCombinations returns all 9 normalized valid HostCaps combinations in
// deterministic order.
func CanonicalCombinations() []HostCaps { return capstate.CanonicalCombinations() }

// Parse parses a comma-separated capability specification into a normalized HostCaps.
func Parse(raw string) (HostCaps, error) { return capstate.Parse(raw) }

// ParseSpecs parses one or more CLI capability specifications and merges them
// into a single normalized HostCaps.
func ParseSpecs(specs []string) (HostCaps, error) { return capstate.ParseSpecs(specs) }

// ParseList parses a structured list of capability names (e.g. from JSON config).
func ParseList(names []string) (HostCaps, error) { return capstate.ParseList(names) }

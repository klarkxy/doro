// Package hostcap defines doro's orthogonal host capability model (HostCaps)
// and builds neutral, positively registered host modules (fs, workspace, exec,
// $, process) and their global convenience shortcuts.
package hostcap

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalidHostCap indicates a malformed, empty, unknown, or invalid host
	// capability specification (including unsupported names such as "all" or
	// combining "none" with other capabilities).
	ErrInvalidHostCap = errors.New("invalid host capability")

	// ErrHostCapRequiresTrustMode indicates requested host capabilities cannot
	// be built without --trust-mode.
	ErrHostCapRequiresTrustMode = errors.New("host capability requires --trust-mode")
)

// FSAccess selects the filesystem capability level mounted into a window.
type FSAccess uint8

const (
	// FSNone mounts no filesystem module.
	FSNone FSAccess = iota
	// FSRead mounts read-only filesystem inspection (read, list, grep, glob, stat).
	FSRead
	// FSReadWrite mounts full filesystem operations (FSRead plus write, edit, remove).
	FSReadWrite
)

// String returns the canonical token for FSAccess ("none", "fs:read", or "fs").
func (a FSAccess) String() string {
	switch a {
	case FSNone:
		return "none"
	case FSRead:
		return "fs:read"
	case FSReadWrite:
		return "fs"
	default:
		return fmt.Sprintf("FSAccess(%d)", a)
	}
}

// Valid reports whether a is a known FSAccess level.
func (a FSAccess) Valid() bool {
	return a <= FSReadWrite
}

// HostCaps describes the optional built-in host capabilities granted to a window.
//
// Normalization rules:
//   - Exec unilaterally implies Env (Exec => Env).
//   - FSReadWrite ("fs") covers FSRead ("fs:read").
//   - "none" must be standalone and represents the zero HostCaps.
//   - Empty items, unknown names, and "all" are rejected.
//
// Because FS has 3 states (none / fs:read / fs) and (Exec, Env) has 3 valid
// normalized states (neither / env / exec+env), there are exactly 9 canonical
// combinations.
type HostCaps struct {
	FS   FSAccess
	Exec bool
	Env  bool
}

// None returns the zero HostCaps (no optional built-in host capabilities).
func None() HostCaps {
	return HostCaps{}
}

// ReadOnly returns HostCaps with read-only filesystem inspection (fs:read).
func ReadOnly() HostCaps {
	return HostCaps{FS: FSRead}
}

// FullLocal returns the standard local host capability set (fs, exec, env).
func FullLocal() HostCaps {
	return HostCaps{FS: FSReadWrite, Exec: true, Env: true}
}

// CanonicalCombinations returns all 9 normalized valid HostCaps combinations in
// deterministic order.
func CanonicalCombinations() []HostCaps {
	fsLevels := []FSAccess{FSNone, FSRead, FSReadWrite}
	procStates := []struct {
		exec bool
		env  bool
	}{
		{false, false},
		{false, true},
		{true, true},
	}
	out := make([]HostCaps, 0, len(fsLevels)*len(procStates))
	for _, fsLevel := range fsLevels {
		for _, ps := range procStates {
			out = append(out, HostCaps{
				FS:   fsLevel,
				Exec: ps.exec,
				Env:  ps.env,
			})
		}
	}
	return out
}

// Validate checks that c holds valid enum values.
func (c HostCaps) Validate() error {
	if !c.FS.Valid() {
		return fmt.Errorf("%w: invalid filesystem access level %d", ErrInvalidHostCap, c.FS)
	}
	return nil
}

// Normalize returns the canonical form of c (Exec implies Env).
func (c HostCaps) Normalize() HostCaps {
	if c.Exec {
		c.Env = true
	}
	return c
}

// Equal reports whether c and other represent the same normalized capability set.
func (c HostCaps) Equal(other HostCaps) bool {
	return c.Normalize() == other.Normalize()
}

// IsEmpty reports whether no optional host capabilities are enabled.
func (c HostCaps) IsEmpty() bool {
	n := c.Normalize()
	return n.FS == FSNone && !n.Exec && !n.Env
}

// HasFS reports whether any filesystem module (fs:read or fs) is enabled.
func (c HostCaps) HasFS() bool {
	return c.FS == FSRead || c.FS == FSReadWrite
}

// HasFSRead reports whether filesystem reading is enabled.
func (c HostCaps) HasFSRead() bool {
	return c.HasFS()
}

// HasFSWrite reports whether mutating filesystem operations (write/edit/remove) are enabled.
func (c HostCaps) HasFSWrite() bool {
	return c.FS == FSReadWrite
}

// HasWorkspace reports whether the neutral workspace module ({ cd, pwd }) is mounted.
func (c HostCaps) HasWorkspace() bool {
	return c.HasFS() || c.Exec
}

// HasProcess reports whether the process module is mounted for this capability set
// and entrypoint mode (ModeRun always mounts process; non-run mounts it iff Env/Exec).
func (c HostCaps) HasProcess(runMode bool) bool {
	return runMode || c.Normalize().Env
}

// NativeModules returns the sorted public native module names mounted for c
// (subset of "exec", "fs", "workspace").
func (c HostCaps) NativeModules() []string {
	n := c.Normalize()
	var out []string
	if n.Exec {
		out = append(out, "exec")
	}
	if n.HasFS() {
		out = append(out, "fs")
	}
	if n.HasWorkspace() {
		out = append(out, "workspace")
	}
	return out
}

// PackageModules returns the sorted built-in virtual CommonJS package names
// mounted for c and runMode (subset of "$", "process").
func (c HostCaps) PackageModules(runMode bool) []string {
	n := c.Normalize()
	var out []string
	if n.Exec {
		out = append(out, "$")
	}
	if n.HasProcess(runMode) {
		out = append(out, "process")
	}
	return out
}

// IsReadOnlyFSOnly reports whether ONLY read-only filesystem access is enabled
// (no writes, no exec, no env).
func (c HostCaps) IsReadOnlyFSOnly() bool {
	n := c.Normalize()
	return n.FS == FSRead && !n.Exec && !n.Env
}

// RequiresTrustMode reports whether c exposes mutating filesystem access, command
// execution, or host environment access that requires --trust-mode in v0.1.
func (c HostCaps) RequiresTrustMode() bool {
	n := c.Normalize()
	return n.FS == FSReadWrite || n.Exec || n.Env
}

// TrustRequiredNames returns the subset of canonical capability names in c that
// require --trust-mode.
func (c HostCaps) TrustRequiredNames() []string {
	n := c.Normalize()
	var out []string
	if n.FS == FSReadWrite {
		out = append(out, "fs")
	}
	if n.Exec {
		out = append(out, "exec")
	}
	if n.Env {
		out = append(out, "env")
	}
	return out
}

// Names returns the normalized, canonical slice of capability names in stable order:
// ["fs" | "fs:read", "exec", "env"]. Empty HostCaps returns a non-nil empty slice []string{}.
func (c HostCaps) Names() []string {
	n := c.Normalize()
	out := make([]string, 0, 3)
	switch n.FS {
	case FSRead:
		out = append(out, "fs:read")
	case FSReadWrite:
		out = append(out, "fs")
	}
	if n.Exec {
		out = append(out, "exec")
	}
	if n.Env {
		out = append(out, "env")
	}
	return out
}

// String formats c as a comma-separated normalized capability string, or "none"
// when no optional host capabilities are enabled.
func (c HostCaps) String() string {
	names := c.Names()
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ",")
}

// Parse parses a comma-separated capability specification (such as "fs:read",
// "fs,exec", or "none") into a normalized HostCaps.
//
// Empty input, empty segments, unknown names, "all", and combining "none" with
// any other item are rejected with ErrInvalidHostCap.
func Parse(raw string) (HostCaps, error) {
	if strings.TrimSpace(raw) == "" {
		return HostCaps{}, fmt.Errorf("%w: capability specification must not be empty", ErrInvalidHostCap)
	}
	parts := strings.Split(raw, ",")
	return parseTokens(parts)
}

// ParseSpecs parses one or more CLI capability specifications (each optionally
// comma-separated) and merges them into a single normalized HostCaps.
//
// Empty specs slice or any empty segment is rejected. "none" must appear alone
// across the entire merged specification.
func ParseSpecs(specs []string) (HostCaps, error) {
	if len(specs) == 0 {
		return HostCaps{}, fmt.Errorf("%w: capability specification must not be empty", ErrInvalidHostCap)
	}
	var tokens []string
	for _, raw := range specs {
		if strings.TrimSpace(raw) == "" {
			return HostCaps{}, fmt.Errorf("%w: empty capability specification", ErrInvalidHostCap)
		}
		tokens = append(tokens, strings.Split(raw, ",")...)
	}
	return parseTokens(tokens)
}

// ParseList parses a structured list of capability names (e.g. from JSON config).
// An empty list represents explicitly cleared host capabilities (HostCaps{}).
// Each entry must be a single capability name without commas; empty entries,
// unknown names, "all", and combining "none" with any other entry are rejected.
func ParseList(names []string) (HostCaps, error) {
	if len(names) == 0 {
		return HostCaps{}, nil
	}
	for _, raw := range names {
		if strings.Contains(raw, ",") {
			return HostCaps{}, fmt.Errorf("%w: %q must be a single capability name (split comma-separated items into separate array elements)", ErrInvalidHostCap, strings.TrimSpace(raw))
		}
	}
	return parseTokens(names)
}

func parseTokens(tokens []string) (HostCaps, error) {
	if len(tokens) == 0 {
		return HostCaps{}, fmt.Errorf("%w: capability specification must not be empty", ErrInvalidHostCap)
	}
	var caps HostCaps
	hasNone := false
	for _, raw := range tokens {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			return HostCaps{}, fmt.Errorf("%w: empty capability name", ErrInvalidHostCap)
		}
		switch tok {
		case "none":
			hasNone = true
		case "fs:read":
			if caps.FS < FSRead {
				caps.FS = FSRead
			}
		case "fs":
			caps.FS = FSReadWrite
		case "exec":
			caps.Exec = true
		case "env":
			caps.Env = true
		default:
			if strings.EqualFold(tok, "all") {
				return HostCaps{}, fmt.Errorf("%w: %q is not supported; list explicit capabilities (fs:read, fs, exec, env, or none)", ErrInvalidHostCap, tok)
			}
			return HostCaps{}, fmt.Errorf("%w: unknown capability %q (valid: fs:read, fs, exec, env, none)", ErrInvalidHostCap, tok)
		}
	}
	if hasNone && len(tokens) > 1 {
		return HostCaps{}, fmt.Errorf("%w: %q must be used standalone and cannot be combined with other capabilities", ErrInvalidHostCap, "none")
	}
	return caps.Normalize(), nil
}

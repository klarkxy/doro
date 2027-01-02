// Package envutil provides shared child-process environment recursion-guard
// helpers and cross-platform executable lookup (PATH / PATHEXT) shared across
// hostcap, nodestdlib, and mcpbridge.
package envutil

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/klarkxy/doro/internal/secrets"
)

// DefaultWindowsPathExt is the fallback PATHEXT list used on Windows when
// PATHEXT is unset or blank.
const DefaultWindowsPathExt = ".COM;.EXE;.BAT;.CMD"

// PreserveInheritedNestingEnv strips any per-command override of DORO_NESTED /
// DORO_NESTING_DEPTH and restores the inherited pre-override markers so a
// command's temporary env override can never clear DORO_NESTED or lower depth.
// Uses secrets.IsProtectedInternalEnvVar (exact non-trimmed case-insensitive
// comparison) so ordinary env vars with surrounding whitespace remain overridable
// and subject to secret validation/scrubbing.
func PreserveInheritedNestingEnv(merged, inherited []string) []string {
	out := make([]string, 0, len(merged)+2)
	for _, entry := range merged {
		if k, _, ok := strings.Cut(entry, "="); ok && secrets.IsProtectedInternalEnvVar(k) {
			continue
		}
		out = append(out, entry)
	}
	for _, entry := range inherited {
		if k, _, ok := strings.Cut(entry, "="); ok && secrets.IsProtectedInternalEnvVar(k) {
			out = append(out, entry)
		}
	}
	return out
}

// DefaultNestedChildEnv provides fallback recursion-guard env markers
// (DORO_NESTED=1 and incremented DORO_NESTING_DEPTH) when a caller does not
// supply a custom ChildEnv builder.
func DefaultNestedChildEnv(base []string) []string {
	depth := 0
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "DORO_NESTING_DEPTH") {
			if d, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && d > depth {
				depth = d
			} else if strings.TrimSpace(v) != "" {
				depth = max(depth, 1)
			}
		} else if strings.EqualFold(k, "DORO_NESTED") && strings.TrimSpace(v) != "" && v != "0" && !strings.EqualFold(v, "false") {
			depth = max(depth, 1)
		}
	}
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && secrets.IsProtectedInternalEnvVar(k) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "DORO_NESTED=1", "DORO_NESTING_DEPTH="+strconv.Itoa(depth+1))
	return out
}

// HasPathSeparator reports whether name contains an OS path separator
// ('/' on Unix; '/' or '\' on Windows). On Unix, '\' is a valid filename
// character and must not bypass PATH lookup into the current working directory.
func HasPathSeparator(name string) bool {
	return HasPathSeparatorForOS(name, runtime.GOOS)
}

// HasPathSeparatorForOS reports whether name contains a path separator for goos.
func HasPathSeparatorForOS(name, goos string) bool {
	if goos == "windows" {
		return strings.ContainsAny(name, `/\`)
	}
	return strings.ContainsRune(name, '/')
}

// LookupEnvInSlice looks up key in a KEY=VALUE slice, returning the last entry
// matching key (case-insensitively on Windows).
func LookupEnvInSlice(env []string, key string) (string, bool) {
	caseFold := runtime.GOOS == "windows"
	for i := len(env) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(env[i], "=")
		if !ok {
			continue
		}
		if (caseFold && strings.EqualFold(k, key)) || (!caseFold && k == key) {
			return v, true
		}
	}
	return "", false
}

// WindowsPathExts parses a semicolon-delimited PATHEXT value into normalized
// dot-prefixed extensions, falling back to DefaultWindowsPathExt when blank.
func WindowsPathExts(pathExt string) []string {
	if strings.TrimSpace(pathExt) == "" {
		pathExt = DefaultWindowsPathExt
	}
	var exts []string
	for _, e := range strings.Split(pathExt, ";") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		exts = append(exts, e)
	}
	return exts
}

// LookupCommand resolves cmdName against absolute PATH entries (skipping empty
// or relative PATH entries to preserve Go's os/exec.ErrDot protection against
// workspace-planted executable hijacking), Windows PATHEXT, and cwdAbs.
// Returns (resolvedPath, statErrCode) where statErrCode is "", "ENOENT", or "EACCES".
func LookupCommand(cmdName, cwdAbs string, getenv func(string) (string, bool)) (string, string) {
	if strings.TrimSpace(cmdName) == "" {
		return "", "ENOENT"
	}
	hasSep := HasPathSeparator(cmdName)
	if runtime.GOOS == "windows" {
		pathExt, _ := getenv("PATHEXT")
		exts := WindowsPathExts(pathExt)
		findWin := func(base string) (string, string) {
			sawDir := false
			if filepath.Ext(base) != "" {
				if fi, err := os.Stat(base); err == nil {
					if !fi.IsDir() {
						return base, ""
					}
					sawDir = true
				}
			}
			for _, ext := range exts {
				cand := base + ext
				if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
					return cand, ""
				}
			}
			if sawDir {
				return "", "EACCES"
			}
			return "", "ENOENT"
		}
		if hasSep || filepath.VolumeName(cmdName) != "" {
			base := cmdName
			if !filepath.IsAbs(base) {
				if cwdAbs != "" {
					base = filepath.Join(cwdAbs, base)
				} else if abs, err := filepath.Abs(base); err == nil {
					base = abs
				}
			}
			return findWin(base)
		}
		pathVal, ok := getenv("PATH")
		if !ok || strings.TrimSpace(pathVal) == "" {
			return "", "ENOENT"
		}
		for _, dir := range filepath.SplitList(pathVal) {
			if dir == "" || !filepath.IsAbs(dir) {
				continue
			}
			if found, _ := findWin(filepath.Join(dir, cmdName)); found != "" {
				return found, ""
			}
		}
		return "", "ENOENT"
	}

	// Unix: resolve explicit relative/absolute paths or search absolute PATH dirs.
	checkUnix := func(p string) (string, string) {
		fi, err := os.Stat(p)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return "", "EACCES"
			}
			return "", "ENOENT"
		}
		if fi.IsDir() {
			return "", "EACCES"
		}
		if fi.Mode().Perm()&0o111 == 0 {
			return "", "EACCES"
		}
		return p, ""
	}
	if hasSep {
		base := cmdName
		if !filepath.IsAbs(base) {
			if cwdAbs != "" {
				base = filepath.Join(cwdAbs, base)
			} else if abs, err := filepath.Abs(base); err == nil {
				base = abs
			}
		}
		return checkUnix(base)
	}
	pathVal, ok := getenv("PATH")
	if !ok || strings.TrimSpace(pathVal) == "" {
		return "", "ENOENT"
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		if found, _ := checkUnix(filepath.Join(dir, cmdName)); found != "" {
			return found, ""
		}
	}
	return "", "ENOENT"
}

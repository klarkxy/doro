package plugins

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Containment errors returned when a plugin path escapes its package root.
var (
	ErrPathOutsideRoot = errors.New("path escapes plugin root")
	ErrInvalidRelPath  = errors.New("invalid plugin-relative path")
)

const maxLinkHops = 40

// ResolvePluginRoot returns the canonical absolute filesystem root of a plugin directory.
func ResolvePluginRoot(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", ErrInvalidRelPath
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(realRoot)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("plugin root %q is not a directory", dir)
	}
	return realRoot, nil
}

// ContainPath validates that rel is a safe plugin-relative path staying strictly
// inside rootDir after both lexical cleaning and symlink/junction resolution (§4.1).
// When requireDotSlash is true, rel must begin with "./".
func ContainPath(rootDir, rel string, requireDotSlash bool) (string, error) {
	if rel == "" || strings.ContainsRune(rel, '\x00') {
		return "", ErrInvalidRelPath
	}
	if requireDotSlash && !strings.HasPrefix(rel, "./") {
		return "", fmt.Errorf("%w: must begin with './': %q", ErrInvalidRelPath, rel)
	}
	if isAbsoluteOrDrivePath(rel) {
		return "", fmt.Errorf("%w: absolute path %q", ErrPathOutsideRoot, rel)
	}
	norm := strings.ReplaceAll(rel, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: traversal segment in %q", ErrPathOutsideRoot, rel)
		}
	}
	cleanSlash := path.Clean(norm)
	if cleanSlash == ".." || strings.HasPrefix(cleanSlash, "../") || strings.HasPrefix(cleanSlash, "/") {
		return "", fmt.Errorf("%w: %q", ErrPathOutsideRoot, rel)
	}
	if rootDir == "" {
		// Virtual FS mode (no OS root): lexical containment already verified.
		return cleanSlash, nil
	}
	realRoot, err := ResolvePluginRoot(rootDir)
	if err != nil {
		return "", err
	}
	return resolveWithinRoot(realRoot, cleanSlash)
}

// ContainExistingFile checks that an existing file or directory inside rootDir does not escape via symlinks or junctions.
func ContainExistingFile(rootDir, rel string) (string, error) {
	resolved, err := ContainPath(rootDir, rel, false)
	if err != nil {
		return "", err
	}
	if rootDir == "" {
		return resolved, nil
	}
	if _, err := os.Stat(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// ContainPluginRootExpr validates an Agent Plugins command or cwd field that may
// start with "./", "${PLUGIN_ROOT}", "${PLUGIN_ROOT}/", or "${PLUGIN_DATA}".
// Plain executable tokens (like "doro" or "node") without path separators return ("", nil)
// when allowBareCommand is true.
func ContainPluginRootExpr(rootDir, expr string, allowBareCommand bool) (string, error) {
	if expr == "" || strings.ContainsRune(expr, '\x00') {
		return "", ErrInvalidRelPath
	}
	if expr == "${PLUGIN_DATA}" || strings.HasPrefix(expr, "${PLUGIN_DATA}/") {
		rest := strings.TrimPrefix(expr, "${PLUGIN_DATA}")
		if rest != "" {
			if _, err := ContainPath("", "."+rest, true); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	if expr == "${PLUGIN_ROOT}" {
		if rootDir == "" {
			return ".", nil
		}
		return ResolvePluginRoot(rootDir)
	}
	if strings.HasPrefix(expr, "${PLUGIN_ROOT}/") {
		rel := "./" + strings.TrimPrefix(expr, "${PLUGIN_ROOT}/")
		return ContainPath(rootDir, rel, true)
	}
	if strings.HasPrefix(expr, "./") {
		return ContainPath(rootDir, expr, true)
	}
	// Reject explicit traversal or absolute paths in package command/cwd fields.
	if strings.HasPrefix(expr, "../") || expr == ".." || isAbsoluteOrDrivePath(expr) {
		return "", fmt.Errorf("%w: %q", ErrPathOutsideRoot, expr)
	}
	if allowBareCommand && !strings.ContainsAny(expr, "/\\") {
		return "", nil
	}
	return "", fmt.Errorf("%w: %q", ErrInvalidRelPath, expr)
}

func isAbsoluteOrDrivePath(p string) bool {
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return true
	}
	if filepath.VolumeName(p) != "" {
		return true
	}
	// Guard Windows drive prefix like "C:foo" even on non-Windows hosts.
	if len(p) >= 2 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' {
		return true
	}
	return false
}

// resolveWithinRoot walks cleanSlash segment by segment under realRoot in OS resolution order,
// expanding both symlinks and Windows directory junctions/reparse points via os.Readlink
// before resolving any subsequent ".." segments, and rejecting any hop that leaves realRoot.
func resolveWithinRoot(realRoot, cleanSlash string) (string, error) {
	if cleanSlash == "." || cleanSlash == "" {
		return realRoot, nil
	}
	queue := strings.Split(cleanSlash, "/")
	cur := realRoot
	hops := 0

	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			parent := filepath.Dir(cur)
			if cur == realRoot || !withinDir(realRoot, parent) {
				return "", fmt.Errorf("%w: link target escapes root for %q", ErrPathOutsideRoot, cleanSlash)
			}
			cur = parent
			continue
		}
		next := filepath.Join(cur, seg)
		if !withinDir(realRoot, next) {
			return "", fmt.Errorf("%w: %q", ErrPathOutsideRoot, cleanSlash)
		}
		// os.Readlink resolves both symlinks and Windows NTFS junctions/mount points.
		if linkTarget, err := os.Readlink(next); err == nil {
			hops++
			if hops > maxLinkHops {
				return "", fmt.Errorf("%w: too many symlink hops", ErrPathOutsideRoot)
			}
			// Strip Windows extended-length prefix if returned by Readlink on junctions.
			linkTarget = strings.TrimPrefix(linkTarget, `\??\`)
			if filepath.IsAbs(linkTarget) || isAbsoluteOrDrivePath(linkTarget) {
				// Evaluate symlinks before lexical Clean so nested links + ".." follow OS semantics.
				resolved := linkTarget
				if evaled, err := filepath.EvalSymlinks(linkTarget); err == nil {
					resolved = evaled
				} else {
					resolved = filepath.Clean(linkTarget)
				}
				if !withinDir(realRoot, resolved) {
					return "", fmt.Errorf("%w: link resolves outside root for %q", ErrPathOutsideRoot, cleanSlash)
				}
				relTarget, err := filepath.Rel(realRoot, resolved)
				if err != nil {
					return "", fmt.Errorf("%w: link escapes root for %q", ErrPathOutsideRoot, cleanSlash)
				}
				cur = realRoot
				if relTarget != "." {
					prefix := strings.Split(filepath.ToSlash(relTarget), "/")
					queue = append(prefix, queue...)
				}
				continue
			}
			// Relative link target: prepend its segments to queue so nested links
			// and any ".." segments are resolved in OS order relative to cur.
			relLink := linkTarget
			if filepath.Separator == '\\' {
				relLink = strings.ReplaceAll(relLink, "\\", "/")
			}
			prefix := strings.Split(relLink, "/")
			queue = append(prefix, queue...)
			continue
		}
		cur = next
	}

	if evaled, err := filepath.EvalSymlinks(cur); err == nil {
		if !withinDir(realRoot, evaled) {
			return "", fmt.Errorf("%w: target resolves outside root for %q", ErrPathOutsideRoot, cleanSlash)
		}
		return evaled, nil
	}
	if !withinDir(realRoot, cur) {
		return "", fmt.Errorf("%w: %q", ErrPathOutsideRoot, cleanSlash)
	}
	return cur, nil
}

func withinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

package plugins

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/klarkxy/doro/internal/pathguard"
)

// Containment errors returned when a plugin path escapes its package root.
var (
	ErrPathOutsideRoot = errors.New("path escapes plugin root")
	ErrInvalidRelPath  = errors.New("invalid plugin-relative path")
)

// ResolvePluginRoot returns the canonical absolute filesystem root of a plugin directory.
func ResolvePluginRoot(dir string) (string, error) {
	realRoot, err := pathguard.ResolveRoot(dir)
	if err != nil {
		var re *pathguard.RootError
		if errors.As(err, &re) {
			switch re.Stage {
			case pathguard.RootStageEmpty:
				return "", ErrInvalidRelPath
			case pathguard.RootStageAbs, pathguard.RootStageEvalSymlinks, pathguard.RootStageStat:
				return "", re.Cause
			case pathguard.RootStageNotDir:
				return "", fmt.Errorf("plugin root %q is not a directory", dir)
			}
		}
		return "", err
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
	if pathguard.IsAbsoluteOrDrivePath(rel) {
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
	resolved, err := pathguard.WalkContained(realRoot, cleanSlash)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPathOutsideRoot, err)
	}
	return resolved, nil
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
	if strings.HasPrefix(expr, "../") || expr == ".." || pathguard.IsAbsoluteOrDrivePath(expr) {
		return "", fmt.Errorf("%w: %q", ErrPathOutsideRoot, expr)
	}
	if allowBareCommand && !strings.ContainsAny(expr, "/\\") {
		return "", nil
	}
	return "", fmt.Errorf("%w: %q", ErrInvalidRelPath, expr)
}

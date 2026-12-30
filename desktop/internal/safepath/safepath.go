package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxLinkHops = 40

// Containment errors returned by WalkContained.
var (
	ErrPathEscapesRoot = errors.New("path escapes root")
	ErrTooManyLinkHops = errors.New("too many symlink hops")
)

// RootStage identifies which canonicalization step failed in ResolveRoot.
type RootStage string

const (
	RootStageEmpty        RootStage = "empty"
	RootStageAbs          RootStage = "abs"
	RootStageEvalSymlinks RootStage = "eval_symlinks"
	RootStageStat         RootStage = "stat"
	RootStageNotDir       RootStage = "not_dir"
)

// RootError describes a failure during ResolveRoot along with the failing stage
// and any underlying filesystem error.
type RootError struct {
	Stage RootStage
	Dir   string
	Cause error
}

func (e *RootError) Error() string {
	switch e.Stage {
	case RootStageEmpty:
		return "root directory is empty"
	case RootStageNotDir:
		return fmt.Sprintf("root %q is not a directory", e.Dir)
	default:
		if e.Cause != nil {
			return fmt.Sprintf("resolve root %q (%s): %v", e.Dir, e.Stage, e.Cause)
		}
		return fmt.Sprintf("resolve root %q (%s)", e.Dir, e.Stage)
	}
}

func (e *RootError) Unwrap() error {
	return e.Cause
}

// ResolveRoot canonicalizes dir into an existing, symlink-resolved directory path.
// On failure it returns a *RootError identifying the failing stage and underlying cause.
func ResolveRoot(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", &RootError{Stage: RootStageEmpty, Dir: dir}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", &RootError{Stage: RootStageAbs, Dir: dir, Cause: err}
	}
	realRoot, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", &RootError{Stage: RootStageEvalSymlinks, Dir: dir, Cause: err}
	}
	info, err := os.Stat(realRoot)
	if err != nil {
		return "", &RootError{Stage: RootStageStat, Dir: dir, Cause: err}
	}
	if !info.IsDir() {
		return "", &RootError{Stage: RootStageNotDir, Dir: dir}
	}
	return realRoot, nil
}

// WalkContained walks cleanSlash segment by segment under realRoot in OS resolution order,
// expanding both symlinks and Windows directory junctions/reparse points via os.Readlink
// before resolving any subsequent ".." segments, and rejecting any hop that leaves realRoot.
func WalkContained(realRoot, cleanSlash string) (string, error) {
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
			if cur == realRoot || !WithinDir(realRoot, parent) {
				return "", fmt.Errorf("%w: link target escapes root for %q", ErrPathEscapesRoot, cleanSlash)
			}
			cur = parent
			continue
		}
		next := filepath.Join(cur, seg)
		if !WithinDir(realRoot, next) {
			return "", fmt.Errorf("%w: %q", ErrPathEscapesRoot, cleanSlash)
		}
		// os.Readlink resolves both POSIX/Windows symlinks and Windows NTFS junctions/mount points.
		if linkTarget, err := os.Readlink(next); err == nil {
			hops++
			if hops > maxLinkHops {
				return "", ErrTooManyLinkHops
			}
			// Strip Windows extended-length prefix if returned by Readlink on junctions.
			linkTarget = strings.TrimPrefix(linkTarget, `\??\`)
			if filepath.IsAbs(linkTarget) || IsAbsoluteOrDrivePath(linkTarget) {
				// Evaluate symlinks before lexical Clean so nested links + ".." follow OS semantics.
				resolved := linkTarget
				if evaled, err := filepath.EvalSymlinks(linkTarget); err == nil {
					resolved = evaled
				} else {
					resolved = filepath.Clean(linkTarget)
				}
				if !WithinDir(realRoot, resolved) {
					return "", fmt.Errorf("%w: link resolves outside root for %q", ErrPathEscapesRoot, cleanSlash)
				}
				relTarget, err := filepath.Rel(realRoot, resolved)
				if err != nil {
					return "", fmt.Errorf("%w: link escapes root for %q", ErrPathEscapesRoot, cleanSlash)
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
		if !WithinDir(realRoot, evaled) {
			return "", fmt.Errorf("%w: target resolves outside root for %q", ErrPathEscapesRoot, cleanSlash)
		}
		return evaled, nil
	}
	if !WithinDir(realRoot, cur) {
		return "", fmt.Errorf("%w: %q", ErrPathEscapesRoot, cleanSlash)
	}
	return cur, nil
}

// IsAbsoluteOrDrivePath reports whether p is an absolute path, UNC/rooted slash path,
// or begins with a Windows drive-letter prefix (even on non-Windows hosts).
func IsAbsoluteOrDrivePath(p string) bool {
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

// WithinDir reports whether target is equal to or strictly contained within root.
func WithinDir(root, target string) bool {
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

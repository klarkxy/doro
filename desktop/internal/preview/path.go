package preview

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Structured error kinds returned by workspace-bounded preview operations.
var (
	ErrInvalidRoot      = errors.New("invalid workspace root")
	ErrUnauthorizedPath = errors.New("path outside authorized workspace")
	ErrPermissionDenied = errors.New("permission denied")
	ErrNotFound         = errors.New("file not found")
	ErrNotRegularFile   = errors.New("non-regular file rejected")
	ErrIsDirectory      = errors.New("target is a directory")
	ErrOversized        = errors.New("file exceeds preview size limit")
	ErrIO               = errors.New("file read error")
)

const maxLinkHops = 40

// Error carries a machine-readable sentinel kind alongside a user-facing explanation.
type Error struct {
	Kind    error
	Path    string
	Size    int64
	Limit   int64
	Message string
	Cause   error
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	if e.Kind != nil {
		return e.Kind.Error()
	}
	return "preview error"
}

func (e *Error) Unwrap() error {
	if e.Kind != nil {
		return e.Kind
	}
	return e.Cause
}

// HumanMessage formats a concise, understandable feedback string for UI display.
func HumanMessage(err error) string {
	if err == nil {
		return ""
	}
	var pe *Error
	if errors.As(err, &pe) && pe.Message != "" {
		return pe.Message
	}
	switch {
	case errors.Is(err, ErrUnauthorizedPath):
		return "无权访问该路径：仅允许预览当前已授权工作区内的文件。"
	case errors.Is(err, ErrPermissionDenied):
		return "无权读取该文件：操作系统拒绝了访问权限。"
	case errors.Is(err, ErrOversized):
		return fmt.Sprintf("文件超过预览上限（最大 %s），请缩小范围或使用代码读取片段。", FormatBytes(MaxPreviewBytes))
	case errors.Is(err, ErrNotFound):
		return "找不到指定文件，请检查路径或重新扫描目录。"
	case errors.Is(err, ErrNotRegularFile):
		return "不支持预览特殊文件或设备节点，仅允许普通文件。"
	case errors.Is(err, ErrIsDirectory):
		return "目标是目录而不是文件，请展开目录后选择具体文件。"
	case errors.Is(err, ErrInvalidRoot):
		return "当前工作区根目录不可用，无法进行文件预览。"
	default:
		return "无法预览文件：" + err.Error()
	}
}

// ResolveWorkspaceRoot canonicalizes the authorized workspace root directory.
func ResolveWorkspaceRoot(rootDir string) (string, error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", &Error{Kind: ErrInvalidRoot, Message: "当前工作区目录为空，无法预览文件。"}
	}
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return "", &Error{Kind: ErrInvalidRoot, Cause: err, Message: "无法解析工作区根目录。"}
	}
	realRoot, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", &Error{Kind: ErrInvalidRoot, Cause: err, Message: "工作区根目录不存在或无法访问。"}
	}
	info, err := os.Stat(realRoot)
	if err != nil || !info.IsDir() {
		return "", &Error{Kind: ErrInvalidRoot, Cause: err, Message: "工作区根路径不是有效目录。"}
	}
	return realRoot, nil
}

// ResolveWithinWorkspace resolves target (relative to rootDir or an absolute path inside rootDir)
// without stripping meaningful filename whitespace, enforcing strict realpath containment and
// rejecting "..", absolute/drive/UNC escapes, symlinks, and Windows NTFS directory junctions
// that resolve outside the authorized workspace root.
func ResolveWithinWorkspace(rootDir, target string) (resolvedPath, relSlash string, err error) {
	realRoot, err := ResolveWorkspaceRoot(rootDir)
	if err != nil {
		return "", "", err
	}
	if target == "" || target == "." || target == "./" {
		return realRoot, ".", nil
	}
	if strings.ContainsRune(target, '\x00') {
		return "", "", &Error{Kind: ErrUnauthorizedPath, Path: target, Message: "路径包含非法空字符，已拒绝访问。"}
	}

	var relClean string
	if isAbsoluteOrDrivePath(target) {
		// Allow absolute paths ONLY if they resolve strictly inside realRoot.
		candidate := target
		if evaled, evalErr := filepath.EvalSymlinks(candidate); evalErr == nil {
			candidate = evaled
		} else {
			candidate = filepath.Clean(candidate)
		}
		if !withinDir(realRoot, candidate) {
			return "", "", &Error{
				Kind:    ErrUnauthorizedPath,
				Path:    target,
				Message: "无权访问该路径：目标位于当前工作区之外。",
			}
		}
		rel, relErr := filepath.Rel(realRoot, candidate)
		if relErr != nil || !withinDir(realRoot, candidate) {
			return "", "", &Error{
				Kind:    ErrUnauthorizedPath,
				Path:    target,
				Message: "无权访问该路径：目标位于当前工作区之外。",
			}
		}
		relClean = filepath.ToSlash(rel)
	} else {
		norm := target
		if filepath.Separator == '\\' {
			norm = strings.ReplaceAll(norm, "\\", "/")
		}
		for _, seg := range strings.Split(norm, "/") {
			if seg == ".." {
				return "", "", &Error{
					Kind:    ErrUnauthorizedPath,
					Path:    target,
					Message: "无权访问该路径：禁止使用上级目录跳转（..）越出工作区。",
				}
			}
		}
		relClean = path.Clean(norm)
		if relClean == ".." || strings.HasPrefix(relClean, "../") || strings.HasPrefix(relClean, "/") {
			return "", "", &Error{
				Kind:    ErrUnauthorizedPath,
				Path:    target,
				Message: "无权访问该路径：目标位于当前工作区之外。",
			}
		}
	}

	resolved, err := walkContained(realRoot, relClean)
	if err != nil {
		return "", "", &Error{
			Kind:    ErrUnauthorizedPath,
			Path:    target,
			Cause:   err,
			Message: "无权访问该路径：符号链接或目录联接点指向工作区之外。",
		}
	}
	finalRel, err := filepath.Rel(realRoot, resolved)
	if err != nil || !withinDir(realRoot, resolved) {
		return "", "", &Error{
			Kind:    ErrUnauthorizedPath,
			Path:    target,
			Message: "无权访问该路径：解析后的路径超出工作区范围。",
		}
	}
	return resolved, filepath.ToSlash(finalRel), nil
}

func walkContained(realRoot, cleanSlash string) (string, error) {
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
				return "", ErrUnauthorizedPath
			}
			cur = parent
			continue
		}
		next := filepath.Join(cur, seg)
		if !withinDir(realRoot, next) {
			return "", ErrUnauthorizedPath
		}
		// os.Readlink resolves both POSIX/Windows symlinks and Windows NTFS junctions.
		if linkTarget, err := os.Readlink(next); err == nil {
			hops++
			if hops > maxLinkHops {
				return "", ErrUnauthorizedPath
			}
			linkTarget = strings.TrimPrefix(linkTarget, `\??\`)
			if filepath.IsAbs(linkTarget) || isAbsoluteOrDrivePath(linkTarget) {
				resolved := linkTarget
				if evaled, err := filepath.EvalSymlinks(linkTarget); err == nil {
					resolved = evaled
				} else {
					resolved = filepath.Clean(linkTarget)
				}
				if !withinDir(realRoot, resolved) {
					return "", ErrUnauthorizedPath
				}
				relTarget, err := filepath.Rel(realRoot, resolved)
				if err != nil {
					return "", ErrUnauthorizedPath
				}
				cur = realRoot
				if relTarget != "." {
					prefix := strings.Split(filepath.ToSlash(relTarget), "/")
					queue = append(prefix, queue...)
				}
				continue
			}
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
			return "", ErrUnauthorizedPath
		}
		return evaled, nil
	}
	if !withinDir(realRoot, cur) {
		return "", ErrUnauthorizedPath
	}
	return cur, nil
}

func isAbsoluteOrDrivePath(p string) bool {
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return true
	}
	if filepath.VolumeName(p) != "" {
		return true
	}
	if len(p) >= 2 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' {
		return true
	}
	return false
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

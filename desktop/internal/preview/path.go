package preview

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/klarkxy/doro/internal/pathguard"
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
	realRoot, err := pathguard.ResolveRoot(rootDir)
	if err != nil {
		var re *pathguard.RootError
		if errors.As(err, &re) {
			switch re.Stage {
			case pathguard.RootStageEmpty:
				return "", &Error{Kind: ErrInvalidRoot, Message: "当前工作区目录为空，无法预览文件。"}
			case pathguard.RootStageAbs:
				return "", &Error{Kind: ErrInvalidRoot, Cause: re.Cause, Message: "无法解析工作区根目录。"}
			case pathguard.RootStageEvalSymlinks:
				return "", &Error{Kind: ErrInvalidRoot, Cause: re.Cause, Message: "工作区根目录不存在或无法访问。"}
			case pathguard.RootStageStat, pathguard.RootStageNotDir:
				return "", &Error{Kind: ErrInvalidRoot, Cause: re.Cause, Message: "工作区根路径不是有效目录。"}
			}
		}
		return "", &Error{Kind: ErrInvalidRoot, Cause: err, Message: "无法解析工作区根目录。"}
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
	return resolveWithinResolvedRoot(realRoot, target)
}

func resolveWithinResolvedRoot(realRoot, target string) (resolvedPath, relSlash string, err error) {
	if target == "" || target == "." || target == "./" {
		return realRoot, ".", nil
	}
	if strings.ContainsRune(target, '\x00') {
		return "", "", &Error{Kind: ErrUnauthorizedPath, Path: target, Message: "路径包含非法空字符，已拒绝访问。"}
	}

	var relClean string
	if pathguard.IsAbsoluteOrDrivePath(target) {
		// Allow absolute paths ONLY if they resolve strictly inside realRoot.
		candidate := target
		if evaled, evalErr := filepath.EvalSymlinks(candidate); evalErr == nil {
			candidate = evaled
		} else {
			candidate = filepath.Clean(candidate)
		}
		if !pathguard.WithinDir(realRoot, candidate) {
			return "", "", &Error{
				Kind:    ErrUnauthorizedPath,
				Path:    target,
				Message: "无权访问该路径：目标位于当前工作区之外。",
			}
		}
		rel, relErr := filepath.Rel(realRoot, candidate)
		if relErr != nil || !pathguard.WithinDir(realRoot, candidate) {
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

	resolved, err := pathguard.WalkContained(realRoot, relClean)
	if err != nil {
		return "", "", &Error{
			Kind:    ErrUnauthorizedPath,
			Path:    target,
			Cause:   err,
			Message: "无权访问该路径：符号链接或目录联接点指向工作区之外。",
		}
	}
	finalRel, err := filepath.Rel(realRoot, resolved)
	if err != nil || !pathguard.WithinDir(realRoot, resolved) {
		return "", "", &Error{
			Kind:    ErrUnauthorizedPath,
			Path:    target,
			Message: "无权访问该路径：解析后的路径超出工作区范围。",
		}
	}
	return resolved, filepath.ToSlash(finalRel), nil
}

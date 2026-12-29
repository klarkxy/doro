package projectctx

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/pathguard"
)

const maxManifestReadBytes = 256 * 1024

// detectTooling statically inspects well-known project manifests at projectRoot
// to identify languages, package managers, build/test commands, and entry points.
// It NEVER executes repository scripts or installs dependencies.
func detectTooling(projectRoot string, isGit bool, workRoots []string, explicitWorkDirs bool, confined bool, guard *pathguard.PathGuard) ToolingInfo {
	info := ToolingInfo{
		HasGit: isGit,
	}
	if isGit {
		info.GitBranch = readGitBranch(projectRoot, workRoots, explicitWorkDirs, confined, guard)
	}

	addUnique := func(dst *[]string, val string) {
		if val == "" || slices.Contains(*dst, val) {
			return
		}
		*dst = append(*dst, val)
	}

	// Go
	if _, ok := readSafeRootFile(projectRoot, "go.mod", guard); ok {
		addUnique(&info.Languages, "go")
		addUnique(&info.PackageManagers, "go")
		addUnique(&info.BuildHints, "go build ./...")
		addUnique(&info.TestHints, "go test ./...")
		if isRegularRootFile(projectRoot, "main.go") {
			addUnique(&info.EntryPoints, "main.go")
		}
		if entries, err := os.ReadDir(filepath.Join(projectRoot, "cmd")); err == nil {
			for _, e := range entries {
				if e.IsDir() && isRegularRootFile(filepath.Join(projectRoot, "cmd", e.Name()), "main.go") {
					addUnique(&info.EntryPoints, "cmd/"+e.Name()+"/main.go")
				}
			}
		}
	}

	// JavaScript / TypeScript (package.json)
	if pkgRaw, ok := readSafeRootFile(projectRoot, "package.json", guard); ok {
		if isRegularRootFile(projectRoot, "tsconfig.json") {
			addUnique(&info.Languages, "typescript")
		} else {
			addUnique(&info.Languages, "javascript")
		}

		pm := detectNodePackageManager(projectRoot)
		addUnique(&info.PackageManagers, pm)

		var pkg struct {
			Main    string            `json:"main"`
			Scripts map[string]string `json:"scripts"`
		}
		if err := json.Unmarshal(pkgRaw, &pkg); err == nil {
			if m := strings.TrimSpace(pkg.Main); m != "" && !strings.Contains(m, "..") {
				addUnique(&info.EntryPoints, filepath.ToSlash(m))
			}
			if _, ok := pkg.Scripts["build"]; ok {
				addUnique(&info.BuildHints, pmRunCmd(pm, "build"))
			}
			if _, ok := pkg.Scripts["test"]; ok {
				addUnique(&info.TestHints, pmTestCmd(pm))
			}
			if _, ok := pkg.Scripts["typecheck"]; ok {
				addUnique(&info.TestHints, pmRunCmd(pm, "typecheck"))
			}
		}
	}

	// Rust (Cargo.toml)
	if _, ok := readSafeRootFile(projectRoot, "Cargo.toml", guard); ok {
		addUnique(&info.Languages, "rust")
		addUnique(&info.PackageManagers, "cargo")
		addUnique(&info.BuildHints, "cargo build")
		addUnique(&info.TestHints, "cargo test")
		if isRegularRootFile(filepath.Join(projectRoot, "src"), "main.rs") {
			addUnique(&info.EntryPoints, "src/main.rs")
		} else if isRegularRootFile(filepath.Join(projectRoot, "src"), "lib.rs") {
			addUnique(&info.EntryPoints, "src/lib.rs")
		}
	}

	// Python (pyproject.toml / requirements.txt)
	if pyRaw, ok := readSafeRootFile(projectRoot, "pyproject.toml", guard); ok {
		addUnique(&info.Languages, "python")
		switch {
		case isRegularRootFile(projectRoot, "uv.lock"):
			addUnique(&info.PackageManagers, "uv")
			addUnique(&info.TestHints, "uv run pytest")
		case isRegularRootFile(projectRoot, "poetry.lock"):
			addUnique(&info.PackageManagers, "poetry")
			addUnique(&info.TestHints, "poetry run pytest")
		default:
			addUnique(&info.PackageManagers, "pip")
			if strings.Contains(string(pyRaw), "pytest") || hasDir(filepath.Join(projectRoot, "tests")) {
				addUnique(&info.TestHints, "pytest")
			}
		}
	} else if _, ok := readSafeRootFile(projectRoot, "requirements.txt", guard); ok {
		addUnique(&info.Languages, "python")
		addUnique(&info.PackageManagers, "pip")
		if hasDir(filepath.Join(projectRoot, "tests")) {
			addUnique(&info.TestHints, "pytest")
		}
	}

	// Makefile static target hints
	if mkRaw, ok := readSafeRootFile(projectRoot, "Makefile", guard); ok {
		lines := strings.Split(string(mkRaw), "\n")
		for _, line := range lines {
			switch {
			case strings.HasPrefix(line, "build:"):
				addUnique(&info.BuildHints, "make build")
			case strings.HasPrefix(line, "test:"):
				addUnique(&info.TestHints, "make test")
			}
		}
	}

	return info
}

func detectNodePackageManager(root string) string {
	switch {
	case isRegularRootFile(root, "pnpm-lock.yaml"):
		return "pnpm"
	case isRegularRootFile(root, "yarn.lock"):
		return "yarn"
	case isRegularRootFile(root, "bun.lock") || isRegularRootFile(root, "bun.lockb"):
		return "bun"
	default:
		return "npm"
	}
}

func pmRunCmd(pm, script string) string {
	switch pm {
	case "pnpm", "yarn", "bun":
		return pm + " " + script
	default:
		return "npm run " + script
	}
}

func pmTestCmd(pm string) string {
	switch pm {
	case "pnpm", "yarn", "bun":
		return pm + " test"
	default:
		return "npm test"
	}
}

func readSafeRootFile(root, name string, guard *pathguard.PathGuard) ([]byte, bool) {
	full := filepath.Join(root, name)
	if _, err := os.Lstat(full); err != nil {
		return nil, false
	}
	eval, _, err := evalPathWithJunctions(full)
	if err != nil || !isPathWithin(root, eval) {
		return nil, false
	}
	full = eval
	if guard != nil {
		absP, dispP, hops, err := guard.ResolvePathFrom(root, name, false)
		if err != nil {
			return nil, false
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpRead, name, absP, dispP, hops); err != nil {
			return nil, false
		}
		full = absP
	}
	fi, err := os.Stat(full)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxManifestReadBytes))
	if err != nil {
		return nil, false
	}
	return data, true
}

func isRegularRootFile(dir, name string) bool {
	fi, err := os.Lstat(filepath.Join(dir, name))
	return err == nil && fi.Mode().IsRegular()
}

func hasDir(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir()
}

// readGitBranch parses .git/HEAD (supporting both standard .git dirs and
// worktree .git pointer files) without spawning a git subprocess.
// It rejects symlinked .git / .git/HEAD entries and enforces workspace
// confinement and PathGuard read rules on gitdir targets and HEAD files.
func readGitBranch(projectRoot string, workRoots []string, explicitWorkDirs bool, confined bool, guard *pathguard.PathGuard) string {
	gitEntry := filepath.Join(projectRoot, ".git")
	fi, err := os.Lstat(gitEntry)
	if err != nil {
		return ""
	}
	if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return ""
	}

	gitDir := gitEntry
	if fi.Mode().IsRegular() {
		f, err := os.Open(gitEntry)
		if err != nil {
			return ""
		}
		raw, err := io.ReadAll(io.LimitReader(f, 4096))
		_ = f.Close()
		if err != nil {
			return ""
		}
		line := strings.TrimSpace(string(raw))
		target, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			return ""
		}
		target = strings.TrimSpace(target)
		if target == "" {
			return ""
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(projectRoot, target)
		}
		evalGitDir, _, evalErr := evalPathWithJunctions(filepath.Clean(target))
		if evalErr != nil {
			return ""
		}
		evalGitDir = filepath.Clean(evalGitDir)
		if confined && !isPathWithin(projectRoot, evalGitDir) && containingWorkspaceRoot(workRoots, explicitWorkDirs, guard, evalGitDir) == "" {
			return ""
		}
		if guard != nil {
			absP, dispP, hops, rErr := guard.ResolvePathFrom(projectRoot, target, true)
			if rErr != nil {
				return ""
			}
			if cErr := guard.CheckOperationWithHops(pathguard.PathOpRead, target, absP, dispP, hops); cErr != nil {
				return ""
			}
			evalGitDir = absP
		}
		dInfo, statErr := os.Stat(evalGitDir)
		if statErr != nil || !dInfo.IsDir() {
			return ""
		}
		gitDir = evalGitDir
	} else if !fi.IsDir() {
		return ""
	}

	headFile := filepath.Join(gitDir, "HEAD")
	hLfi, lerr := os.Lstat(headFile)
	if lerr != nil || !hLfi.Mode().IsRegular() {
		return ""
	}
	evalHead, _, evalErr := evalPathWithJunctions(headFile)
	if evalErr != nil || !isPathWithin(gitDir, evalHead) {
		return ""
	}
	if guard != nil {
		absP, dispP, hops, rErr := guard.ResolvePathFrom(gitDir, "HEAD", false)
		if rErr != nil {
			return ""
		}
		if cErr := guard.CheckOperationWithHops(pathguard.PathOpRead, "HEAD", absP, dispP, hops); cErr != nil {
			return ""
		}
		evalHead = absP
	}

	f, err := os.Open(evalHead)
	if err != nil {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(f, 512))
	_ = f.Close()
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(raw))
	if strings.ContainsAny(head, "\r\n") {
		return ""
	}
	if ref, ok := strings.CutPrefix(head, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		if !isSafeGitRef(ref) {
			return ""
		}
		if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return branch
		}
		return ref
	}
	if len(head) >= 7 && len(head) <= 64 && isHex(head) {
		return "detached@" + head[:7]
	}
	return ""
}

func isSafeGitRef(ref string) bool {
	if ref == "" || len(ref) > 256 || !strings.HasPrefix(ref, "refs/") {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c < 0x20 || c == 0x7f || c == ' ' || c == '\t' {
			return false
		}
	}
	return true
}

func isHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

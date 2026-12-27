package modules

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ResolvedKind classifies a resolved CommonJS target.
type ResolvedKind int

const (
	KindNative ResolvedKind = iota + 1
	KindJS
	KindJSON
)

// ResolvedModule holds the canonical virtual module identity and loaded payload.
type ResolvedModule struct {
	Kind         ResolvedKind
	ID           string
	PackageRoot  string
	Source       []byte
	Origin       string
	Native       *NativeModule
	registration *registeredSource
}

type packageJSON struct {
	Name    string          `json:"name"`
	Type    string          `json:"type"`
	Main    string          `json:"main"`
	Exports json.RawMessage `json:"exports"`
}

// Resolve resolves specifier relative to a calling module (fromID, fromPkgRoot)
// strictly within virtual space managed by reg, never touching the host OS filesystem.
func Resolve(reg Registry, fromID, fromPkgRoot, specifier string) (*ResolvedModule, error) {
	spec := strings.TrimSpace(specifier)
	if spec == "" {
		return nil, fmt.Errorf("%w: empty module specifier", ErrInvalidSpecifier)
	}
	if err := validateSpecifierSyntax(spec); err != nil {
		return nil, err
	}
	if reg == nil {
		return nil, fmt.Errorf("%w: %q", ErrModuleNotFound, spec)
	}

	if isRelativeSpecifier(spec) {
		return resolveRelative(reg, fromID, fromPkgRoot, spec)
	}
	return resolveBare(reg, fromPkgRoot, spec)
}

func validateSpecifierSyntax(spec string) error {
	if strings.ContainsRune(spec, '\x00') {
		return fmt.Errorf("%w: specifier contains NUL byte", ErrInvalidSpecifier)
	}
	if strings.Contains(spec, `\`) {
		return fmt.Errorf("%w: backslashes and Windows paths are not allowed (%q)", ErrInvalidSpecifier, spec)
	}
	if hasDrivePrefix(spec) {
		return fmt.Errorf("%w: host drive paths are not allowed (%q)", ErrInvalidSpecifier, spec)
	}
	if strings.HasPrefix(spec, "//") {
		return fmt.Errorf("%w: UNC/network paths are not allowed (%q)", ErrInvalidSpecifier, spec)
	}
	if strings.HasPrefix(spec, "/") {
		return fmt.Errorf("%w: absolute filesystem paths are not allowed (%q)", ErrInvalidSpecifier, spec)
	}
	if idx := strings.IndexByte(spec, ':'); idx > 0 {
		scheme := strings.ToLower(spec[:idx])
		if scheme == "node" {
			return fmt.Errorf("%w: Node.js built-in %q is not provided by host", ErrModuleNotFound, spec)
		}
		return fmt.Errorf("%w: URL/scheme specifiers are not allowed (%q)", ErrInvalidSpecifier, spec)
	}
	return nil
}

func hasDrivePrefix(s string) bool {
	if len(s) < 2 {
		return false
	}
	c := s[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && s[1] == ':'
}

func isRelativeSpecifier(spec string) bool {
	return spec == "." || spec == ".." || strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../")
}

// joinWithinRoot resolves rel starting from fromDir while enforcing that the path
// never traverses above root (even transiently via "..").
func joinWithinRoot(root, fromDir, rel string) (string, error) {
	root = path.Clean("/" + strings.TrimPrefix(root, "/"))
	fromDir = path.Clean("/" + strings.TrimPrefix(fromDir, "/"))

	var baseRel string
	switch {
	case root == "/":
		baseRel = strings.TrimPrefix(fromDir, "/")
	case fromDir == root:
		baseRel = ""
	case strings.HasPrefix(fromDir, root+"/"):
		baseRel = strings.TrimPrefix(fromDir, root+"/")
	default:
		return "", fmt.Errorf("%w: base directory %q outside root %q", ErrInvalidSpecifier, fromDir, root)
	}

	var stack []string
	if baseRel != "" {
		stack = strings.Split(baseRel, "/")
	}

	for _, seg := range strings.Split(rel, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return "", fmt.Errorf("%w: relative path %q escapes %q", ErrInvalidSpecifier, rel, root)
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, seg)
		}
	}

	if len(stack) == 0 {
		return root, nil
	}
	if root == "/" {
		return "/" + strings.Join(stack, "/"), nil
	}
	return root + "/" + strings.Join(stack, "/"), nil
}

func resolveRelative(reg Registry, fromID, fromPkgRoot, spec string) (*ResolvedModule, error) {
	root := fromPkgRoot
	fromDir := "/"
	if fromID != "" {
		fromDir = path.Dir(fromID)
	}
	if root == "" {
		root = "/"
	}

	target, err := joinWithinRoot(root, fromDir, spec)
	if err != nil {
		return nil, err
	}

	isESMDefault := false
	if pkg, ok, pErr := loadPackageJSON(reg, root); pErr != nil {
		return nil, pErr
	} else if ok && pkg.Type == "module" {
		isESMDefault = true
	}

	mod, err := resolveFileOrDir(reg, target, root, isESMDefault, nil)
	if err != nil {
		if errors.Is(err, ErrModuleNotFound) {
			return nil, fmt.Errorf("%w: %q", ErrModuleNotFound, spec)
		}
		return nil, err
	}
	return mod, nil
}

func resolveBare(reg Registry, fromPkgRoot, spec string) (*ResolvedModule, error) {
	pkgName, subpath, err := parseBareSpecifier(spec)
	if err != nil {
		return nil, err
	}

	// Host-registered native modules take precedence for exact registered names.
	if mod, ok := reg.LookupNative(spec); ok {
		return &ResolvedModule{
			Kind:   KindNative,
			ID:     "native:" + mod.Name,
			Native: mod,
		}, nil
	}

	searchDirs := nodeModulesSearchDirs(fromPkgRoot, pkgName)
	for _, pkgDir := range searchDirs {
		mod, err := resolvePackageDir(reg, pkgDir, pkgName, subpath)
		if err == nil {
			return mod, nil
		}
		if errors.Is(err, ErrModuleNotFound) {
			continue
		}
		return nil, err
	}

	return nil, fmt.Errorf("%w: %q", ErrModuleNotFound, spec)
}

// ValidCatalogName checks only syntax. It must not read package sources.
func ValidCatalogName(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.Contains(name, ":") ||
		strings.TrimSpace(name) != name || strings.IndexFunc(name, unicode.IsControl) >= 0 ||
		validateSpecifierSyntax(name) != nil || isRelativeSpecifier(name) {
		return false
	}
	_, _, err := parseBareSpecifier(name)
	return err == nil
}

func parseBareSpecifier(spec string) (pkgName, subpath string, err error) {
	if strings.HasSuffix(spec, "/") {
		return "", "", fmt.Errorf("%w: trailing slash in module specifier %q", ErrInvalidSpecifier, spec)
	}
	parts := strings.Split(spec, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", fmt.Errorf("%w: malformed module specifier %q", ErrInvalidSpecifier, spec)
		}
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) < 2 || len(parts[0]) <= 1 {
			return "", "", fmt.Errorf("%w: incomplete scoped package %q", ErrInvalidSpecifier, spec)
		}
		pkgName = parts[0] + "/" + parts[1]
		if len(parts) > 2 {
			subpath = strings.Join(parts[2:], "/")
		}
		return pkgName, subpath, nil
	}
	pkgName = parts[0]
	if len(parts) > 1 {
		subpath = strings.Join(parts[1:], "/")
	}
	return pkgName, subpath, nil
}

func nodeModulesSearchDirs(fromPkgRoot, pkgName string) []string {
	var dirs []string
	seen := make(map[string]struct{})
	add := func(d string) {
		if _, ok := seen[d]; !ok {
			seen[d] = struct{}{}
			dirs = append(dirs, d)
		}
	}

	if fromPkgRoot != "" && fromPkgRoot != "/" {
		cur := fromPkgRoot
		for cur != "" && cur != "/" {
			if path.Base(cur) != "node_modules" {
				add(cur + "/node_modules/" + pkgName)
			}
			cur = path.Dir(cur)
		}
	}
	add("/node_modules/" + pkgName)
	return dirs
}

func resolvePackageDir(reg Registry, pkgDir, pkgName, subpath string) (*ResolvedModule, error) {
	pkg, hasPkgJSON, err := loadPackageJSON(reg, pkgDir)
	if err != nil {
		return nil, err
	}

	isESMDefault := hasPkgJSON && pkg.Type == "module"

	if hasPkgJSON {
		if trimmedExports := strings.TrimSpace(string(pkg.Exports)); trimmedExports != "" && trimmedExports != "null" {
			subpathKey := "."
			if subpath != "" {
				subpathKey = "./" + subpath
			}
			targetRel, err := resolvePackageExports(pkg.Exports, subpathKey)
			if err != nil {
				return nil, fmt.Errorf("%w: package %q subpath %q (%v)", ErrSubpathNotExported, pkgName, subpathKey, err)
			}
			if !strings.HasPrefix(targetRel, "./") {
				return nil, fmt.Errorf("%w: invalid exports target %q in package %q", ErrInvalidSpecifier, targetRel, pkgName)
			}
			targetPath, err := joinWithinRoot(pkgDir, pkgDir, targetRel)
			if err != nil {
				return nil, fmt.Errorf("%w: exports target %q escapes package %q", ErrInvalidSpecifier, targetRel, pkgName)
			}
			return loadExactFile(reg, targetPath, pkgDir, isESMDefault)
		}
	}

	if subpath != "" {
		targetPath, err := joinWithinRoot(pkgDir, pkgDir, subpath)
		if err != nil {
			return nil, err
		}
		return resolveFileOrDir(reg, targetPath, pkgDir, isESMDefault, nil)
	}

	if hasPkgJSON && strings.TrimSpace(pkg.Main) != "" {
		mainTarget, err := joinWithinRoot(pkgDir, pkgDir, strings.TrimSpace(pkg.Main))
		if err != nil {
			return nil, fmt.Errorf("%w: package %q main %q escapes package root", ErrInvalidSpecifier, pkgName, pkg.Main)
		}
		if mainTarget != pkgDir {
			visited := map[string]struct{}{pkgDir: {}}
			mod, err := resolveFileOrDir(reg, mainTarget, pkgDir, isESMDefault, visited)
			if err == nil || !errors.Is(err, ErrModuleNotFound) {
				return mod, err
			}
		}
	}

	// Fallback: direct file <pkgDir>[.{js,cjs,json}] or directory <pkgDir>/index.{js,cjs,json}.
	// A direct single-file module (e.g. /node_modules/cyc_a.js) lives inside path.Dir(pkgDir)
	// rather than inside a package directory <pkgDir>/, so its PackageRoot must be path.Dir(mod.ID)
	// (e.g. "/node_modules") to permit sibling relative requires like require("./cyc_b") while
	// still confining traversal strictly inside that virtual directory.
	mod, err := resolveDirectFile(reg, pkgDir, path.Dir(pkgDir))
	if err == nil || !errors.Is(err, ErrModuleNotFound) {
		return mod, err
	}
	return resolveDirIndex(reg, pkgDir, pkgDir, isESMDefault)
}

type scannedManifest struct {
	pkg *packageJSON
	err error
}

func loadPackageJSON(reg Registry, pkgDir string) (*packageJSON, bool, error) {
	pkgPath := path.Join(pkgDir, "package.json")
	if view, _ := reg.(*StaticRegistry); view != nil && view.probeManifests != nil {
		if src := view.sources[pkgPath]; src != nil {
			return view.scanManifest(pkgPath, src)
		}
	}
	raw, err := reg.LoadSource(pkgPath)
	if err != nil {
		if errors.Is(err, ErrModuleNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	pkg, err := parsePackageJSON(pkgPath, raw)
	return pkg, err == nil, err
}

// The discovery view snapshots immutable registrations. Charge and parse
// each memory manifest once, including malformed parents and offline rechecks.
func (view *StaticRegistry) scanManifest(pkgPath string, src *registeredSource) (*packageJSON, bool, error) {
	if hit, ok := view.probeManifests[src]; ok {
		return hit.pkg, hit.err == nil, hit.err
	}
	budget, limited := view.loader.(manifestBudget)
	if limited && !budget.ChargeManifest(len(src.data)) {
		return nil, false, ErrModuleLimitExceeded
	}
	pkg, err := parsePackageJSON(pkgPath, src.data)
	view.probeManifests[src] = scannedManifest{pkg, err}
	return pkg, err == nil, err
}

func parsePackageJSON(pkgPath string, raw []byte) (*packageJSON, error) {
	var pkg packageJSON
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", pkgPath, err)
	}
	return &pkg, nil
}

func resolveDirectFile(reg Registry, targetPath, pkgRoot string) (*ResolvedModule, error) {
	if extErr := checkUnsupportedExt(targetPath); extErr != nil {
		return nil, extErr
	}

	var candidates []string
	switch path.Ext(targetPath) {
	case ".js", ".cjs", ".json":
		candidates = append(candidates, targetPath)
	}
	for _, ext := range []string{".js", ".cjs", ".json"} {
		candidates = append(candidates, targetPath+ext)
	}

	for _, cand := range candidates {
		mod, err := loadExactFile(reg, cand, pkgRoot, false)
		if err != nil {
			if errors.Is(err, ErrModuleNotFound) {
				continue
			}
			return nil, err
		}
		ext := strings.ToLower(path.Ext(cand))
		if ext == ".js" || ext == "" {
			if dirPkg, ok, pErr := loadPackageJSON(reg, pkgRoot); pErr != nil {
				return nil, pErr
			} else if ok && dirPkg.Type == "module" {
				return nil, fmt.Errorf("%w: %q is treated as ESM by package.json \"type\":\"module\" (CommonJS only)", ErrUnsupportedFormat, cand)
			}
		}
		return mod, nil
	}
	return nil, ErrModuleNotFound
}

func resolveDirIndex(reg Registry, targetPath, pkgRoot string, isESMDefault bool) (*ResolvedModule, error) {
	for _, idx := range []string{"index.js", "index.cjs", "index.json"} {
		mod, err := loadExactFile(reg, path.Join(targetPath, idx), pkgRoot, isESMDefault)
		if err == nil || !errors.Is(err, ErrModuleNotFound) {
			return mod, err
		}
	}
	return nil, ErrModuleNotFound
}

func resolveFileOrDir(reg Registry, targetPath, pkgRoot string, isESMDefault bool, visited map[string]struct{}) (*ResolvedModule, error) {
	if extErr := checkUnsupportedExt(targetPath); extErr != nil {
		return nil, extErr
	}

	if targetPath != "/" {
		// 1. Exact file when extension is explicitly supported.
		switch path.Ext(targetPath) {
		case ".js", ".cjs", ".json":
			mod, err := loadExactFile(reg, targetPath, pkgRoot, isESMDefault)
			if err == nil || !errors.Is(err, ErrModuleNotFound) {
				return mod, err
			}
		}

		// 2. Append extensions: .js, .cjs, .json.
		for _, ext := range []string{".js", ".cjs", ".json"} {
			mod, err := loadExactFile(reg, targetPath+ext, pkgRoot, isESMDefault)
			if err == nil || !errors.Is(err, ErrModuleNotFound) {
				return mod, err
			}
		}
	}

	// 3. Directory package.json "main" (for nested subdirs inside a package) or index.{js,cjs,json}.
	if targetPath != pkgRoot {
		if subPkg, ok, err := loadPackageJSON(reg, targetPath); err != nil {
			return nil, err
		} else if ok && strings.TrimSpace(subPkg.Main) != "" {
			subMain, err := joinWithinRoot(pkgRoot, targetPath, strings.TrimSpace(subPkg.Main))
			if err != nil {
				return nil, err
			}
			if visited == nil {
				visited = make(map[string]struct{})
			}
			visited[targetPath] = struct{}{}
			if _, seen := visited[subMain]; !seen {
				visited[subMain] = struct{}{}
				subESM := isESMDefault
				if subPkg.Type == "module" {
					subESM = true
				} else if subPkg.Type == "commonjs" {
					subESM = false
				}
				mod, err := resolveFileOrDir(reg, subMain, pkgRoot, subESM, visited)
				if err == nil || !errors.Is(err, ErrModuleNotFound) {
					return mod, err
				}
			}
		}
	}

	return resolveDirIndex(reg, targetPath, pkgRoot, isESMDefault)
}

func checkUnsupportedExt(p string) error {
	switch strings.ToLower(path.Ext(p)) {
	case ".mjs":
		return fmt.Errorf("%w: ESM module %q (.mjs) is not supported (CommonJS only)", ErrUnsupportedFormat, p)
	case ".node":
		return fmt.Errorf("%w: native addon %q (.node) is not supported", ErrUnsupportedFormat, p)
	default:
		return nil
	}
}

func moduleSourceRegistry(reg Registry) Registry {
	// Only overlays that explicitly delegate all virtual files can preserve
	// a registration. Embedding StaticRegistry can override LoadSource.
	for {
		overlay, ok := reg.(interface{ UnwrapModuleSources() Registry })
		if !ok {
			break
		}
		reg = overlay.UnwrapModuleSources()
	}
	return reg
}

func loadExactFile(reg Registry, virtualPath, pkgRoot string, isESMDefault bool) (*ResolvedModule, error) {
	if extErr := checkUnsupportedExt(virtualPath); extErr != nil {
		return nil, extErr
	}

	reg = moduleSourceRegistry(reg)
	mod := &ResolvedModule{ID: virtualPath, PackageRoot: pkgRoot}
	var err error
	if sr, ok := reg.(*StaticRegistry); ok {
		mod.Source, mod.Origin, err = sr.loadSourceWithOrigin(virtualPath, mod)
	} else {
		mod.Source, mod.Origin, err = LoadSourceWithOrigin(reg, virtualPath)
	}
	if err != nil {
		return nil, err
	}

	ext := strings.ToLower(path.Ext(virtualPath))
	switch ext {
	case ".json":
		mod.Kind = KindJSON
	case ".cjs":
		mod.Kind = KindJS
	case ".js", "":
		if isESMDefault {
			return nil, fmt.Errorf("%w: %q is treated as ESM by package.json \"type\":\"module\" (CommonJS only)", ErrUnsupportedFormat, virtualPath)
		}
		mod.Kind = KindJS
	default:
		return nil, fmt.Errorf("%w: unsupported extension %q on %q", ErrUnsupportedFormat, ext, virtualPath)
	}
	return mod, nil
}

// resolvePackageExports resolves Node.js package.json "exports" for CommonJS ("require", "node", "default").
func resolvePackageExports(raw json.RawMessage, subpathKey string) (string, error) {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("malformed exports field: %w", err)
	}

	switch exp := parsed.(type) {
	case string:
		if subpathKey == "." {
			return exp, nil
		}
		return "", errors.New("shorthand exports only exposes root '.'")

	case []any:
		if subpathKey != "." {
			return "", errors.New("array exports only exposes root '.'")
		}
		return resolveExportTarget(exp)

	case map[string]any:
		if len(exp) == 0 {
			return "", errors.New("empty exports map")
		}
		// Distinguish subpath map (keys start with ".") from root condition map.
		isSubpathMap := false
		for k := range exp {
			if strings.HasPrefix(k, ".") {
				isSubpathMap = true
				break
			}
		}
		if !isSubpathMap {
			if subpathKey != "." {
				return "", errors.New("conditional exports only exposes root '.'")
			}
			return resolveExportTarget(exp)
		}

		// 1. Exact subpath match.
		if val, ok := exp[subpathKey]; ok {
			return resolveExportTarget(val)
		}

		// 2. Pattern match (keys containing a single '*'), choosing longest prefix, then longest suffix.
		bestPrefixLen := -1
		bestSuffixLen := -1
		var bestTarget any
		var bestMatch string
		for pattern, val := range exp {
			star := strings.IndexByte(pattern, '*')
			if star == -1 || strings.IndexByte(pattern[star+1:], '*') != -1 {
				continue
			}
			prefix := pattern[:star]
			suffix := pattern[star+1:]
			if len(subpathKey) >= len(prefix)+len(suffix) &&
				strings.HasPrefix(subpathKey, prefix) &&
				strings.HasSuffix(subpathKey, suffix) {
				if len(prefix) > bestPrefixLen || (len(prefix) == bestPrefixLen && len(suffix) > bestSuffixLen) {
					bestPrefixLen = len(prefix)
					bestSuffixLen = len(suffix)
					bestTarget = val
					bestMatch = subpathKey[len(prefix) : len(subpathKey)-len(suffix)]
				}
			}
		}
		if bestPrefixLen >= 0 {
			resolved, err := resolveExportTarget(bestTarget)
			if err != nil {
				return "", err
			}
			return strings.ReplaceAll(resolved, "*", bestMatch), nil
		}

		return "", errors.New("no matching subpath entry")

	default:
		return "", errors.New("exports value is null or unsupported type")
	}
}

var errExportBlocked = errors.New("explicitly blocked by null export target")

func resolveExportTarget(target any) (string, error) {
	switch t := target.(type) {
	case nil:
		return "", errExportBlocked
	case string:
		return t, nil
	case []any:
		var lastErr error
		for _, item := range t {
			res, err := resolveExportTarget(item)
			if err == nil {
				return res, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return "", lastErr
		}
		return "", errors.New("empty fallback array in exports")
	case map[string]any:
		// CommonJS condition precedence: "require" > "node" > "default".
		// "import" and "module" are intentionally skipped because this runtime is CommonJS-only.
		var lastErr error
		for _, cond := range []string{"require", "node", "default"} {
			val, ok := t[cond]
			if !ok {
				continue
			}
			res, err := resolveExportTarget(val)
			if err == nil {
				return res, nil
			}
			if errors.Is(err, errExportBlocked) {
				return "", err
			}
			lastErr = err
		}
		if lastErr != nil {
			return "", lastErr
		}
		return "", errors.New("no CommonJS condition ('require', 'node', or 'default') matched")
	default:
		return "", errors.New("unsupported exports target type")
	}
}

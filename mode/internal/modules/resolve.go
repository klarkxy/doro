package modules

import (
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

	// Unified #430 resolution metadata populated by ResolveUnified.
	CanonicalURL   string
	VirtualPath    string
	Format         ModuleFormat
	PackageName    string
	PackageVersion string
	Subpath        string
	BuiltinName    string
}

var (
	cjsProbeExts  = []string{".js", ".cjs", ".json"}
	cjsIndexFiles = []string{"index.js", "index.cjs", "index.json"}
)

// resolveRequireCJS resolves a CommonJS-only require target via ResolveUnified
// (without built-in module interception) and rejects ESM targets with ErrUnsupportedFormat.
func resolveRequireCJS(reg Registry, fromID, fromPkgRoot, specifier string) (*ResolvedModule, error) {
	mod, err := resolveUnified(reg, ResolveRequest{
		Specifier:       specifier,
		Referrer:        fromID,
		ReferrerPkgRoot: fromPkgRoot,
		Mode:            ModeRequire,
		Builtins:        []string{},
	}, true)
	if err != nil {
		return nil, err
	}
	if mod.Format == FormatESM {
		return nil, fmt.Errorf("%w: %q is an ESM module (CommonJS only)", ErrUnsupportedFormat, mod.ID)
	}
	return mod, nil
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

// ValidCatalogName checks only syntax. It must not read package sources.
func ValidCatalogName(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.Contains(name, ":") ||
		strings.HasSuffix(name, "/") ||
		strings.TrimSpace(name) != name || strings.IndexFunc(name, unicode.IsControl) >= 0 ||
		validateUnifiedSpecifierSyntax(name, "") != nil || isRelativeSpecifier(name) {
		return false
	}
	_, _, err := parseUnifiedBareSpecifier(name, "")
	return err == nil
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
	last := reg
	walkRegistryOverlays(reg, false, func(cur Registry) bool {
		last = cur
		return false
	})
	return last
}

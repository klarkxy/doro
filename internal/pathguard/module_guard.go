package pathguard

import (
	"errors"
	"path/filepath"
	"slices"
)

// ModuleReadGuard checks module paths resolved by the host's confined reader.
// It never opens a module or grants filesystem access to the mount.
type ModuleReadGuard struct {
	guards []*PathGuard
}

// NewModuleReadGuard validates the session's workspaces. The host already
// validated and pinned mountRoot at startup. Use its canonical spelling only
// as a fallback for relative rules, even while the mount is unavailable.
func NewModuleReadGuard(workDirs []string, mountRoot string, cfg PathGuardConfig) (*ModuleReadGuard, error) {
	if !filepath.IsAbs(mountRoot) {
		return nil, errors.New("module mount root must be absolute")
	}
	roots, err := resolveWorkspaceRoots(workDirs, false)
	if err != nil {
		return nil, err
	}
	// PathGuard uses the first containing root for each path. Start with
	// outer workspaces, then give each nested one a turn at matching first.
	// Leave the mount last in every view, including for raw paths and hops.
	slices.SortFunc(roots, func(a, b string) int { return len(a) - len(b) })
	base := newPathGuard(append(roots, mountRoot), false, cfg)
	g := &ModuleReadGuard{guards: []*PathGuard{base}}
	if len(base.allowed) == 0 && len(base.protectedRead) == 0 {
		return g, nil
	}
	for i, root := range base.normRoots[:len(roots)] {
		for _, parent := range base.normRoots[:i] {
			if _, nested := relativeToPreNorm(parent, root); nested {
				view := *base // share immutable compiled rules
				view.normRoots = append([]string{root}, base.normRoots...)
				g.guards = append(g.guards, &view)
				break
			}
		}
	}
	return g, nil
}

// Check applies read rules to the original path, canonical target and link hops.
func (g *ModuleReadGuard) Check(rawPath, target, displayPath string, hops []string) error {
	if len(g.guards) == 0 {
		return ErrPathGuardDenied
	}
	// An explicit exception still overrides protection within a workspace.
	// A denial from another workspace must not depend on configuration order.
	for _, guard := range g.guards {
		if err := guard.CheckOperationWithHops(PathOpRead, rawPath, target, displayPath, hops); err != nil {
			return err
		}
	}
	return nil
}

package preset

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/klarkxy/doro/mode"
)

func (w *workspace) fsGlob(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: glob(pattern, opts?) requires pattern", mode.ErrInvalidArgument)
	}
	rawPattern, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPattern) == "" {
		return nil, fmt.Errorf("%w: glob pattern must be a non-empty string", mode.ErrInvalidArgument)
	}

	includeHidden := false
	maxEntries := defaultListMaxEntries
	var baseDirRaw string

	if len(args) >= 2 && args[1] != nil {
		opts, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: glob opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["cwd"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: glob opts.cwd must be a string", mode.ErrInvalidArgument)
			}
			baseDirRaw = s
		}
		if v, exists := opts["includeHidden"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: includeHidden must be a boolean", mode.ErrInvalidArgument)
			}
			includeHidden = b
		}
		if v, exists := opts["maxEntries"]; exists && v != nil {
			n, err := toPositiveInt(v, "maxEntries")
			if err != nil {
				return nil, err
			}
			maxEntries = min(n, hardListMaxEntries)
		}
	}

	curCtx := w.withActiveCWD(ctx)
	activeCWD := w.state.EffectiveCWD(ctx)
	if strings.TrimSpace(baseDirRaw) != "" {
		resolvedBase, displayBase, hops, err := w.guard.ResolvePathWithHopsCtx(curCtx, baseDirRaw, true)
		if err != nil {
			return nil, err
		}
		if err := w.guard.CheckOperationWithHops(PathOpList, baseDirRaw, resolvedBase, displayBase, hops); err != nil {
			return nil, err
		}
		info, err := os.Stat(resolvedBase)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("glob cwd %q is not an existing directory", displayBase)
		}
		activeCWD = resolvedBase
		curCtx = WithCWD(ctx, activeCWD)
	}

	expandedPatterns := expandBraces(strings.TrimSpace(rawPattern))
	seen := make(map[string]bool)
	var results []string

	for _, pat := range expandedPatterns {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		matched, err := w.globSinglePattern(curCtx, activeCWD, pat, includeHidden, maxEntries-len(results))
		if err != nil {
			return nil, err
		}
		for _, m := range matched {
			if !seen[m] {
				seen[m] = true
				results = append(results, m)
				if len(results) >= maxEntries {
					break
				}
			}
		}
		if len(results) >= maxEntries {
			break
		}
	}

	slices.Sort(results)
	out := make([]any, len(results))
	for i, p := range results {
		out[i] = p
	}
	return out, nil
}

func (w *workspace) globSinglePattern(ctx context.Context, activeCWD, rawPat string, includeHidden bool, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	if strings.ContainsRune(rawPat, '\x00') {
		return nil, fmt.Errorf("%w: glob pattern contains NUL byte", ErrPathGuardDenied)
	}

	slashed := strings.ReplaceAll(rawPat, `\`, `/`)
	// Expand leading ~/ against guard's homeDir if present.
	if strings.HasPrefix(slashed, "~/") || slashed == "~" {
		slashed = strings.ReplaceAll(w.guard.expandTilde(slashed), `\`, `/`)
	}

	// Split static prefix (no wildcards) from dynamic wildcard suffix so we start
	// walking at the deepest static ancestor instead of scanning the entire filesystem.
	basePrefix, patRemainder := splitGlobStaticPrefix(slashed)

	var walkRoot string
	var patSegs []string
	var err error

	if basePrefix != "" {
		var disp string
		var hops []string
		walkRoot, disp, hops, err = w.guard.ResolvePathWithHopsCtx(ctx, basePrefix, true)
		if err != nil {
			return nil, err
		}
		if err := w.guard.CheckOperationWithHops(PathOpList, basePrefix, walkRoot, disp, hops); err != nil {
			return nil, err
		}
		patSegs = splitSlashSegments(patRemainder)
	} else {
		walkRoot = activeCWD
		patSegs = splitSlashSegments(slashed)
	}

	// If there are no wildcard segments at all, check the single target directly.
	if len(patSegs) == 0 {
		info, statErr := os.Stat(walkRoot)
		if statErr != nil {
			return nil, nil
		}
		if w.guard.IsSensitiveForTraversal(walkRoot) {
			return nil, nil
		}
		_ = info
		return []string{w.guard.displayPath(walkRoot, activeCWD)}, nil
	}

	info, statErr := os.Stat(walkRoot)
	if statErr != nil || !info.IsDir() {
		return nil, nil
	}

	// If pattern explicitly mentions a dot-segment (e.g. ".github/**"), allow hidden entries.
	patternTargetsHidden := includeHidden
	for _, seg := range patSegs {
		if strings.HasPrefix(seg, ".") && seg != "." && seg != ".." {
			patternTargetsHidden = true
			break
		}
	}

	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin" || isWindowsStylePath(slashed)
	hasDoubleStar := slices.Contains(patSegs, "**")
	maxDepth := len(patSegs)

	var matches []string
	stopWalk := errors.New("glob limit reached")

	walkErr := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return nil
		}
		if path == walkRoot {
			return nil
		}

		name := d.Name()
		if d.IsDir() && (strings.EqualFold(name, ".git") || strings.EqualFold(name, "node_modules")) {
			return filepath.SkipDir
		}
		if !patternTargetsHidden && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !w.guard.EntryAllowed(path, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if w.guard.IsSensitiveForTraversal(path) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && d.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
			if resolved, evalErr := filepath.EvalSymlinks(path); evalErr == nil && w.guard.IsSensitiveForTraversal(resolved) {
				return nil
			}
		}

		rel, relErr := filepath.Rel(walkRoot, path)
		if relErr != nil {
			return nil
		}
		relSegs := splitSlashSegments(filepath.ToSlash(rel))

		if matchGlobSegments(patSegs, relSegs, fold) {
			matches = append(matches, w.guard.displayPath(path, activeCWD))
			if len(matches) >= limit {
				return stopWalk
			}
		}

		// Prune recursion beyond maxDepth when pattern has no "**".
		if d.IsDir() && !hasDoubleStar && len(relSegs) >= maxDepth {
			return filepath.SkipDir
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, stopWalk) {
		return nil, walkErr
	}
	return matches, nil
}

// splitGlobStaticPrefix extracts the longest leading directory prefix containing
// no wildcard characters ('*' or '?').
func splitGlobStaticPrefix(slashed string) (prefix, remainder string) {
	isAbsPOSIX := strings.HasPrefix(slashed, "/")
	drivePrefix := ""
	rest := slashed
	if isWindowsDriveAbsolute(rest) {
		drivePrefix = rest[:2]
		rest = rest[2:]
		if strings.HasPrefix(rest, "/") {
			drivePrefix += "/"
			rest = rest[1:]
		}
	} else if isAbsPOSIX {
		rest = rest[1:]
	}

	parts := strings.Split(rest, "/")
	var staticParts []string
	splitIdx := len(parts)
	for i, part := range parts {
		if strings.ContainsAny(part, "*?") {
			splitIdx = i
			break
		}
		if part != "" {
			staticParts = append(staticParts, part)
		}
	}

	remParts := parts[splitIdx:]
	remainder = strings.Join(remParts, "/")

	if drivePrefix != "" {
		if len(staticParts) == 0 {
			return drivePrefix, remainder
		}
		return drivePrefix + strings.Join(staticParts, "/"), remainder
	}
	if isAbsPOSIX {
		if len(staticParts) == 0 {
			return "/", remainder
		}
		return "/" + strings.Join(staticParts, "/"), remainder
	}
	return strings.Join(staticParts, "/"), remainder
}

// expandBraces performs simple single-level/nested `{a,b}` brace expansion
// (capped at 64 expansions to prevent combinatorial blowup).
func expandBraces(pattern string) []string {
	const maxExpansions = 64
	out := []string{pattern}
	for {
		expanded := false
		var next []string
		for _, p := range out {
			openIdx := strings.IndexByte(p, '{')
			if openIdx < 0 {
				next = append(next, p)
				continue
			}
			// Find matching '}' accounting for nested braces.
			depth := 0
			closeIdx := -1
			for i := openIdx; i < len(p); i++ {
				if p[i] == '{' {
					depth++
				} else if p[i] == '}' {
					depth--
					if depth == 0 {
						closeIdx = i
						break
					}
				}
			}
			if closeIdx < 0 {
				next = append(next, p)
				continue
			}
			body := p[openIdx+1 : closeIdx]
			alts := splitTopLevelCommas(body)
			if len(alts) <= 1 {
				next = append(next, p)
				continue
			}
			expanded = true
			prefix := p[:openIdx]
			suffix := p[closeIdx+1:]
			for _, alt := range alts {
				if len(next) >= maxExpansions {
					break
				}
				next = append(next, prefix+alt+suffix)
			}
		}
		out = next
		if !expanded || len(out) >= maxExpansions {
			break
		}
	}
	return out
}

func splitTopLevelCommas(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

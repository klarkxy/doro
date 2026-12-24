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
	activeCWD := w.activeState(ctx).EffectiveCWD(ctx)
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
		matched, err := w.globSinglePattern(curCtx, activeCWD, pat, includeHidden, maxEntries)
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
		if pathHasSkippedDir(basePrefix) {
			return nil, nil
		}
		var disp string
		var hops []string
		walkRoot, disp, hops, err = w.guard.ResolvePathWithHopsCtx(ctx, basePrefix, true)
		if err != nil {
			return nil, err
		}
		if err := w.guard.CheckOperationWithHops(PathOpList, basePrefix, walkRoot, disp, hops); err != nil {
			// Skip sensitive-path guardrail matches silently (consistent with traversal filtering);
			// confinement escapes already returned an error from ResolvePathWithHopsCtx above.
			if errors.Is(err, ErrPathGuardDenied) {
				return nil, nil
			}
			return nil, err
		}
		if rel, relErr := filepath.Rel(activeCWD, walkRoot); relErr == nil && !strings.HasPrefix(rel, "..") && pathHasSkippedDir(rel) {
			return nil, nil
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
		if rel, relErr := filepath.Rel(activeCWD, walkRoot); relErr == nil && !strings.HasPrefix(rel, "..") && pathHasSkippedDir(rel) {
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

		// Prune hidden directories unless includeHidden is true or the pattern can
		// explicitly match a dot-prefixed segment at this depth.
		if d.IsDir() && !includeHidden && strings.HasPrefix(name, ".") {
			if !globPatternCanMatchHiddenDir(patSegs, relSegs, fold) {
				return filepath.SkipDir
			}
		}

		if matchGlobSegmentsWithHidden(patSegs, relSegs, includeHidden, fold) {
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
// no wildcard characters ('*' or '?'), preserving UNC `//server/share` prefixes.
func splitGlobStaticPrefix(slashed string) (prefix, remainder string) {
	isUNC := strings.HasPrefix(slashed, "//")
	isAbsPOSIX := !isUNC && strings.HasPrefix(slashed, "/")
	drivePrefix := ""
	rest := slashed
	if isUNC {
		rest = strings.TrimLeft(slashed, "/")
	} else if isWindowsDriveAbsolute(rest) {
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

	if isUNC {
		if len(staticParts) == 0 {
			return "//", remainder
		}
		return "//" + strings.Join(staticParts, "/"), remainder
	}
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

// expandBraces performs single-level and nested `{a,b}` brace expansion,
// capping the final count at 64 fully-expanded patterns so partially-expanded
// patterns are never returned when hitting the quota.
func expandBraces(pattern string) []string {
	const maxExpansions = 64
	queue := []string{pattern}
	var done []string

	for len(queue) > 0 && len(done) < maxExpansions {
		p := queue[0]
		queue = queue[1:]

		openIdx, closeIdx, alts, ok := findFirstExpandableBrace(p)
		if !ok {
			done = append(done, p)
			continue
		}
		prefix := p[:openIdx]
		suffix := p[closeIdx+1:]
		expanded := make([]string, 0, len(alts))
		for _, alt := range alts {
			expanded = append(expanded, prefix+alt+suffix)
		}
		// Depth-first prepend so fully-expanded outputs emerge deterministically
		// in left-to-right order without filling the quota with unexpanded strings.
		queue = append(expanded, queue...)
	}
	return done
}

func findFirstExpandableBrace(p string) (openIdx, closeIdx int, alts []string, ok bool) {
	for start := 0; start < len(p); start++ {
		if p[start] != '{' {
			continue
		}
		depth := 0
		end := -1
		for i := start; i < len(p); i++ {
			if p[i] == '{' {
				depth++
			} else if p[i] == '}' {
				depth--
				if depth == 0 {
					end = i
					break
				}
			}
		}
		if end < 0 {
			return 0, 0, nil, false
		}
		parts := splitTopLevelCommas(p[start+1 : end])
		if len(parts) > 1 {
			return start, end, parts, true
		}
	}
	return 0, 0, nil, false
}

func pathHasSkippedDir(p string) bool {
	slashed := strings.ReplaceAll(p, `\`, `/`)
	for _, seg := range strings.Split(slashed, "/") {
		if strings.EqualFold(seg, ".git") || strings.EqualFold(seg, "node_modules") {
			return true
		}
	}
	return false
}

// globPatternCanMatchHiddenDir checks whether a hidden directory at relSegs
// could match a prefix of patSegs (only when an explicit dot-prefixed pattern
// segment corresponds to the dot-prefixed directory).
func globPatternCanMatchHiddenDir(patSegs, relSegs []string, fold bool) bool {
	return matchGlobPrefixHidden(patSegs, relSegs, fold)
}

func matchGlobPrefixHidden(pat, rel []string, fold bool) bool {
	if len(rel) == 0 {
		return true
	}
	if len(pat) == 0 {
		return false
	}
	if pat[0] == "**" {
		// "**" skips 0 segments or consumes a non-hidden segment only.
		if matchGlobPrefixHidden(pat[1:], rel, fold) {
			return true
		}
		if !strings.HasPrefix(rel[0], ".") {
			return matchGlobPrefixHidden(pat, rel[1:], fold)
		}
		return false
	}
	if strings.HasPrefix(rel[0], ".") && !strings.HasPrefix(pat[0], ".") {
		return false
	}
	if !wildcardMatchRunes(pat[0], rel[0], fold) {
		return false
	}
	return matchGlobPrefixHidden(pat[1:], rel[1:], fold)
}

// matchGlobSegmentsWithHidden matches full path segments against patSegs,
// enforcing per-segment hidden dot-file rules and rune-aware `*`/`?` matching.
func matchGlobSegmentsWithHidden(pat, path []string, includeHidden, fold bool) bool {
	if len(pat) == 0 {
		return len(path) == 0
	}
	if pat[0] == "**" {
		if matchGlobSegmentsWithHidden(pat[1:], path, includeHidden, fold) {
			return true
		}
		if len(path) > 0 && (includeHidden || !strings.HasPrefix(path[0], ".")) {
			return matchGlobSegmentsWithHidden(pat, path[1:], includeHidden, fold)
		}
		return false
	}
	if len(path) == 0 {
		return false
	}
	if !includeHidden && strings.HasPrefix(path[0], ".") && !strings.HasPrefix(pat[0], ".") {
		return false
	}
	if !wildcardMatchRunes(pat[0], path[0], fold) {
		return false
	}
	return matchGlobSegmentsWithHidden(pat[1:], path[1:], includeHidden, fold)
}

// wildcardMatchRunes matches single-segment glob patterns with '*' (0+ runes)
// and '?' (1 Unicode rune), supporting multi-byte UTF-8 names (e.g. CJK/emoji).
func wildcardMatchRunes(pattern, text string, fold bool) bool {
	if fold {
		pattern = strings.ToLower(pattern)
		text = strings.ToLower(text)
	}
	pr := []rune(pattern)
	tr := []rune(text)
	pi, ti := 0, 0
	starIdx := -1
	matchIdx := 0

	for ti < len(tr) {
		if pi < len(pr) && (pr[pi] == '?' || pr[pi] == tr[ti]) {
			pi++
			ti++
		} else if pi < len(pr) && pr[pi] == '*' {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pr) && pr[pi] == '*' {
		pi++
	}
	return pi == len(pr)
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

const maxGrepGlobExpansions = 256

// expandBracesChecked expands `{a,b}` brace groups up to maxExpansions patterns,
// returning an error instead of silently dropping patterns when the limit is exceeded.
func expandBracesChecked(pattern string, maxExpansions int) ([]string, error) {
	queue := []string{pattern}
	var done []string

	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]

		openIdx, closeIdx, alts, ok := findFirstExpandableBrace(p)
		if !ok {
			if len(done) >= maxExpansions {
				return nil, fmt.Errorf("%w: grep glob brace expansion exceeds maximum of %d patterns", mode.ErrInvalidArgument, maxExpansions)
			}
			done = append(done, p)
			continue
		}
		if len(done)+len(queue)+len(alts) > maxExpansions {
			return nil, fmt.Errorf("%w: grep glob brace expansion exceeds maximum of %d patterns", mode.ErrInvalidArgument, maxExpansions)
		}
		prefix := p[:openIdx]
		suffix := p[closeIdx+1:]
		expanded := make([]string, 0, len(alts))
		for _, alt := range alts {
			expanded = append(expanded, prefix+alt+suffix)
		}
		queue = append(expanded, queue...)
	}
	return done, nil
}

// grepGlobMatcher compiles a user-supplied fs.grep opts.glob filter (supporting
// {a,b} brace expansion, **, *, ?, and [...] character classes).
type grepGlobMatcher struct {
	patterns []grepGlobPattern
	fold     bool
}

type grepGlobPattern struct {
	anchored bool
	segs     []string
}

func compileGrepGlob(raw string) (*grepGlobMatcher, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	expanded, err := expandBracesChecked(trimmed, maxGrepGlobExpansions)
	if err != nil {
		return nil, err
	}
	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	patterns := make([]grepGlobPattern, 0, len(expanded))
	for _, pat := range expanded {
		p := strings.ReplaceAll(strings.TrimSpace(pat), `\`, `/`)
		if p == "" {
			continue
		}
		// Treat trailing "/" as a directory prefix glob (e.g. "sub/" -> "sub/**")
		// before checking anchoring so directory globs match files beneath them.
		if strings.HasSuffix(p, "/") {
			p = strings.TrimRight(p, "/")
			if p == "" {
				continue
			}
			p += "/**"
		}
		// Record whether the pattern contains any path separator BEFORE stripping
		// leading "/" or "./", so root-anchored patterns like "/*.go" or "./*.go"
		// stay anchored to the search root instead of degrading to basename matches.
		anchored := strings.Contains(p, "/")
		for strings.HasPrefix(p, "./") {
			p = p[2:]
		}
		p = strings.TrimLeft(p, "/")
		if p == "" {
			continue
		}
		if !anchored {
			patterns = append(patterns, grepGlobPattern{
				anchored: false,
				segs:     []string{p},
			})
		} else {
			segs := collapseDoubleStars(splitSlashSegments(p))
			if len(segs) > 0 {
				patterns = append(patterns, grepGlobPattern{
					anchored: true,
					segs:     segs,
				})
			}
		}
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	return &grepGlobMatcher{
		patterns: patterns,
		fold:     fold,
	}, nil
}

// Match reports whether relSlash (forward-slash relative path from grep root)
// matches any compiled pattern.
func (m *grepGlobMatcher) Match(relSlash string) bool {
	if m == nil {
		return true
	}
	relSlash = strings.TrimPrefix(strings.ReplaceAll(relSlash, `\`, `/`), "./")
	relSegs := splitSlashSegments(relSlash)
	if len(relSegs) == 0 {
		return false
	}
	base := relSegs[len(relSegs)-1]
	for i := range m.patterns {
		p := &m.patterns[i]
		if !p.anchored {
			if fnmatchSegment(p.segs[0], base, m.fold, false) {
				return true
			}
		} else {
			if matchPathSegments(p.segs, relSegs, m.fold, false) {
				return true
			}
		}
	}
	return false
}

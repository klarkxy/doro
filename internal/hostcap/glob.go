package hostcap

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

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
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
	var opts map[string]any
	var baseDirRaw string

	if len(args) >= 2 && args[1] != nil {
		opts, ok = args[1].(map[string]any)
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
	}
	entries, err := newEntryPage(opts)
	if err != nil {
		return nil, err
	}

	windowCWD := w.readCWD(w.withActiveCWD(ctx))
	activeCWD := windowCWD
	displayBase := "."
	if strings.TrimSpace(baseDirRaw) != "" {
		resolvedBase, disp, hops, err := w.guard.ResolvePathFrom(windowCWD, baseDirRaw, true)
		if err != nil {
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, baseDirRaw); rh != nil {
				rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
			}
			return nil, err
		}
		if err := w.guard.CheckOperationWithHops(pathguard.PathOpList, baseDirRaw, resolvedBase, disp, hops); err != nil {
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, disp); rh != nil {
				rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
			}
			return nil, err
		}
		info, err := os.Stat(resolvedBase)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("glob cwd %q is not an existing directory", disp)
		}
		activeCWD = resolvedBase
		displayBase = disp
	}
	patterns, clipped := expandBraces(strings.TrimSpace(rawPattern))
	plans := make([]globPatternPlan, 0, len(patterns))
	type approvalTarget struct {
		root           string
		display        string
		outOfWorkspace bool
	}
	var approvalTargets []approvalTarget
	seenRoots := make(map[string]struct{}, len(patterns)+1)
	addApprovalTarget := func(root, disp string) {
		if root == "" {
			return
		}
		if _, dup := seenRoots[root]; dup {
			return
		}
		seenRoots[root] = struct{}{}
		if disp == "" {
			disp = w.guard.DisplayPath(root, windowCWD)
		}
		approvalTargets = append(approvalTargets, approvalTarget{
			root:           root,
			display:        disp,
			outOfWorkspace: w.isOutOfWorkspace(root),
		})
	}

	for _, pat := range patterns {
		plan, planErr := w.planGlobPattern(windowCWD, activeCWD, pat)
		if planErr != nil {
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, displayBase); rh != nil {
				rh.MarkDenied(receiptErrorCategory(planErr, "path_guard"), planErr.Error())
			}
			return nil, planErr
		}
		plans = append(plans, plan)
		if !plan.skip && plan.walkRoot != "" {
			addApprovalTarget(plan.walkRoot, plan.displayRoot)
		}
	}
	if len(approvalTargets) == 0 {
		addApprovalTarget(activeCWD, displayBase)
	}

	rhTarget := displayBase
	if len(approvalTargets) == 1 && approvalTargets[0].display != "" {
		rhTarget = approvalTargets[0].display
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, rhTarget)
	for _, tgt := range approvalTargets {
		if err := w.checkApproval(ctx, approval.Action{
			Kind:           approval.ActionFSRead,
			Mutating:       false,
			OutOfWorkspace: tgt.outOfWorkspace,
			Target:         tgt.display,
			Detail:         "fs.glob",
		}, rh); err != nil {
			return nil, err
		}
	}
	rh.MarkStarted(nil)

	page := globPage{entryPage: entries}
	if len(plans) > 1 {
		page.seen = make(map[string]bool)
	}
	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			rh.MarkFailed("canceled", err.Error(), nil)
			return nil, err
		}
		if err := w.executeGlobPlan(ctx, activeCWD, plan, includeHidden, &page); err != nil {
			rh.MarkFailed(receiptErrorCategory(err, "io_error"), err.Error(), nil)
			return nil, err
		}
		if page.stopped() {
			break
		}
	}
	if clipped && page.exhausted == "" {
		page.exhausted = "maxPatterns"
	}
	// Preserve glob's existing sorted page. Offsets follow discovery order
	// (brace expansion, then WalkDir), so even overlapping patterns can be
	// resumed without sorting or retaining the entire tree.
	slices.SortFunc(page.items, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
	if err := ctx.Err(); err != nil {
		rh.MarkFailed("canceled", err.Error(), nil)
		return nil, err
	}
	rh.MarkCompleted(nil, nil)
	result := page.result("fs.glob")
	if clipped && page.exhausted != "maxPatterns" && result.SourceWarning != nil {
		result.SourceWarning.Hint += " Also split the clipped brace alternatives and deduplicate the results."
	}
	return result, nil
}

type globPage struct {
	*entryPage
	seen map[string]bool
}

func (p *globPage) stopped() bool {
	return p.more || p.exhausted != ""
}

func (p *globPage) add(path string) {
	if p.seen != nil {
		if p.seen[path] {
			return
		}
		// Offsets must not make the set of retained names unbounded.
		// A single pattern needs no such set and can page past this cap.
		if len(p.seen) >= hardListMaxEntries {
			p.exhausted = "dedupLimit"
			// A unique name beyond the cap may itself precede a deep
			// offset. Only claim an omitted result after reaching it.
			p.more = p.skipped == p.offset
			return
		}
		p.seen[path] = true
	}
	if p.take() {
		p.items = append(p.items, path)
	}
}

func (w *workspace) globDisplayPath(path, cwd string) string {
	// WalkDir preserves the spelling of each entry. Folded comparisons
	// (including filepath.Rel on Windows) can merge distinct siblings.
	if path == cwd {
		return "."
	}
	sep := string(filepath.Separator)
	if rel, ok := strings.CutPrefix(path, strings.TrimSuffix(cwd, sep)+sep); ok {
		return filepath.ToSlash(rel)
	}
	if !w.guard.Confined() {
		return filepath.ToSlash(path)
	}
	if runtime.GOOS == "windows" && filepath.VolumeName(cwd) == filepath.VolumeName(path) {
		// Keep the exact sibling name without exposing an absolute path.
		from, to := pathguard.SplitPathComponents(cwd), pathguard.SplitPathComponents(path)
		for len(from) > 0 && len(to) > 0 && from[0] == to[0] {
			from, to = from[1:], to[1:]
		}
		return strings.TrimSuffix(strings.Repeat("../", len(from))+strings.Join(to, "/"), "/")
	}
	return w.guard.DisplayPath(path, cwd)
}

type globPatternPlan struct {
	slashed     string
	patSegs     []string
	walkRoot    string
	displayRoot string
	skip        bool
	unknownIO   bool
}

func (w *workspace) planGlobPattern(windowCWD, activeCWD, rawPat string) (globPatternPlan, error) {
	if strings.ContainsRune(rawPat, '\x00') {
		return globPatternPlan{}, fmt.Errorf("%w: glob pattern contains NUL byte", pathguard.ErrPathGuardDenied)
	}

	slashed := strings.ReplaceAll(rawPat, `\`, `/`)
	// Expand leading ~/ against guard's homeDir if present.
	if strings.HasPrefix(slashed, "~/") || slashed == "~" {
		slashed = strings.ReplaceAll(w.guard.ExpandTilde(slashed), `\`, `/`)
	}

	// Split static prefix (no wildcards) from dynamic wildcard suffix so we resolve
	// the deepest static ancestor BEFORE approval checking and traversal.
	basePrefix, patRemainder := splitGlobStaticPrefix(slashed)

	patSegs := pathguard.SplitSlashSegments(patRemainder)
	excluded := globRequiresSkippedDir(patSegs)
	walkRoot := activeCWD
	displayRoot := w.guard.DisplayPath(walkRoot, windowCWD)
	if basePrefix != "" {
		if pathHasSkippedDir(basePrefix) {
			return globPatternPlan{skip: true}, nil
		}
		var hops []string
		var err error
		walkRoot, _, hops, err = w.guard.ResolvePathFrom(activeCWD, basePrefix, true)
		if errors.Is(err, pathguard.ErrPathInspection) {
			if excluded || (!w.guard.HasAllowedRules() &&
				errors.Is(w.guard.CheckOperationWithHops(pathguard.PathOpList, basePrefix, "", "", hops), pathguard.ErrPathGuardDenied)) {
				return globPatternPlan{skip: true}, nil
			}
			return globPatternPlan{skip: true, unknownIO: true}, nil
		}
		if missingEntryTarget(err) {
			return globPatternPlan{skip: true}, nil
		}
		if err != nil {
			return globPatternPlan{}, err
		}
		displayRoot = w.guard.DisplayPath(walkRoot, windowCWD)
		if err := w.guard.CheckOperationWithHops(pathguard.PathOpList, basePrefix, walkRoot, displayRoot, hops); err != nil {
			if errors.Is(err, pathguard.ErrPathGuardDenied) {
				return globPatternPlan{skip: true}, nil
			}
			return globPatternPlan{}, err
		}
		if rel, relErr := filepath.Rel(activeCWD, walkRoot); relErr == nil && !strings.HasPrefix(rel, "..") && pathHasSkippedDir(rel) {
			return globPatternPlan{skip: true}, nil
		}
	}
	if excluded {
		return globPatternPlan{skip: true}, nil
	}
	return globPatternPlan{
		slashed:     slashed,
		patSegs:     patSegs,
		walkRoot:    walkRoot,
		displayRoot: displayRoot,
	}, nil
}

func (w *workspace) executeGlobPlan(ctx context.Context, activeCWD string, plan globPatternPlan, includeHidden bool, page *globPage) error {
	if plan.unknownIO {
		page.unknown = "ioError"
		return nil
	}
	if plan.skip {
		return nil
	}
	walkRoot := plan.walkRoot
	patSegs := plan.patSegs
	slashed := plan.slashed

	info, statErr := os.Stat(walkRoot)
	if statErr != nil {
		if !missingEntryTarget(statErr) {
			page.unknown = "ioError"
		}
		return nil
	}
	// A static target participates in the same deduplication and page
	// boundary as wildcard results from all the other expansions.
	if len(patSegs) == 0 {
		if !w.guard.IsSensitiveForTraversal(walkRoot) {
			page.add(w.globDisplayPath(walkRoot, activeCWD))
		}
		return nil
	}
	if !info.IsDir() {
		return nil
	}

	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin" || pathguard.IsWindowsStylePath(slashed)
	patSegs = pathguard.CollapseDoubleStars(patSegs)
	// Skip hidden subtrees before matching their ancestors against **.
	matchHidden := includeHidden || slices.ContainsFunc(patSegs, func(seg string) bool {
		return strings.HasPrefix(seg, ".")
	})

	return filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			page.unknown = "ioError"
			return nil
		}
		if path == walkRoot {
			return nil
		}

		if !page.canProbe() {
			return filepath.SkipAll
		}
		name := d.Name()
		if shouldSkipDefaultDir(name, d.IsDir(), matchHidden) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(walkRoot, path)
		if relErr != nil {
			page.unknown = "ioError"
			return nil
		}
		relSegs := pathguard.SplitSlashSegments(filepath.ToSlash(rel))

		match, descend, err := globMatch(ctx, patSegs, relSegs, includeHidden, fold)
		if err != nil {
			return err
		}
		if !match && (!d.IsDir() || !descend) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !page.allowed(w, path, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if match {
			page.add(w.globDisplayPath(path, activeCWD))
			if page.stopped() {
				return filepath.SkipAll
			}
		}
		if d.IsDir() && !descend {
			return filepath.SkipDir
		}
		return nil
	})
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
	} else if pathguard.IsWindowsDriveAbsolute(rest) {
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

const maxGlobExpansions = 64

// Retain only the first fully expanded patterns, in left-to-right order.
// An unexpanded branch may match no files, so clipping cannot prove there
// are additional results.
func expandBraces(pattern string) ([]string, bool) {
	queue := []string{pattern}
	var done []string
	clipped := false
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		open, close, alts, ok := findFirstExpandableBrace(p)
		if !ok {
			done = append(done, p)
			continue
		}
		remaining := maxGlobExpansions - len(done)
		if len(alts)+len(queue) > remaining {
			clipped = true
			alts = alts[:min(len(alts), remaining)]
			queue = queue[:remaining-len(alts)]
		}
		expanded := make([]string, 0, len(alts)+len(queue))
		for _, alt := range alts {
			expanded = append(expanded, p[:open]+alt+p[close+1:])
		}
		queue = append(expanded, queue...)
	}
	return done, clipped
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

func globRequiresSkippedDir(segs []string) bool {
	// Trailing ** can match zero names. The last required segment may
	// itself be a regular file named node_modules or .git.
	for len(segs) > 0 && segs[len(segs)-1] == "**" {
		segs = segs[:len(segs)-1]
	}
	for i := 0; i+1 < len(segs); i++ {
		if shouldSkipDefaultDir(segs[i], true, true) {
			return true
		}
	}
	return false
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

// globMatch reports both an exact match and whether a descendant can
// match. Keep one row of reachable path prefixes, so repeated ** segments
// never branch recursively. Unlike gitignore a trailing ** can match zero
// segments, and implicit wildcards need explicit permission for dotfiles.
func globMatch(ctx context.Context, pat, path []string, includeHidden, fold bool) (match, descend bool, err error) {
	reachable := make([]bool, len(path)+1)
	reachable[0] = true
	for i, pattern := range pat {
		if err := ctx.Err(); err != nil {
			return false, false, err
		}
		if pattern == "**" {
			for j, name := range path {
				if j%64 == 0 && ctx.Err() != nil {
					return false, false, ctx.Err()
				}
				if reachable[j] && (includeHidden || !strings.HasPrefix(name, ".")) {
					reachable[j+1] = true
				}
			}
		} else {
			// Drop prefixes that cannot consume their next name before
			// folding or decoding a potentially long pattern.
			if !includeHidden && !strings.HasPrefix(pattern, ".") {
				for j, name := range path {
					if reachable[j] && strings.HasPrefix(name, ".") {
						reachable[j] = false
					}
				}
			}
			if !slices.Contains(reachable[:len(path)], true) {
				return false, descend, nil
			}
			if fold {
				pattern = strings.ToLower(pattern)
			}
			runes := []rune(pattern)
			// Traverse backwards to read the previous row before overwriting it.
			for j := len(path) - 1; j >= 0; j-- {
				if j%64 == 0 && ctx.Err() != nil {
					return false, false, ctx.Err()
				}
				reachable[j+1] = reachable[j] && wildcardMatchRunes(runes, path[j], fold)
			}
			reachable[0] = false
		}
		if reachable[len(path)] && (i+1 < len(pat) || pattern == "**") {
			descend = true
		}
	}
	return reachable[len(path)], descend, nil
}

// wildcardMatchRunes matches single-segment glob patterns with '*' (0+ runes)
// and '?' (1 Unicode rune), supporting multi-byte UTF-8 names (e.g. CJK/emoji).
func wildcardMatchRunes(pr []rune, text string, fold bool) bool {
	if fold {
		text = strings.ToLower(text)
	}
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
			segs := pathguard.CollapseDoubleStars(pathguard.SplitSlashSegments(p))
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

func grepPathSegments(relSlash string) []string {
	return pathguard.SplitSlashSegments(strings.TrimPrefix(strings.ReplaceAll(relSlash, `\`, "/"), "./"))
}

// Match reports whether relSlash (forward-slash relative path from grep root)
// matches any compiled pattern.
func (m *grepGlobMatcher) Match(relSlash string) bool {
	if m == nil {
		return true
	}
	relSegs := grepPathSegments(relSlash)
	if len(relSegs) == 0 {
		return false
	}
	base := relSegs[len(relSegs)-1]
	for i := range m.patterns {
		p := &m.patterns[i]
		if !p.anchored {
			if pathguard.FnmatchSegment(p.segs[0], base, m.fold, false) {
				return true
			}
		} else {
			if pathguard.MatchPathSegments(p.segs, relSegs, m.fold, false) {
				return true
			}
		}
	}
	return false
}

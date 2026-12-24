package preset

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const maxGitignoreFileBytes = 1 * 1024 * 1024 // 1 MiB

// gitignoreRule represents one parsed rule line from a .gitignore file.
type gitignoreRule struct {
	negated  bool
	dirOnly  bool
	anchored bool
	// segs holds path segments when anchored is true, or a single basename pattern when anchored is false.
	segs []string
}

type gitignoreFrame struct {
	dir   string // canonical/cleaned absolute directory containing the .gitignore
	rules []gitignoreRule
}

// gitignoreStack tracks active .gitignore rule frames along the current
// directory traversal path (outermost ancestor first, deepest directory last).
type gitignoreStack struct {
	frames []gitignoreFrame
}

// loadAncestorGitignores initializes a gitignoreStack with .gitignore files from
// the enclosing repository or workspace boundary down to (but NOT including)
// targetDir, so targetDir/.gitignore can be pushed uniformly on directory entry.
func loadAncestorGitignores(guard *PathGuard, targetDir string) *gitignoreStack {
	stack := &gitignoreStack{}
	boundary := findGitignoreBoundary(guard, targetDir)
	if boundary == "" || sameCleanPath(boundary, targetDir) {
		return stack
	}

	// Collect directories from filepath.Dir(targetDir) up to boundary (inclusive),
	// then load outermost-first.
	var dirs []string
	cur := filepath.Dir(targetDir)
	for {
		dirs = append(dirs, cur)
		if sameCleanPath(cur, boundary) {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		stack.PushDir(guard, dirs[i])
	}
	return stack
}

// findGitignoreBoundary determines the outermost ancestor directory from which
// .gitignore files apply to targetDir:
//  1. The nearest ancestor (or targetDir itself) containing ".git" (file or dir),
//     stopping before escaping a matched workspace root.
//  2. Otherwise, the enclosing workspace root if targetDir is inside one.
//  3. Otherwise, targetDir itself.
func findGitignoreBoundary(guard *PathGuard, targetDir string) string {
	cleanTarget := filepath.Clean(targetDir)
	wsRoot := ""
	if guard != nil {
		if root, ok := guard.matchRoot(cleanTarget); ok {
			wsRoot = filepath.Clean(root)
		}
	}

	cur := cleanTarget
	for {
		if hasDotGitEntry(cur) {
			return cur
		}
		if wsRoot != "" && sameCleanPath(cur, wsRoot) {
			return wsRoot
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		// Never walk above a confined workspace root.
		if guard != nil && guard.Confined() {
			if _, ok := guard.matchRoot(parent); !ok {
				return cur
			}
		}
		cur = parent
	}

	if wsRoot != "" {
		return wsRoot
	}
	return cleanTarget
}

func hasDotGitEntry(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

func sameCleanPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// PushDir reads dir/.gitignore (if present and permitted by guard) and pushes
// its parsed rules onto the stack. It returns true if a frame was pushed.
func (s *gitignoreStack) PushDir(guard *PathGuard, dir string) bool {
	data, ok := readSafeGitignore(guard, dir)
	if !ok {
		return false
	}
	rules := parseGitignore(data)
	if len(rules) == 0 {
		return false
	}
	s.frames = append(s.frames, gitignoreFrame{
		dir:   filepath.Clean(dir),
		rules: rules,
	})
	return true
}

// Pop removes the innermost pushed .gitignore frame.
func (s *gitignoreStack) Pop() {
	if len(s.frames) > 0 {
		s.frames = s.frames[:len(s.frames)-1]
	}
}

// IsIgnored evaluates all active .gitignore frames from outermost to innermost
// for absPath (with isDir indicating whether absPath is a directory).
// Later matching rules override earlier ones (including negation rules).
func (s *gitignoreStack) IsIgnored(absPath string, isDir bool) bool {
	if s == nil || len(s.frames) == 0 {
		return false
	}
	ignored := false
	for i := range s.frames {
		frame := &s.frames[i]
		rel, err := filepath.Rel(frame.dir, absPath)
		if err != nil {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == "." || relSlash == "" || relSlash == ".." || strings.HasPrefix(relSlash, "../") {
			continue
		}
		relSegs := splitSlashSegments(relSlash)
		if len(relSegs) == 0 {
			continue
		}
		base := relSegs[len(relSegs)-1]
		for j := range frame.rules {
			rule := &frame.rules[j]
			if rule.dirOnly && !isDir {
				continue
			}
			var matched bool
			if rule.anchored {
				matched = matchPathSegments(rule.segs, relSegs, false, true)
			} else {
				matched = fnmatchSegment(rule.segs[0], base, false, true)
			}
			if matched {
				ignored = !rule.negated
			}
		}
	}
	return ignored
}

func readSafeGitignore(guard *PathGuard, dir string) ([]byte, bool) {
	giPath := filepath.Join(dir, ".gitignore")
	linfo, err := os.Lstat(giPath)
	if err != nil || linfo.IsDir() {
		return nil, false
	}
	target := giPath
	if linfo.Mode()&(os.ModeSymlink|fsModeIrregular) != 0 {
		if guard != nil {
			if err := guard.CheckLinkTargetConfined(giPath, ".gitignore"); err != nil {
				return nil, false
			}
		}
		resolved, evalErr := filepath.EvalSymlinks(giPath)
		if evalErr != nil {
			return nil, false
		}
		if guard != nil && guard.IsSensitiveForTraversal(resolved) {
			return nil, false
		}
		fi, statErr := os.Stat(resolved)
		if statErr != nil || !fi.Mode().IsRegular() || fi.Size() > maxGitignoreFileBytes {
			return nil, false
		}
		target = resolved
	} else if !linfo.Mode().IsRegular() || linfo.Size() > maxGitignoreFileBytes {
		return nil, false
	}
	if guard != nil && guard.IsSensitiveForTraversal(giPath) {
		return nil, false
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxGitignoreFileBytes+1))
	if err != nil || len(data) > maxGitignoreFileBytes {
		return nil, false
	}
	return data, true
}

const fsModeIrregular = os.ModeIrregular

// parseGitignore parses gitignore(5) content into an ordered list of rules.
func parseGitignore(data []byte) []gitignoreRule {
	// Strip UTF-8 BOM if present at the start of the file.
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	var rules []gitignoreRule
	for len(data) > 0 {
		idx := bytes.IndexByte(data, '\n')
		var rawLine []byte
		if idx < 0 {
			rawLine = data
			data = nil
		} else {
			rawLine = data[:idx]
			data = data[idx+1:]
		}
		if len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\r' {
			rawLine = rawLine[:len(rawLine)-1]
		}
		if rule, ok := parseGitignoreLine(string(rawLine)); ok {
			rules = append(rules, rule)
		}
	}
	return rules
}

func parseGitignoreLine(line string) (gitignoreRule, bool) {
	if line == "" {
		return gitignoreRule{}, false
	}
	// Comments start with an unescaped '#'.
	if line[0] == '#' {
		return gitignoreRule{}, false
	}
	// Strip unescaped trailing spaces per gitignore(5).
	line = trimUnescapedTrailingSpaces(line)
	if line == "" {
		return gitignoreRule{}, false
	}

	negated := false
	if line[0] == '!' {
		negated = true
		line = line[1:]
		if line == "" {
			return gitignoreRule{}, false
		}
	}

	dirOnly := false
	if strings.HasSuffix(line, "/") {
		dirOnly = true
		line = strings.TrimRight(line, "/")
		if line == "" {
			return gitignoreRule{}, false
		}
	}

	anchored := false
	if strings.Contains(line, "/") {
		anchored = true
		line = strings.TrimLeft(line, "/")
		if line == "" {
			return gitignoreRule{}, false
		}
	}

	if !anchored {
		return gitignoreRule{
			negated:  negated,
			dirOnly:  dirOnly,
			anchored: false,
			segs:     []string{line},
		}, true
	}

	segs := collapseDoubleStars(splitSlashSegments(line))
	if len(segs) == 0 {
		return gitignoreRule{}, false
	}
	return gitignoreRule{
		negated:  negated,
		dirOnly:  dirOnly,
		anchored: true,
		segs:     segs,
	}, true
}

func trimUnescapedTrailingSpaces(s string) string {
	end := len(s)
	for end > 0 && s[end-1] == ' ' {
		// Count consecutive backslashes immediately preceding this space.
		bs := 0
		for i := end - 2; i >= 0 && s[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			// Escaped space ("\ "): keep it and stop trimming.
			break
		}
		end--
	}
	return s[:end]
}

func collapseDoubleStars(segs []string) []string {
	if len(segs) == 0 {
		return nil
	}
	out := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg == "**" && len(out) > 0 && out[len(out)-1] == "**" {
			continue
		}
		out = append(out, seg)
	}
	return out
}

// grepGlobMatcher compiles a user-supplied fs.grep opts.glob filter (supporting
// {a,b} brace expansion, **, *, ?, and [...] character classes).
type grepGlobMatcher struct {
	patterns []grepGlobPattern
	fold     bool
}

type grepGlobPattern struct {
	hasSlash bool
	segs     []string
}

func compileGrepGlob(raw string) *grepGlobMatcher {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	expanded := expandBraces(trimmed)
	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	patterns := make([]grepGlobPattern, 0, len(expanded))
	for _, pat := range expanded {
		p := strings.ReplaceAll(strings.TrimSpace(pat), `\`, `/`)
		for strings.HasPrefix(p, "./") {
			p = p[2:]
		}
		p = strings.TrimLeft(p, "/")
		p = strings.TrimRight(p, "/")
		if p == "" {
			continue
		}
		if !strings.Contains(p, "/") {
			patterns = append(patterns, grepGlobPattern{
				hasSlash: false,
				segs:     []string{p},
			})
		} else {
			segs := collapseDoubleStars(splitSlashSegments(p))
			if len(segs) > 0 {
				patterns = append(patterns, grepGlobPattern{
					hasSlash: true,
					segs:     segs,
				})
			}
		}
	}
	if len(patterns) == 0 {
		return nil
	}
	return &grepGlobMatcher{
		patterns: patterns,
		fold:     fold,
	}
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
		if !p.hasSlash {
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

// matchPathSegments matches pathSegs against patSegs with "**" wildcard support
// in O(len(patSegs) * len(pathSegs)) time using iterative dynamic programming.
// A trailing "**" (e.g. "abc/**") requires at least one path segment after "abc"
// per gitignore(5), while leading/middle "**" matches zero or more segments.
func matchPathSegments(patSegs, pathSegs []string, fold, allowEscape bool) bool {
	P := len(patSegs)
	S := len(pathSegs)
	// dp[j] = whether patSegs[i:] matches pathSegs[j:].
	next := make([]bool, S+1)
	curr := make([]bool, S+1)
	next[S] = true // empty pat matches empty path

	for i := P - 1; i >= 0; i-- {
		clear(curr)
		pat := patSegs[i]
		if pat == "**" {
			if i == P-1 {
				// Trailing "**" (or standalone "**") requires >= 1 remaining path segment.
				for j := 0; j < S; j++ {
					curr[j] = true
				}
			} else {
				// Leading or middle "**" matches 0 or more segments:
				// curr[j] = next[j] || (j < S && curr[j+1])
				curr[S] = next[S]
				for j := S - 1; j >= 0; j-- {
					curr[j] = next[j] || curr[j+1]
				}
			}
		} else {
			for j := S - 1; j >= 0; j-- {
				if next[j+1] && fnmatchSegment(pat, pathSegs[j], fold, allowEscape) {
					curr[j] = true
				}
			}
		}
		curr, next = next, curr
	}
	return next[0]
}

// fnmatchSegment matches a single path segment (no '/') against a glob pattern
// supporting '*', '?', '[...]' character classes (with [!...] / [^...] negation
// and a-z ranges), and optional backslash escaping (for gitignore).
// Operates on Unicode runes in O(len(pat) * len(text)) worst-case time.
func fnmatchSegment(pattern, text string, fold, allowEscape bool) bool {
	if fold {
		pattern = strings.ToLower(pattern)
		text = strings.ToLower(text)
	}
	pr := []rune(pattern)
	tr := []rune(text)

	pi, ti := 0, 0
	starPI, starTI := -1, -1

	for ti < len(tr) {
		if pi < len(pr) {
			switch pr[pi] {
			case '*':
				// Collapse consecutive '*'.
				for pi < len(pr) && pr[pi] == '*' {
					pi++
				}
				starPI = pi
				starTI = ti
				continue
			case '?':
				pi++
				ti++
				continue
			case '\\':
				if allowEscape && pi+1 < len(pr) {
					if pr[pi+1] == tr[ti] {
						pi += 2
						ti++
						continue
					}
				} else if pr[pi] == tr[ti] {
					pi++
					ti++
					continue
				}
			case '[':
				if matched, nextPI, valid := matchCharClass(pr, pi, tr[ti], allowEscape); valid {
					if matched {
						pi = nextPI
						ti++
						continue
					}
				} else if pr[pi] == tr[ti] {
					// Unclosed '[' treated as a literal '['.
					pi++
					ti++
					continue
				}
			default:
				if pr[pi] == tr[ti] {
					pi++
					ti++
					continue
				}
			}
		}
		if starPI != -1 {
			starTI++
			ti = starTI
			pi = starPI
			continue
		}
		return false
	}

	for pi < len(pr) && pr[pi] == '*' {
		pi++
	}
	return pi == len(pr)
}

// matchCharClass parses and evaluates a '[...]' character class starting at pr[start] == '['.
// Returns (matched, indexAfterClosingBracket, validClass).
func matchCharClass(pr []rune, start int, ch rune, allowEscape bool) (bool, int, bool) {
	i := start + 1
	if i >= len(pr) {
		return false, start, false
	}
	negate := false
	if pr[i] == '!' || pr[i] == '^' {
		negate = true
		i++
	}
	matched := false
	first := true
	for i < len(pr) {
		if pr[i] == ']' && !first {
			if negate {
				return !matched, i + 1, true
			}
			return matched, i + 1, true
		}
		first = false

		lo, nextI := readClassRune(pr, i, allowEscape)
		i = nextI
		// Check for range lo-hi (only if '-' is followed by a non-']' rune).
		if i+1 < len(pr) && pr[i] == '-' && pr[i+1] != ']' {
			hi, afterHi := readClassRune(pr, i+1, allowEscape)
			i = afterHi
			if ch >= lo && ch <= hi {
				matched = true
			}
		} else if ch == lo {
			matched = true
		}
	}
	// Unclosed '[' -> not a valid class.
	return false, start, false
}

func readClassRune(pr []rune, i int, allowEscape bool) (rune, int) {
	if allowEscape && pr[i] == '\\' && i+1 < len(pr) {
		return pr[i+1], i + 2
	}
	return pr[i], i + 1
}

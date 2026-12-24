package preset

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestParseGitignoreAndMatchRules(t *testing.T) {
	root := t.TempDir()
	// Include UTF-8 BOM, CRLF lines, comments, escaped characters, trailing spaces,
	// anchored/unanchored rules, directory-only rules, ** patterns, char classes, and negation.
	content := "\xEF\xBB\xBF" +
		"# comment line\r\n" +
		"   \r\n" +
		"*.log   \r\n" +
		"!important.log\r\n" +
		"\\#literal-hash.txt\r\n" +
		"\\!literal-bang.txt\r\n" +
		"trail\\ \r\n" +
		"build/\r\n" +
		"/root-only.txt\r\n" +
		"doc/frotz\r\n" +
		"a/**/b\r\n" +
		"abc/**\r\n" +
		"!abc/keep.txt\r\n" +
		"file[0-9].[ch]\r\n" +
		"neg[!0-9].txt\r\n" +
		"**/deep/target.tmp\r\n"

	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(content), 0o600); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}

	stack := &gitignoreStack{}
	if !stack.PushDir(nil, root) {
		t.Fatalf("expected PushDir to load root .gitignore")
	}

	cases := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{"debug.log", false, true},
		{"sub/debug.log", false, true},
		{"important.log", false, false},
		{"sub/important.log", false, false},
		{"#literal-hash.txt", false, true},
		{"!literal-bang.txt", false, true},
		{"trail ", false, true},
		{"trail", false, false},
		{"build", true, true},
		{"build", false, false}, // dirOnly does not match file named "build"
		{"sub/build", true, true},
		{"root-only.txt", false, true},
		{"sub/root-only.txt", false, false}, // anchored to root
		{"doc/frotz", false, true},
		{"sub/doc/frotz", false, false}, // mid-slash anchors to .gitignore dir
		{"a/b", false, true},
		{"a/x/b", false, true},
		{"a/x/y/b", false, true},
		{"x/a/b", false, false},
		{"abc", true, false}, // abc/** must NOT ignore dir abc itself
		{"abc/drop.txt", false, true},
		{"abc/sub/drop.txt", false, true},
		{"abc/keep.txt", false, false}, // negated inside non-ignored dir abc
		{"file3.c", false, true},
		{"file9.h", false, true},
		{"filea.c", false, false},
		{"nega.txt", false, true},
		{"neg5.txt", false, false},
		{"deep/target.tmp", false, true},
		{"x/y/deep/target.tmp", false, true},
		{"source.go", false, false},
	}

	for _, tc := range cases {
		abs := filepath.Join(root, filepath.FromSlash(tc.rel))
		if got := stack.IsIgnored(abs, tc.isDir); got != tc.want {
			t.Errorf("IsIgnored(%q, isDir=%v) = %v, want %v", tc.rel, tc.isDir, got, tc.want)
		}
	}
}

func TestGitignoreNestedOverrideAndAncestorLoading(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "logs", "prod")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".gitignore"), []byte("*.log\n*.tmp\n!keep.tmp\n"), 0o600); err != nil {
		t.Fatalf("write root .gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "logs", ".gitignore"), []byte("!important.log\nkeep.tmp\n"), 0o600); err != nil {
		t.Fatalf("write logs/.gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".gitignore"), []byte("important.log\n!critical.log\n"), 0o600); err != nil {
		t.Fatalf("write logs/prod/.gitignore: %v", err)
	}

	guard, err := NewPathGuard([]string{ws}, true, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	stack := loadAncestorGitignores(guard, sub)
	pushed := stack.PushDir(guard, sub)
	if !pushed {
		t.Fatalf("expected sub .gitignore to push")
	}

	// Root ignores *.log; logs/ un-ignores important.log; logs/prod/ re-ignores important.log and un-ignores critical.log.
	if !stack.IsIgnored(filepath.Join(sub, "other.log"), false) {
		t.Fatalf("expected other.log ignored by root *.log")
	}
	if !stack.IsIgnored(filepath.Join(sub, "important.log"), false) {
		t.Fatalf("expected important.log re-ignored by logs/prod/.gitignore")
	}
	if stack.IsIgnored(filepath.Join(sub, "critical.log"), false) {
		t.Fatalf("expected critical.log un-ignored by logs/prod/.gitignore")
	}
	if !stack.IsIgnored(filepath.Join(sub, "keep.tmp"), false) {
		t.Fatalf("expected keep.tmp re-ignored by logs/.gitignore")
	}

	// Popping logs/prod restores logs/.gitignore precedence.
	stack.Pop()
	if stack.IsIgnored(filepath.Join(ws, "logs", "important.log"), false) {
		t.Fatalf("expected logs/important.log un-ignored after popping prod")
	}
}

func TestGrepGlobMatcher(t *testing.T) {
	cases := []struct {
		glob string
		rel  string
		want bool
	}{
		{"*.go", "main.go", true},
		{"*.go", "internal/preset/coding.go", true},
		{"*.go", "internal/preset/coding.txt", false},
		{"*.{go,md}", "README.md", true},
		{"*.{go,md}", "a/b/c.go", true},
		{"*.{go,md}", "a/b/c.ts", false},
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/c.go", true},
		{"internal/**/*.go", "internal/a.go", true},
		{"internal/**/*.go", "internal/x/y/z.go", true},
		{"internal/**/*.go", "cmd/a.go", false},
		{"sub/*.txt", "sub/a.txt", true},
		{"sub/*.txt", "sub/deep/a.txt", false},
		{"sub/*.txt", "a.txt", false},
		{"./sub/*.txt", "sub/a.txt", true},
		{"/*.go", "main.go", true},
		{"/*.go", "sub/main.go", false},
		{"./*.go", "main.go", true},
		{"./*.go", "sub/main.go", false},
		{"sub/", "sub/a.go", true},
		{"sub/", "sub/deep/a.go", true},
		{"sub/", "a.go", false},
		{"sub/*/", "sub/x/a.go", true},
		{"sub/*/", "sub/a.go", false},
		{"src/**", "src/a.go", true},
		{"src/**", "src/nested/b.go", true},
		{"file[0-9].txt", "dir/file7.txt", true},
		{"file[0-9].txt", "dir/filex.txt", false},
		{"file[!0-9].txt", "dir/filex.txt", true},
		{"file[!0-9].txt", "dir/file7.txt", false},
	}

	for _, tc := range cases {
		m, err := compileGrepGlob(tc.glob)
		if err != nil {
			t.Fatalf("compileGrepGlob(%q) err = %v", tc.glob, err)
		}
		if m == nil {
			t.Fatalf("compileGrepGlob(%q) = nil", tc.glob)
		}
		if got := m.Match(tc.rel); got != tc.want {
			t.Errorf("glob(%q).Match(%q) = %v, want %v", tc.glob, tc.rel, got, tc.want)
		}
	}

	// Brace expansion exceeding maxGrepGlobExpansions returns an explicit error
	// instead of silently dropping patterns.
	if _, err := compileGrepGlob("{a,b,c,d}{1,2,3,4}{w,x,y,z}{p,q,r,s}{m,n}"); err == nil {
		t.Fatalf("expected error for excessive brace expansion (>256 patterns)")
	}
}

func TestGitignoreCaseSensitivityByOS(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.log\n"), 0o600); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	stack := &gitignoreStack{}
	if !stack.PushDir(nil, root) {
		t.Fatalf("PushDir failed")
	}
	wantUpper := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	if got := stack.IsIgnored(filepath.Join(root, "DEBUG.LOG"), false); got != wantUpper {
		t.Fatalf("IsIgnored(DEBUG.LOG) on %s = %v, want %v", runtime.GOOS, got, wantUpper)
	}
}

func TestGitignoreMonorepoAncestorDiscovery(t *testing.T) {
	repo := t.TempDir()
	pkgDir := filepath.Join(repo, "packages", "app")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir pkgDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.log\n"), 0o600); err != nil {
		t.Fatalf("write repo .gitignore: %v", err)
	}

	// Unconfined workdir at packages/app MUST still discover repo/.gitignore via .git!
	unconfinedGuard, err := NewPathGuard([]string{pkgDir}, false, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard unconfined: %v", err)
	}
	uStack := loadAncestorGitignores(unconfinedGuard, pkgDir)
	if !uStack.IsIgnored(filepath.Join(pkgDir, "debug.log"), false) {
		t.Fatalf("unconfined monorepo subdir failed to inherit repo/.gitignore")
	}

	// Confined workdir at packages/app MUST NOT walk above its confined workspace root.
	confinedGuard, err := NewPathGuard([]string{pkgDir}, true, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard confined: %v", err)
	}
	cStack := loadAncestorGitignores(confinedGuard, pkgDir)
	if cStack.IsIgnored(filepath.Join(pkgDir, "debug.log"), false) {
		t.Fatalf("confined workdir unexpectedly walked above its workspace root")
	}
}

func TestFnmatchSegmentEdgeCases(t *testing.T) {
	cases := []struct {
		pat         string
		text        string
		allowEscape bool
		want        bool
	}{
		{"[unclosed", "[unclosed", true, true},
		{"[a-]", "a", true, true},
		{"[a-]", "-", true, true},
		{"[-a]", "-", true, true},
		{"[]a]", "]", true, true},
		{"[]a]", "a", true, true},
		{"[!]", "[!]", true, true},
		{"a\\*b", "a*b", true, true},
		{"a\\*b", "axxxb", true, false},
		{"你好?", "你好吗", false, true},
		{"你好?", "你好", false, false},
	}
	for _, tc := range cases {
		if got := fnmatchSegment(tc.pat, tc.text, false, tc.allowEscape); got != tc.want {
			t.Errorf("fnmatchSegment(%q, %q, esc=%v) = %v, want %v", tc.pat, tc.text, tc.allowEscape, got, tc.want)
		}
	}
}

package hostcap

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestGlobMatchAndDescend(t *testing.T) {
	for _, tc := range []struct {
		pat, path                    string
		hidden, fold, match, descend bool
	}{
		{"*.go", "other", false, false, false, false},
		{"*/target/*.go", "src/other", false, false, false, false},
		{"*/target", "src", false, false, false, true},
		{"*/**/target", "src", false, false, false, true},
		{"*/**", "src", false, false, true, true},
		{"*/target/*.go", "src/target", false, false, false, true},
		{"*/target/*.go", "src/target/main.go", false, false, true, false},
		{"**/file", "file", false, false, true, true},
		{"foo/**", "foo", false, false, true, true},
		{"**/.gitignore", "a/.gitignore", false, false, true, false},
		{"**/*.go", ".cache", false, false, false, false},
		{"**/*.go", ".cache", true, false, false, true},
		{"**/.cache/*.go", "a/.cache", false, false, false, true},
		{"**/.cache/*.go", "a/.cache/.other", false, false, false, false},
		{"**/*.go", "src/.hidden.go", false, true, false, false},
		{"**/.*.go", "src/.hidden.go", false, true, true, false},
		{"**/*.go", "src/.hidden.go", true, true, true, true},
		{"**/文?.Go", "子/文档.go", false, true, true, true},
	} {
		match, down, err := globMatch(t.Context(), strings.Split(tc.pat, "/"), strings.Split(tc.path, "/"), tc.hidden, tc.fold)
		if err != nil || match != tc.match || down != tc.descend {
			t.Errorf("%s in %s: got %t/%t, %v", tc.pat, tc.path, match, down, err)
		}
	}
}

func BenchmarkGlobHiddenName(b *testing.B) {
	pat := []string{strings.Repeat("A", 64<<10) + "*"}
	path := []string{".hidden"}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		match, down, err := globMatch(ctx, pat, path, false, true)
		if match || down || err != nil {
			b.Fatalf("match=%t descend=%t err=%v", match, down, err)
		}
	}
}

func BenchmarkGlobUnreachableSuffix(b *testing.B) {
	pat := []string{"*", strings.Repeat("A", 64<<10) + "*"}
	path := []string{"file"}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		match, down, err := globMatch(ctx, pat, path, false, true)
		if match || !down || err != nil {
			b.Fatalf("match=%t descend=%t err=%v", match, down, err)
		}
	}
}

func TestGlobRepeatedDoubleStars(t *testing.T) {
	pat := append(slices.Repeat([]string{"**", "a"}, 48), "missing")
	path := slices.Repeat([]string{"a"}, 96)
	if match, down, err := globMatch(t.Context(), pat, path, false, false); err != nil || match || !down {
		t.Fatalf("match=%t descend=%t err=%v", match, down, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := globMatch(ctx, pat, path, false, false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestGrepGlobMatcher(t *testing.T) {
	cases := []struct {
		glob string
		rel  string
		want bool
	}{
		{"*.go", "main.go", true},
		{"*.go", "internal/hostcap/build.go", true},
		{"*.go", "internal/hostcap/build.txt", false},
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

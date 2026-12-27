package preset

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

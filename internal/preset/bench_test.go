package preset

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func BenchmarkBootstrapCodingSession(b *testing.B) {
	dir := b.TempDir()
	ctx := context.Background()
	reg := DefaultRegistry()
	res, err := reg.Build(ctx, []string{CodingPresetName}, ApplyOptions{
		WorkDir:   dir,
		TrustMode: true,
	}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = res.Close() }()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sess, err := mode.New(mode.Options{Modules: res.Registry})
		if err != nil {
			b.Fatal(err)
		}
		if err := BootstrapCodingSession(ctx, sess); err != nil {
			_ = sess.Close()
			b.Fatal(err)
		}
		_ = sess.Close()
	}
}

func BenchmarkPathGuardIsSensitive(b *testing.B) {
	dir := b.TempDir()
	g, err := NewPathGuard([]string{dir}, false, PathGuardConfig{
		ProtectedPaths:      []string{"secrets/**"},
		ProtectedWritePaths: []string{"deploy/prod/**"},
	})
	if err != nil {
		b.Fatal(err)
	}
	target := filepath.Join(dir, "internal", "preset", "coding.go")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if g.IsSensitiveForTraversal(target) {
			b.Fatal("unexpected sensitive match")
		}
	}
}

func BenchmarkPathGuardCheckOperation(b *testing.B) {
	dir := b.TempDir()
	g, err := NewPathGuard([]string{dir}, true, PathGuardConfig{
		ProtectedPaths:      []string{"secrets/**"},
		ProtectedWritePaths: []string{"deploy/prod/**"},
	})
	if err != nil {
		b.Fatal(err)
	}
	target := filepath.Join(dir, "internal", "preset", "coding.go")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := g.CheckOperation(PathOpWrite, "internal/preset/coding.go", target, "internal/preset/coding.go"); err != nil {
			b.Fatal(err)
		}
	}
}

package preset

import (
	"bytes"
	"context"
	"fmt"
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

func BenchmarkReadRedactedBounded(b *testing.B) {
	ctx := context.Background()
	sizes := []struct {
		name string
		size int
	}{
		{name: "1MiB", size: 1 << 20},
		{name: "4MiB", size: 4 << 20},
		{name: "16MiB", size: 16 << 20},
	}
	secretCounts := []int{0, 10}

	for _, sz := range sizes {
		data := bytes.Repeat([]byte("line of ordinary source code content 0123456789abcdef\n"), sz.size/54+1)[:sz.size]
		for _, numSecrets := range secretCounts {
			var secrets []string
			for i := 0; i < numSecrets; i++ {
				secrets = append(secrets, fmt.Sprintf("sk-bench-secret-token-%02d-abcdefghijklmnop", i))
			}
			scrubber := NewSecretScrubber(secrets...)
			b.Run(fmt.Sprintf("%s/%dsecrets", sz.name, numSecrets), func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					out, truncated, err := readRedactedBounded(ctx, bytes.NewReader(data), len(data), scrubber)
					if err != nil {
						b.Fatal(err)
					}
					if truncated || len(out) != len(data) {
						b.Fatalf("unexpected result: truncated=%v len=%d want=%d", truncated, len(out), len(data))
					}
				}
			})
			if numSecrets > 0 {
				// Embed secrets periodically (every 16 KiB, including across 64 KiB chunk boundaries)
				// to benchmark actual match-and-replace allocation and throughput.
				hitData := append([]byte(nil), data...)
				expectedShrink := 0
				for off, idx := 16*1024-10, 0; off+len(secrets[0]) < len(hitData); off, idx = off+16*1024, idx+1 {
					sec := secrets[idx%len(secrets)]
					copy(hitData[off:], sec)
					expectedShrink += len(sec) - len(SecretMask)
				}
				wantLen := len(hitData) - expectedShrink
				b.Run(fmt.Sprintf("%s/%dsecrets_hits", sz.name, numSecrets), func(b *testing.B) {
					b.SetBytes(int64(len(hitData)))
					b.ReportAllocs()
					b.ResetTimer()
					for b.Loop() {
						out, truncated, err := readRedactedBounded(ctx, bytes.NewReader(hitData), len(hitData), scrubber)
						if err != nil {
							b.Fatal(err)
						}
						if truncated || len(out) != wantLen {
							b.Fatalf("unexpected hit result: truncated=%v len=%d want=%d", truncated, len(out), wantLen)
						}
					}
				})
			}
		}
	}
}

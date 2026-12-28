package hostcap

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func BenchmarkBootstrapCodingSession(b *testing.B) {
	dir := b.TempDir()
	ctx := context.Background()
	res, err := Build(ctx, FullLocal(), ApplyOptions{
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
		sess, err := mode.New(res.ApplyModeOptions(mode.Options{}))
		if err != nil {
			b.Fatal(err)
		}
		if err := BootstrapSession(ctx, sess, res.BootstrapScripts); err != nil {
			_ = sess.Close()
			b.Fatal(err)
		}
		_ = sess.Close()
	}
}

// Concurrent relative reads share only in-flight cwd resolution. Each file
// still goes through its own link checks, stat, open and redaction.
func BenchmarkParallelWindowReads(b *testing.B) {
	root := b.TempDir()
	for i := range 32 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%d.txt", i)), []byte("ok"), 0600); err != nil {
			b.Fatal(err)
		}
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	if err != nil {
		b.Fatal(err)
	}
	ctx := pathguard.WithCWD(b.Context(), root)
	b.ReportAllocs()
	b.SetParallelism(4)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			result, err := w.fsRead(ctx, []any{fmt.Sprintf("file-%d.txt", i%32)})
			if err != nil || result.(map[string]any)["content"] != "ok" {
				b.Errorf("read %v, %v", result, err)
				return
			}
			i++
		}
	})
}

func BenchmarkPathGuardIsSensitive(b *testing.B) {
	dir := b.TempDir()
	g, err := pathguard.NewPathGuard([]string{dir}, false, pathguard.PathGuardConfig{
		ProtectedPaths:      []string{"secrets/**"},
		ProtectedWritePaths: []string{"deploy/prod/**"},
	})
	if err != nil {
		b.Fatal(err)
	}
	target := filepath.Join(dir, "internal", "hostcap", "build.go")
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
	g, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{
		ProtectedPaths:      []string{"secrets/**"},
		ProtectedWritePaths: []string{"deploy/prod/**"},
	})
	if err != nil {
		b.Fatal(err)
	}
	target := filepath.Join(dir, "internal", "hostcap", "build.go")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := g.CheckOperation(pathguard.PathOpWrite, "internal/hostcap/build.go", target, "internal/hostcap/build.go"); err != nil {
			b.Fatal(err)
		}
	}
}

// Exercise the same per-window cwd and guard as a coding MCP call. Resolving
// the cwd per directory entry adds filesystem work proportional to entry count.
func BenchmarkListWindow(b *testing.B) {
	dir := b.TempDir()
	for i := range 128 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("item-%03d", i)), []byte("fixture"), 0600); err != nil {
			b.Fatal(err)
		}
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: dir, ConfineWorkDir: true})
	if err != nil {
		b.Fatal(err)
	}
	ctx := pathguard.WithCWD(b.Context(), dir)
	for _, recursive := range []bool{false, true} {
		b.Run(fmt.Sprintf("recursive=%t", recursive), func(b *testing.B) {
			args := []any{".", map[string]any{"recursive": recursive}}
			b.ReportAllocs()
			for b.Loop() {
				items, err := w.fsList(ctx, args)
				if err != nil || len(items.(mode.HostResult).Value.([]any)) != 128 {
					b.Fatalf("list returned %v, %v", items, err)
				}
			}
		})
	}
}

// BenchmarkListNestedDirs measures confined vs unconfined recursive fs.list,
// fs.glob, and fs.grep across 2,000 nested directories (250 branches x depth 8).
func BenchmarkListNestedDirs(b *testing.B) {
	dir := b.TempDir()
	const (
		branches = 250
		depth    = 8
	)
	for i := range branches {
		parts := make([]string, 0, depth+1)
		parts = append(parts, dir, fmt.Sprintf("b%03d", i))
		for d := 1; d < depth; d++ {
			parts = append(parts, fmt.Sprintf("d%d", d))
		}
		leafDir := filepath.Join(parts...)
		if err := os.MkdirAll(leafDir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(leafDir, "leaf.txt"), []byte("needle\n"), 0o600); err != nil {
			b.Fatal(err)
		}
	}

	const wantListEntries = branches*depth + branches
	const wantLeafFiles = branches

	for _, confined := range []bool{false, true} {
		w, err := newWorkspace(ApplyOptions{WorkDir: dir, ConfineWorkDir: confined})
		if err != nil {
			b.Fatal(err)
		}
		ctx := pathguard.WithCWD(b.Context(), dir)

		b.Run(fmt.Sprintf("list/confined=%t", confined), func(b *testing.B) {
			args := []any{".", map[string]any{"recursive": true, "maxEntries": int64(wantListEntries + 100)}}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				items, err := w.fsList(ctx, args)
				if err != nil || len(items.(mode.HostResult).Value.([]any)) != wantListEntries {
					b.Fatalf("list returned %v, %v", items, err)
				}
			}
		})

		b.Run(fmt.Sprintf("glob/confined=%t", confined), func(b *testing.B) {
			args := []any{"**/*.txt", map[string]any{"maxEntries": int64(wantLeafFiles + 100)}}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				items, err := w.fsGlob(ctx, args)
				if err != nil || len(items.(mode.HostResult).Value.([]any)) != wantLeafFiles {
					b.Fatalf("glob returned %v, %v", items, err)
				}
			}
		})

		b.Run(fmt.Sprintf("grep/confined=%t", confined), func(b *testing.B) {
			args := []any{"needle", map[string]any{"path": "."}}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := w.fsGrep(ctx, args)
				if err != nil {
					b.Fatal(err)
				}
				if n := len(got.(map[string]any)["matches"].([]any)); n != wantLeafFiles {
					b.Fatalf("grep got %d matches, want %d", n, wantLeafFiles)
				}
			}
		})
	}
}

// BenchmarkGrepFile covers large log searches, including the two cases
// that should be able to stop reading after the first buffer.
func BenchmarkGrepFile(b *testing.B) {
	dir := b.TempDir()
	const line = "step done 14:05:10 sample 测试行 xyz 0123456789abcdef\r\n"
	data := bytes.Repeat([]byte(line), (4<<20)/len(line))
	for _, name := range []string{"log.txt", "binary"} {
		copy(data, "match")
		if name == "binary" {
			data[1] = 0
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: dir, ConfineWorkDir: true})
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, mode string
		lines, want      int
	}{
		{"FirstFile", "log.txt", "files", 0, 1},
		{"Count", "log.txt", "count", 0, 1},
		{"Content", "log.txt", "content", 0, 1},
		{"Context", "log.txt", "content", 3, 1},
		{"Binary", "binary", "files", 0, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			args := []any{"match", map[string]any{"path": tc.path, "mode": tc.mode, "context": int64(tc.lines)}}
			b.ReportAllocs()
			for b.Loop() {
				got, err := w.fsGrep(b.Context(), args)
				if err != nil {
					b.Fatal(err)
				}
				if n := len(got.(map[string]any)["matches"].([]any)); n != tc.want {
					b.Fatalf("got %d matches, want %d", n, tc.want)
				}
			}
		})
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
			var secretVals []string
			for i := 0; i < numSecrets; i++ {
				secretVals = append(secretVals, fmt.Sprintf("sk-bench-secret-token-%02d-abcdefghijklmnop", i))
			}
			scrubber := secrets.NewSecretScrubber(secretVals...)
			b.Run(fmt.Sprintf("%s/%dsecrets", sz.name, numSecrets), func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					out, truncated, err := readRedactedBounded(ctx, bytes.NewReader(data), len(data), scrubber, int64(len(data)))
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
				for off, idx := 16*1024-10, 0; off+len(secretVals[0]) < len(hitData); off, idx = off+16*1024, idx+1 {
					sec := secretVals[idx%len(secretVals)]
					copy(hitData[off:], sec)
					expectedShrink += len(sec) - len(secrets.SecretMask)
				}
				wantLen := len(hitData) - expectedShrink
				b.Run(fmt.Sprintf("%s/%dsecrets_hits", sz.name, numSecrets), func(b *testing.B) {
					b.SetBytes(int64(len(hitData)))
					b.ReportAllocs()
					b.ResetTimer()
					for b.Loop() {
						out, truncated, err := readRedactedBounded(ctx, bytes.NewReader(hitData), len(hitData), scrubber, int64(len(hitData)))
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

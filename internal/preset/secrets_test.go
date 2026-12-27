package preset

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
)

func TestSecretScrubberEnvAndRedaction(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin",
		"UNRELATED_VAR=keep-me",
		"DORO_NESTED=1",
		"DORO_NESTING_DEPTH=2",
		"DORO_API_KEY=sk-doro-primary-secret",
		"ANTHROPIC_API_KEY=sk-ant-secret",
		"ANTHROPIC_AUTH_TOKEN=tok-ant-auth",
		"OPENAI_API_KEY=sk-openai-secret",
		"GEMINI_API_KEY=AIza-gemini-secret",
		"ALIAS_TOKEN=sk-config-only-secret",
	}

	scrubber := NewSecretScrubberFromEnv(baseEnv, "sk-config-only-secret", "sk-config")
	scrubbed := scrubber.ScrubEnv(baseEnv)

	joined := strings.Join(scrubbed, "\n")
	for _, forbidden := range []string{
		"DORO_API_KEY",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"ALIAS_TOKEN",
		"sk-doro-primary-secret",
		"sk-config-only-secret",
	} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("ScrubEnv failed to strip %q:\n%s", forbidden, joined)
		}
	}
	for _, kept := range []string{"PATH=/usr/bin", "UNRELATED_VAR=keep-me", "DORO_NESTED=1", "DORO_NESTING_DEPTH=2"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("ScrubEnv unexpectedly removed %q:\n%s", kept, joined)
		}
	}

	// Longest-first redaction prevents partial leftovers when one secret is a prefix of another.
	sample := "key1=sk-doro-primary-secret key2=sk-config-only-secret short=sk-config ok=keep-me"
	redacted := scrubber.Redact(sample)
	want := "key1=*** key2=*** short=*** ok=keep-me"
	if redacted != want {
		t.Fatalf("Redact() = %q, want %q", redacted, want)
	}
}

func TestShortPlaceholderSecretPreservesNestingAndOrdinaryOutput(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin",
		"CI=1",
		"NODE_ENV=test",
		"DORO_NESTED=1",
		"DORO_NESTING_DEPTH=1",
		"DORO_API_KEY=1",
		"OPENAI_API_KEY=test",
	}

	scrubber := NewSecretScrubberFromEnv(baseEnv)
	scrubbed := scrubber.ScrubEnv(baseEnv)
	joined := strings.Join(scrubbed, "\n")

	for _, forbidden := range []string{"DORO_API_KEY=", "OPENAI_API_KEY="} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("ScrubEnv should still strip reserved var %q:\n%s", forbidden, joined)
		}
	}
	for _, kept := range []string{"CI=1", "NODE_ENV=test", "DORO_NESTED=1", "DORO_NESTING_DEPTH=1"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("ScrubEnv corrupted unrelated/internal var %q:\n%s", kept, joined)
		}
	}
	if got := scrubber.Redact("version 1.1 latest"); got != "version 1.1 latest" {
		t.Fatalf("short env placeholder key corrupted ordinary output: %q", got)
	}

	// Short local gateway tokens (< MinRedactSecretLen) passed explicitly do NOT
	// corrupt ordinary text ("localhost") or unrelated env vars (NODE_ENV=test, CI=1).
	explicitShort := NewSecretScrubber("local", "1", "test")
	if got := explicitShort.Redact("http://localhost:3425 version 1.1 latest"); got != "http://localhost:3425 version 1.1 latest" {
		t.Fatalf("short explicit token corrupted ordinary output: %q", got)
	}
	scrubbedShort := explicitShort.ScrubEnv([]string{"DORO_API_KEY=local", "DORO_NESTED=1", "CI=1", "NODE_ENV=test"})
	joinedShort := strings.Join(scrubbedShort, "\n")
	if strings.Contains(joinedShort, "DORO_API_KEY=") || !strings.Contains(joinedShort, "DORO_NESTED=1") ||
		!strings.Contains(joinedShort, "CI=1") || !strings.Contains(joinedShort, "NODE_ENV=test") {
		t.Fatalf("short explicit token ScrubEnv unexpected: %q", joinedShort)
	}
}

func TestFsReadAndExecTruncateAfterSecretRedaction(t *testing.T) {
	wsDir := t.TempDir()
	const secret = "sk-boundary-secret-token-98765"
	// Single secret spanning maxBytes=20.
	if err := os.WriteFile(filepath.Join(wsDir, "cut.txt"), []byte("0123456789"+secret+"TAIL"), 0o600); err != nil {
		t.Fatalf("write cut.txt: %v", err)
	}
	// Two secrets where redacting the first shortens the buffer and pulls a second secret to the cut boundary.
	if err := os.WriteFile(filepath.Join(wsDir, "two.txt"), []byte(secret+strings.Repeat("A", 75)+secret+"END"), 0o600); err != nil {
		t.Fatalf("write two.txt: %v", err)
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{secret},
	})
	defer cleanup()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("fs");
			const r1 = await fs.read("cut.txt", { maxBytes: 20 });
			const r2 = await fs.read("cut.txt", { startLine: 1, endLine: 1, maxBytes: 20 });
			const r3 = await fs.read("two.txt", { maxBytes: 100 });
			({ c1: r1.content, t1: r1.truncated, c2: r2.content, c3: r3.content })
		`,
	})
	if err != nil {
		t.Fatalf("boundary fs.read failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	if m["c1"] != "0123456789***TAIL" || m["c2"] != "0123456789***TAIL" || m["t1"] != false {
		t.Fatalf("expected full redacted content without false truncation, got %#v", m)
	}
	if c3 := m["c3"].(string); strings.Contains(c3, secret[:8]) {
		t.Fatalf("two-secret truncation leaked prefix of second secret: %q", c3)
	}

	// Verify finalizeExecStream also scrubs a trailing partial secret prefix when capture buffer caps out.
	scrubber := NewSecretScrubber(secret)
	buf := &limitedBuffer{limit: 100}
	_, _ = buf.Write([]byte(secret + strings.Repeat("A", 55) + secret))
	out, trunc := finalizeExecStream(buf, 80, scrubber, false)
	if !trunc || strings.Contains(out, secret[:8]) {
		t.Fatalf("finalizeExecStream leaked partial secret prefix: trunc=%v out=%q", trunc, out)
	}
}

func TestReadRedactedBoundedSlidingWindow(t *testing.T) {
	ctx := context.Background()

	t.Run("secret spans 64 KiB chunk boundary", func(t *testing.T) {
		const secret = "sk-chunk-boundary-secret-1234567890"
		scrubber := NewSecretScrubber(secret)
		prefix := strings.Repeat("A", 64*1024-10)
		suffix := strings.Repeat("B", 1024)
		input := prefix + secret + suffix

		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), 128*1024, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false, got true")
		}
		want := prefix + SecretMask + suffix
		if got != want {
			t.Fatalf("chunk boundary redaction mismatch: len(got)=%d len(want)=%d containsSecret=%v", len(got), len(want), strings.Contains(got, secret[:8]))
		}
	})

	t.Run("multi-secret shrinkage across maxBytes", func(t *testing.T) {
		const secret = "sk-shrinkage-secret-token-abcdef123456"
		scrubber := NewSecretScrubber(secret)
		// Many secrets shrink from 38 bytes to 3 bytes each, pulling later secrets into maxBytes.
		input := strings.Repeat(secret+"X", 20) + secret + "TAIL"
		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), 80, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if !truncated {
			t.Fatalf("expected truncated=true, got false")
		}
		if len(got) != 80 {
			t.Fatalf("len(got) = %d, want 80", len(got))
		}
		if strings.Contains(got, secret[:8]) {
			t.Fatalf("multi-secret shrinkage leaked secret prefix: %q", got)
		}
		want := strings.Repeat(SecretMask+"X", 20)
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("rawCap hit redacts trailing partial secret prefix", func(t *testing.T) {
		// Use a large secret so rawCap is reached with redacted output still <= maxBytes.
		secret := "sk-rawcap-prefix-" + strings.Repeat("Z", 1983) // 2000 bytes
		scrubber := NewSecretScrubber(secret)
		maxBytes := 500
		// rawCap = 500*4 + 2000 + 4096 = 8096 bytes -> 4 full secrets (8000 bytes) + 96-byte prefix.
		input := strings.Repeat(secret, 5)

		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), maxBytes, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if !truncated {
			t.Fatalf("expected truncated=true on rawCap hit, got false")
		}
		if strings.Contains(got, "sk-rawcap") {
			t.Fatalf("rawCap hit leaked trailing secret prefix: %q", got)
		}
		want := strings.Repeat(SecretMask, 5)
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("exact maxBytes EOF fit with and without secrets", func(t *testing.T) {
		const secret = "sk-exact-fit-secret-12345"
		scrubber := NewSecretScrubber(secret)

		// With secrets: redacted output length equals maxBytes exactly at EOF.
		input := strings.Repeat("A", 17) + secret // 17 + 3 = 20 bytes after redaction
		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), 20, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false on exact redacted maxBytes fit, got true")
		}
		if got != strings.Repeat("A", 17)+SecretMask {
			t.Fatalf("got %q, want %q", got, strings.Repeat("A", 17)+SecretMask)
		}

		// One byte over maxBytes at EOF must truncate.
		gotOver, truncOver, err := readRedactedBounded(ctx, strings.NewReader(input+"!"), 20, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if !truncOver {
			t.Fatalf("expected truncated=true when redacted output exceeds maxBytes by 1")
		}
		if gotOver != strings.Repeat("A", 17)+SecretMask {
			t.Fatalf("got %q, want %q", gotOver, strings.Repeat("A", 17)+SecretMask)
		}
	})

	t.Run("zero-secret fast path", func(t *testing.T) {
		for _, scrubber := range []*SecretScrubber{nil, NewSecretScrubber()} {
			exact := strings.Repeat("x", 100)
			got, truncated, err := readRedactedBounded(ctx, strings.NewReader(exact), 100, scrubber, 0)
			if err != nil {
				t.Fatalf("exact zero-secret error: %v", err)
			}
			if truncated || got != exact {
				t.Fatalf("exact zero-secret: truncated=%v len=%d", truncated, len(got))
			}

			over := strings.Repeat("x", 100) + "y"
			got, truncated, err = readRedactedBounded(ctx, strings.NewReader(over), 100, scrubber, 0)
			if err != nil {
				t.Fatalf("over zero-secret error: %v", err)
			}
			if !truncated || got != exact {
				t.Fatalf("over zero-secret: truncated=%v len=%d", truncated, len(got))
			}

			// UTF-8 boundary truncation.
			utf8Str := "abc" + "éé" // 3 + 2 + 2 = 7 bytes
			got, truncated, err = readRedactedBounded(ctx, strings.NewReader(utf8Str), 4, scrubber, 0)
			if err != nil {
				t.Fatalf("utf8 zero-secret error: %v", err)
			}
			if !truncated || got != "abc" {
				t.Fatalf("utf8 zero-secret: truncated=%v got=%q", truncated, got)
			}

			// Cancelled context returns error.
			cctx, cancel := context.WithCancel(ctx)
			cancel()
			if _, _, err := readRedactedBounded(cctx, strings.NewReader(exact), 100, scrubber, 0); err == nil {
				t.Fatalf("expected context cancellation error")
			}
		}
	})

	t.Run("binary continuation bytes do not stall sliding window", func(t *testing.T) {
		const secret = "sk-binary-window-secret-9999"
		scrubber := NewSecretScrubber(secret)
		// 128 KiB of invalid UTF-8 continuation bytes with a secret across the 64 KiB boundary.
		half := strings.Repeat("\x80", 64*1024-8)
		input := half + secret + half
		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), 256*1024, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false")
		}
		want := half + SecretMask + half
		if got != want {
			t.Fatalf("binary sliding window mismatch: len(got)=%d len(want)=%d", len(got), len(want))
		}
	})

	t.Run("cross-chunk nested secret does not leak longer secret", func(t *testing.T) {
		sShort := "short12345"
		p := "sk-live-abcdefgh"
		q := strings.Repeat("Q", 74)
		sLong := p + sShort + q // 100 bytes
		scrubber := NewSecretScrubber(sLong, sShort)

		// sLong starts at 65510; sShort sits at [65526, 65536) right at the 64 KiB chunk boundary,
		// while q begins in the second chunk at 65536.
		input := strings.Repeat("A", 65510) + sLong + "TAIL"
		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), 128*1024, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false, got true")
		}
		want := scrubber.Redact(input)
		if got != want {
			t.Fatalf("cross-chunk nested secret mismatch: len(got)=%d len(want)=%d containsPrefix=%v containsBody=%v",
				len(got), len(want), strings.Contains(got, p), strings.Contains(got, q[:8]))
		}
	})

	t.Run("cross-chunk partially overlapping secrets preserve longest-first precedence", func(t *testing.T) {
		sShort := "OVERLAP12345"                   // 12 bytes
		sLong := "12345" + strings.Repeat("L", 95) // 100 bytes
		scrubber := NewSecretScrubber(sLong, sShort)

		// Place sShort at [65434, 65446) straddling limit=65436, and sLong at [65441, 65541)
		// extending past the 64 KiB chunk boundary.
		input := strings.Repeat("A", 65434) + "OVERLAP" + sLong + "TAIL"
		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), 128*1024, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false, got true")
		}
		want := scrubber.Redact(input)
		if got != want {
			t.Fatalf("cross-chunk overlapping secrets mismatch: len(got)=%d len(want)=%d", len(got), len(want))
		}
	})

	t.Run("secret containing mask token is not double-redacted across chunks", func(t *testing.T) {
		s := "abc***def" // 9 bytes
		scrubber := NewSecretScrubber(s)

		// "abc" + s + "def" ends exactly at byte 65536; single-pass Redact produces "abc***def"
		// which must not be re-redacted on the next chunk.
		input := strings.Repeat("A", 65521) + "abc" + s + "def" + strings.Repeat("B", 100)
		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), 128*1024, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false, got true")
		}
		want := scrubber.Redact(input)
		if got != want {
			t.Fatalf("mask-containing secret mismatch: len(got)=%d len(want)=%d", len(got), len(want))
		}
	})

	t.Run("repeating-character secret makes forward progress across chunks", func(t *testing.T) {
		const secret = "AAAAAAAA"
		scrubber := NewSecretScrubber(secret)
		input := strings.Repeat("A", 128*1024+5)
		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), 256*1024, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false, got true")
		}
		want := scrubber.Redact(input)
		if got != want {
			t.Fatalf("repeating-character secret mismatch: len(got)=%d len(want)=%d", len(got), len(want))
		}
	})

	t.Run("non-EOF read error propagates on zero-secret and sliding-window paths", func(t *testing.T) {
		boom := errors.New("simulated read failure")
		for _, tc := range []struct {
			name     string
			scrubber *SecretScrubber
		}{
			{name: "zero-secret", scrubber: NewSecretScrubber()},
			{name: "sliding-window", scrubber: NewSecretScrubber("sk-read-err-secret-12345")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls := 0
				r := testReaderFunc(func(p []byte) (int, error) {
					calls++
					if calls == 1 {
						return copy(p, "partial-prefix-data"), nil
					}
					return 0, boom
				})
				_, _, err := readRedactedBounded(ctx, r, 128*1024, tc.scrubber, 0)
				if !errors.Is(err, boom) {
					t.Fatalf("expected error %v, got %v", boom, err)
				}
			})
		}
	})

	t.Run("non-zero-secret path cancels mid-stream", func(t *testing.T) {
		scrubber := NewSecretScrubber("sk-cancel-midstream-secret-1234")
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()

		calls := 0
		r := testReaderFunc(func(p []byte) (int, error) {
			calls++
			for i := range p {
				p[i] = 'A'
			}
			if calls == 1 {
				cancel()
			}
			return len(p), nil
		})

		_, _, err := readRedactedBounded(cctx, r, 256*1024, scrubber, 0)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("expected cancellation before second read, got %d reads", calls)
		}
	})

	t.Run("rawCap hit combined with cross-chunk overlapping secrets", func(t *testing.T) {
		sShort := "OVLP12345"                        // 9 bytes
		sLong := "12345" + strings.Repeat("L", 1995) // 2000 bytes
		scrubber := NewSecretScrubber(sLong, sShort)
		maxBytes := 20000
		// rawCap = 20000*4 + 2000 + 4096 = 86096 bytes (> 64 KiB chunk boundary).
		const rawCap = 86096

		// Place 32 full sLong (64000 bytes), 1520 'A's (65520), "OVLP" (65524) + sLong (65524..67524)
		// so sShort sits at [65520, 65529) and sLong crosses the 64 KiB boundary (65536),
		// followed by 9 full sLong (67524..85524) and a 572-byte partial sLong prefix ending at rawCap.
		input := strings.Repeat(sLong, 32) +
			strings.Repeat("A", 1520) +
			"OVLP" + sLong +
			strings.Repeat(sLong, 9) +
			sLong + "TRAILING"

		got, truncated, err := readRedactedBounded(ctx, strings.NewReader(input), maxBytes, scrubber, 0)
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if !truncated {
			t.Fatalf("expected truncated=true on rawCap hit, got false")
		}
		want := scrubber.RedactTrailingPrefix(scrubber.Redact(input[:rawCap]))
		if got != want {
			t.Fatalf("rawCap + cross-chunk overlapping secrets mismatch: len(got)=%d len(want)=%d", len(got), len(want))
		}
		if strings.Contains(got, "LLLLLLLL") {
			t.Fatalf("leaked sLong body in output")
		}
	})

	t.Run("concurrent AddValue growing MaxSecretLen during streaming read", func(t *testing.T) {
		scrubber := NewSecretScrubber("sk-initial-short-1")
		addedSecret := "sk-added-longer-" + strings.Repeat("X", 200)

		// Deliver 192 KiB across multiple chunks; add a much longer secret before the chunk
		// containing it is read, and also mutate scrubber concurrently to exercise -race.
		chunk1 := strings.Repeat("A", 64*1024)
		chunk2 := strings.Repeat("B", 64*1024-50) + addedSecret + strings.Repeat("C", 64*1024)
		var chunks = []string{chunk1, chunk2}
		idx := 0
		r := testReaderFunc(func(p []byte) (int, error) {
			if idx >= len(chunks) {
				return 0, io.EOF
			}
			if idx == 1 {
				scrubber.AddValue(addedSecret)
			}
			n := copy(p, chunks[idx])
			chunks[idx] = chunks[idx][n:]
			if len(chunks[idx]) == 0 {
				idx++
			}
			return n, nil
		})

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				scrubber.AddValue("sk-concurrent-grow-" + strings.Repeat("Y", 30+i*25))
			}
		}()

		got, truncated, err := readRedactedBounded(ctx, r, 256*1024, scrubber, 0)
		wg.Wait()
		if err != nil {
			t.Fatalf("readRedactedBounded error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false, got true")
		}
		if strings.Contains(got, addedSecret) || strings.Contains(got, "sk-added-longer-") {
			t.Fatalf("dynamically added longer secret leaked into output")
		}
		want := chunk1 + strings.Repeat("B", 64*1024-50) + SecretMask + strings.Repeat("C", 64*1024)
		if got != want {
			t.Fatalf("concurrent AddValue output mismatch: len(got)=%d len(want)=%d", len(got), len(want))
		}
	})
}

type testReaderFunc func([]byte) (int, error)

func (f testReaderFunc) Read(p []byte) (int, error) {
	return f(p)
}

func TestExecRunStripsAPIKeysAndRedactsOutputAndWidensStreamCap(t *testing.T) {
	wsDir := t.TempDir()

	// Set env vars for this test process (restored automatically by t.Setenv).
	const (
		envDoroKey   = "sk-env-doro-secret-999"
		envOpenAIKey = "sk-env-openai-secret-888"
		cfgActiveKey = "sk-file-active-secret-777"
		unrelatedVal = "ordinary-value-visible"
	)
	t.Setenv("DORO_API_KEY", envDoroKey)
	t.Setenv("OPENAI_API_KEY", envOpenAIKey)
	t.Setenv("DORO_TEST_UNRELATED_VAR", unrelatedVal)

	helperGo := `package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	switch os.Args[1] {
	case "env":
		fmt.Printf("DORO=%s|OPENAI=%s|UNRELATED=%s|NESTED=%s",
			os.Getenv("DORO_API_KEY"),
			os.Getenv("OPENAI_API_KEY"),
			os.Getenv("DORO_TEST_UNRELATED_VAR"),
			os.Getenv("DORO_NESTED"),
		)
	case "echo-secret":
		fmt.Printf("out:%s:%s", os.Args[2], os.Args[3])
		fmt.Fprintf(os.Stderr, "err:%s", os.Args[3])
	case "large":
		// 512 KiB > old 256 KiB hardExecMaxOutput cap
		fmt.Print(strings.Repeat("X", 512*1024))
	}
}
`
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module example.com/sechelper\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte(helperGo), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	binName := "sechelper"
	if runtime.GOOS == "windows" {
		binName = "sechelper.exe"
	}
	binPath := filepath.Join(wsDir, binName)

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{cfgActiveKey},
	})
	defer cleanup()
	ctx := context.Background()

	// Build helper binary.
	rBuild, err := sess.Submit(ctx, mode.Request{
		Code: `await require("exec").run("go", ["build", "-o", inputs.binName, "."])`,
		Inputs: map[string]any{
			"binName": binName,
		},
	})
	if err != nil || rBuild.Value.(map[string]any)["exitCode"] != int64(0) {
		t.Fatalf("build helper failed: val=%#v err=%v", rBuild.Value, err)
	}

	// 1. Child process does NOT see DORO_API_KEY or OPENAI_API_KEY, but DOES see unrelated vars + DORO_NESTED.
	rEnv, err := sess.Submit(ctx, mode.Request{
		Code:   `await require("exec").run(inputs.bin, ["env"])`,
		Inputs: map[string]any{"bin": binPath},
	})
	if err != nil {
		t.Fatalf("exec env failed: %v", err)
	}
	envOut := rEnv.Value.(map[string]any)["stdout"].(string)
	wantEnv := "DORO=|OPENAI=|UNRELATED=" + unrelatedVal + "|NESTED=1"
	if envOut != wantEnv {
		t.Fatalf("child env output = %q, want %q", envOut, wantEnv)
	}

	// 2. If a child prints a registered doro API key literal to stdout or stderr, it is redacted to "***".
	rRedact, err := sess.Submit(ctx, mode.Request{
		Code:   `await require("exec").run(inputs.bin, ["echo-secret", inputs.k1, inputs.k2])`,
		Inputs: map[string]any{"bin": binPath, "k1": envDoroKey, "k2": cfgActiveKey},
	})
	if err != nil {
		t.Fatalf("exec echo-secret failed: %v", err)
	}
	rm := rRedact.Value.(map[string]any)
	if rm["stdout"] != "out:***:*"+"**" || rm["stderr"] != "err:***" {
		t.Fatalf("expected redacted stdout/stderr, got stdout=%q stderr=%q", rm["stdout"], rm["stderr"])
	}

	// 3. Large stdout (512 KiB > old 256 KiB cap) succeeds untruncated inside the window by default,
	// and timeoutMs > 5m (e.g. 600000ms) is accepted without error.
	rLarge, err := sess.Submit(ctx, mode.Request{
		Code:   `const res = await require("exec").run(inputs.bin, ["large"], { timeoutMs: 600000 }); ({ len: res.stdout.length, truncated: res.stdoutTruncated })`,
		Inputs: map[string]any{"bin": binPath},
	})
	if err != nil {
		t.Fatalf("exec large failed: %v (res=%+v)", err, rLarge)
	}
	lm := rLarge.Value.(map[string]any)
	if lm["truncated"] != false || lm["len"] != int64(512*1024) {
		t.Fatalf("expected 512 KiB untruncated stdout, got len=%v truncated=%v", lm["len"], lm["truncated"])
	}
}

func TestSecretScrubberPreviewEdges(t *testing.T) {
	const key = "fixture-secret"
	s := NewSecretScrubber(key)
	for split := 1; split < len(key); split++ {
		pad := strings.Repeat("界😀", 20)
		head, changed := s.RedactPreviewEdge("seen"+key+pad+key[:split], false)
		tail, changedTail := s.RedactPreviewEdge(key[split:]+pad+key+"end", true)
		if !changed || !changedTail || !utf8.ValidString(head+tail) ||
			!strings.HasPrefix(head, "seen***") || !strings.HasSuffix(tail, "***end") ||
			strings.Trim(strings.TrimPrefix(head, "seen***"), "界😀") != "" ||
			strings.Trim(strings.TrimSuffix(tail, "***end"), "界😀") != "" {
			t.Fatalf("split=%d: %q / %q", split, head, tail)
		}
	}
}

func TestPreviewEdgesWithoutTextOrScrubber(t *testing.T) {
	var absent *SecretScrubber
	enabled := NewSecretScrubber("fixture-secret")
	for _, tail := range []bool{false, true} {
		if got, masked := absent.RedactPreviewEdge("unchanged", tail); masked || got != "unchanged" {
			t.Fatalf("nil scrubber: %q masked=%v", got, masked)
		}
		if got, masked := enabled.RedactPreviewEdge("", tail); masked || got != "" {
			t.Fatalf("empty text: %q masked=%v", got, masked)
		}
	}
}

func TestPreviewEdgesRedactLiteralsFormedByMasks(t *testing.T) {
	const inner = "synthetic-inner-value"
	const outer = "abcd***efgh"
	s := NewSecretScrubber(inner, outer)
	field := "visible-abcd" + inner + "efgh-end"
	want := s.Redact(field)
	if want != "visible-***-end" {
		t.Fatal(want)
	}
	guard := strings.Repeat(".", s.MaxSecretLen()-1)
	for _, tail := range []bool{false, true} {
		text := field + guard
		if tail {
			text = guard + field
		}
		if got, masked := s.RedactPreviewEdge(text, tail); !masked || got != want {
			t.Fatalf("tail=%t got %q masked=%t, want %q", tail, got, masked, want)
		}
	}
}

func TestOverlappingPreviewKeepsAdjacentMasks(t *testing.T) {
	const a, b = "synthetic-A", "synthetic-B"
	s := NewSecretScrubber(a, b)
	const text = "start-" + a + b + "-end"
	want := s.Redact(text)
	if got := s.RedactOverlapping(text); got != want {
		t.Fatalf("adjacent masks: got %q, want %q", got, want)
	}
	guard := strings.Repeat(".", s.MaxSecretLen()-1)
	if got, changed := s.RedactPreviewEdge(guard+text, true); !changed || got != want {
		t.Fatalf("adjacent masks in suffix: got %q changed=%v, want %q", got, changed, want)
	}
}

func TestPreviewBoundsDeepMaskCascades(t *testing.T) {
	s := NewSecretScrubber("synthetic-key", "***aaaaa")
	if got := s.RedactOverlapping("synthetic-key" + strings.Repeat("a", 50000)); got != SecretMask {
		t.Fatalf("deep cascade left %d bytes", len(got))
	}
}

func BenchmarkRedactSparseField(b *testing.B) {
	const key = "synthetic-key"
	s := NewSecretScrubber(key, "unmatched-key")
	text := key + strings.Repeat("x", 1<<20)
	b.ReportAllocs()
	for b.Loop() {
		_ = s.RedactOverlapping(text)
	}
}

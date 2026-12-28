package hostcap

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/klarkxy/doro/internal/secrets"
)

func TestLineRangeMultilineChunks(t *testing.T) {
	const inner = "sample-label"
	const joined = "值-" + inner + "\r\n" + "第二行-🌳"
	scrub := secrets.NewSecretScrubber(inner, joined)
	const body = "start\nhead " + joined + " tail\nlast\n"
	for _, r := range []io.Reader{
		strings.NewReader(body),
		iotest.OneByteReader(strings.NewReader(body)),
		iotest.DataErrReader(strings.NewReader(body)),
		io.MultiReader(strings.NewReader("start\nhead 值-"+inner), strings.NewReader("\r\n第二行-🌳 tail\nlast\n")),
	} {
		got, cut, err := readLineRange(t.Context(), r, 2, 4, 100, true, scrub, int64(len(body)))
		if err != nil || cut || got != "2: head ***\r\n3: *** tail\n4: last\n" {
			t.Errorf("reader %T: got %q, cut=%v err=%v", r, got, cut, err)
		}
	}
}

func TestLineRangeMultilineExactBudget(t *testing.T) {
	scrub := secrets.NewSecretScrubber("sample-first\nsample-second")
	for _, text := range []string{"before\n", "before\nextra", "sample-first\nsample-second\n", "无尾换行"} {
		want := scrub.RedactPreservingLines(text)
		for _, n := range []int{1, 4, 7, len(want) - 1, len(want), len(want) + 1} {
			for _, r := range []io.Reader{strings.NewReader(text), iotest.OneByteReader(strings.NewReader(text))} {
				got, cut, err := readLineRange(t.Context(), r, 1, 0, n, false, scrub, 0)
				if err != nil || cut != (n < len(want)) || got != secrets.TruncateUTF8Bytes(want, n) {
					t.Fatalf("reader %T text %q max=%d got %q, cut=%v err=%v", r, text, n, got, cut, err)
				}
			}
		}
	}
}

func TestGrepMultilineEarlyStopAndRollback(t *testing.T) {
	const marker = "sample-first\nsample-second"
	scrub := secrets.NewSecretScrubber(marker)
	var buffers grepBuffers
	body := "hit\n" + strings.Repeat("extra line\n", 1<<16) + "hit\n" + strings.Repeat("extra line\n", 1<<16)
	r := strings.NewReader(body)
	p := testGrepPage("files", 0)
	p.secrets = scrub
	if err := p.scanReader(t.Context(), &buffers, r, int64(len(body)), "first.txt"); err != nil {
		t.Fatal(err)
	}
	if n := len(body) - r.Len(); n > 128<<10 || len(p.matches) != 1 {
		t.Errorf("read %d bytes for a first-line file hit, matches=%d", n, len(p.matches))
	}
	// A later file on the same traversal must never see bytes or errors
	// left behind by an earlier file.
	checkNext := func() {
		t.Helper()
		next := testGrepPage("content", 0)
		next.secrets = scrub
		const text = "hit only here\n"
		if err := next.scanReader(t.Context(), &buffers, strings.NewReader(text), int64(len(text)), "next.txt"); err != nil || len(next.matches) != 1 {
			t.Fatalf("next file: %d matches err=%v", len(next.matches), err)
		}
		match := next.matches[0].(map[string]any)
		if match["text"] != "hit only here" || match["line"] != int64(1) {
			t.Fatalf("cross-file result: %#v", match)
		}
	}
	checkNext()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p = testGrepPage("content", 0)
	p.secrets = scrub
	bad := io.MultiReader(strings.NewReader(body[:160<<10]), iotest.ErrReader(errors.New("fixture failure")))
	if err := p.scanReader(ctx, &buffers, bad, int64(len(body)), "bad.txt"); err != nil || len(p.matches) != 0 || p.seenItems != 0 {
		t.Errorf("bad file changed page: %v matches=%d seen=%d", err, len(p.matches), p.seenItems)
	}
	cancel()
	checkNext()
	if err := p.scanReader(ctx, &buffers, strings.NewReader(body), int64(len(body)), "cancelled.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestLineScanRawByteLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("scan to the physical byte limit")
	}
	const value = "sample-first\nsample-second"
	scrub := secrets.NewSecretScrubber(value)
	full := secrets.NewSecretScrubber(value, "sample-firstExtra", "marker-sample")
	for _, tc := range []struct {
		tail   string
		beyond string
		want   string
		scrub  *secrets.SecretScrubber
	}{
		{"中文", "", "2: 中文", nil},
		{"中文", "x", "2: 中文", nil},
		{"中\xe6\x96", "\x87", "2: 中", nil},
		{value, "", "2: ***\n3: ***", scrub},
		{"sample-first\nsamp", "le-second", "2: ***\n3: ***", scrub},
		{"marker-sample", "-first", "2: ***", full},
		{"marker-sample", "-first", "2: ***", secrets.NewSecretScrubber("marker-sample", "sample-first")},
		{"private-prefix-fixture-inner", "-hidden", "2: ***", secrets.NewSecretScrubber("fixture-inner", "private-prefix-fixture-inner-hidden")},
		{"private-prefix-\r\nfixture-inner", "-hidden", "2: ***\r\n3: ***", secrets.NewSecretScrubber("fixture-inner", "private-prefix-\r\nfixture-inner-hidden")},
	} {
		// Skip a long virtual first line. Do not allocate a full scan-sized fixture.
		fill := testReaderFunc(func(p []byte) (int, error) { clear(p); return len(p), nil })
		prefix := io.LimitReader(fill, int64(maxLineScanFileBytes-1-len(tc.tail)))
		r := io.MultiReader(prefix, strings.NewReader("\n"+tc.tail+tc.beyond))
		got, cut, err := readLineRange(t.Context(), r, 2, 0, 256, true, tc.scrub, maxLineScanFileBytes)
		if err != nil || cut != (tc.beyond != "") || got != tc.want {
			t.Errorf("tail %q beyond %q: got %q cut=%v err=%v, want %q", tc.tail, tc.beyond, got, cut, err, tc.want)
		}
	}
}

func TestMultilineReaderWindowSizes(t *testing.T) {
	const marker = "full-header\r\nsecond-segment\n第三行"
	scrub := secrets.NewSecretScrubber("full-header", "second-segment", marker, "unrelated")
	for _, size := range []int{1, 7, 15, 23, 42, 63, 511, 4093, 8192, 65536} {
		body := strings.Repeat("长🌳"+marker+"\r\na\n", 50) + marker + "\nend"
		r := strings.NewReader(body)
		limited := testReaderFunc(func(p []byte) (int, error) { return r.Read(p[:min(len(p), size)]) })
		reader := &multilineReader{ctx: t.Context(), src: limited, secrets: scrub}
		got, err := io.ReadAll(reader)
		if err != nil || string(got) != scrub.RedactPreservingLines(body) {
			t.Fatalf("chunk %d: length=%d error=%v", size, len(got), err)
		}
	}
}

func BenchmarkMultilineWalk(b *testing.B) {
	scrub := secrets.NewSecretScrubber("sample-first\nsample-second")
	body := strings.Repeat("other data\n", 80)
	var buffers grepBuffers
	p := testGrepPage("count", 0)
	p.secrets = scrub
	b.ReportAllocs()
	for b.Loop() {
		if err := p.scanReader(b.Context(), &buffers, strings.NewReader(body), int64(len(body)), "tiny.txt"); err != nil || len(p.matches) != 0 {
			b.Fatal("grep mismatch", err)
		}
	}
}

func BenchmarkMultilineFile(b *testing.B) {
	scrub := secrets.NewSecretScrubber("sample-first\nsample-second")
	body := "hit\n" + strings.Repeat("message abc def\n", 1<<18)
	for _, kind := range []string{"ReadTail", "GrepFirst", "GrepCount"} {
		b.Run(kind, func(b *testing.B) {
			var buffers grepBuffers
			b.ReportAllocs()
			for b.Loop() {
				r := strings.NewReader(body)
				if kind == "ReadTail" {
					if _, cut, err := readLineRange(b.Context(), r, 1<<18, 0, 4096, false, scrub, int64(len(body))); err != nil || cut {
						b.Fatalf("cut=%v, err=%v", cut, err)
					}
					continue
				}
				mode := "count"
				if kind == "GrepFirst" {
					mode = "files"
				}
				p := testGrepPage(mode, 0)
				p.secrets = scrub
				if err := p.scanReader(b.Context(), &buffers, r, int64(len(body)), "file.txt"); err != nil || len(p.matches) != 1 {
					b.Fatal("grep mismatch", err)
				}
			}
		})
	}
}

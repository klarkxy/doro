package secrets

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"unicode/utf8"
)

func TestStreamRedactorArbitraryAndOneByteChunkSplits(t *testing.T) {
	cases := []struct {
		name    string
		secrets []string
		input   string
	}{
		{
			name:    "single_secret_utf8",
			secrets: []string{"sk-synth-secret-12345"},
			input:   "前导界😀 sk-synth-secret-12345 后缀😀界",
		},
		{
			name:    "overlapping_secrets",
			secrets: []string{"abcdefgh1234", "1234ijklmnop"},
			input:   "head abcdefgh1234ijklmnop tail",
		},
		{
			name:    "adjacent_secrets",
			secrets: []string{"synthetic-A", "synthetic-B"},
			input:   "start-synthetic-Asynthetic-B-end",
		},
		{
			name:    "cascade_shorter_inner_longer_outer",
			secrets: []string{"12345678", "abcd***efgh"},
			input:   "prefix abcd12345678efgh suffix",
		},
		{
			name:    "cascade_multi_level",
			secrets: []string{"12345678", "abcd***efgh", "xy***zw12"},
			input:   "head xyabcd12345678efghzw12 tail",
		},
		{
			name:    "cascade_leftward_chain",
			secrets: []string{"12345678", "aaaa***1"},
			input:   "ok aaaaaaaaaaaaaaaa123456781111 done",
		},
		{
			name:    "cascade_multi_star_pattern",
			secrets: []string{"12345678", "ab*cd***ef"},
			input:   "head ab*cd12345678ef tail",
		},
		{
			name:    "periodic_self_overlap",
			secrets: []string{"AAAAAAAA", "AAAAAAAAA"},
			input:   strings.Repeat("A", 37) + "😀",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scrub := NewSecretScrubber(tc.secrets...)
			want := scrub.RedactOverlapping(tc.input)

			// 1-byte chunks via io.Copy + iotest.OneByteReader
			var oneByteOut bytes.Buffer
			r1 := NewStreamRedactor(&oneByteOut, scrub, StreamRedactorOptions{
				OnEmit: func(chunk string) {
					if !utf8.ValidString(chunk) {
						t.Errorf("emitted invalid UTF-8 chunk: %q", chunk)
					}
				},
			})
			if _, err := io.Copy(r1, iotest.OneByteReader(strings.NewReader(tc.input))); err != nil {
				t.Fatalf("1-byte Write error: %v", err)
			}
			if err := r1.Flush(false); err != nil {
				t.Fatalf("Flush error: %v", err)
			}
			if oneByteOut.String() != want {
				t.Fatalf("1-byte stream = %q, want %q", oneByteOut.String(), want)
			}

			// Every possible 2-chunk split point
			for split := 1; split < len(tc.input); split++ {
				var out bytes.Buffer
				r := NewStreamRedactor(&out, scrub, StreamRedactorOptions{
					OnEmit: func(chunk string) {
						if !utf8.ValidString(chunk) {
							t.Errorf("split %d emitted invalid UTF-8 chunk: %q", split, chunk)
						}
					},
				})
				if _, err := r.WriteString(tc.input[:split]); err != nil {
					t.Fatalf("split %d part1: %v", split, err)
				}
				if _, err := r.WriteString(tc.input[split:]); err != nil {
					t.Fatalf("split %d part2: %v", split, err)
				}
				if err := r.Close(); err != nil {
					t.Fatalf("split %d Close: %v", split, err)
				}
				if out.String() != want {
					t.Fatalf("split %d = %q, want %q", split, out.String(), want)
				}
			}
		})
	}
}

func TestStreamRedactorTruncationBoundaryNeverLeaksPartialSecret(t *testing.T) {
	const secret = "sk-supersecret-98765"

	// Sweep MaxBytes across every position before, inside, and after the secret.
	// Not even a 1-byte prefix of the secret may appear at the cap!
	const input = "012345678" + secret + "trailing-visible"
	scrub := NewSecretScrubber(secret)

	for maxBytes := 1; maxBytes <= len(input); maxBytes++ {
		var out bytes.Buffer
		r := NewStreamRedactor(&out, scrub, StreamRedactorOptions{MaxBytes: maxBytes})
		if _, err := io.Copy(r, iotest.OneByteReader(strings.NewReader(input))); err != nil {
			t.Fatalf("maxBytes=%d copy: %v", maxBytes, err)
		}
		if err := r.Flush(false); err != nil {
			t.Fatalf("maxBytes=%d flush: %v", maxBytes, err)
		}
		got := out.String()
		if len(got) > maxBytes {
			t.Fatalf("maxBytes=%d emitted %d bytes: %q", maxBytes, len(got), got)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("maxBytes=%d emitted invalid UTF-8: %q", maxBytes, got)
		}
		// Must never contain any prefix of secret (even "s" after "012345678")!
		if strings.HasPrefix(got, "012345678s") || strings.Contains(got, "sk-") || strings.Contains(got, "super") {
			t.Fatalf("maxBytes=%d leaked partial secret: %q", maxBytes, got)
		}
		// Must never emit a partial SecretMask ("*" or "**") at the end.
		if strings.HasSuffix(got, "*") && !strings.HasSuffix(got, SecretMask) {
			t.Fatalf("maxBytes=%d split SecretMask: %q", maxBytes, got)
		}
	}

	// Upstream-truncated stream ending mid-secret (4+ byte prefix) MUST mask
	// the partial prefix on Flush(true) AND on nested shorter-inside-longer secrets.
	const inner = "fixture-inner"
	const outer = "private-prefix-" + inner + "-hidden"
	scrubNested := NewSecretScrubber(inner, outer)
	var outNested bytes.Buffer
	rn := NewStreamRedactor(&outNested, scrubNested, StreamRedactorOptions{MaxBytes: 128})
	if _, err := io.Copy(rn, iotest.OneByteReader(strings.NewReader("visible private-prefix-"+inner))); err != nil {
		t.Fatalf("nested write: %v", err)
	}
	if err := rn.Flush(true); err != nil {
		t.Fatalf("nested flush: %v", err)
	}
	if outNested.String() != "visible ***" || !rn.Truncated() {
		t.Fatalf("nested truncated = %q truncated=%v, want %q true", outNested.String(), rn.Truncated(), "visible ***")
	}

	// UTF-8 rune boundary at MaxBytes.
	var utf8Out bytes.Buffer
	ru := NewStreamRedactor(&utf8Out, NewSecretScrubber(secret), StreamRedactorOptions{MaxBytes: 5})
	_, _ = ru.WriteString("界😀hello")
	_ = ru.Flush(false)
	if utf8Out.String() != "界" || !utf8.ValidString(utf8Out.String()) || !ru.Truncated() {
		t.Fatalf("utf8 MaxBytes cap = %q truncated=%v, want %q true", utf8Out.String(), ru.Truncated(), "界")
	}
}

func TestStreamRedactorJSONAndURLEscapedValuesOneByteChunks(t *testing.T) {
	const secret = `tok"en&1/2+3=4` + "\nend"
	scrub := NewSecretScrubber()
	scrub.RegisterValue(secret)

	payload := strings.Join([]string{
		`json_go={"v":"tok\"en\u00261/2+3=4\nend"}`,
		`json_js={"v":"tok\"en&1/2+3=4\nend"}`,
		`url_q=tok%22en%261%2F2%2B3%3D4%0Aend`,
		`url_ec=` + encodeURIComponent(secret),
		`raw=` + secret,
	}, " | ")

	var out bytes.Buffer
	r := NewStreamRedactor(&out, scrub, StreamRedactorOptions{})
	if _, err := io.Copy(r, iotest.OneByteReader(strings.NewReader(payload))); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if err := r.Flush(false); err != nil {
		t.Fatalf("flush: %v", err)
	}
	got := out.String()
	for _, forbidden := range []string{`tok"`, `tok\"`, `tok%22`, `1/2+3=4`, `1%2F2`} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("escaped secret leaked %q in %q", forbidden, got)
		}
	}
	if strings.Count(got, SecretMask) != 5 {
		t.Fatalf("expected 5 masks, got %q", got)
	}
}

func TestStreamRedactorDeepCascadeFailClosedAndNormalTextUnaffected(t *testing.T) {
	// Pathological rightward cascade fails closed cleanly to "***" without hanging.
	scrubDeep := NewSecretScrubber("synthetic-key", "***aaaaa")
	var outDeep bytes.Buffer
	rd := NewStreamRedactor(&outDeep, scrubDeep, StreamRedactorOptions{})
	if _, err := rd.WriteString("synthetic-key" + strings.Repeat("a", 50000)); err != nil {
		t.Fatalf("deep cascade write: %v", err)
	}
	if err := rd.Flush(false); err != nil {
		t.Fatalf("deep cascade flush: %v", err)
	}
	if outDeep.String() != SecretMask || !rd.Truncated() {
		t.Fatalf("deep cascade got %q truncated=%v, want %q true", outDeep.String(), rd.Truncated(), SecretMask)
	}

	// Ordinary large English text with a single-char-prefix "*" secret ("a***bcde")
	// MUST stream smoothly without hitting the pending suppression cap.
	scrubMild := NewSecretScrubber("a***bcde")
	plain := strings.Repeat("banana ordinary text without secret\n", 10000) // ~360 KiB > 256 KiB
	var outPlain bytes.Buffer
	rp := NewStreamRedactor(&outPlain, scrubMild, StreamRedactorOptions{})
	if _, err := rp.WriteString(plain); err != nil {
		t.Fatalf("plain write: %v", err)
	}
	if err := rp.Flush(false); err != nil {
		t.Fatalf("plain flush: %v", err)
	}
	if outPlain.String() != plain || rp.Truncated() {
		t.Fatalf("ordinary text unexpectedly modified or suppressed: len=%d want=%d truncated=%v", outPlain.Len(), len(plain), rp.Truncated())
	}
}

func TestStreamRedactorPreserveLinesAndDynamicRegistration(t *testing.T) {
	scrub := NewSecretScrubber("first-secret")
	var out bytes.Buffer
	r := NewStreamRedactor(&out, scrub, StreamRedactorOptions{PreserveLines: true})

	const multiline = "lineA-secret\r\nlineB-secret"
	// Write prefix and first half BEFORE registering the multiline secret!
	if _, err := r.WriteString("ok\nlineA-"); err != nil {
		t.Fatalf("write part 1: %v", err)
	}
	scrub.RegisterValue(multiline)
	if _, err := r.WriteString("secret\r\nlineB-secret\ntail\n"); err != nil {
		t.Fatalf("write part 2: %v", err)
	}
	if err := r.Flush(false); err != nil {
		t.Fatalf("flush: %v", err)
	}
	want := "ok\n***\r\n***\ntail\n"
	if out.String() != want {
		t.Fatalf("preserveLines dynamic = %q, want %q", out.String(), want)
	}
}

func TestStreamRedactorCancelAndFlushSafety(t *testing.T) {
	const secret = "sk-cancel-secret-9999"
	scrub := NewSecretScrubber(secret)

	var out bytes.Buffer
	r := NewStreamRedactor(&out, scrub, StreamRedactorOptions{})
	if _, err := r.WriteString("before sk-cancel-sec"); err != nil {
		t.Fatalf("write before cancel: %v", err)
	}
	if err := r.Cancel(); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !r.Canceled() || !r.Truncated() {
		t.Fatalf("expected Canceled()=true Truncated()=true")
	}
	if out.String() != "before ***" {
		t.Fatalf("Cancel leaked partial secret: %q", out.String())
	}

	// Subsequent Write returns context.Canceled; repeated Cancel/Flush/Close are idempotent.
	if n, err := r.WriteString("more"); !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatalf("Write after Cancel = (%d, %v), want (0, context.Canceled)", n, err)
	}
	if err := r.Cancel(); err != nil {
		t.Fatalf("second Cancel: %v", err)
	}
	if err := r.Flush(false); err != nil {
		t.Fatalf("Flush after Cancel: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close after Cancel: %v", err)
	}
	if out.String() != "before ***" {
		t.Fatalf("repeated flush/close double-emitted: %q", out.String())
	}

	// Write after normal Flush returns io.ErrClosedPipe.
	var out2 bytes.Buffer
	r2 := NewStreamRedactor(&out2, scrub, StreamRedactorOptions{})
	_, _ = r2.WriteString("hello")
	_ = r2.Flush(false)
	if _, err := r2.WriteString("late"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write after Flush err = %v, want io.ErrClosedPipe", err)
	}

	// Concurrent Write + Cancel must be race-free and never leak secret bytes.
	var out3 bytes.Buffer
	r3 := NewStreamRedactor(&out3, scrub, StreamRedactorOptions{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 200 {
			if _, err := r3.WriteString("msg " + secret + "\n"); err != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		_ = r3.Cancel()
	}()
	wg.Wait()
	if strings.Contains(out3.String(), "sk-cancel") {
		t.Fatalf("concurrent cancel leaked secret: %q", out3.String())
	}
}

func TestStreamRedactorNilScrubberUTF8OneByte(t *testing.T) {
	const text = "你好世界😀🚀ok"
	var out bytes.Buffer
	r := NewStreamRedactor(&out, nil, StreamRedactorOptions{
		OnEmit: func(chunk string) {
			if !utf8.ValidString(chunk) {
				t.Errorf("nil-scrubber emitted invalid UTF-8 chunk: %q", chunk)
			}
		},
	})
	if _, err := io.Copy(r, iotest.OneByteReader(strings.NewReader(text))); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if out.String() != text || r.BytesEmitted() != len(text) || r.Truncated() {
		t.Fatalf("got %q bytes=%d trunc=%v, want %q", out.String(), r.BytesEmitted(), r.Truncated(), text)
	}
}

type failWriter struct {
	err error
}

func (f failWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func TestStreamRedactorPreserveLinesCapAndWriteError(t *testing.T) {
	// Multiline secret with PreserveLines + tight MaxBytes emits complete mask lines only.
	const multiline = "sec-line-one\nsec-line-two\nsec-line-three"
	scrub := NewSecretScrubber(multiline)
	var out bytes.Buffer
	r := NewStreamRedactor(&out, scrub, StreamRedactorOptions{
		MaxBytes:      7, // fits "***\n***" (7 bytes) cleanly, never partial "***"
		PreserveLines: true,
	})
	_, _ = r.WriteString(multiline)
	_ = r.Flush(false)
	if out.String() != "***\n***" || !r.Truncated() {
		t.Fatalf("preserveLines cap = %q truncated=%v, want %q true", out.String(), r.Truncated(), "***\n***")
	}

	// Underlying writer errors propagate cleanly from Write and Flush.
	wantErr := errors.New("disk full")
	rf := NewStreamRedactor(failWriter{err: wantErr}, scrub, StreamRedactorOptions{})
	_, _ = rf.WriteString("short")
	if err := rf.Flush(false); !errors.Is(err, wantErr) {
		t.Fatalf("Flush error = %v, want %v", err, wantErr)
	}
}

func TestStreamRedactorMultiStarCascadeAndPostCascadeTruncation(t *testing.T) {
	// Regression P1-2: secret with >=4 consecutive stars split across chunks.
	scrubMultiStar := NewSecretScrubber("X******Y", "ZZZZZZZZ")
	want := scrubMultiStar.RedactOverlapping("aaaaaaaaX***ZZZZZZZZY")
	if want != "aaaaaaaa***" {
		t.Fatalf("unexpected RedactOverlapping baseline: %q", want)
	}
	var out bytes.Buffer
	r := NewStreamRedactor(&out, scrubMultiStar, StreamRedactorOptions{})
	if _, err := r.WriteString("aaaaaaaaX***ZZZZZZZ"); err != nil {
		t.Fatalf("chunk 1: %v", err)
	}
	if _, err := r.WriteString("ZY"); err != nil {
		t.Fatalf("chunk 2: %v", err)
	}
	if err := r.Flush(false); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if out.String() != want {
		t.Fatalf("multi-star split = %q, want %q", out.String(), want)
	}

	// Also sweep 1-byte chunks on the multi-star cascade.
	var out1B bytes.Buffer
	r1B := NewStreamRedactor(&out1B, scrubMultiStar, StreamRedactorOptions{})
	if _, err := io.Copy(r1B, iotest.OneByteReader(strings.NewReader("aaaaaaaaX***ZZZZZZZZY"))); err != nil {
		t.Fatalf("1-byte copy: %v", err)
	}
	if err := r1B.Flush(false); err != nil {
		t.Fatalf("1-byte flush: %v", err)
	}
	if out1B.String() != want {
		t.Fatalf("multi-star 1-byte = %q, want %q", out1B.String(), want)
	}

	// Regression P1-3: post-cascade trailing prefix must be masked on Flush(true) and Cancel().
	scrubTrunc := NewSecretScrubber("AAAAAAAA", "***SUPER_SECRET")
	for _, viaCancel := range []bool{false, true} {
		var outT bytes.Buffer
		rt := NewStreamRedactor(&outT, scrubTrunc, StreamRedactorOptions{})
		if _, err := rt.WriteString("pre AAAAAAAASUPER_SE"); err != nil {
			t.Fatalf("write: %v", err)
		}
		if viaCancel {
			if err := rt.Cancel(); err != nil {
				t.Fatalf("Cancel: %v", err)
			}
		} else {
			if err := rt.Flush(true); err != nil {
				t.Fatalf("Flush(true): %v", err)
			}
		}
		if outT.String() != "pre ***" || strings.Contains(outT.String(), "SUPER") {
			t.Fatalf("viaCancel=%v leaked post-cascade trailing prefix: %q", viaCancel, outT.String())
		}
	}
}

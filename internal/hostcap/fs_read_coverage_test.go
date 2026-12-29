package hostcap

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// Existing low-level stream tests assert the historical JS boolean.
func readRedactedBounded(ctx context.Context, r io.Reader, maxBytes int, scrubber *secrets.SecretScrubber, sizeHint int64) (string, bool, error) {
	s, state, err := readBoundedCoverage(ctx, r, maxBytes, scrubber, sizeHint)
	return s, state != readComplete, err
}

func readLineRange(ctx context.Context, r io.Reader, startLine, endLine, maxBytes int, numbered bool, scrubber *secrets.SecretScrubber, sizeHint int64) (string, bool, error) {
	s, state, err := readRangeCoverage(ctx, r, startLine, endLine, maxBytes, numbered, scrubber, sizeHint)
	return s, state != readComplete, err
}

func TestReadScanStoppedInsideRequestedRange(t *testing.T) {
	in := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(errLineScanLimit))
	value, state, err := readRangeCoverage(t.Context(), in, 1, 2, 128, false, nil, 0)
	if err != nil || state != scanClipped || value != "partial" {
		t.Fatalf("read: %q %d %v", value, state, err)
	}
	for _, s := range []readCoverage{scanClipped, scanUnverified} {
		w := readResult("doc", value, s).(mode.HostResult).SourceWarning
		if w.Truncated != (s == scanClipped) || !strings.Contains(w.Hint, "cannot extend") {
			t.Fatalf("%d: %+v", s, w)
		}
	}
}

func TestReadLineLimitAfterCompleteLine(t *testing.T) {
	for _, limit := range []int{2, 20} {
		input := io.MultiReader(strings.NewReader("x\n"), iotest.ErrReader(errLineScanLimit))
		value, state, err := readRangeCoverage(t.Context(), input, 1, 2, limit, false, secrets.NewSecretScrubber("long-private-placeholder"), 0)
		if err != nil || state != scanClipped || value != "x\n" {
			t.Fatalf("limit %d: %q state %d error %v", limit, value, state, err)
		}
	}
}

func TestReadReceiptNeedsEvidenceOfOmittedContent(t *testing.T) {
	check := func(value string, state readCoverage, err error) {
		t.Helper()
		if err != nil || (state != readUnverified && state != scanUnverified) {
			t.Fatalf("expected uncertain range, got %d: %v", state, err)
		}
		out := readResult("doc", value, state).(mode.HostResult)
		if out.SourceWarning.Truncated || out.Value.(map[string]any)["truncated"] != true {
			t.Fatalf("uncertain input incorrectly labeled: %+v", out.SourceWarning)
		}
	}
	// The scanner runs out before discovering whether line 8 even exists.
	check(readRangeCoverage(t.Context(), iotest.ErrReader(errLineScanLimit), 8, 9, 16, false, nil, 0))
	// Repeated long values shrink under redaction. Consuming the raw budget
	// doesn't by itself prove that the requested output exceeds maxBytes.
	key := strings.Repeat("a", 256)
	scrub := secrets.NewSecretScrubber(key)
	const limit = 1024
	n := int(boundedReadLimit(limit, scrub.MaxSecretLen()))
	raw := strings.Repeat(key, n/len(key)+1)[:n]
	check(readBoundedCoverage(t.Context(), strings.NewReader(raw), limit, scrub, int64(len(raw))))
}

func TestReadScanLimitProvisionalMask(t *testing.T) {
	// The raw prefix "a\nb\n" may be followed by "else" or "ending".
	// With "else" the first physical line fits in two bytes, but the
	// precautionary "***\n" does not. A mask can span multiple buffers.
	const partial = "a\nb\n"
	long := strings.Repeat("z\n", 2100)
	scrub := secrets.NewSecretScrubber(partial+"ending", "fixed-tag", long+"ending", "doc-a\r\nb\r\nending",
		"cross-scan", "scan-extra", "same\nsame", "stable\nfixed", "first\nlater", "later-comes-first")
	for _, tc := range []struct {
		name, raw         string
		start, end, limit int
		numbered          bool
		want              string
		state             readCoverage
	}{
		{"temporary mask", partial, 1, 1, 2, false, "**", scanUnverified},
		{"numbered after skip", "ok\n" + partial, 2, 2, 5, true, "2: **", scanUnverified},
		{"skipped temporary line", partial, 2, 2, 2, false, "**", scanUnverified},
		{"no newline", "abcdfixed", 1, 0, 5, false, "abcd*", scanUnverified},
		{"ordinary mask first", "fixed-tag" + partial, 1, 1, 3, false, "***", scanUnverified},
		{"overlapping masks", "cross-scan", 1, 1, 2, false, "**", scanUnverified},
		{"CRLF", "doc-a\r\nb\r\n", 2, 2, 3, false, "***", scanUnverified},
		{"confirmed mask overflow", "fixed-tag" + partial, 1, 1, 2, false, "**", readClipped},
		{"confirmed literal overflow", "abcd" + partial, 1, 1, 3, false, "abc", readClipped},
		{"confirmed number overflow", partial, 1, 1, 2, true, "1:", readClipped},
		{"confirmed number after skip", partial, 2, 2, 2, true, "2:", readClipped},
		{"previous provisional line expands", partial, 1, 2, 8, true, "1: ***\n2", scanUnverified},
		{"long confirmed lines", strings.Repeat("ok\n", 2000) + partial, 2001, 2001, 2, false, "**", scanUnverified},
		{"exact before tail", "ok\n" + partial, 1, 1, 3, false, "ok\n", readComplete},
		{"peek provisional", "ok\n" + partial, 1, 2, 3, false, "ok\n", scanUnverified},
		{"peek next number", "ok\n" + partial, 1, 2, 6, true, "1: ok\n", readClipped},
		{"peek after provisional line", partial, 1, 2, 7, true, "1: ***\n", scanUnverified},
		{"complete multiline mask", "same\nsame", 1, 1, 4, false, "***\n", readComplete},
		{"complete mask before partial suffix", "stable\nfixed", 1, 1, 4, false, "***\n", readComplete},
		{"complete mask after skip", "ok\nsame\nsame", 2, 2, 7, true, "2: ***\n", readComplete},
		{"complete mask clipped", "same\nsame", 1, 1, 2, false, "**", readClipped},
		{"preemptible mask", "first\nlater", 1, 1, 4, false, "***\n", scanUnverified},
		{"peek confirmed", "ok\nx" + partial, 1, 2, 3, false, "ok\n", readClipped},
		{"end inside tail", partial, 1, 1, 4, false, "***\n", scanUnverified},
		{"buffered stable byte", "abcd" + long, 1, 1, 3, false, "abc", readClipped},
		{"buffered temporary byte", "abcd" + long, 1, 1, 4, false, "abcd", scanUnverified},
		{"later buffer", long, 2000, 2000, 2, false, "**", scanUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, input := range []io.Reader{
				io.MultiReader(strings.NewReader(tc.raw), iotest.ErrReader(errLineScanLimit)),
				&lineScanReader{io.LimitedReader{R: strings.NewReader(tc.raw + "!"), N: int64(len(tc.raw) + 1)}},
			} {
				got, state, err := readRangeCoverage(t.Context(), input, tc.start, tc.end, tc.limit, tc.numbered, scrub, 0)
				if err != nil || state != tc.state || got != tc.want {
					t.Errorf("%T: got %q state=%v err=%v, want %q state=%v", input, got, state, err, tc.want, tc.state)
				}
			}
		})
	}
}

func TestReadProvisionalMaskAtPhysicalLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("scan to the physical byte limit")
	}
	const tail = "\na\nb\n"
	fill := testReaderFunc(func(p []byte) (int, error) { clear(p); return len(p), nil })
	input := io.MultiReader(io.LimitReader(fill, int64(maxLineScanFileBytes-len(tail))), strings.NewReader(tail+"else"))
	scrub := secrets.NewSecretScrubber("a\nb\nending")
	got, state, err := readRangeCoverage(t.Context(), input, 2, 2, 2, false, scrub, maxLineScanFileBytes)
	if err != nil || state != scanUnverified || got != "**" {
		t.Fatalf("got %q state=%v err=%v", got, state, err)
	}
	out := readResult("doc", got, state).(mode.HostResult)
	if out.Value.(map[string]any)["truncated"] != true || out.SourceWarning.Truncated || !strings.Contains(out.SourceWarning.Hint, "cannot extend") {
		t.Fatalf("invalid scan receipt: %+v", out)
	}
	// Without the scan cap the requested line is complete at this budget.
	full, state, err := readRangeCoverage(t.Context(), strings.NewReader(tail+"else"), 2, 2, 2, false, scrub, 0)
	if err != nil || state != readComplete || full != "a\n" {
		t.Fatalf("full read: %q state=%v err=%v", full, state, err)
	}
}

func TestReadProvisionalMaskCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, tail string
		start              int
	}{
		{"selected", "", "a\nb\n", 1},
		{"skipping", "", "unfinished", 2},
		{"peek", "x\n", "a\nb\n", 1},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		scrub := secrets.NewSecretScrubber()
		last := testReaderFunc(func(p []byte) (int, error) {
			scrub.AddValue("a\nb\nending")
			cancel()
			return copy(p, tc.tail), errLineScanLimit
		})
		input := io.MultiReader(strings.NewReader(tc.prefix), last)
		_, _, err := readRangeCoverage(ctx, input, tc.start, 0, 2, false, scrub, 0)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: scan limit masked cancellation: %v", tc.name, err)
		}
	}
}

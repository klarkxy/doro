package preset

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/klarkxy/doro/mode"
)

// Existing low-level stream tests assert the historical JS boolean.
func readRedactedBounded(ctx context.Context, r io.Reader, maxBytes int, secrets *SecretScrubber, sizeHint int64) (string, bool, error) {
	s, state, err := readBoundedCoverage(ctx, r, maxBytes, secrets, sizeHint)
	return s, state != readComplete, err
}

func readLineRange(ctx context.Context, r io.Reader, startLine, endLine, maxBytes int, numbered bool, secrets *SecretScrubber, sizeHint int64) (string, bool, error) {
	s, state, err := readRangeCoverage(ctx, r, startLine, endLine, maxBytes, numbered, secrets, sizeHint)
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
		value, state, err := readRangeCoverage(t.Context(), input, 1, 2, limit, false, NewSecretScrubber("long-private-placeholder"), 0)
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
	scrub := NewSecretScrubber(key)
	const limit = 1024
	n := int(boundedReadLimit(limit, scrub.MaxSecretLen()))
	raw := strings.Repeat(key, n/len(key)+1)[:n]
	check(readBoundedCoverage(t.Context(), strings.NewReader(raw), limit, scrub, int64(len(raw))))
}

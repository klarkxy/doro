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

func TestReadRedactedBoundedSizeHint(t *testing.T) {
	const marker = "fixture-0123456789"
	input := strings.Repeat("字", 21843) + marker + "\r\n" + strings.Repeat("z", 4000)
	for _, scrub := range []*secrets.SecretScrubber{nil, secrets.NewSecretScrubber(marker)} {
		want := scrub.Redact(input)
		for _, hint := range []int64{-1, 0, 2, int64(len(input)), 1 << 40} {
			for _, limit := range []int{1, 65530, 65534, len(want) - 1, len(want), len(want) + 1} {
				r := iotest.DataErrReader(strings.NewReader(input))
				got, truncated, err := readRedactedBounded(t.Context(), r, limit, scrub, hint)
				if err != nil || truncated != (len(want) > limit) || got != secrets.TruncateUTF8Bytes(want, limit) {
					t.Fatalf("hint %d limit %d: got len=%d truncated=%v err=%v, full length=%d", hint, limit, len(got), truncated, err, len(want))
				}
			}
		}
	}
}

func TestReadLineRangeSkipsLongLines(t *testing.T) {
	scrub := secrets.NewSecretScrubber("fixture-0123456789")
	input := strings.Repeat("中文", 35000) + "\r\n\nfixture-0123456789😀\r\nlast"
	for _, hint := range []int64{0, 1, int64(len(input)), 1 << 40} {
		for _, tc := range []struct {
			start, end, limit int
			want              string
			truncated         bool
		}{
			{2, 2, 4, "2: \n", false},
			{3, 0, 9, "3: ***", true},
			{3, 3, 12, "3: ***😀\r\n", false},
			{3, 0, 12, "3: ***😀\r\n", true},
			{4, 0, 7, "4: last", false},
			{5, 0, 7, "", false},
		} {
			got, truncated, err := readLineRange(t.Context(), strings.NewReader(input), tc.start, tc.end, tc.limit, true, scrub, hint)
			if err != nil || got != tc.want || truncated != tc.truncated {
				t.Fatalf("hint %d range %+v: got %q truncated=%v err=%v", hint, tc, got, truncated, err)
			}
		}
	}
}

func TestReadLineRangeSkipCancelAndError(t *testing.T) {
	boom := errors.New("fixture read failure")
	r := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(boom))
	if _, _, err := readLineRange(t.Context(), r, 3, 0, 100, false, nil, 10); !errors.Is(err, boom) {
		t.Fatalf("skip error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	long := testReaderFunc(func(p []byte) (int, error) {
		calls++
		cancel()
		return len(p), nil
	})
	if _, _, err := readLineRange(ctx, long, 2, 0, 20, false, nil, 0); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("cancellation while skipping a long line: err=%v reads=%d", err, calls)
	}
}

func BenchmarkReadLineRangeTail(b *testing.B) {
	data := strings.Repeat(strings.Repeat("字", 84)+"\r\n", 16000)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		text, truncated, err := readLineRange(b.Context(), strings.NewReader(data), 15980, 16000, 65536, false, nil, int64(len(data)))
		if err != nil || truncated || len(text) != 254*21 {
			b.Fatalf("read tail: len=%d truncated=%v err=%v", len(text), truncated, err)
		}
	}
}

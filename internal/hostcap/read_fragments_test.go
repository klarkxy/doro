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

func TestReadLineRangeBoundsSelectedLine(t *testing.T) {
	const marker = "fixture-0123456789"
	for _, scrub := range []*secrets.SecretScrubber{nil, secrets.NewSecretScrubber(marker)} {
		line := strings.Repeat("x", 4091) + marker + strings.Repeat("长", 1<<20)
		r := strings.NewReader(line)
		got, truncated, err := readLineRange(t.Context(), r, 1, 1, 4105, true, scrub, 0)
		want := secrets.TruncateUTF8Bytes("1: "+scrub.Redact(line[:4200]), 4105)
		if err != nil || !truncated || got != want {
			t.Fatalf("selected line: len=%d want=%d truncated=%v err=%v", len(got), len(want), truncated, err)
		}
		if n := len(line) - r.Len(); n > 3*4096 {
			t.Errorf("read %d bytes for a 4105-byte preview", n)
		}
	}
}

func TestReadLineRangeFragmentBoundaries(t *testing.T) {
	const marker = "fixture-0123456789"
	for _, scrub := range []*secrets.SecretScrubber{nil, secrets.NewSecretScrubber(marker)} {
		for _, suffix := range []string{"", "\n", "\r\n", "😀", marker, marker + "😀\r\n"} {
			for _, n := range []int{4091, 4094, 4095, 4096, 4097, 8192} {
				input := strings.Repeat("x", n) + suffix
				for _, numbered := range []bool{false, true} {
					want := scrub.Redact(input)
					if numbered {
						want = "1: " + want
					}
					for _, limit := range []int{1, 4095, 4096, 4097, len(want) - 1, len(want), len(want) + 1} {
						r := iotest.DataErrReader(strings.NewReader(input))
						got, truncated, err := readLineRange(t.Context(), r, 1, 0, limit, numbered, scrub, 0)
						if err != nil || got != secrets.TruncateUTF8Bytes(want, limit) || truncated != (limit < len(want)) {
							t.Fatalf("n=%d suffix=%q numbered=%v limit=%d: len=%d want=%d truncated=%v err=%v", n, suffix, numbered, limit, len(got), len(want), truncated, err)
						}
					}
				}
			}
		}
	}
}

func TestReadLineRangeSelectedLineCancellationAndFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	long := testReaderFunc(func(p []byte) (int, error) {
		calls++
		cancel()
		if calls > 1 {
			return 0, io.EOF
		}
		return len(p), nil
	})
	if _, _, err := readLineRange(ctx, long, 1, 1, 10000, false, nil, 0); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled long line: err=%v reads=%d", err, calls)
	}
	boom := errors.New("fixture read error")
	r := io.MultiReader(strings.NewReader(strings.Repeat("x", 8193)), iotest.ErrReader(boom))
	if _, _, err := readLineRange(t.Context(), r, 1, 0, 12000, false, nil, 0); !errors.Is(err, boom) {
		t.Fatalf("selected line read error=%v", err)
	}
}

func BenchmarkReadLineRangePreview(b *testing.B) {
	for _, tc := range []struct {
		name, data string
		budget     int
	}{
		{"SingleLong", strings.Repeat("x", 16<<20), 128},
		{"ShortLines", strings.Repeat("one two 三\r\n", 18000), 1 << 20},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for _, scrub := range []*secrets.SecretScrubber{nil, secrets.NewSecretScrubber("fixture-0123456789")} {
				name := "Plain"
				if scrub != nil {
					name = "Redacted"
				}
				b.Run(name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						got, truncated, err := readLineRange(b.Context(), strings.NewReader(tc.data), 1, 0, tc.budget, true, scrub, int64(len(tc.data)))
						if err != nil || len(got) == 0 || truncated != (len(tc.data) > tc.budget) {
							b.Fatalf("len=%d truncated=%v err=%v", len(got), truncated, err)
						}
					}
				})
			}
		})
	}
}

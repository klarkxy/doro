package secrets

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func naiveRedactSequential(text string, vals []string, preserveLines bool) string {
	out := text
	for _, secret := range vals {
		if strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, replacement(secret, preserveLines))
		}
	}
	return out
}

func runStreamChunked(input string, chunkSize int, s *SecretScrubber, preserveLines bool) string {
	var stream Stream
	var out strings.Builder
	var pending []byte
	raw := []byte(input)
	for pos := 0; pos < len(raw); pos += chunkSize {
		end := min(len(raw), pos+chunkSize)
		pending = append(pending, raw[pos:end]...)
		used := stream.WriteWindow(&out, pending, s, preserveLines)
		pending = pending[:copy(pending, pending[used:])]
	}
	if len(pending) > 0 {
		out.WriteString(stream.Finish(string(pending), s, preserveLines, false))
	}
	return out.String()
}

func TestMultiMatcherAndStreamEquivalence(t *testing.T) {
	cases := []struct {
		name    string
		secrets []string
		input   string
	}{
		{
			name:    "single_secret",
			secrets: []string{"sk-single-secret-12345"},
			input:   "before sk-single-secret-12345 middle sk-single-secret-12345 after",
		},
		{
			name: "ten_distinct_secrets_disjoint",
			secrets: []string{
				"alpha-secret-0001", "beta-secret-00002", "gamma-secret-0003", "delta-secret-0004",
				"epsil-secret-0005", "zeta-secret-00006", "theta-secret-0007", "iota-secret-00008",
				"kappa-secret-0009", "omega-secret-0010",
			},
			input: "start alpha-secret-0001 mid 界😀 gamma-secret-0003 " +
				strings.Repeat("ordinary source line 1234567890\n", 10) +
				"omega-secret-0010 beta-secret-00002 end",
		},
		{
			name: "same_prefix_and_suffix_secrets",
			secrets: []string{
				"sk-bench-secret-token-00-abcdefgh",
				"sk-bench-secret-token-01-abcdefgh",
				"sk-bench-secret-token-02-abcdefgh",
				"sk-bench-secret-token-03-abcdefgh",
			},
			input: "x sk-bench-secret-token-02-abcdefgh y sk-bench-secret-token-00-abcdefgh z",
		},
		{
			name:    "overlapping_secrets_longest_first",
			secrets: []string{"abcdefgh", "ghijklmnO", "mnOPQRSTUV"},
			input:   "pre abcdefghijklmnOPQRSTUV post abcdefghijklmnOPQRSTUV end",
		},
		{
			name:    "nested_substring_secrets",
			secrets: []string{"fixture-inner", "private-prefix-fixture-inner-hidden"},
			input:   "a private-prefix-fixture-inner-hidden b fixture-inner c",
		},
		{
			name:    "self_overlapping_periodic",
			secrets: []string{"AAAAAAAA", "AAAAAAAAA"},
			input:   strings.Repeat("A", 43) + "😀" + strings.Repeat("A", 19),
		},
		{
			name:    "star_containing_cascades",
			secrets: []string{"12345678", "defghi**", "*jklmno!", "abcd***efgh"},
			input:   "abcdefghi12345678jklmno! prefix abcd12345678efgh tail",
		},
		{
			name:    "multiline_and_crlf_secrets",
			secrets: []string{"line1-secret\r\nline2-secret", "lineA-secret\nlineB-secret", "short-sec"},
			input:   "head line1-secret\r\nline2-secret mid lineA-secret\nlineB-secret short-sec tail\n",
		},
		{
			name:    "utf8_and_non_ascii_secrets",
			secrets: []string{"密钥😀第一段-secret", "密钥😀第二段-secret"},
			input:   "前缀 密钥😀第一段-secret 中间 密钥😀第二段-secret 后缀😀",
		},
		{
			name:    "back_to_back_adjacent_secrets",
			secrets: []string{"adjacent-secret-A", "adjacent-secret-B"},
			input:   "adjacent-secret-Aadjacent-secret-B",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSecretScrubber(tc.secrets...)
			vals, _ := s.snapshot()

			for _, preserveLines := range []bool{false, true} {
				want := naiveRedactSequential(tc.input, vals, preserveLines)
				var gotDirect string
				if preserveLines {
					gotDirect = s.RedactPreservingLines(tc.input)
				} else {
					gotDirect = s.Redact(tc.input)
				}
				if gotDirect != want {
					t.Fatalf("preserveLines=%v direct = %q, want %q", preserveLines, gotDirect, want)
				}

				for _, chunkSize := range []int{1, 3, 7, 16, 64, len(tc.input) + 1} {
					gotStream := runStreamChunked(tc.input, chunkSize, s, preserveLines)
					if gotStream != want {
						t.Fatalf("preserveLines=%v chunkSize=%d stream = %q, want %q", preserveLines, chunkSize, gotStream, want)
					}
				}
			}

			// Also verify RedactOverlapping and StreamRedactor agree on UTF-8 validity and no leaks.
			ov := s.RedactOverlapping(tc.input)
			if !utf8.ValidString(ov) {
				t.Fatalf("RedactOverlapping produced invalid UTF-8: %q", ov)
			}
			for _, sec := range tc.secrets {
				if strings.Contains(ov, sec) {
					t.Fatalf("RedactOverlapping leaked %q in %q", sec, ov)
				}
			}
		})
	}
}

func TestMultiMatcherFiftySecretsAndZeroSecrets(t *testing.T) {
	// Zero secrets fast path
	empty := NewSecretScrubber()
	var st Stream
	var buf bytes.Buffer
	plain := "hello world 界😀"
	if used := st.WriteWindow(&buf, []byte(plain), empty, false); used != len(plain) || buf.String() != plain {
		t.Fatalf("empty scrubber fast path failed: used=%d out=%q", used, buf.String())
	}

	// 50 distinct secrets
	var secs []string
	for i := range 50 {
		secs = append(secs, fmt.Sprintf("sec-%02d-tok-%c%c%c%c-end", i, 'a'+(i%26), 'A'+((i*3)%26), '0'+(i%10), 'z'-(i%26)))
	}
	s := NewSecretScrubber(secs...)
	var input strings.Builder
	for i := range 50 {
		input.WriteString(strings.Repeat("ordinary text line 0123456789\n", 5))
		input.WriteString(secs[i])
		input.WriteByte('\n')
	}
	text := input.String()
	vals, _ := s.snapshot()
	want := naiveRedactSequential(text, vals, false)
	if got := s.Redact(text); got != want {
		t.Fatalf("50-secret Redact mismatch")
	}
	if got := runStreamChunked(text, 128, s, false); got != want {
		t.Fatalf("50-secret Stream mismatch")
	}
}

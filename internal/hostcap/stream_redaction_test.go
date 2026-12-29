package hostcap

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/secrets"
)

func TestReadRegistersValuesBetweenChunks(t *testing.T) {
	for _, value := range []string{"fixture-register", "fixture-register\r\nsecond-part"} {
		for _, lineRange := range []bool{false, true} {
			scrub := secrets.NewSecretScrubber()
			r := strings.NewReader(value + " tail\n")
			src := io.MultiReader(strings.NewReader("head "), testReaderFunc(func(p []byte) (int, error) {
				scrub.AddValue(value)
				return r.Read(p[:min(len(p), 4)])
			}))
			var got, want string
			var cut, wantCut bool
			var err error
			if lineRange {
				got, cut, err = readLineRange(t.Context(), src, 1, 0, 256, false, scrub, 0)
				want = "head " + secrets.MaskPreservingLines(value) + " tail\n"
			} else {
				got, cut, err = readRedactedBounded(t.Context(), src, 13, scrub, 0)
				want = "head *** tail"
				wantCut = true
			}
			if err != nil || cut != wantCut || got != want {
				t.Errorf("range=%v multiline=%v: got %q, want %q; cut=%v err=%v", lineRange, strings.Contains(value, "\n"), got, want, cut, err)
			}
		}
	}
}

func TestGrepRegistersMultilineAfterProbe(t *testing.T) {
	const marker = "fixture-one\r\nfixture-two"
	p := testGrepPage("content", 0)
	p.secrets = secrets.NewSecretScrubber("ordinary-value")
	body := strings.NewReader("hit " + marker + " hit\n")
	src := io.MultiReader(strings.NewReader(strings.Repeat("x", 8191)+"\n"), testReaderFunc(func(b []byte) (int, error) {
		p.secrets.AddValue(marker)
		return body.Read(b[:min(5, len(b))])
	}))
	if err := p.scanReader(t.Context(), &grepBuffers{}, src, 0, "late.txt"); err != nil || len(p.matches) != 2 {
		t.Fatalf("grep after probe: %v matches=%v", err, p.matches)
	}
	for i, want := range []string{"hit ***", "*** hit"} {
		match := p.matches[i].(map[string]any)
		if match["text"] != want || match["line"] != int64(i+2) {
			t.Errorf("match %d: %v", i, match)
		}
	}
}

func TestStreamRechecksPendingRawBytesOnRegistration(t *testing.T) {
	const first = "12345678abcdefghi"
	const next = "jkl\n"
	for _, finalWithData := range []bool{false, true} {
		for _, mode := range []string{"numbered", "ordinary", "exec"} {
			scrub := secrets.NewSecretScrubber("12345678")
			tail := strings.NewReader(next)
			src := io.MultiReader(strings.NewReader(first), testReaderFunc(func(p []byte) (int, error) {
				scrub.AddValue("abcdefghijkl")
				n, err := tail.Read(p)
				if finalWithData && tail.Len() == 0 {
					err = io.EOF
				}
				return n, err
			}))
			var got string
			var cut bool
			var err error
			want := "******\n"
			switch mode {
			case "numbered":
				got, cut, err = readLineRange(t.Context(), src, 1, 0, 100, true, scrub, 0)
				want = "1: " + want
			case "ordinary":
				got, cut, err = readRedactedBounded(t.Context(), src, 100, scrub, 0)
			case "exec":
				var live strings.Builder
				w := newRedactingStreamWriter("stdout", 1024, scrub, func(_ string, s string) { live.WriteString(s) })
				_, err = io.Copy(w, src)
				w.Flush(false)
				got = live.String()
			}
			if err != nil || cut || got != want {
				t.Errorf("%s data+EOF=%v: got %q, want %q, cut=%v err=%v", mode, finalWithData, got, want, cut, err)
			}
		}
	}
}

func TestStreamingRegistrationReordersPasses(t *testing.T) {
	scrub := secrets.NewSecretScrubber("marker-one", "fixture-8")
	var live strings.Builder
	w := newRedactingStreamWriter("stdout", 1024, scrub, func(_ string, chunk string) { live.WriteString(chunk) })
	const first = "marker-one text fixture-8 original text "
	const added = "fixture-longer-value"
	_, _ = w.Write([]byte(first))
	scrub.AddValue(added)
	_, _ = w.Write([]byte(added + first))
	w.Flush(false)
	if want := scrub.Redact(first + added + first); live.String() != want {
		t.Errorf("stream %q, batch %q", live.String(), want)
	}
}

func TestStreamingRedactionMatchesBatch(t *testing.T) {
	for _, tc := range []struct {
		input  string
		values []string
	}{
		{"abcdefghijklmnOPQRSTUV", []string{"abcdefgh", "ghijklmnO", "mnOPQRSTUV"}},
		{"中文abcdefghijklm\nnOPQRSTUV后缀", []string{"abcdefgh", "ghijklm\nnO", "m\nnOPQRSTUV"}},
		{"abcdefghi12345678jklmno", []string{"12345678", "defghi**", "*jklmno!"}},
		{"prefix abcd0123456789efgh tail", []string{"0123456789", "abcd***efgh"}},
		{strings.Repeat("A", 63) + "😀", []string{"AAAAAAAA", "AAAAAAAAA"}},
	} {
		scrub := secrets.NewSecretScrubber(tc.values...)
		batchBuf := &limitedBuffer{limit: 1024}
		_, _ = batchBuf.Write([]byte(tc.input))
		want, _ := finalizeExecStream(batchBuf, 1024, scrub, false)
		for _, v := range tc.values {
			if strings.Contains(want, v) {
				t.Errorf("batch finalizeExecStream leaked %q in %q", v, want)
			}
		}
		for i := 1; i < len(tc.input); i++ {
			var live strings.Builder
			w := newRedactingStreamWriter("stdout", 1024, scrub, func(_ string, chunk string) {
				if !utf8.ValidString(chunk) {
					t.Errorf("invalid chunk at split %d", i)
				}
				live.WriteString(chunk)
			})
			_, _ = w.Write([]byte(tc.input[:i]))
			_, _ = w.Write([]byte(tc.input[i:]))
			w.Flush(false)
			if live.String() != want {
				t.Errorf("split %d: stream %q, batch %q", i, live.String(), want)
				break
			}
		}
		input := strings.Repeat(tc.input, 3)
		got, cut, err := readLineRange(t.Context(), iotest.OneByteReader(strings.NewReader(input)), 1, 0, 1024, false, scrub, 0)
		if err != nil || cut || got != scrub.RedactPreservingLines(input) {
			t.Errorf("line stream %q, batch %q, cut=%v err=%v", got, scrub.RedactPreservingLines(input), cut, err)
		}
		got, cut, err = readRedactedBounded(t.Context(), iotest.OneByteReader(strings.NewReader(input)), 1024, scrub, 0)
		if err != nil || cut || got != scrub.Redact(input) {
			t.Errorf("byte stream %q, batch %q, cut=%v err=%v", got, scrub.Redact(input), cut, err)
		}
	}
}

func TestRedactionTruncatedNestedValue(t *testing.T) {
	const inner = "fixture-inner"
	for _, prefix := range []string{"private-prefix-", "private-prefix-\r\n"} {
		part := prefix + inner
		scrub := secrets.NewSecretScrubber(inner, part+"-hidden")
		buf := &limitedBuffer{limit: len(part)}
		_, _ = buf.Write([]byte(part + "-hidden"))
		if got, cut := finalizeExecStream(buf, 100, scrub, false); got != secrets.SecretMask || !cut {
			t.Errorf("capture %q, cut=%v", got, cut)
		}
		for _, truncated := range []bool{true, false} {
			var live strings.Builder
			w := newRedactingStreamWriter("stdout", 1024, scrub, func(_ string, chunk string) { live.WriteString(chunk) })
			_, _ = w.Write([]byte("visible " + part))
			w.Flush(truncated)
			want := "visible " + secrets.SecretMask
			if !truncated {
				want = "visible " + prefix + secrets.SecretMask
			}
			if live.String() != want {
				t.Errorf("truncated=%v: stream %q, want %q", truncated, live.String(), want)
			}
		}
	}
}

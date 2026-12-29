package hostcap

import (
	"bytes"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/secrets"
)

func TestExecUTF8StreamingBoundaries(t *testing.T) {
	for _, marker := range []string{"中", "😀"} {
		for n := 1; n < len(marker); n++ {
			for _, padding := range []int{0, 4096, 32768} {
				prefix := strings.Repeat("数据", padding/6) + "左右"
				full := prefix + marker + "終\n"
				cut := len(prefix) + n
				var live strings.Builder
				stream := newRedactingStreamWriter("stdout", len(full), nil, func(_ string, chunk string) {
					if !utf8.ValidString(chunk) {
						t.Errorf("invalid UTF-8 chunk: padding=%d n=%d", padding, n)
					}
					live.WriteString(chunk)
				})
				_, _ = stream.Write([]byte(full[:cut]))
				_, _ = stream.Write([]byte(full[cut:]))
				stream.Flush(false)
				if got := live.String(); got != full {
					t.Errorf("split marker %q at %d: padding=%d live bytes=%d, want %d", marker, n, padding, len(got), len(full))
				}
				buf := &limitedBuffer{limit: cut}
				_, _ = buf.Write([]byte(full))
				got, trunc := finalizeExecStream(buf, cut, nil, false)
				if !trunc || got != prefix || !utf8.ValidString(got) {
					t.Errorf("capture marker %q at %d: padding=%d bytes=%d want=%d truncated=%v", marker, n, padding, len(got), len(prefix), trunc)
				}
			}
		}
	}
}

func TestExecOverlappingScrubberValues(t *testing.T) {
	const short = "fixture-value"
	const longer = short + "-number-two"
	scrub := secrets.NewSecretScrubber(short, longer)
	input := "words " + longer + " done " + short + "\n"
	for i := 0; i <= len(input); i++ {
		var live strings.Builder
		stream := newRedactingStreamWriter("stdout", len(input), scrub, func(_ string, chunk string) { live.WriteString(chunk) })
		_, _ = stream.Write([]byte(input[:i]))
		_, _ = stream.Write([]byte(input[i:]))
		stream.Flush(false)
		want := scrub.Redact(input)
		if live.String() != want {
			t.Fatalf("live output disagrees with the complete output at split %d", i)
		}
	}
}

func TestExecRealProcessUTF8AndTimeout(t *testing.T) {
	const secret = "fixture-pending-value"
	const start = "fixture-pend"
	for _, tc := range []struct {
		name     string
		timeout  int
		want     string
		timedOut bool
	}{
		{"stream-utf8", 10000, strings.Repeat("中", 1500) + "😀\n", false},
		{"partial-output", 1000, "done:***", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var live strings.Builder
			result, err := runBootstrappedCodingScript(t, ApplyOptions{
				WorkDir: t.TempDir(), SecretValues: []string{secret},
				OnExecOutput: func(stream, chunk string) {
					if stream == "stdout" {
						live.WriteString(chunk)
					}
				},
			}, `const r = await exec.run(inputs.exe, [inputs.command, inputs.part], {timeoutMs:inputs.timeout});
				({ text: r.stdout, timedOut: r.timedOut })`, map[string]any{
				"exe": parityHelperExe(t), "command": tc.name, "part": start, "timeout": tc.timeout,
			})
			if err != nil {
				t.Fatalf("exec failed: %v", err)
			}
			m, ok := result.Value.(map[string]any)
			if !ok || m["text"] != tc.want || live.String() != tc.want || m["timedOut"] != tc.timedOut {
				t.Fatalf("captured match=%v live match=%v timedOut=%v", m["text"] == tc.want, live.String() == tc.want, m["timedOut"])
			}
		})
	}
}

func TestExecCaptureRetainsEarlierValues(t *testing.T) {
	buf := &limitedBuffer{limit: 1024}
	chunk := bytes.Repeat([]byte{'a'}, 4096)
	var records []string
	var expected string
	for _, n := range []int{1, 6, 16, 3, 50, 127, 1, 1024} {
		part := chunk[:n]
		for i := range part {
			part[i] = byte('a' + len(records))
		}
		complete := expected + string(part)
		expected = complete[:min(len(complete), buf.limit)]
		if wrote, err := buf.Write(part); err != nil || wrote != n {
			t.Fatalf("Write = %d, %v", wrote, err)
		}
		clear(part)
		current, clipped := buf.decoded(false)
		if current != expected || clipped != (len(complete) > buf.limit) {
			t.Fatalf("decoded len=%d, clipped=%v, want len=%d", len(current), clipped, len(expected))
		}
		records = append(records, current)
	}
	for n, rec := range records {
		if !strings.HasPrefix(expected, rec) {
			t.Fatalf("read %d mutated after later writes", n)
		}
	}
}

func TestWorkspaceDrainExecWaitsForActiveExec(t *testing.T) {
	ws := &workspace{}
	if !ws.drainExec(10 * time.Millisecond) {
		t.Fatalf("idle workspace drainExec returned false")
	}

	end := ws.beginExec()
	if ws.drainExec(15 * time.Millisecond) {
		t.Fatalf("drainExec returned true while exec still active")
	}

	drained := make(chan bool, 1)
	go func() {
		drained <- ws.drainExec(2 * time.Second)
	}()
	time.Sleep(15 * time.Millisecond)
	end()
	if ok := <-drained; !ok {
		t.Fatalf("drainExec did not observe exec completion")
	}
	// Calling end() twice must be a safe no-op.
	end()
	if !ws.drainExec(10 * time.Millisecond) {
		t.Fatalf("workspace drainExec after completion returned false")
	}
}

func BenchmarkExecCapture(b *testing.B) {
	for _, tc := range []struct {
		name   string
		blocks int
	}{{"Short", 1}, {"Large", 128}} {
		b.Run(tc.name, func(b *testing.B) {
			data := bytes.Repeat([]byte("消息 ok\n"), 3276)
			for _, streaming := range []bool{false, true} {
				name := "Quiet"
				if streaming {
					name = "Live"
				}
				b.Run(name, func(b *testing.B) {
					limit := len(data) * tc.blocks
					scrub := secrets.NewSecretScrubber("sample-redaction-value")
					b.ReportAllocs()
					for b.Loop() {
						buf := &limitedBuffer{limit: limit}
						live := 0
						var stream *redactingStreamWriter
						if streaming {
							stream = newRedactingStreamWriter("stdout", limit, scrub, func(_ string, s string) { live += len(s) })
						}
						for range tc.blocks {
							_, _ = buf.Write(data)
							if stream != nil {
								_, _ = stream.Write(data)
							}
						}
						res, trunc := finalizeExecStream(buf, limit, scrub, false)
						if stream != nil {
							stream.Flush(trunc)
						}
						if trunc || len(res) != limit || (streaming && live != limit) {
							b.Fatalf("got=%d live=%d truncated=%v", len(res), live, trunc)
						}
					}
				})
			}
		})
	}
}

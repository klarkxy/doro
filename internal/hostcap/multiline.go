package hostcap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"

	"github.com/klarkxy/doro/internal/secrets"
)

// Keep the raw scan limit independent of replacement lengths. Signal the
// limit only after observing one more byte, so an exact fit is still EOF.
var errLineScanLimit = errors.New("line scan limit reached")

type lineScanReader struct{ io.LimitedReader }

func (r *lineScanReader) Read(p []byte) (int, error) {
	n, err := r.LimitedReader.Read(p)
	if r.N == 0 && n > 0 {
		return n - 1, errLineScanLimit
	}
	return n, err
}

// multilineReader masks before splitting into physical lines. It checks
// for newly registered values after each source read.
type multilineReader struct {
	ctx         context.Context
	src         io.Reader
	secrets     *secrets.SecretScrubber
	live        *liveSecretScrubber
	stream      secrets.Stream
	grep        bool // allow ordinary single-line matches against original text
	pending     []byte
	ready       bytes.Buffer
	terminal    error
	provisional int // final mask length, in output bytes, at a scan cutoff
}

func (r *multilineReader) currentSecrets() *secrets.SecretScrubber {
	if r.live != nil {
		return r.live.current()
	}
	return r.secrets
}

// Reuse only storage, never unread bytes or terminal errors from a previous
// file. A files-only search can stop in the middle of the first buffer.
func (r *multilineReader) resetForGrep(ctx context.Context, src io.Reader, scrubber *secrets.SecretScrubber, live *liveSecretScrubber) {
	r.ctx, r.src, r.secrets, r.live = ctx, src, scrubber, live
	r.stream = secrets.Stream{}
	r.grep = true
	r.pending = r.pending[:0]
	r.ready.Reset()
	r.terminal = nil
	r.provisional = 0
}

// inProvisionalTail reports whether the byte just consumed is part of
// the precautionary mask. Count backwards from the end, including both
// buffers, so skipped lines and partial reads need no running offsets.
func (r *multilineReader) inProvisionalTail(buffered int) bool {
	return r != nil && r.provisional > r.ready.Len()+buffered
}

func (r *multilineReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.ready.Len() == 0 {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		if r.terminal != nil {
			return 0, r.terminal
		}
		want := min(64<<10, max(len(p), 4096))
		var n int
		var err error
		if len(r.pending) == 0 && !r.needsMask() {
			n, err = r.src.Read(p)
			if !r.needsMask() {
				return n, err
			}
			r.pending = append(r.pending, p[:n]...)
		} else {
			r.pending = slices.Grow(r.pending, want)
			n, err = r.src.Read(r.pending[len(r.pending) : len(r.pending)+want])
			r.pending = r.pending[:len(r.pending)+n]
		}
		if err != nil {
			r.terminal = err
			if errors.Is(err, io.EOF) || err == errLineScanLimit {
				tail := string(r.pending)
				if err == errLineScanLimit {
					tail = secrets.TruncateUTF8Bytes(tail, len(tail))
				}
				masked, provisional := r.stream.FinishWithTail(tail, r.currentSecrets(), true, err == errLineScanLimit)
				r.provisional = provisional
				r.ready.WriteString(masked)
			}
			r.pending = r.pending[:0]
			continue
		}
		if n == 0 {
			return 0, nil
		}
		used := r.stream.WriteWindow(&r.ready, r.pending, r.currentSecrets(), true)
		r.pending = r.pending[:copy(r.pending, r.pending[used:])]
	}
	return r.ready.Read(p)
}

func (r *multilineReader) needsMask() bool {
	scrubber := r.currentSecrets()
	if r.grep {
		return scrubber.HasMultilineSecret()
	}
	return scrubber.MaxSecretLen() != 0
}

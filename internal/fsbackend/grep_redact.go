package fsbackend

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"

	"github.com/klarkxy/doro/internal/secrets"
)

// grepRedactingReader masks registered secrets (including multi-line secrets
// spanning chunk boundaries) BEFORE line splitting and pattern matching so
// multi-line secret fragments are never leaked in content/context output or
// matched in files/count modes (#442 aff337db0d90).
type grepRedactingReader struct {
	ctx      context.Context
	src      io.Reader
	scrubber *secrets.SecretScrubber
	stream   secrets.Stream
	pending  []byte
	ready    bytes.Buffer
	terminal error
}

func newGrepRedactingReader(ctx context.Context, src io.Reader, scrubber *secrets.SecretScrubber) io.Reader {
	if scrubber == nil {
		return src
	}
	return &grepRedactingReader{
		ctx:      ctx,
		src:      src,
		scrubber: scrubber,
	}
}

func (r *grepRedactingReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.ready.Len() == 0 {
		if r.ctx != nil {
			if err := r.ctx.Err(); err != nil {
				return 0, err
			}
		}
		if r.terminal != nil {
			return 0, r.terminal
		}
		want := min(64<<10, max(len(p), 4096))
		r.pending = slices.Grow(r.pending, want)
		n, err := r.src.Read(r.pending[len(r.pending) : len(r.pending)+want])
		r.pending = r.pending[:len(r.pending)+n]
		if err != nil {
			r.terminal = err
			if errors.Is(err, io.EOF) {
				masked, _ := r.stream.FinishWithTail(string(r.pending), r.scrubber, true, false)
				r.ready.WriteString(masked)
			}
			r.pending = r.pending[:0]
			continue
		}
		if n == 0 {
			return 0, nil
		}
		used := r.stream.WriteWindow(&r.ready, r.pending, r.scrubber, true)
		r.pending = r.pending[:copy(r.pending, r.pending[used:])]
	}
	return r.ready.Read(p)
}

package hostcap

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func (w *workspace) fsRead(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.read(path, opts?) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.read path must be a non-empty string", mode.ErrInvalidArgument)
	}

	var startLine, endLine int
	maxBytes := defaultReadMaxBytes
	numbered := false

	if len(args) >= 2 && args[1] != nil {
		opts, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.read opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["startLine"]; exists && v != nil {
			n, err := toPositiveInt(v, "startLine")
			if err != nil {
				return nil, err
			}
			startLine = n
		}
		if v, exists := opts["endLine"]; exists && v != nil {
			n, err := toPositiveInt(v, "endLine")
			if err != nil {
				return nil, err
			}
			endLine = n
		}
		if startLine > 0 && endLine > 0 && endLine < startLine {
			return nil, fmt.Errorf("%w: endLine (%d) must be >= startLine (%d)", mode.ErrInvalidArgument, endLine, startLine)
		}
		if v, exists := opts["maxBytes"]; exists && v != nil {
			n, err := toPositiveInt64(v, "maxBytes")
			if err != nil {
				return nil, err
			}
			maxBytes = int(min(n, hardReadMaxBytes))
		}
		if v, exists := opts["numbered"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: numbered must be a boolean", mode.ErrInvalidArgument)
			}
			numbered = b
		}
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathFrom(w.readCWD(ctx), rawPath, false)
	if err != nil {
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, rawPath); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		}
		return nil, err
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, displayPath)
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, absPath, displayPath, hops); err != nil {
		rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		return nil, err
	}
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: w.isOutOfWorkspace(absPath),
		Target:         displayPath,
		Detail:         "fs.read",
	}, rh); err != nil {
		return nil, err
	}
	rh.MarkStarted(nil)

	info, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("file not found: %q", displayPath)
		} else {
			err = fmt.Errorf("cannot read %q", displayPath)
		}
		rh.MarkFailed("io_error", err.Error(), nil)
		return nil, err
	}
	if info.IsDir() {
		err := fmt.Errorf("cannot read directory %q as a file", displayPath)
		rh.MarkFailed("invalid_target", err.Error(), nil)
		return nil, err
	}

	f, err := os.Open(absPath)
	if err != nil {
		err = fmt.Errorf("open %q failed", displayPath)
		rh.MarkFailed("io_error", err.Error(), nil)
		return nil, err
	}
	defer f.Close()

	// Compute the full on-disk version token before redacting/slicing so
	// expectedVersion matches fs.write/fs.edit even on line-range reads or
	// files containing redacted secrets.
	version := computeFileVersionAndRewind(f, info.Size())
	if version != "" {
		if tracker := w.activeTracker(ctx); tracker != nil {
			tracker.RecordRead(absPath, displayPath, version)
		}
		if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
			wg.RecordRead(owner, absPath, version)
		}
	}

	liveSecrets := w.liveSecrets(ctx)
	if startLine > 0 || endLine > 0 || numbered {
		if startLine == 0 {
			startLine = 1
		}
		content, coverage, err := readRangeCoverageLive(ctx, f, startLine, endLine, maxBytes, numbered, liveSecrets, info.Size())
		if err != nil {
			rh.MarkFailed(receiptErrorCategory(err, "io_error"), err.Error(), nil)
			return nil, fmt.Errorf("read %q: %w", displayPath, err)
		}
		rh.MarkCompleted(nil, nil)
		return readResultWithVersion(displayPath, content, version, coverage), nil
	}

	// Read iteratively with lookahead so multiple redacted secrets shortening the
	// buffer can never pull an incomplete second secret prefix across maxBytes.
	content, coverage, err := readBoundedCoverageLive(ctx, f, maxBytes, liveSecrets, info.Size())
	if err != nil {
		rh.MarkFailed(receiptErrorCategory(err, "io_error"), err.Error(), nil)
		return nil, fmt.Errorf("read %q failed", displayPath)
	}

	rh.MarkCompleted(nil, nil)
	return readResultWithVersion(displayPath, content, version, coverage), nil
}

func computeFileVersionAndRewind(f *os.File, size int64) string {
	if f == nil || size < 0 || size > editMaxFileBytes {
		return ""
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, editMaxFileBytes+1))
	_, seekErr := f.Seek(0, io.SeekStart)
	if err != nil || seekErr != nil || n > editMaxFileBytes {
		return ""
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("v1:%s:%d", hex.EncodeToString(sum[:8]), n)
}

// Preserve the conservative JS flag while distinguishing confirmed loss
// from a raw scan limit that left the requested range unverified.
type readCoverage uint8

const (
	readComplete readCoverage = iota
	readClipped
	readUnverified
	scanUnverified
	scanClipped
)

// The scan reader saw at least one additional raw byte. If masking can
// change its representation, avoid claiming additional output is certain.
func lineLimitCoverage(secrets *secrets.SecretScrubber) readCoverage {
	if secrets.MaxSecretLen() > 0 {
		return scanUnverified
	}
	return scanClipped
}

// A line range is the requested input. Ending at endLine isn't a
// truncation. The byte or scan limit can cut through a line, so the
// returned byte count is not a safe offset into the original file.
func readResult(path, content string, coverage readCoverage) any {
	return readResultWithVersion(path, content, "", coverage)
}

func readResultWithVersion(path, content, version string, coverage readCoverage) any {
	truncated := coverage != readComplete
	res := map[string]any{"path": path, "content": content, "bytes": int64(len(content)), "truncated": truncated}
	if version != "" {
		res["version"] = version
	}
	if !truncated {
		return res
	}
	hint := "Retry with smaller startLine/endLine ranges or a larger maxBytes. Check truncated before using .content."
	if coverage == scanUnverified || coverage == scanClipped {
		hint = fmt.Sprintf("Line scanning stopped at %d bytes from the start. Changing startLine or maxBytes cannot extend this limit. Use a smaller input file.", maxLineScanFileBytes)
	}
	return mode.HostResult{Value: res, SourceWarning: &mode.SourceWarning{
		Source: "fs.read", Reason: "readLimit", Truncated: coverage == readClipped || coverage == scanClipped,
		Hint: hint,
	}}
}

func boundedReadLimit(maxBytes, lookahead int) int64 {
	if lookahead == 0 {
		return int64(maxBytes) + 1
	}
	// Masking can shorten the output. Permit extra input, still bounded
	// independently of the compression ratio of the file.
	limit := min(int64(hardReadMaxBytes)+1, int64(maxBytes)*4+4096)
	return max(limit, int64(maxBytes)+1) + int64(lookahead)
}

// sizeHint is a preallocation hint from stat, never an input bound. The
// file may have changed since stat or may report a size of zero despite data.
func readBoundedCoverage(ctx context.Context, r io.Reader, maxBytes int, scrubber *secrets.SecretScrubber, sizeHint int64) (string, readCoverage, error) {
	return readBoundedCoverageLive(ctx, r, maxBytes, newLiveSecretScrubber(scrubber), sizeHint)
}

func readBoundedCoverageLive(ctx context.Context, r io.Reader, maxBytes int, live *liveSecretScrubber, sizeHint int64) (string, readCoverage, error) {
	if err := ctx.Err(); err != nil {
		return "", readComplete, err
	}
	scrubber := live.current()
	lookahead := scrubber.MaxSecretLen()
	rawCap := boundedReadLimit(maxBytes, lookahead)
	var stream secrets.Stream
	chunkSize := min(int64(max(64*1024, lookahead*2)), rawCap)
	var out strings.Builder
	if sizeHint > 0 {
		// Allow at most one chunk of overshoot on the redaction path.
		sizeHint = min(sizeHint, rawCap, int64(maxBytes)+chunkSize)
		out.Grow(int(sizeHint))
		chunkSize = min(chunkSize, max(4096, sizeHint))
	}

	chunk := make([]byte, chunkSize)
	var pending []byte
	var totalRawRead int64
	hitEOF := false
	for totalRawRead < rawCap && out.Len() <= maxBytes {
		if err := ctx.Err(); err != nil {
			return "", readComplete, err
		}
		want := min(chunkSize, rawCap-totalRawRead)
		n, err := r.Read(chunk[:want])
		if n > 0 {
			totalRawRead += int64(n)
			// A value can be registered while Read is blocked, including
			// the first value on a previously empty scrubber or a reused WindowState.
			scrubber = live.current()
			if current := scrubber.MaxSecretLen(); current > lookahead {
				lookahead = current
				rawCap = boundedReadLimit(maxBytes, lookahead)
			}
			if lookahead == 0 {
				out.Write(chunk[:n])
			} else {
				pending = append(pending, chunk[:n]...)
				consumed := stream.WriteWindow(&out, pending, scrubber, false)
				pending = pending[:copy(pending, pending[consumed:])]
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return "", readComplete, err
			}
			hitEOF = true
			break
		}
	}

	if out.Len() <= maxBytes && len(pending) > 0 {
		tail := stream.Finish(string(pending), live.current(), false, !hitEOF && totalRawRead >= rawCap)
		out.WriteString(tail)
	}
	if out.Len() > maxBytes {
		return secrets.TruncateUTF8Bytes(out.String(), maxBytes), readClipped, nil
	}
	if !hitEOF {
		return out.String(), readUnverified, nil
	}
	return out.String(), readComplete, nil
}

func readRangeCoverage(ctx context.Context, r io.Reader, startLine, endLine, maxBytes int, numbered bool, scrubber *secrets.SecretScrubber, sizeHint int64) (string, readCoverage, error) {
	return readRangeCoverageLive(ctx, r, startLine, endLine, maxBytes, numbered, newLiveSecretScrubber(scrubber), sizeHint)
}

func readRangeCoverageLive(ctx context.Context, r io.Reader, startLine, endLine, maxBytes int, numbered bool, live *liveSecretScrubber, sizeHint int64) (string, readCoverage, error) {
	var input io.Reader = &lineScanReader{io.LimitedReader{R: r, N: maxLineScanFileBytes + 1}}
	// Detect registrations after each read and always mask before
	// splitting. A newly registered value may span physical lines.
	var masked *multilineReader
	if live != nil && live.current() != nil {
		masked = &multilineReader{ctx: ctx, src: input, live: live}
		input = masked
	}
	br := bufio.NewReaderSize(input, int(min(64*1024, max(4096, sizeHint))))
	var out strings.Builder
	lineNum := 0

	// Skip directly in the reader buffer, including lines larger than the
	// buffer. Avoid allocating discarded lines or retaining an entire long line.
	for lineNum+1 < startLine {
		if err := ctx.Err(); err != nil {
			return "", readComplete, err
		}
		_, err := br.ReadSlice('\n')
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", readComplete, ctxErr
		}
		switch err {
		case nil:
			lineNum++
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			return "", readComplete, nil
		case errLineScanLimit:
			return "", scanUnverified, nil
		default:
			return "", readComplete, err
		}
	}

	// Stream the selected lines too. ReadString would materialize even a
	// multi-megabyte line before honoring a small preview or cancellation.
	var digits [20]byte
	continuing := false
	for {
		if err := ctx.Err(); err != nil {
			return "", readComplete, err
		}
		fragment, err := br.ReadSlice('\n')
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", readComplete, ctxErr
		}
		if err != nil && err != bufio.ErrBufferFull && err != errLineScanLimit && !errors.Is(err, io.EOF) {
			return "", readComplete, err
		}
		atLineStart := !continuing
		if atLineStart && len(fragment) > 0 {
			lineNum++
			if numbered {
				out.Write(strconv.AppendInt(digits[:0], int64(lineNum), 10))
				out.WriteString(": ")
			}
		}
		continuing = err == bufio.ErrBufferFull
		// Keep one extra byte to distinguish an exact fit. Truncate the
		// entire output so a UTF-8 rune may straddle the fragment boundary.
		take := min(len(fragment), max(0, maxBytes+1-out.Len()))
		out.Write(fragment[:take])
		if out.Len() > maxBytes {
			// Check the first byte over budget. When only the first
			// line number overflowed, any mask consumed so far belongs
			// to a skipped line and cannot affect this result.
			coverage := readClipped
			hasContent := take > 0 || lineNum > startLine
			if hasContent && masked.inProvisionalTail(br.Buffered()+len(fragment)-take) {
				coverage = scanUnverified
			}
			return secrets.TruncateUTF8Bytes(out.String(), maxBytes), coverage, nil
		}
		if err == errLineScanLimit {
			if atLineStart && len(fragment) == 0 {
				return out.String(), scanClipped, nil
			}
			return secrets.TruncateUTF8Bytes(out.String(), maxBytes), lineLimitCoverage(live.current()), nil
		}
		if continuing {
			continue
		}
		if err != nil || lineNum == endLine {
			if masked.inProvisionalTail(br.Buffered()) {
				return out.String(), scanUnverified, nil
			}
			return out.String(), readComplete, nil
		}
		if out.Len() == maxBytes {
			// Probe only the next byte after an exactly fitting line.
			_, err = br.Peek(1)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", readComplete, ctxErr
			}
			if err == errLineScanLimit {
				return out.String(), scanClipped, nil
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return "", readComplete, err
			}
			if err == nil {
				// With line numbers the next digit is already over budget.
				// Only an unstable preceding line can change that verdict.
				buffered := br.Buffered()
				if !numbered {
					buffered--
				}
				if masked.inProvisionalTail(buffered) {
					return out.String(), scanUnverified, nil
				}
				return out.String(), readClipped, nil
			}
			return out.String(), readComplete, nil
		}
	}
}

func computeFileVersionByPath(absPath string) (string, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", err
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("v1:%s:%d", hex.EncodeToString(sum[:8]), n), nil
}

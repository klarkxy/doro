package llm

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

const maxSSEEventBytes = 16 << 20 // 16 MiB safety cap per single SSE event

var errSSEEventTooLarge = errors.New("SSE event exceeds maximum size")

// sseEvent represents one Server-Sent Event frame.
type sseEvent struct {
	Event string
	Data  string
	ID    string
}

// sseReader parses a text/event-stream body without bufio.Scanner's 64KB line limit.
type sseReader struct {
	br *bufio.Reader
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{
		br: bufio.NewReaderSize(r, 32*1024),
	}
}

// Next reads and returns the next complete SSE frame.
// It returns (ev, io.EOF) when the stream ends cleanly after no buffered event,
// or returns any buffered event first before returning io.EOF on the next call.
func (r *sseReader) Next() (sseEvent, error) {
	var (
		ev        sseEvent
		dataLines []string
		hasFields bool
		totalSize int
	)

	for {
		line, err := r.br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return sseEvent{}, err
		}

		eof := errors.Is(err, io.EOF)
		if eof && line == "" {
			if hasFields {
				ev.Data = strings.Join(dataLines, "\n")
				return ev, nil
			}
			return sseEvent{}, io.EOF
		}

		// Strip trailing CR/LF.
		line = strings.TrimRight(line, "\r\n")

		// Blank line dispatches the accumulated event.
		if line == "" {
			if hasFields {
				ev.Data = strings.Join(dataLines, "\n")
				return ev, nil
			}
			if eof {
				return sseEvent{}, io.EOF
			}
			continue
		}

		// Comment line.
		if strings.HasPrefix(line, ":") {
			if eof {
				if hasFields {
					ev.Data = strings.Join(dataLines, "\n")
					return ev, nil
				}
				return sseEvent{}, io.EOF
			}
			continue
		}

		totalSize += len(line)
		if totalSize > maxSSEEventBytes {
			return sseEvent{}, fmt.Errorf("%w of %d bytes", errSSEEventTooLarge, maxSSEEventBytes)
		}

		field, value, hasColon := strings.Cut(line, ":")
		if hasColon && strings.HasPrefix(value, " ") {
			value = value[1:]
		}

		switch field {
		case "event":
			ev.Event = value
			hasFields = true
		case "data":
			dataLines = append(dataLines, value)
			hasFields = true
		case "id":
			ev.ID = value
			hasFields = true
		case "retry":
			// Ignored; client controls retry policy.
		}

		if eof {
			if hasFields {
				ev.Data = strings.Join(dataLines, "\n")
				return ev, nil
			}
			return sseEvent{}, io.EOF
		}
	}
}

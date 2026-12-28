package console

import (
	"io"
	"strings"
)

// Theme returns a snapshot for formatting the current prompt.
func (r *Renderer) Theme() Theme {
	t, _, _, _, _, _, _ := r.snapshot()
	return t
}

// WriteDelta appends one agent text fragment, preserving indentation across chunks.
func (r *Renderer) WriteDelta(depth int, text string, startLine bool) error {
	theme := r.Theme()
	indent := FloorIndent(depth)
	chunk := text
	if startLine && indent != "" {
		if _, err := io.WriteString(r.out, indent); err != nil {
			return err
		}
	}
	if indent != "" && strings.ContainsRune(chunk, '\n') {
		endsNL := strings.HasSuffix(chunk, "\n")
		trimmed := strings.TrimSuffix(chunk, "\n")
		trimmed = strings.ReplaceAll(trimmed, "\n", "\n"+indent)
		if endsNL {
			chunk = trimmed + "\n"
		} else {
			chunk = trimmed
		}
	}
	var styledBuf strings.Builder
	writeMultilineWrapped(&styledBuf, theme, theme.CommentAgent, chunk)
	_, err := io.WriteString(r.out, styledBuf.String())
	return err
}

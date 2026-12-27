package agent

import (
	"fmt"
	"strings"
)

func (b BackgroundWarnings) HasBackgroundWarnings() bool {
	return len(b.BackgroundSourceWarnings) > 0 || b.BackgroundSourceWarningsDropped > 0
}

// BackgroundNotice is for text renderers. Keep the structured batch separate
// in model feedback and JSON output, and quote host text for the terminal.
func (b BackgroundWarnings) BackgroundNotice() string {
	var out strings.Builder
	for _, w := range b.BackgroundSourceWarnings {
		fmt.Fprintf(&out, "Background result from turn %d for %q ", w.TurnSeq, w.Source)
		if w.Truncated {
			out.WriteString("is incomplete")
		} else {
			out.WriteString("has uncertain coverage")
		}
		if w.Reason != "" {
			fmt.Fprintf(&out, " (%q)", w.Reason)
		}
		out.WriteString(". ")
		if w.NextOffset != 0 {
			fmt.Fprintf(&out, "Next offset %d. ", w.NextOffset)
		}
		if w.Hint != "" {
			fmt.Fprintf(&out, "%q ", w.Hint)
		}
	}
	if b.BackgroundSourceWarningsDropped > 0 {
		fmt.Fprintf(&out, "Additional background warnings omitted (%d).", b.BackgroundSourceWarningsDropped)
	}
	return strings.TrimSpace(out.String())
}

func (e *ToolCallResultEvent) DisplayNotice() string {
	if !e.HasBackgroundWarnings() {
		return e.Notice
	}
	return appendNotice(e.Notice, e.BackgroundNotice())
}

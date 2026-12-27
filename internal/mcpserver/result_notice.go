package mcpserver

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

var missingHistoryRef = regexp.MustCompile(`^ReferenceError: _[1-9][0-9]* is not defined$`)

// Keep the existing MCP envelope. A reference describes the value returned
// by the script, never the completeness of a file, search, or tool response.
func appendTruncationHint(notice string, sub host.SubmitResult) string {
	res := sub.Result
	var hints []string
	if notice != "" {
		hints = append(hints, notice)
	}
	if res.Truncated {
		hints = append(hints, resultHint(sub))
	}
	// This is recovery advice for an error message, not evidence that a
	// particular earlier turn existed or that any source was read.
	if res.Status == mode.StatusRuntimeError && res.Error != nil && missingHistoryRef.MatchString(res.Error.Message) {
		hint := "A numbered result may be absent after a turn without a result, deletion, or a VM change."
		if sub.Ephemeral {
			hint = "One-shot windows have no previous results. Use the original named session."
		} else {
			hint += " Check session_id, vm_generation and session.history(). Use a saved variable or recompute if safe."
		}
		hints = append(hints, hint)
	}
	if res.LogsTruncated {
		hints = append(hints, "Foreground logs were truncated. Filter or aggregate before logging.")
	}
	if res.BackgroundLogsTruncated {
		hints = append(hints, "Background logs were truncated. Reduce background logging.")
	}
	return strings.Join(hints, " ")
}

func resultHint(sub host.SubmitResult) string {
	res := sub.Result
	prefix := "Result preview truncated. "
	c := res.Coverage
	switch c.Kind {
	case "array":
		prefix += fmt.Sprintf("JS array: %d items. Samples [0,%d) and [%d,%d), %d whole items omitted. Entries may be shortened. ", c.Total, c.Head, c.Total-c.Tail, c.Total, c.Total-c.Head-c.Tail)
	case "object":
		prefix += fmt.Sprintf("JS object: %d enumerable keys, %d sampled, %d omitted. Values may be shortened. ", c.Total, c.Head, c.Total-c.Head)
	case "string":
		prefix += fmt.Sprintf("JS string: %d UTF-16 code units. ", c.Total)
		if c.Redacted {
			prefix += "Redacted sample, offsets unavailable. "
		} else {
			prefix += fmt.Sprintf("Samples [0,%d) and [%d,%d). ", c.Head, c.Total-c.Tail, c.Total)
		}
	}
	switch {
	case sub.Ephemeral:
		return prefix + "The one-shot window has closed. Use a named session and return a summary when rerunning."
	case sub.ResetAfterTurn:
		return prefix + "The session was reset after this turn. Old results expired. Recompute in the new VM if safe."
	case sub.State == host.StateClosed || res.SessionClosed:
		return prefix + "The window closed. Old results expired. Start a new named session and recompute if safe."
	case sub.State != host.StateHot:
		return prefix + "The old VM is unavailable. Check session.archive() for restorable named variables or recompute if safe."
	case !res.HasResult || res.ResultRef == "":
		return prefix + "No automatic history binding could be saved. Use a named variable or rerun with an explicit binding if safe."
	}
	hint := fmt.Sprintf("The JS value is available in %s in this VM.", res.ResultRef)
	switch c.Kind {
	case "string":
		hint += fmt.Sprintf(" Use %s.slice(start, end) at character boundaries.", res.ResultRef)
	case "array":
		hint += fmt.Sprintf(" Use Array.prototype.slice.call(%s, start, end). For custom array constructors, read individual indices instead.", res.ResultRef)
	case "object":
		hint += fmt.Sprintf(" Inspect Object.keys(%s).slice(start, end), then select fields.", res.ResultRef)
	}
	if res.ResultRef == "_" {
		hint += " The numbered binding was unavailable. Save _ to a variable before returning another value."
	}
	return prefix + hint
}

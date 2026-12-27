package mcpserver

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// The VM can append a recovery hint to the same ReferenceError. Preserve the
// MCP notice as well, since only the caller knows if the window was one-shot.
var missingHistoryRef = regexp.MustCompile(`^ReferenceError: _([1-9][0-9]*) is not defined( \(hint: [^\r\n]+\))?$`)

func isMissingHistoryRef(message string) bool {
	match := missingHistoryRef.FindStringSubmatch(message)
	if match == nil {
		return false
	}
	n, err := strconv.ParseInt(match[1], 10, 64)
	return err == nil && n <= mode.MaxSafeInteger
}

// Keep the existing MCP envelope. A reference describes the value returned
// by the script, never the completeness of a file, search, or tool response.
func applyResultHints(out *RunCodeOutput, sub host.SubmitResult) {
	res := sub.Result
	out.Notice = res.AppendSourceNotice(out.Notice)
	var hints []string
	if out.Notice != "" {
		hints = append(hints, out.Notice)
	}
	if res.Truncated {
		hints = append(hints, resultHint(sub))
	}
	// This is recovery advice for an error message, not evidence that a
	// particular earlier turn existed or that any source was read.
	if res.Status == mode.StatusRuntimeError && out.Error != nil && isMissingHistoryRef(out.Error.Message) {
		expired := expiredResultHint(sub)
		switch {
		case sub.Ephemeral:
			hints = append(hints, "One-shot windows have no previous results. Use the original named session.")
		case expired != "":
			// A script may throw the exact text of a previous VM hint.
			// Correct only engine-added advice on this copy of the receipt.
			if out.Error.HintAdded {
				updated := *out.Error
				updated.Message, _, _ = strings.Cut(updated.Message, " (hint: ")
				updated.HintAdded = false
				out.Error = &updated
			}
			hints = append(hints, expired)
		default:
			hints = append(hints, "A numbered result may be absent after a turn without a result, deletion, or a VM change. "+
				"Check session_id, vm_generation and session.history(). Use a saved variable or recompute if safe.")
		}
	}
	if res.LogsTruncated {
		hints = append(hints, "Foreground logs were truncated. Filter or aggregate before logging.")
	}
	if res.BackgroundLogsTruncated {
		hints = append(hints, "Background logs were truncated. Reduce background logging.")
	}
	out.Notice = strings.Join(hints, " ")
}

func expiredResultHint(sub host.SubmitResult) string {
	switch {
	case sub.ResetAfterTurn:
		return "The session was reset after this turn. Old results expired. Recompute in the new VM if safe."
	case sub.State == host.StateClosed || sub.Result.SessionClosed:
		return "The window closed. Old results expired. Start a new named session and recompute if safe."
	case sub.State != host.StateHot:
		return "The old VM is unavailable. Check session.archive() for restorable named variables or recompute if safe."
	}
	return ""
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
	if sub.Ephemeral {
		return prefix + "The one-shot window has closed. Use a named session and return a summary when rerunning."
	}
	if hint := expiredResultHint(sub); hint != "" {
		return prefix + hint
	}
	if !res.HasResult || res.ResultRef == "" {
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
	if len(res.SourceWarnings) > 0 {
		hint += " Slicing cannot recover omitted source data."
	}
	return prefix + hint
}

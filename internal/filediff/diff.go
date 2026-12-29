package filediff

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/klarkxy/doro/internal/secrets"
)

const (
	// DefaultMaxDiffLines bounds rendered unified diff lines.
	DefaultMaxDiffLines = 200
	// DefaultMaxDiffBytes bounds rendered unified diff UTF-8 bytes (16 KiB).
	DefaultMaxDiffBytes = 16 * 1024
	// DefaultContextLines sets surrounding unchanged context lines per unified hunk.
	DefaultContextLines = 3
	// maxMyersDiffLines caps full O(ND) Myers search on the differing middle span
	// to bound CPU and memory on massive generated files.
	maxMyersDiffLines = 6000
)

// DiffOptions configures bounded unified diff generation.
type DiffOptions struct {
	MaxLines     int
	MaxBytes     int
	ContextLines int
	Redactor     *secrets.SecretScrubber
}

// UnifiedDiffResult holds computed line statistics and bounded unified patch text.
type UnifiedDiffResult struct {
	Additions int
	Deletions int
	Binary    bool
	Truncated bool
	Unified   string
}

type diffOpKind uint8

const (
	opEqual diffOpKind = iota
	opDelete
	opInsert
)

type diffOp struct {
	kind    diffOpKind
	oldLine int // 1-based line number in old (valid for opEqual, opDelete)
	newLine int // 1-based line number in new (valid for opEqual, opInsert)
	text    string
}

// ComputeUnifiedDiff generates a bounded, secret-redacted unified diff between
// oldRaw and newRaw for displayPath.
func ComputeUnifiedDiff(displayPath string, oldRaw, newRaw []byte, opts DiffOptions) UnifiedDiffResult {
	maxLines := opts.MaxLines
	if maxLines <= 0 {
		maxLines = DefaultMaxDiffLines
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDiffBytes
	}
	ctxLines := opts.ContextLines
	if ctxLines <= 0 {
		ctxLines = DefaultContextLines
	}

	safePath := displayPath
	if opts.Redactor != nil {
		safePath = opts.Redactor.RedactOverlapping(safePath)
	}

	if bytes.Equal(oldRaw, newRaw) {
		return UnifiedDiffResult{}
	}

	if IsBinary(oldRaw) || IsBinary(newRaw) {
		return UnifiedDiffResult{
			Binary:  true,
			Unified: fmt.Sprintf("Binary files a/%s and b/%s differ", safePath, safePath),
		}
	}

	oldNorm, _ := NormalizeToLF(oldRaw)
	newNorm, _ := NormalizeToLF(newRaw)
	oldLines := splitDiffLines(oldNorm)
	newLines := splitDiffLines(newNorm)

	ops := myersDiffLines(oldLines, newLines)

	var adds, dels int
	for _, op := range ops {
		switch op.kind {
		case opInsert:
			adds++
		case opDelete:
			dels++
		}
	}
	if adds == 0 && dels == 0 {
		return UnifiedDiffResult{}
	}

	hunks := groupHunks(ops, ctxLines)
	if len(hunks) == 0 {
		return UnifiedDiffResult{Additions: adds, Deletions: dels}
	}

	// Redact full normalized documents BEFORE splitting into hunk lines so
	// multiline secrets (spanning \n or \r\n) are masked across every affected
	// line while keeping real addition/deletion statistics intact.
	displayOldLines := oldLines
	displayNewLines := newLines
	if opts.Redactor != nil {
		redactedOld := splitDiffLines(opts.Redactor.RedactLinesPreservingNewlines(oldNorm))
		if len(redactedOld) == len(oldLines) {
			displayOldLines = redactedOld
		}
		redactedNew := splitDiffLines(opts.Redactor.RedactLinesPreservingNewlines(newNorm))
		if len(redactedNew) == len(newLines) {
			displayNewLines = redactedNew
		}
	}

	var rendered []string
	oldHeader := "a/" + safePath
	newHeader := "b/" + safePath
	if len(oldRaw) == 0 {
		oldHeader = "/dev/null"
	}
	if len(newRaw) == 0 {
		newHeader = "/dev/null"
	}
	rendered = append(rendered, "--- "+oldHeader, "+++ "+newHeader)

	for _, h := range hunks {
		rendered = append(rendered, fmt.Sprintf("@@ -%d,%d +%d,%d @@", h.oldStart, h.oldCount, h.newStart, h.newCount))
		for _, op := range h.ops {
			line := op.text
			switch op.kind {
			case opEqual, opDelete:
				if op.oldLine >= 1 && op.oldLine <= len(displayOldLines) {
					line = displayOldLines[op.oldLine-1]
				}
			case opInsert:
				if op.newLine >= 1 && op.newLine <= len(displayNewLines) {
					line = displayNewLines[op.newLine-1]
				}
			}
			if opts.Redactor != nil {
				line = opts.Redactor.RedactOverlapping(line)
			}
			switch op.kind {
			case opEqual:
				rendered = append(rendered, " "+line)
			case opDelete:
				rendered = append(rendered, "-"+line)
			case opInsert:
				rendered = append(rendered, "+"+line)
			}
		}
	}

	truncated := false
	if len(rendered) > maxLines {
		rendered = rendered[:maxLines]
		truncated = true
	}

	var sb strings.Builder
	for i, line := range rendered {
		piece := line
		if i > 0 {
			piece = "\n" + line
		}
		if sb.Len()+len(piece) > maxBytes {
			truncated = true
			if sb.Len() == 0 {
				sb.WriteString(secrets.TruncateUTF8Bytes(piece, maxBytes))
			}
			break
		}
		sb.WriteString(piece)
	}

	unified := sb.String()
	if opts.Redactor != nil {
		// Second overlapping pass ensures cross-prefix boundary safety after assembly.
		unified = opts.Redactor.RedactOverlapping(unified)
	}
	if truncated {
		const suffix = "\n... [diff truncated]"
		if len(unified)+len(suffix) <= maxBytes {
			unified += suffix
		} else if maxBytes > len(suffix) {
			unified = secrets.TruncateUTF8Bytes(unified, maxBytes-len(suffix)) + suffix
		}
	}

	return UnifiedDiffResult{
		Additions: adds,
		Deletions: dels,
		Truncated: truncated,
		Unified:   unified,
	}
}

func splitDiffLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	// Avoid generating a phantom empty line for a normal trailing newline.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

type diffHunk struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
	ops      []diffOp
}

func groupHunks(ops []diffOp, ctxLines int) []diffHunk {
	type span struct{ start, end int }
	var spans []span
	for i, op := range ops {
		if op.kind == opEqual {
			continue
		}
		s := max(0, i-ctxLines)
		e := min(len(ops), i+ctxLines+1)
		if len(spans) > 0 && s <= spans[len(spans)-1].end {
			spans[len(spans)-1].end = max(spans[len(spans)-1].end, e)
		} else {
			spans = append(spans, span{start: s, end: e})
		}
	}

	hunks := make([]diffHunk, 0, len(spans))
	for _, sp := range spans {
		slice := ops[sp.start:sp.end]
		var oldStart, newStart, oldCount, newCount int
		for _, op := range slice {
			switch op.kind {
			case opEqual:
				if oldStart == 0 {
					oldStart = op.oldLine
				}
				if newStart == 0 {
					newStart = op.newLine
				}
				oldCount++
				newCount++
			case opDelete:
				if oldStart == 0 {
					oldStart = op.oldLine
				}
				oldCount++
			case opInsert:
				if newStart == 0 {
					newStart = op.newLine
				}
				newCount++
			}
		}
		if oldCount > 0 && newStart == 0 {
			newStart = inferStartLine(ops, sp.start, false)
		}
		if newCount > 0 && oldStart == 0 {
			oldStart = inferStartLine(ops, sp.start, true)
		}
		hunks = append(hunks, diffHunk{
			oldStart: oldStart,
			oldCount: oldCount,
			newStart: newStart,
			newCount: newCount,
			ops:      slice,
		})
	}
	return hunks
}

func inferStartLine(ops []diffOp, idx int, oldSide bool) int {
	for i := idx - 1; i >= 0; i-- {
		if oldSide && ops[i].oldLine > 0 {
			return ops[i].oldLine
		}
		if !oldSide && ops[i].newLine > 0 {
			return ops[i].newLine
		}
	}
	return 0
}

func myersDiffLines(a, b []string) []diffOp {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil
	}

	// Trim matching prefix and suffix so local edits on large files stay O(1).
	prefix := 0
	for prefix < n && prefix < m && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix && a[n-1-suffix] == b[m-1-suffix] {
		suffix++
	}

	midA := a[prefix : n-suffix]
	midB := b[prefix : m-suffix]

	out := make([]diffOp, 0, n+m)
	for i := 0; i < prefix; i++ {
		out = append(out, diffOp{kind: opEqual, oldLine: i + 1, newLine: i + 1, text: a[i]})
	}

	midOps := computeMidMyers(midA, midB, prefix, prefix)
	out = append(out, midOps...)

	for i := 0; i < suffix; i++ {
		oi := n - suffix + i
		ni := m - suffix + i
		out = append(out, diffOp{kind: opEqual, oldLine: oi + 1, newLine: ni + 1, text: a[oi]})
	}
	return out
}

func computeMidMyers(a, b []string, oldOffset, newOffset int) []diffOp {
	n, m := len(a), len(b)
	if n == 0 {
		ops := make([]diffOp, m)
		for i, line := range b {
			ops[i] = diffOp{kind: opInsert, newLine: newOffset + i + 1, text: line}
		}
		return ops
	}
	if m == 0 {
		ops := make([]diffOp, n)
		for i, line := range a {
			ops[i] = diffOp{kind: opDelete, oldLine: oldOffset + i + 1, text: line}
		}
		return ops
	}

	// Guard against quadratic memory/CPU on huge differing regions.
	if n+m > maxMyersDiffLines {
		ops := make([]diffOp, 0, n+m)
		for i, line := range a {
			ops = append(ops, diffOp{kind: opDelete, oldLine: oldOffset + i + 1, text: line})
		}
		for i, line := range b {
			ops = append(ops, diffOp{kind: opInsert, newLine: newOffset + i + 1, text: line})
		}
		return ops
	}

	maxD := n + m
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, min(maxD+1, 128))

	for d := 0; d <= maxD; d++ {
		reached := false
		for k := -d; k <= d; k += 2 {
			var x int
			if d == 0 {
				x = 0
			} else if k == -d || (k != d && v[k-1+maxD] < v[k+1+maxD]) {
				x = v[k+1+maxD]
			} else {
				x = v[k-1+maxD] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[k+maxD] = x
			if x >= n && y >= m {
				reached = true
				break
			}
		}
		snap := make([]int, len(v))
		copy(snap, v)
		trace = append(trace, snap)
		if reached {
			break
		}
	}

	// Backtrack shortest edit script from (n, m) to (0, 0).
	rev := make([]diffOp, 0, n+m)
	x, y := n, m
	for d := len(trace) - 1; d > 0; d-- {
		prev := trace[d-1]
		k := x - y
		var prevK int
		if k == -d || (k != d && prev[k-1+maxD] < prev[k+1+maxD]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prev[prevK+maxD]
		prevY := prevX - prevK

		for x > prevX && y > prevY {
			rev = append(rev, diffOp{
				kind:    opEqual,
				oldLine: oldOffset + x,
				newLine: newOffset + y,
				text:    a[x-1],
			})
			x--
			y--
		}
		if x == prevX {
			rev = append(rev, diffOp{
				kind:    opInsert,
				newLine: newOffset + y,
				text:    b[y-1],
			})
			y--
		} else {
			rev = append(rev, diffOp{
				kind:    opDelete,
				oldLine: oldOffset + x,
				text:    a[x-1],
			})
			x--
		}
	}
	for x > 0 && y > 0 {
		rev = append(rev, diffOp{
			kind:    opEqual,
			oldLine: oldOffset + x,
			newLine: newOffset + y,
			text:    a[x-1],
		})
		x--
		y--
	}

	// Reverse in place.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

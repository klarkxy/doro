package preset

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/klarkxy/doro/mode"
)

// Offsets count eligible entries in a fresh traversal. No directory handles,
// paths or authority are retained across calls. A changing tree is not a snapshot.
type entryPage struct {
	offset, limit   int
	skipped, probes int
	items           []any
	more            bool
	unknown         string
}

func newEntryPage(opts map[string]any) (*entryPage, error) {
	p := &entryPage{limit: defaultListMaxEntries, items: make([]any, 0)}
	if v := opts["maxEntries"]; v != nil {
		n, err := toPositiveInt(v, "maxEntries")
		if err != nil {
			return nil, err
		}
		p.limit = min(n, hardListMaxEntries)
	}
	if v := opts["offset"]; v != nil {
		n, err := toNonNegativeInt(v, "offset")
		if err != nil {
			return nil, err
		}
		p.offset = n
	}
	return p, nil
}

// Don't turn a full page into an unbounded walk through filtered entries
// just to prove EOF. Count candidates here, before applying the filters.
func (p *entryPage) canProbe() bool {
	if len(p.items) < p.limit {
		return true
	}
	if p.probes >= hardListMaxEntries {
		if p.unknown == "" {
			p.unknown = "lookaheadLimit"
		}
		return false
	}
	p.probes++
	return true
}

// take is called only after filters and deduplication. A full page by
// itself is not evidence of truncation. Probe one more eligible entry.
func (p *entryPage) take() bool {
	if p.skipped < p.offset {
		p.skipped++
		return false
	}
	if len(p.items) >= p.limit {
		p.more = true
		return false
	}
	return true
}

func (p *entryPage) result(source string) mode.HostResult {
	props := map[string]any{
		"offset": p.offset, "maxEntries": p.limit, "nextOffset": nil,
		"complete": !p.more && p.unknown == "", "truncated": p.more,
	}
	res := mode.HostResult{Value: p.items, ArrayProperties: props}
	if !p.more && p.unknown == "" {
		return res
	}
	w := &mode.SourceWarning{Source: source, Reason: p.unknown, Truncated: p.more}
	switch p.unknown {
	case "":
		w.Reason = "maxEntries"
		w.NextOffset = p.offset + len(p.items)
		props["nextOffset"] = w.NextOffset
		w.Hint = fmt.Sprintf("Continue with the same options and offset: %d until nextOffset is null.", w.NextOffset)
	case "lookaheadLimit":
		w.Hint = fmt.Sprintf("Narrow the search or increase maxEntries (up to %d) and verify complete.", hardListMaxEntries)
	default:
		w.Hint = "Check access to the tree and retry the affected directories."
	}
	if !p.more {
		// null distinguishes an inconclusive scan from both a verified end
		// and a confirmed omitted result.
		props["truncated"] = nil
	}
	props["truncatedReason"] = w.Reason
	res.SourceWarning = w
	return res
}

// Keep confinement, sensitive paths and link targets out of counts as well
// as out of the returned data, including while probing for a next page.
func (p *entryPage) allowed(w *workspace, path string, d fs.DirEntry) bool {
	if w.guard.IsSensitiveForTraversal(path) {
		return false
	}
	ok, err := w.guard.checkEntry(path, d)
	if err != nil {
		p.unknown = "ioError"
	}
	if !ok {
		return false
	}
	if d.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		if resolved, err := filepath.EvalSymlinks(path); err == nil && w.guard.IsSensitiveForTraversal(resolved) {
			return false
		}
	}
	return true
}

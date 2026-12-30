package hostcap

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"syscall"

	"github.com/klarkxy/doro/internal/pathguard"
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
	exhausted       string // stops traversal even if a prior read failed
}

func newEntryPage(opts map[string]any) (*entryPage, error) {
	p := &entryPage{limit: defaultListMaxEntries, items: make([]any, 0)}
	if v := opts["maxEntries"]; v != nil {
		n, err := toPositiveInt64(v, "maxEntries")
		if err != nil {
			return nil, err
		}
		p.limit = int(min(n, hardListMaxEntries))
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
		p.exhausted = "lookaheadLimit"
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
	reason := p.exhausted
	if reason == "" {
		reason = p.unknown
	}
	props := map[string]any{
		"offset": p.offset, "maxEntries": p.limit, "nextOffset": nil,
		"complete": !p.more && reason == "", "truncated": p.more,
	}
	res := mode.HostResult{Value: p.items, ArrayProperties: props}
	if !p.more && reason == "" {
		return res
	}
	w := &mode.SourceWarning{Source: source, Reason: reason, Truncated: p.more}
	switch reason {
	case "":
		// A continuation must round-trip through both the native offset
		// parser and JavaScript Number. Only test this after proving more.
		const maxOffset = min(int64(math.MaxInt), mode.MaxSafeInteger)
		if int64(p.offset) > maxOffset-int64(len(p.items)) {
			w.Reason = "offsetLimit"
			w.Hint = "Narrow the search by directory and restart at offset 0. The next offset exceeds the supported range."
			break
		}
		w.Reason = "maxEntries"
		w.NextOffset = p.offset + len(p.items)
		props["nextOffset"] = w.NextOffset
		w.Hint = fmt.Sprintf("If needed, continue with the same options and offset: %d. Follow nextOffset until null and check complete.", w.NextOffset)
	case "maxPatterns":
		w.Hint = fmt.Sprintf("Split the glob into groups of at most %d expanded patterns and deduplicate the results.", maxGlobExpansions)
	case "dedupLimit":
		w.Hint = "Page each brace alternative separately and deduplicate the results."
	case "lookaheadLimit":
		w.Hint = fmt.Sprintf("Narrow the search or increase maxEntries (up to %d) and verify complete.", hardListMaxEntries)
	default:
		w.Hint = "Check access to the tree, restart the original query at offset 0 and follow nextOffset on a stable tree."
	}
	if p.unknown == "ioError" && p.exhausted != "" {
		// Repairing the unreadable subtree may change every later offset.
		w.Reason = "ioError"
		w.Hint = "Check access and restart at offset 0. " + w.Hint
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

// A missing or non-directory component rules out the target. Other probe
// failures leave the completeness of the page unknown.
func missingEntryTarget(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// Keep confinement, sensitive paths and link targets out of counts as well
// as out of the returned data, including while probing for a next page.
func (p *entryPage) allowed(w *workspace, path string, d fs.DirEntry) bool {
	if w.guard.IsSensitiveForTraversal(path) {
		return false
	}
	isLink := d.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0
	ok, err := w.guard.CheckEntry(path, d)
	if err != nil && (!isLink || (!missingEntryTarget(err) && !errors.Is(err, pathguard.ErrPathGuardDenied))) {
		p.unknown = "ioError"
	}
	return ok
}

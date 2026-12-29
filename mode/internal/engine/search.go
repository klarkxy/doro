package engine

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	searchPageSize = 12
	maxQueryBytes  = 512
)

func (r *Runtime) installSearch(vm *moejs.Runtime, help *moejs.Object) {
	rlm := vm.Realm()
	// Pre-build and freeze fixed validation errors before user code runs so a
	// catch block cannot mutate a later validation error.
	validationError := func(message string) *moejs.Object {
		e := newTypeError(rlm, "%s", message)
		e.Freeze(rlm)
		return e
	}
	badCursor := validationError("help.search cursor must be a nextCursor string")
	badQuery := validationError("help.search(query, offset?, cursor?) expects a string; use an empty string to browse")
	invalidQuery := validationError("help.search query contains an unpaired surrogate")
	longQuery := validationError(fmt.Sprintf("help.search query exceeds %d UTF-8 bytes", maxQueryBytes))
	badOffset := validationError("help.search offset must be a number")
	invalidOffset := validationError("help.search offset must be a nonnegative integer up to 2147483647")

	fn := makeHostFunc(rlm, "search", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		arg0 := moejs.Arg(args, 0)
		if !arg0.IsString() {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(badQuery)}
		}
		js := arg0.AsString()
		query, ok := fitJSString(js, maxQueryBytes)
		if !ok {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(longQuery)}
		}
		if hasLoneSurrogate(js, query) {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(invalidQuery)}
		}
		var offset int
		if arg1 := moejs.Arg(args, 1); !arg1.IsUndefined() {
			if !arg1.IsNumber() {
				return moejs.Undefined(), &moejs.Exception{Value: objVal(badOffset)}
			}
			n := arg1.AsNumber()
			if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > math.MaxInt32 || math.Trunc(n) != n {
				return moejs.Undefined(), &moejs.Exception{Value: objVal(invalidOffset)}
			}
			offset = int(n)
		}
		var start catalogCursor
		if arg2 := moejs.Arg(args, 2); !arg2.IsUndefined() {
			if !arg2.IsString() {
				return moejs.Undefined(), &moejs.Exception{Value: objVal(badCursor)}
			}
			raw, ok := fitJSString(arg2.AsString(), 64)
			if !ok {
				return moejs.Undefined(), &moejs.Exception{Value: objVal(badCursor)}
			}
			start, ok = parseCatalogCursor(raw)
			if !ok {
				return moejs.Undefined(), &moejs.Exception{Value: objVal(badCursor)}
			}
		}
		return searchPage(vm, r.modLoader.capabilities(query, start), query, offset), nil
	})
	r.recordHostDoc(fn, hostDoc{
		Name:        "help.search(query, offset?, cursor?)",
		Description: "Find visible operations. Inspect help(match.id). Use nextOffset within a segment and nextCursor to continue.",
		Sync:        true,
		Builtin:     true,
	})
	_ = defineDataProp(rlm, help, "search", objVal(fn), true, true, true)
}

// Every term must match. Prefer names and explicit aliases to incidental
// mentions in prose. Host priority only breaks ties within a rank.
func matchRank(c modules.Capability, raw, q string, terms []string) int {
	qualified := c.Module != "" && c.Source != "module" && c.Source != "package"
	label := c.Name
	if qualified {
		label = c.Module + "." + c.Name
	}
	if c.ID == raw {
		return 8
	}
	if qualified && label == raw {
		return 7
	}
	if raw != "" && c.Name == raw {
		return 6
	}
	if q == "" {
		return 1
	}
	if strings.EqualFold(c.ID, q) || qualified && strings.EqualFold(label, q) {
		return 5
	}
	if strings.EqualFold(c.Name, q) {
		return 4
	}
	for _, k := range c.Keywords {
		if strings.EqualFold(k, q) {
			return 3
		}
	}
	label = strings.ToLower(label)
	if strings.Contains(label, q) {
		return 2
	}
	haystack := label + " " + strings.ToLower(c.ID+" "+strings.Join(c.Keywords, " ")+" "+c.Summary)
	for _, term := range terms {
		if !strings.Contains(haystack, term) {
			return 0
		}
	}
	return 1
}

const searchPreviewBytes = 240

// Oversized providers also retain the public preview and normalized status.
// The raw keyword list is no longer needed once the hit has a rank.
type catalogHit struct {
	i, rank, priority int
	id                string
	preview, status   string
}

func compareHits(a, b catalogHit) int {
	if a.rank != b.rank {
		return cmp.Compare(b.rank, a.rank)
	}
	if a.priority != b.priority {
		return cmp.Compare(b.priority, a.priority)
	}
	return strings.Compare(a.id, b.id)
}

func searchPage(vm *moejs.Runtime, index catalogIndex, query string, offset int) moejs.Value {
	q := strings.ToLower(strings.TrimSpace(query))
	terms := strings.Fields(q)
	var matches []catalogHit
	for i, c := range index.items {
		if index.canceled() {
			break
		}
		rank := index.seen[c.ID]
		if rank == 0 {
			rank = matchRank(c, query, q, terms)
		}
		if rank > 0 {
			matches = append(matches, catalogHit{i: i, rank: rank, priority: c.Priority, id: c.ID})
		}
	}
	if !index.canceled() {
		// Sort only hits. No need to sort the full VM catalog first.
		slices.SortFunc(matches, compareHits)
	}
	if index.scope.catalogCanceled() {
		return moejs.Undefined()
	}
	yielded := index.canceled()
	if yielded {
		// A background callback still expects a page. Do not publish
		// incomplete rankings or advance its cursor past unscanned rows.
		matches = nil
		index.partial = true
		index.next = ""
	}
	rlm := vm.Realm()
	start := min(offset, len(matches))
	stop := min(start+searchPageSize, len(matches))
	rows := make([]moejs.Value, 0, stop-start)
	// Null prototypes also prevent promise resolution from consulting an
	// inherited then getter when a turn returns the page or a row.
	put := func(obj *moejs.Object, key string, val moejs.Value) {
		_ = defineDataProp(rlm, obj, key, val, true, true, true)
	}
	for _, hit := range matches[start:stop] {
		c := index.items[hit.i]
		if index.hints != nil && c.Module == index.deepModule {
			index.hints.remember(c.ID, index.start.at)
		}
		row := rlm.NewObjectWithProto(nil)
		put(row, "id", strVal(c.ID))
		put(row, "name", strVal(c.Name))
		put(row, "source", strVal(c.Source))
		put(row, "module", strVal(c.Module))
		put(row, "status", strVal(c.Status))
		put(row, "summary", strVal(trimToUTF8Bytes(c.Summary, searchPreviewBytes)))
		rows = append(rows, objVal(row))
	}
	out := rlm.NewObjectWithProto(nil)
	// Keep Array methods available when returning just page.matches.
	list := rlm.NewArrayFromSlice(rows)
	_ = defineDataProp(rlm, list, "then", moejs.Undefined(), true, false, true)
	put(out, "matches", objVal(list))
	put(out, "total", moejs.Int(int64(len(matches))))
	put(out, "partial", moejs.Bool(index.partial))
	put(out, "offline", moejs.Bool(index.offline))
	put(out, "incomplete", moejs.Bool(index.incomplete))
	put(out, "truncated", moejs.Bool(stop < len(matches)))
	if index.start.phase != "" {
		put(out, "cursor", strVal(index.start.String()))
	}
	hint := "Use help(match.id) for details."
	if yielded {
		hint = "Search paused for a foreground interrupt. Retry this segment."
	} else if len(matches) == 0 {
		hint = "No matches in this segment."
	}
	if stop < len(matches) {
		put(out, "nextOffset", moejs.Int(int64(stop)))
		hint += " Page within this segment with help.search(query, nextOffset, cursor)."
	}
	if index.next != "" {
		put(out, "nextCursor", strVal(index.next))
		hint += " After the last page, continue with help.search(query, 0, nextCursor). Restart after catalog changes."
	}
	if index.offline {
		hint += " A source is offline. Reconnect before retrying."
	}
	if index.incomplete {
		hint += " A source directory is incomplete. Index limits may omit operations. For MCP, check the module's tools() result directly."
	}
	put(out, "hint", strVal(hint))
	return objVal(out)
}

func (r *Runtime) describeCapability(js *moejsengine.String, id string) (string, bool) {
	if len(id) > 386 || !strings.Contains(id, ":") || hasLoneSurrogate(js, id) {
		return "", false
	}
	scope := r.getScope(r.loop.CurrentExecScope())
	c, ok := r.modLoader.lookupCapability(scope, id)
	if scope.catalogCanceled() {
		return "", true
	}
	if !ok {
		// An unmounted capability may itself have an ID-shaped name.
		if uc, unavailable := r.unavailableCaps[strings.TrimSpace(id)]; unavailable && !r.isUnavailableCapShadowed(uc) {
			return "", false
		}
		// A stale ID is not a module specifier. Avoid a second, unscoped
		// lookup and a full module scan in ordinary string help.
		if source, tail, _ := strings.Cut(id, ":"); source != "" {
			if module, _, hasName := strings.Cut(tail, ":"); hasName && modules.ValidCatalogName(module) {
				return "Capability not found in this window. Search again with help.search(query).", true
			}
		}
		return "", false
	}
	detail := c.Detail
	switch c.Source {
	case "builtin":
		if strings.Contains(c.Name, ".") {
			detail = "Object member: " + c.Name
		} else {
			detail = "Window global: " + c.Name
		}
	case "package":
		detail = "VM startup snapshot. Confirm with require(" + jsStringLiteral(c.Module) + "); use a new VM to rescan packages."
		if c.Detail != "" {
			detail += "\n" + c.Detail
		}
	case "module":
		name := jsStringLiteral(c.Module)
		detail = "Load with require(" + name + "). Inspect members without loading with help(" + name + ")."
	}
	line := fmt.Sprintf("%s (%s) [%s] · %s", c.Name, c.Source, c.Status, c.Module)
	if c.Summary != "" {
		line += "\n" + c.Summary
	}
	return joinHelp(line, detail), true
}

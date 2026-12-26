package engine

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	searchPageSize = 12
	maxQueryBytes  = 512
)

func (r *Runtime) installSearch(vm *goja.Runtime, help *goja.Object) {
	// Goja captures native callers' names when creating a TypeError, even
	// through call/apply. Build the fixed errors before user code runs and
	// freeze them so a catch block cannot change a later validation error.
	freeze, _ := goja.AssertFunction(vm.Get("Object").ToObject(vm).Get("freeze"))
	validationError := func(message string) *goja.Object {
		e := vm.NewTypeError(message)
		if _, err := freeze(goja.Undefined(), e); err != nil {
			panic(err)
		}
		return e
	}
	badQuery := validationError("help.search(query, offset?) expects a string; use an empty string to browse")
	longQuery := validationError(fmt.Sprintf("help.search query exceeds %d UTF-8 bytes", maxQueryBytes))
	badOffset := validationError("help.search offset must be a number")
	invalidOffset := validationError("help.search offset must be a nonnegative integer up to 2147483647")
	fn := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		s, ok := call.Argument(0).(goja.String)
		if !ok {
			panic(badQuery)
		}
		query, ok := fitJSString(s, r.importedStringType(vm), maxQueryBytes)
		if !ok {
			panic(longQuery)
		}
		var offset int
		if arg := call.Argument(1); !goja.IsUndefined(arg) {
			if !goja.IsNumber(arg) {
				panic(badOffset)
			}
			n := arg.ToFloat()
			if n < 0 || n > math.MaxInt32 || math.Trunc(n) != n {
				panic(invalidOffset)
			}
			offset = int(n)
		}
		return searchPage(vm, r.modLoader.capabilities(), query, offset)
	})
	_ = fn.ToObject(vm).DefineDataProperty("name", vm.ToValue("search"), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	r.recordHostDoc(fn.ToObject(vm), hostDoc{Name: "help.search(query, offset?)", Description: "Find visible operations by task, alias or name. Inspect help(match.id); continue with nextOffset.", Sync: true, Builtin: true})
	_ = help.DefineDataProperty("search", fn, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
}

// Every term must match. Prefer names and explicit aliases to incidental
// mentions in prose. The catalog's ID order breaks ties across sources.
func matchRank(c modules.Capability, raw, q string, terms []string) int {
	qualified := c.Module != "" && c.Source != "module" && c.Source != "package"
	label := c.Name
	if qualified {
		label = c.Module + "." + c.Name
	}
	if raw != "" && (c.ID == raw || qualified && label == raw) {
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

func searchPage(vm *goja.Runtime, index catalogIndex, query string, offset int) goja.Value {
	q := strings.ToLower(strings.TrimSpace(query))
	terms := strings.Fields(q)
	type match struct{ i, rank int }
	var matches []match
	partial := index.partial
	for i, c := range index.items {
		if index.scope.catalogCanceled() {
			return goja.Undefined()
		}
		if c.Status == "incomplete" || c.Status == "offline" {
			partial = true
		}
		if rank := matchRank(c, query, q, terms); rank > 0 {
			matches = append(matches, match{i, rank})
		}
	}
	if index.scope.catalogCanceled() {
		return goja.Undefined()
	}
	// Sort only hits. There is no need to sort the full VM catalog first.
	slices.SortFunc(matches, func(a, b match) int {
		if a.rank != b.rank {
			return cmp.Compare(b.rank, a.rank)
		}
		return strings.Compare(index.items[a.i].ID, index.items[b.i].ID)
	})
	if index.scope.catalogCanceled() {
		return goja.Undefined()
	}
	start := min(offset, len(matches))
	stop := min(start+searchPageSize, len(matches))
	rows := make([]any, 0, stop-start)
	// Null prototypes also prevent promise resolution from consulting an
	// inherited then getter when a turn returns the page or a row.
	put := func(obj *goja.Object, key string, val any) {
		_ = obj.DefineDataProperty(key, vm.ToValue(val), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	}
	for _, hit := range matches[start:stop] {
		c := index.items[hit.i]
		row := vm.CreateObject(nil)
		put(row, "id", c.ID)
		put(row, "name", c.Name)
		put(row, "source", c.Source)
		put(row, "module", c.Module)
		put(row, "status", c.Status)
		put(row, "summary", trimToUTF8Bytes(c.Summary, 240))
		rows = append(rows, row)
	}
	out := vm.CreateObject(nil)
	// Keep Array methods available when returning just page.matches.
	list := vm.NewArray(rows...)
	_ = list.DefineDataProperty("then", goja.Undefined(), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_FALSE)
	put(out, "matches", list)
	put(out, "total", len(matches))
	put(out, "partial", partial)
	put(out, "truncated", stop < len(matches))
	if stop < len(matches) {
		put(out, "nextOffset", stop)
	}
	put(out, "hint", "Use help(match.id) for details. Repeat help.search(query, nextOffset) for more.")
	return out
}

func (r *Runtime) describeCapability(js goja.String, id string) (string, bool) {
	if len(id) > 386 || !strings.Contains(id, ":") || hasLoneSurrogate(js, id) {
		return "", false
	}
	index := r.modLoader.capabilities()
	if index.scope.catalogCanceled() {
		return "", true
	}
	for _, c := range index.items {
		if c.ID != id {
			continue
		}
		detail := c.Detail
		switch c.Source {
		case "builtin":
			detail = "Window global: " + c.Name
		case "function":
			// The ID passed the visible catalog check. Fetch the longer notes
			// only for the selected export, without binding or loading it.
			if mod, ok := r.modLoader.catalogNative(c.Module); ok && mod != nil {
				if fn := hostFunction(mod.Exports[c.Name]); fn != nil && fn.detail != "" {
					detail += "\n" + trimToUTF8Bytes(fn.detail, maxHelpBytes)
				}
			}
		case "package":
			detail = "VM startup snapshot. Confirm with require(" + jsStringLiteral(c.Module) + "); use a new VM to rescan packages."
			if pkg, ok := r.modLoader.documentedPackage(c.Module); ok {
				detail += "\n" + trimToUTF8Bytes(pkg.Help.Detail, maxHelpBytes)
			}
		case "module":
			detail = "require(" + jsStringLiteral(c.Module) + ")"
		}
		line := fmt.Sprintf("%s (%s) [%s] · %s", c.Name, c.Source, c.Status, c.Module)
		if c.Summary != "" {
			line += "\n" + c.Summary
		}
		return joinHelp(line, detail), true
	}
	return "", false
}

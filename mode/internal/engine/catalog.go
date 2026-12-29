package engine

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	maxCatalogItems = 8192
	// Bound even providers dominated by duplicates or reserved records.
	maxCatalogScan = 4 * maxCatalogItems
)

// A cursor resumes within the sorted public list, never by a caller-supplied
// registry key. As with offsets, restart if the provider snapshot changes.
type catalogCursor struct {
	module     int
	phase      string
	at         int
	span, skip int // raw scan length and ordered hits consumed within it
}

func (p catalogCursor) String() string {
	if p.span > 0 {
		return fmt.Sprintf("%d %s %d %d %d", p.module, p.phase, p.at, p.span, p.skip)
	}
	return fmt.Sprintf("%d %s %d", p.module, p.phase, p.at)
}

func parseCatalogCursor(raw string) (catalogCursor, bool) {
	var p catalogCursor
	if strings.Count(raw, " ") == 4 {
		_, err := fmt.Sscanf(raw, "%d %s %d %d %d", &p.module, &p.phase, &p.at, &p.span, &p.skip)
		return p, err == nil && p.phase == "op" && p.module >= 0 && p.at >= 0 &&
			p.skip > 0 && p.skip < p.span && p.span <= maxCatalogScan-2 && p.String() == raw
	}
	_, err := fmt.Sscanf(raw, "%d %s %d", &p.module, &p.phase, &p.at)
	valid := (p.phase == "module" && p.at == 0) || p.phase == "member" || p.phase == "op"
	return p, err == nil && valid && p.module >= 0 && p.at >= 0 && p.String() == raw
}

// A zero-value catalog is the complete off-loop host view. A VM may have
// no foreground scope (e.g. a timer), but must still enforce its budget.
type catalogIndex struct {
	items      []modules.Capability
	seen       map[string]int // zero until an oversized provider has already ranked the hit
	scope      *evalScope
	background *Runtime
	start      catalogCursor
	query      string
	preferred  int
	next       string
	deepModule string
	hints      *catalogHints
	scanned    int
	bounded    bool
	nativeDoc  bool
	partial    bool
	offline    bool
	incomplete bool
	redact     func(string) string
}

// Static registrations and bare ListNative names have no separate public
// description. A wrapper's explicit listing can replace or omit it.
func useNativeDescription(reg modules.Registry) bool {
	_, static := reg.(*modules.StaticRegistry)
	_, listed := reg.(modules.AvailableLister)
	return static || !listed
}

// Capabilities enumerates host metadata off-loop without VM clipping.
func Capabilities(reg modules.Registry) []modules.Capability {
	c := catalogIndex{nativeDoc: useNativeDescription(reg)}
	c.collect(func(name string) (*modules.NativeModule, bool) {
		mod, ok := modules.LookupCatalogNative(reg, name)
		return mod, ok && mod != nil
	}, snapshotAvailableModules(reg))
	slices.SortFunc(c.items, func(a, b modules.Capability) int {
		return strings.Compare(a.ID, b.ID)
	})
	return c.items
}

func (m *moduleLoader) capabilities(query string, start catalogCursor) catalogIndex {
	scope := m.rt.getScope(m.rt.loop.CurrentExecScope())
	c := catalogIndex{bounded: true, scope: scope, start: start, query: query, redact: m.rt.redact}
	if scope == nil {
		c.background = m.rt
	}
	if c.canceled() {
		return c
	}
	c.nativeDoc = useNativeDescription(m.reg)
	visible := m.catalogInfos(scope)
	c.partial = m.catalogClipped
	c.preferred = m.preferredModule(visible, query)
	// Only a continuation can refer to provider records beyond the
	// first scan. Remember bounded hints for returned IDs, never details.
	if start.phase == "op" && start.at > 0 && start.module < len(visible) {
		c.hints = &m.discoveryHints
		c.deepModule = visible[c.position(start.module)].Name
	}
	c.collect(m.catalogNative, visible)
	return c
}

// Start with the module explicitly named by an ID or qualified query.
// Search the public list only. A user-supplied name cannot trigger an
// unlisted provider, and an unrelated full segment cannot hide the target.
func (m *moduleLoader) preferredModule(visible []modules.ModuleInfo, query string) int {
	find := func(name string) (int, bool) {
		return slices.BinarySearchFunc(visible, name, func(info modules.ModuleInfo, key string) int {
			return strings.Compare(info.Name, key)
		})
	}
	// An opaque member can contain any number of colons. Do not interpret
	// the middle field as a module if a qualified function explains it.
	head, tail, _ := strings.Cut(query, ":")
	fallback, found := find(query)
	if name, _, ok := strings.Cut(tail, ":"); ok && name != "" {
		if i, listed := find(name); listed {
			if reservedSource(head) {
				return i
			}
			fallback, found = i, true
		}
	}
	// A qualified function outranks a module with the same full name.
	// Only probe a listed prefix when the spelling is ambiguous. Never
	// enumerate exports or invoke Discover to choose a traversal order.
	for {
		dot := strings.LastIndexByte(head, '.')
		if dot <= 0 {
			break
		}
		head = head[:dot]
		if i, listed := find(head); listed {
			if !found {
				return i
			}
			if _, mod, ok := m.catalogModule(head); ok && mod != nil && hostFunction(mod.Exports[query[dot+1:]]) != nil {
				return i
			}
		}
	}
	if found {
		return fallback
	}
	return 0
}

// Cursor positions refer to this stable permutation for the same query.
// No need to copy, mutate or sort the entire public list on each page.
func (c *catalogIndex) position(i int) int {
	if i == 0 {
		return c.preferred
	}
	if i <= c.preferred {
		return i - 1
	}
	return i
}

// The sorted startup names remain valid until a new static native name
// is registered. Descriptions and provider metadata are resolved at use.
func (m *moduleLoader) catalogInfos(scope *evalScope) []modules.ModuleInfo {
	if sr, ok := m.reg.(*modules.StaticRegistry); ok && sr != nil {
		if n := modules.NativeCatalogCount(sr); n != m.cachedNativeCount {
			visible := m.availableInfos(scope)
			if scope.catalogCanceled() {
				return nil
			}
			m.cachedAvailable, m.cachedNativeCount = visible, n
		}
	}
	return m.cachedAvailable
}

// Iterate lazily so the overview can stop at its byte limit. Do not consult
// Discover or re-enumerate virtual packages for either module listing.
func (m *moduleLoader) visibleModules(yield func(modules.ModuleInfo, *modules.NativeModule) bool) {
	m.visibleModulesWhile(nil, yield)
}

func (m *moduleLoader) visibleModulesWhile(stop func() error, yield func(modules.ModuleInfo, *modules.NativeModule) bool) {
	scope := m.rt.getScope(m.rt.loop.CurrentExecScope())
	infos := m.catalogInfos(scope)
	for i, item := range infos {
		if scope.catalogCanceled() || (stop != nil && stop() != nil) {
			return
		}
		if i > 0 && infos[i-1].Name == item.Name {
			continue // both public candidates were resolved together
		}
		if info, mod, ok := m.catalogModule(item.Name); ok {
			if _, visible := VisibleModuleID(info, m.rt.redact); visible && !yield(info, mod) {
				return
			}
		}
	}
}

func (s *evalScope) catalogCanceled() bool {
	return s != nil && s.aborted.Load()
}

// An earlier turn's timer has no live scope of its own. A foreground
// interrupt cannot stop that timer's JS, but its barrier still needs the
// same loop. Yield the search, leaving the timer and its owner intact.
func (c *catalogIndex) canceled() bool {
	if c.background == nil {
		return c.scope.catalogCanceled()
	}
	r := c.background
	r.scopeMu.RLock()
	defer r.scopeMu.RUnlock()
	for _, s := range r.scopes {
		if s.catalogCanceled() {
			return true
		}
	}
	return false
}

// Keep one public description per (name, kind). A native candidate may
// disappear after startup, leaving a published package as the only choice.
func sortedModuleInfos(infos []modules.ModuleInfo) []modules.ModuleInfo {
	return sortedRegistryInfos(nil, infos)
}

// Only the off-loop snapshot of a custom listing may consult the source
// registry to distinguish manuals for the same public package.
func sortedRegistryInfos(reg modules.Registry, infos []modules.ModuleInfo) []modules.ModuleInfo {
	infos = slices.DeleteFunc(infos, func(info modules.ModuleInfo) bool {
		return info.Kind != "native" && info.Kind != "package"
	})
	compare := func(a, b modules.ModuleInfo) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(a.Description, b.Description)
	}
	slices.SortFunc(infos, compare)
	n := 0
	for i := 0; i < len(infos); {
		best := infos[i]
		j := i + 1
		if best.Kind == "package" {
			for j < len(infos) && compare(best, infos[j]) == 0 {
				j++
			}
			if j > i+1 {
				best = modules.SelectPackageHelp(reg, infos[i:j])
			}
		}
		for j < len(infos) && infos[j].Name == best.Name && infos[j].Kind == best.Kind {
			j++
		}
		infos[n] = best
		n++
		i = j
	}
	clear(infos[n:])
	return infos[:n]
}

// i is the first entry for a name. Resolve both public candidates with one
// native lookup. A private native shadows the package but stays unlisted.
func resolveCatalogCandidate(infos []modules.ModuleInfo, i int, lookup func(string) (*modules.NativeModule, bool)) (modules.ModuleInfo, *modules.NativeModule, bool) {
	info := infos[i]
	// A cached top-level native can still occupy this name after its
	// public metadata was withdrawn. No package is reachable in that VM.
	if mod, occupied := lookup(info.Name); occupied {
		return info, mod, mod != nil && info.Kind == "native"
	}
	if info.Kind == "native" && i+1 < len(infos) && infos[i+1].Name == info.Name {
		info = infos[i+1]
	}
	return info, nil, info.Kind == "package"
}

// A top-level require(name) may already resolve to a package even after a
// native registration. Loading a subpath or a nested dependency is different.
func (m *moduleLoader) resolvedPackage(name string) bool {
	_, ok := m.lookupLoadedPackage(name)
	return ok
}

func (m *moduleLoader) catalogNative(name string) (*modules.NativeModule, bool) {
	if m.resolvedPackage(name) {
		return nil, false
	}
	if entry := m.visibleCache().cache["native:"+name]; entry != nil && entry.native != nil {
		// A wrapper may withdraw an entire module after it was loaded.
		// Its startup list is an upper bound, not a permanent grant.
		if _, static := m.reg.(*modules.StaticRegistry); !static {
			if live, ok := modules.LookupCatalogNative(m.reg, name); !ok || live == nil {
				return nil, m.visibleCache().resolvedIDs[resolveKey{spec: name}] == entry.id
			}
		}
		// Reuse the registration that created this instance, including its
		// live Discover callback. Do not inspect mutable JavaScript exports.
		return entry.native, true
	}
	mod, ok := modules.LookupCatalogNative(m.reg, name)
	return mod, ok && mod != nil
}

// Call only when there is more work. Cancellation ends the request, while
// running out of room produces a usable page with explicit partial coverage.
func (c *catalogIndex) stop(module int, phase string, at int) bool {
	if c.canceled() {
		return true
	}
	if c.bounded && (len(c.items) >= maxCatalogItems || c.scanned >= maxCatalogScan) {
		c.resume(module, phase, at)
		return true
	}
	c.scanned++
	return false
}

func (c *catalogIndex) resume(module int, phase string, at int) {
	c.partial = true
	c.next = catalogCursor{module: module, phase: phase, at: at}.String()
}

func (c *catalogIndex) add(module string, op modules.Operation) {
	if item, ok := c.candidate(module, op); ok {
		c.items = append(c.items, item)
	}
}

func (c *catalogIndex) identify(module string, op modules.Operation) (modules.Capability, bool) {
	item := modules.Capability{Module: module, Operation: op}
	if c.bounded && !item.FitsWindowLimits() {
		c.partial = true
		return modules.Capability{}, false
	}
	if (op.Name == "" && op.Source != "function") || op.Source == "" || strings.Contains(op.Source, ":") {
		return modules.Capability{}, false
	}
	if !utf8.ValidString(op.Name) || !utf8.ValidString(op.Source) || !utf8.ValidString(op.Status) {
		c.partial = true
		return modules.Capability{}, false
	}
	// The final field may itself contain colons. Only distinct public IDs
	// count against the item budget. The first declaration owns the detail.
	id := op.Source + ":" + module + ":" + op.Name
	// Do not rename or count private operations. A masked ID could collide
	// with a different public operation and would never be safe to copy.
	if c.redact != nil && (c.redact(op.Name) != op.Name || c.redact(op.Source) != op.Source ||
		c.redact(id) != id || c.redact(op.Status) != op.Status) {
		return modules.Capability{}, false
	}
	item.ID = id
	return item, true
}

func (c *catalogIndex) candidate(module string, op modules.Operation) (modules.Capability, bool) {
	item, ok := c.identify(module, op)
	if !ok {
		return modules.Capability{}, false
	}
	if c.seen != nil {
		if _, exists := c.seen[item.ID]; exists {
			return modules.Capability{}, false
		}
		c.seen[item.ID] = 0
	}
	item.Operation = c.metadata(op)
	return item, true
}

func (c *catalogIndex) metadata(op modules.Operation) modules.Operation {
	if c.redact != nil && op.FormatSummary != nil {
		summary, cut := op.FormatSummary(c.redact)
		op.Summary = summary
		c.partial = c.partial || cut
	}
	if c.bounded {
		op.Summary = c.searchText(op.Summary, modules.MaxSummaryBytes)
		if len(op.Keywords) > 32 {
			c.partial = true
			op.Keywords = op.Keywords[:32]
		}
	}
	op.Keywords = slices.Clone(op.Keywords)
	if c.bounded {
		for i, k := range op.Keywords {
			op.Keywords[i] = c.searchText(k, 128)
		}
	}
	if op.Status == "" {
		op.Status = "registered"
	}
	switch op.Status {
	case "offline":
		c.offline, c.partial = true, true
	case "incomplete", "unverified":
		c.incomplete, c.partial = true, true
	}
	return op
}

func (c *catalogIndex) moduleOperation(info modules.ModuleInfo) modules.Operation {
	if info.Kind == "native" {
		return modules.Operation{Source: "module", Name: info.Name, Summary: info.Description}
	}
	summary := info.Description
	if !c.bounded || c.redact != nil {
		summary = modules.FullDescription(info)
	}
	c.partial = c.partial || modules.DescriptionClipped(info)
	return modules.Operation{Source: "package", Name: info.Name, Summary: summary, Status: "snapshot"}
}

func (c *catalogIndex) collect(lookup func(string) (*modules.NativeModule, bool), visible []modules.ModuleInfo) {
	if c.canceled() {
		return
	}
	c.seen = make(map[string]int)
	if c.start.phase == "" {
		for name, summary := range defaultWindowBuiltins {
			c.add("", modules.Operation{Source: "builtin", Name: name, Summary: summary, Status: "available"})
		}
	} else {
		c.partial = true // earlier segments are not part of this total
	}
	for i := c.start.module; i < len(visible); i++ {
		pos := c.position(i)
		name := visible[pos].Name
		if pos > 0 && visible[pos-1].Name == name {
			continue
		}
		if c.stop(i, "module", 0) {
			return
		}
		if (c.bounded && len(name) > 384) || !modules.ValidCatalogName(name) {
			c.partial = true
			continue
		}
		if c.redact != nil && c.redact(name) != name {
			continue
		}
		info, mod, ok := resolveCatalogCandidate(visible, pos, lookup)
		if !ok {
			continue
		}
		if mod == nil {
			c.add(name, c.moduleOperation(info))
			continue
		}

		var start catalogCursor
		if i == c.start.module {
			start = c.start
		}
		if start.phase == "" || start.phase == "module" {
			if c.nativeDoc {
				info.Description = mod.Description
			}
			c.add(name, c.moduleOperation(info))
		}
		if start.phase != "op" && len(mod.Exports) > 0 {
			if c.stop(i, "member", start.at) {
				return
			}
			members, rawCount := c.members(name, mod.Exports)
			for j := start.at; j < rawCount; j++ {
				if c.stop(i, "member", j) {
					return
				}
				// Skipped keys still consume raw scan steps after the sorted
				// prefix, without further comparisons or map lookups.
				if j < len(members) {
					c.addMember(name, members[j], mod.Exports[members[j]])
				}
			}
		}
		if mod.Discover == nil {
			continue
		}
		if start.phase != "op" {
			start = catalogCursor{}
		}
		if c.stop(i, "op", start.at) {
			return
		}
		if !c.collectOperations(i, name, mod.Discover(), start) {
			return
		}
	}
}

func (c *catalogIndex) members(name string, exports map[string]any) ([]string, int) {
	if c.bounded && len(exports) > maxCatalogItems {
		// Do not enumerate an unbounded map. Exact keys come from a
		// length-limited query.
		c.partial = true
		keys := c.exactMembers(name)
		return keys, len(keys)
	}
	keys := make([]string, 0, len(exports))
	for key := range exports {
		if c.bounded && len(key) > 384 {
			c.partial = true
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	// Retain the same ordering when a segment resumes with more room.
	c.preferMember(name, keys, exports)
	return keys, len(exports)
}

func (c *catalogIndex) exactMembers(module string) []string {
	if c.query == "" {
		return nil
	}
	for _, prefix := range []string{"function:" + module + ":", module + "."} {
		if member, ok := strings.CutPrefix(c.query, prefix); ok {
			// The full query may itself be a literal export name.
			return []string{member, c.query}
		}
	}
	return []string{c.query}
}

func (c *catalogIndex) preferMember(name string, members []string, exports map[string]any) {
	for _, key := range c.exactMembers(name) {
		if j, found := slices.BinarySearch(members, key); found && hostFunction(exports[key]) != nil {
			members[0], members[j] = members[j], members[0]
			return
		}
	}
}

func (c *catalogIndex) addMember(name, member string, v any) {
	if c.bounded && len(member) > 384 {
		c.partial = true
		return
	}
	fn := hostFunction(v)
	if fn == nil {
		return
	}
	await := "await "
	if fn.IsSync() {
		await = ""
	}
	c.add(name, modules.Operation{
		Source: "function", Name: member, Summary: fn.Description(),
		Detail: fmt.Sprintf("%srequire(%s)[%s](...args)", await, jsStringLiteral(name), jsStringLiteral(member)),
	})
}

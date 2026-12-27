package modules

import (
	"maps"
	"slices"
)

// SelectPackageHelp breaks ties between otherwise identical public manuals.
// Compare registration identity with the source registry once, outside the
// sort. A replacement after this snapshot must still pass MatchesEntry.
func SelectPackageHelp(reg Registry, tied []ModuleInfo) ModuleInfo {
	best := tied[0]
	var current *registeredSource
	if best.Help.registration != nil && slices.ContainsFunc(tied[1:], func(info ModuleInfo) bool {
		return !SameHelpEntry(best.Help, info.Help)
	}) {
		if r, ok := moduleSourceRegistry(reg).(*StaticRegistry); ok && r != nil {
			r.mu.RLock()
			current = r.sources[best.Help.entryID]
			r.mu.RUnlock()
		}
	}
	for _, candidate := range tied[1:] {
		a, b := candidate.Help, best.Help
		if current != nil && (a.registration == current) != (b.registration == current) {
			if a.registration == current {
				best = candidate
			}
			continue
		}
		if preferMemberDocs(a.Members, b.Members) {
			best = candidate
		}
	}
	return best
}

// Prefer more documented members, then the lexically first list of
// (name, text) pairs. Keep one whole listing, never merge across versions.
func preferMemberDocs(a, b map[string]string) bool {
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	if maps.Equal(a, b) {
		return false
	}
	ak, bk := slices.Sorted(maps.Keys(a)), slices.Sorted(maps.Keys(b))
	for i, k := range ak {
		if k != bk[i] {
			return k < bk[i]
		}
		if a[k] != b[k] {
			return a[k] < b[k]
		}
	}
	return false
}

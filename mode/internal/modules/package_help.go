package modules

import (
	"maps"
	"slices"
)

// SelectPackageHelp selects one whole listing for a name and public summary.
// Check the current entry before comparing the manuals. Binding a function
// still requires MatchesEntry after the package has actually loaded.
func SelectPackageHelp(reg Registry, tied []ModuleInfo) ModuleInfo {
	best := tied[0]
	var current *registeredSource
	if r, ok := moduleSourceRegistry(reg).(*StaticRegistry); ok && r != nil {
		// A new package.json may select another file while both source
		// registrations are still present. Resolve only conflicting paths,
		// once per group, off the event loop.
		var path string
		for _, info := range tied {
			if h := info.Help; h != nil && h.registration != nil {
				if path != "" && path != h.entryID {
					if entry := r.resolvePackage(best.Name); entry != nil {
						current = entry.registration
					}
					path = ""
					break
				}
				path = h.entryID
			}
		}
		if path != "" {
			r.mu.RLock()
			current = r.sources[path]
			r.mu.RUnlock()
		}
	}
	for _, candidate := range tied[1:] {
		if preferPackageHelp(candidate, best, current) {
			best = candidate
		}
	}
	return best
}

func preferPackageHelp(candidate, best ModuleInfo, current *registeredSource) bool {
	a, b := candidate.Help, best.Help
	switch {
	case a == nil || b == nil:
		return a != nil
	case current != nil && (a.registration == current) != (b.registration == current):
		return a.registration == current
	case (a.Detail == "") != (b.Detail == ""):
		return a.Detail != ""
	case a.Detail != b.Detail:
		return a.Detail < b.Detail
	case a.entryID != b.entryID:
		return a.entryID > b.entryID
	case !maps.Equal(a.Members, b.Members):
		return preferMemberDocs(a.Members, b.Members)
	case DescriptionClipped(candidate) != DescriptionClipped(best):
		// Preserve the partial signal and the host's full summary.
		return DescriptionClipped(candidate)
	default:
		return FullDescription(candidate) < FullDescription(best)
	}
}

// Prefer more documented members, then the lexically first list of
// (name, text) pairs. Keep one whole listing, never merge across versions.
func preferMemberDocs(a, b map[string]string) bool {
	if len(a) != len(b) {
		return len(a) > len(b)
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

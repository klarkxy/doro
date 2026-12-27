package window

import (
	"github.com/klarkxy/doro/mode"
)

// Both overlays supply internal native bindings only. Forward the base
// package listing and registration identity without advertising private hooks.
func (o *windowOverlayRegistry) UnwrapModuleSources() mode.ModuleRegistry         { return o.base }
func (o *deferredWindowOverlayRegistry) UnwrapModuleSources() mode.ModuleRegistry { return o.base }
func (o *windowOverlayRegistry) ListAvailable() []mode.ModuleInfo                 { return windowListing(o.base) }
func (o *deferredWindowOverlayRegistry) ListAvailable() []mode.ModuleInfo {
	return windowListing(o.base)
}

func windowListing(base mode.ModuleRegistry) []mode.ModuleInfo {
	if base == nil {
		return nil
	}
	var visible []mode.ModuleInfo
	if available, ok := base.(mode.AvailableLister); ok {
		visible = available.ListAvailable()
	} else {
		for _, name := range base.ListNative() {
			item := mode.ModuleInfo{Name: name, Kind: "native"}
			if m, ok := base.LookupNative(name); ok && m != nil {
				item.Description = m.Description
			}
			visible = append(visible, item)
		}
	}
	out := make([]mode.ModuleInfo, 0, len(visible))
	for _, item := range visible {
		if item.Name != internalWindowModuleName && item.Name != internalWindowDoroModuleName {
			out = append(out, item)
		}
	}
	return out
}

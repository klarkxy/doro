// Baseline capability catalog exports for Wave 1 (#348).
// TODO(#350): complete full catalog index, search, cursor, and provider handling in #350.
package moengine

import (
	"slices"
	"strings"

	"github.com/klarkxy/doro/mode/internal/modules"
)

// VisibleModuleName reports whether name is safe and non-empty to display.
func VisibleModuleName(name string, redact func(string) string) bool {
	if name == "" || len(name) > maxHelpBytes+previewRedactSlackBytes {
		return false
	}
	if redact != nil && redact(name) != name {
		return false
	}
	return true
}

// VisibleModuleID checks only the public identity of a module info record.
func VisibleModuleID(info modules.ModuleInfo, redact func(string) string) (string, bool) {
	if !VisibleModuleName(info.Name, redact) {
		return "", false
	}
	return info.Name, true
}

// Capabilities enumerates host metadata off-loop without VM clipping.
func Capabilities(reg modules.Registry) []modules.Capability {
	infos := snapshotAvailableModules(reg)
	out := make([]modules.Capability, 0, len(infos))
	for _, info := range infos {
		out = append(out, modules.Capability{
			ID:     info.Name,
			Module: info.Name,
			Operation: modules.Operation{
				Summary: info.Description,
			},
		})
	}
	slices.SortFunc(out, func(a, b modules.Capability) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

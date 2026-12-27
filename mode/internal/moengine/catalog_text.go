package moengine

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode/internal/modules"
)

// The host publishes public metadata. Apply its optional egress scrubber
// before matching and clipping too: otherwise either a query or the prefix
// left at a page boundary could reveal a value removed during serialization.
func catalogText(raw string, limit int, redact func(string) string) (string, bool) {
	if redact != nil && raw != "" {
		// Do not feed unbounded provider text to a synchronous callback.
		// A partial input might cut through a secret, so omit it entirely.
		if len(raw) > limit+previewRedactSlackBytes {
			return "", true
		}
		raw = redact(raw)
	}
	text := trimToUTF8Bytes(raw, limit)
	if !utf8.ValidString(text) {
		return "", true
	}
	if len(text) != len(raw) {
		// A small prefix in the index must not pin a large redactor result.
		return strings.Clone(text), true
	}
	return text, false
}

func (c *catalogIndex) searchText(raw string, limit int) string {
	text, cut := catalogText(raw, limit, c.redact)
	c.partial = c.partial || cut
	return text
}

func (r *Runtime) moduleSummary(info modules.ModuleInfo) string {
	if info.Kind == "package" && r.redact != nil {
		text, _ := catalogText(modules.FullDescription(info), modules.MaxSummaryBytes, r.redact)
		return text
	}
	return r.helpText(info.Description)
}

func (r *Runtime) helpText(raw string) string {
	text, cut := catalogText(raw, maxHelpBytes, r.redact)
	if cut && text == "" {
		return "[help truncated]"
	}
	return text
}

// VisibleModuleName keeps ordinary module lookup independent of search IDs.
// Bound the work passed to the synchronous redactor as for other help text.
func VisibleModuleName(name string, redact func(string) string) bool {
	if redact != nil && len(name) > maxHelpBytes+previewRedactSlackBytes {
		return false
	}
	return modules.ValidCatalogName(name) && (redact == nil || redact(name) == name)
}

func (r *Runtime) publicName(name string) bool {
	return len(name) <= 384 && utf8.ValidString(name) && (r.redact == nil || r.redact(name) == name)
}

func (r *Runtime) publicExportNames(nm *modules.NativeModule) []string {
	scope := r.getScope(r.loop.CurrentExecScope())
	keys := make([]string, 0, len(nm.Exports))
	for key := range nm.Exports {
		if scope.catalogCanceled() {
			return nil
		}
		if r.publicName(key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

package catalog

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
)

// SummaryBytes bounds the public task index, independently of result and
// log budgets. This fits a typical small project plus the search fallback.
const (
	SummaryBytes    = 1024
	MinSummaryBytes = 64
	MaxSummaryBytes = 16 << 10
)

// ValidateSummaryBytes checks explicit host limits. Even the smallest
// configured index can include the full search call and a partial marker.
func ValidateSummaryBytes(n int) error {
	if n < MinSummaryBytes || n > MaxSummaryBytes {
		return fmt.Errorf("must be between %d and %d bytes (got %d)", MinSummaryBytes, MaxSummaryBytes, n)
	}
	return nil
}

const searchCall = "help.search(query)"
const searchGuide = "Find operations by task with " + searchCall + ", then help(match.id)."

// Never embed untrusted downstream prose or schemas as instructions. The
// words below are deliberately finite. Raw metadata stays in on-demand help.
var taskVocabulary = strings.Fields("issue issues PR pull request review reviews repositories commits git branches browser screenshot navigate pages web search filesystem read write edit remove list grep glob subprocess command files directory database query SQL tables schema data documents tickets tasks calendar events email messages logs containers docker deployments charts images video audio media convert resize transcode books authors chapter chapters publish inventory stock price pricing currency payments invoices orders analytics feedback bugs tests code 库存 单价 金额 商品 订单 小说 章节 检索 更新 排行 作者 书籍 发布 问题 缺陷 反馈 仓库 提交 评审 数据库 查询 文件 搜索 转码 图片 视频")
var taskWord = regexp.MustCompile(`[a-z0-9]+`)

const identifierPattern = `^[@\p{L}\p{N}_$.-][\p{L}\p{N}_.$/@+-]`

var identifier = regexp.MustCompile(identifierPattern + `{0,95}$`)

// Mount listings have their own byte budget and must still use safe names.
var mountIdentifier = regexp.MustCompile(identifierPattern + `*$`)

func taskTerms(name, summary string) []string {
	text := strings.ToLower(name + " " + summary)
	tokens := taskWord.FindAllString(text, -1)
	var out []string
	for _, term := range taskVocabulary {
		if term[0] >= 128 && strings.Contains(text, term) || slices.Contains(tokens, strings.ToLower(term)) {
			out = append(out, term)
		}
	}
	return out
}

type taskGroup struct {
	label    string
	words    []string
	pinned   []string
	names    []string
	priority int
}

// CapabilitySummary is a startup snapshot. Query the window for the live
// index after list changes. No extra tool or model call is needed.
func CapabilitySummary(reg mode.ModuleRegistry, redact func(string) string) string {
	return CapabilitySummaryWithBudget(reg, redact, SummaryBytes)
}

// CapabilitySummaryWithBudget limits only the startup index, including the
// search hint. The registry and the window's search results are unchanged.
func CapabilitySummaryWithBudget(reg mode.ModuleRegistry, redact func(string) string, budget int) string {
	summary, _, _ := StartupCatalogWithBudget(reg, redact, budget)
	return summary
}

// StartupCatalog uses the default budget for callers without a configured limit.
func StartupCatalog(reg mode.ModuleRegistry, redact func(string) string) (summary string, native, packages []string) {
	return StartupCatalogWithBudget(reg, redact, SummaryBytes)
}

// StartupCatalogWithBudget derives the short task index and advertised module names
// from one public snapshot. In particular, ListNative may include private
// overlay entries and must not supplement a narrower AvailableLister.
func StartupCatalogWithBudget(reg mode.ModuleRegistry, redact func(string) string, budget int) (summary string, native, packages []string) {
	items := mode.Capabilities(reg)
	visible := items[:0]
	for _, c := range items {
		if isReservedInternalModule(c.Module) || isReservedInternalModule(c.Name) {
			continue
		}
		if redact != nil {
			// Native module status is synthesized by Capabilities after the
			// window checks the original fields. Provider statuses are explicit.
			if redact(c.ID) != c.ID || redact(c.Source) != c.Source ||
				(c.Source != "module" && redact(c.Status) != c.Status) ||
				redact(c.Name) != c.Name || redact(c.Module) != c.Module {
				continue
			}
			if c.FormatSummary != nil {
				c.Summary, _ = c.FormatSummary(redact)
			}
			c.Summary = redact(c.Summary)
			for j, k := range c.Keywords {
				c.Keywords[j] = redact(k)
			}
		}
		visible = append(visible, c)
		if !c.FitsWindowLimits() || !mountIdentifier.MatchString(c.Module) {
			continue
		}
		switch c.Source {
		case "module":
			native = append(native, c.Module)
		case "package":
			packages = append(packages, c.Module)
		}
	}
	slices.Sort(native)
	slices.Sort(packages)
	return summarize(visible, budget), native, packages
}

func summarize(items []mode.Capability, budget int) string {
	// Order operations before applying the per-source cap, so a pinned
	// action in a large directory is represented in its source's first words.
	items = slices.Clone(items)
	slices.SortFunc(items, func(a, b mode.Capability) int {
		if n := cmp.Compare(b.Priority, a.Priority); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	groups := map[string]*taskGroup{}
	partial := false
	for _, c := range items {
		if c.Source == "index" || !c.FitsWindowLimits() {
			partial = true
			continue
		}
		if c.Status == "not_found" || c.Status == "offline" || c.Status == "unverified" {
			continue
		}
		var label string
		var words []string
		switch c.Source {
		case "mcp":
			label = c.Module
			words = taskTerms(c.Name, c.Summary)
			// In the MCP bridge only explicit host hints supply the public
			// keywords. Downstream prose stays behind the finite vocabulary.
			words = append(slices.Clone(c.Keywords), words...)
		case "cli":
			if !identifier.MatchString(c.Name) {
				partial = true
				continue
			}
			label = "cli/" + c.Name
			words = append([]string{c.Summary}, c.Keywords...)
		case "module", "package":
			if c.Source == "module" && (strings.HasPrefix(c.Module, "mcp/") || c.Module == "mcp") {
				continue
			}
			label = c.Module
			if c.Summary != "" {
				words = taskTerms("", c.Summary)
			}
		default:
			continue
		}
		if !identifier.MatchString(label) {
			partial = true
			continue
		}
		group := groups[label]
		if group == nil {
			group = &taskGroup{label: label, priority: c.Priority}
			groups[label] = group
		}
		group.priority = max(group.priority, c.Priority)
		if c.Source == "mcp" {
			switch {
			case !identifier.MatchString(c.Name), len(group.pinned)+len(group.names) >= 8:
				partial = true
			case c.Priority > 0:
				group.pinned = append(group.pinned, c.Name)
			default:
				group.names = append(group.names, c.Name)
			}
		}
		for _, word := range words {
			if len(group.words) >= 18 {
				partial = true
				break
			}
			// CLI descriptions come from explicit host configuration. Keep
			// separators and markup out of the compact table.
			word = strings.Join(strings.FieldsFunc(word, func(r rune) bool {
				return r == utf8.RuneError || !unicode.IsPrint(r) || strings.ContainsRune(" [];<>", r)
			}), " ")
			if word != "" && !slices.Contains(group.words, word) {
				group.words = append(group.words, word)
			}
		}
	}
	if len(groups) == 0 && !partial {
		return ""
	}
	ordered := make([]*taskGroup, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	slices.SortFunc(ordered, func(a, b *taskGroup) int {
		if n := cmp.Compare(b.priority, a.priority); n != 0 {
			return n
		}
		return cmp.Compare(a.label, b.label)
	})
	return renderSummary(ordered, budget, partial)
}

// Reserve the source and its highest-priority operation before spending
// space on descriptions or lower-priority names.
func (g *taskGroup) minLineBytes() int {
	if len(g.pinned) > 0 {
		return len(g.label) + len(" []") + len(g.pinned[0])
	}
	return len(g.label)
}

// Only prose can be shortened. Module labels and operation names must
// survive whole, even if an earlier entry leaves just a few bytes.
func (g *taskGroup) line(room int) (string, bool) {
	var parts []string
	partial := false
	add := func(s string, prose bool) {
		if len(s) > room {
			partial = true
			if !prose || room < utf8.UTFMax+len("…") {
				return
			}
			s = truncateUTF8Bytes(s, room-len("…")) + "…"
		}
		parts = append(parts, s)
		room -= len(s) + len(", ")
	}
	for _, name := range g.pinned {
		add(name, false)
	}
	for _, word := range g.words {
		add(word, true)
	}
	// Unpinned opaque names come last so later tasks remain discoverable.
	for _, name := range g.names {
		add(name, false)
	}
	if len(parts) == 0 {
		return g.label, partial
	}
	return g.label + " [" + strings.Join(parts, ", ") + "]", partial
}

func summaryTopics(ordered []*taskGroup, room int) (string, bool) {
	terms := map[string]bool{}
	for _, g := range ordered {
		for _, word := range taskTerms(g.label, strings.Join(g.words, " ")) {
			terms[word] = true
		}
	}
	var topics []string
	partial := false
	for _, term := range taskVocabulary {
		if !terms[term] {
			continue
		}
		if len(term) > room {
			partial = true
			break
		}
		topics = append(topics, term)
		room -= len(term) + len(", ")
	}
	return strings.Join(topics, ", "), partial
}

// Try the complete entries before reserving space for an omission count.
// An optional overview must not displace an entry that would otherwise fit.
func completeSummaryLines(ordered []*taskGroup, room int) []string {
	var lines []string
	priorities := 0
	for _, g := range ordered {
		if len(g.label) > room {
			return nil
		}
		line, cut := g.line(room - len(g.label) - len(" []"))
		if cut {
			return nil
		}
		lines = append(lines, line)
		room -= len(line) + len("; ")
		if g.priority > 0 {
			priorities++
		}
	}
	if len(ordered) > 16 && room > len("topics []") {
		topics, cut := summaryTopics(ordered, min(256, room-len("topics []")))
		if topics != "" && !cut {
			lines = slices.Insert(lines, priorities, "topics ["+topics+"]")
		}
	}
	return lines
}

func renderSummary(ordered []*taskGroup, budget int, partial bool) string {
	if budget < len(searchCall) {
		return ""
	}
	const prefix = "Task index: "
	note := func(omitted int) string {
		if omitted > 0 {
			return fmt.Sprintf(" (partial, %d omitted)", omitted)
		}
		return " (partial)"
	}
	// Prefer a real source over a longer explanation of the search call.
	reserve := len(prefix) + len(". ") + len(note(len(ordered)))
	guide := searchGuide
	if budget < 256 || len(ordered) > 0 && budget < reserve+len(guide)+ordered[0].minLineBytes() {
		guide = searchCall
	}
	marker := ""
	if partial {
		marker = note(0)
	}
	room := budget - len(prefix) - len(". ") - len(guide) - len(marker)
	if lines := completeSummaryLines(ordered, room); len(lines) > 0 {
		return prefix + strings.Join(lines, "; ") + marker + ". " + guide
	}

	// Only the clipped form needs space for the largest omission count.
	left := budget - reserve - len(guide)
	if left < 0 {
		empty := strings.TrimSpace(prefix) + note(len(ordered)) + ". " + searchCall
		if len(empty) <= budget {
			return empty
		}
		return searchCall
	}
	reserved := 0
	slots := make([]int, len(ordered))
	for i, g := range ordered {
		if g.priority <= 0 {
			break
		}
		if reserved+g.minLineBytes() > left {
			continue
		}
		slots[i] = g.minLineBytes() + len("; ")
		reserved += slots[i]
	}
	var lines []string
	add := func(line string) {
		lines = append(lines, line)
		left -= len(line) + len("; ")
	}
	omitted := 0
	overview := len(ordered) > 16
	addOverview := func() {
		if overview && left > len("topics []") {
			overview = false
			topics, cut := summaryTopics(ordered, min(256, left-len("topics []")))
			if topics != "" {
				add("topics [" + topics + "]")
				partial = partial || cut
			}
		}
	}
	for i, g := range ordered {
		reserved -= slots[i]
		if g.priority <= 0 {
			addOverview()
		}
		if len(g.label) > left-reserved {
			omitted++
			continue
		}
		room := min(152, max(28, budget/len(ordered)-len(g.label)-8))
		if g.priority > 0 {
			room = max(160, g.minLineBytes()-len(g.label)-len(" []"))
		}
		line, cut := g.line(min(room, left-reserved-len(g.label)-len(" []")))
		partial = partial || cut
		add(line)
	}
	// All sources may have a positive priority.
	addOverview()
	if len(lines) == 0 {
		return strings.TrimSpace(prefix) + note(omitted) + ". " + guide
	}
	text := prefix + strings.Join(lines, "; ")
	if omitted > 0 || partial {
		text += note(omitted)
	}
	return text + ". " + guide
}

func truncateUTF8Bytes[T ~[]byte | ~string](data T, maxBytes int) T {
	if maxBytes <= 0 {
		var zero T
		return zero
	}
	if len(data) > maxBytes {
		data = data[:maxBytes]
	}
	n := len(data)
	start := max(0, n-utf8.UTFMax)
	for i := n - 1; i >= start; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune([]byte(data[i:])) {
				return data[:i]
			}
			break
		}
	}
	return data
}

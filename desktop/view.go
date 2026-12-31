package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/chart"
	"github.com/ELY-Open-Source/CrychicUI/data"
	"github.com/ELY-Open-Source/CrychicUI/feedback"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/klarkxy/doro/desktop/internal/deepview"
)

// One card belongs to one immutable result or one fenced block. The list
// can unmount its rows at any time. Local choices survive that virtualization.
// Cards ALWAYS hold frozen snapshot data and never bind back to live VM variables.
type cardView struct {
	card         *deepview.Card
	src          string
	raw          *ui.Signal[bool]
	redact       func(string) string
	controls     map[*deepview.Node]*cardControls
	snapshotGen  int
	snapshotOnly bool
}

type cardControls struct {
	tabular     *ui.Signal[bool]
	expanded    *ui.Signal[bool]
	point       *ui.Signal[int]
	selectedRow *ui.Signal[int]
	sort        *ui.Signal[ui.SortOrder]
	layout      *ui.Signal[ui.TableLayout]
	page        *ui.Signal[int]
	tab         *ui.Signal[int]
}

func newCard(c *deepview.Card, src string) *cardView {
	return &cardView{card: c, src: src, raw: ui.NewSignal(false), controls: map[*deepview.Node]*cardControls{}}
}

func (v *cardView) cloneSnapshot(fallbackGen int) *cardView {
	if v == nil || v.card == nil {
		return nil
	}
	gen := v.snapshotGen
	if gen <= 0 {
		gen = fallbackGen
	}
	cp := newCard(v.card.Clone(), v.src)
	cp.redact = v.redact
	cp.snapshotGen = gen
	cp.snapshotOnly = true
	return cp
}

func (v *cardView) isHistoricalSnapshot(p *sheet) bool {
	if v == nil {
		return false
	}
	if v.snapshotOnly {
		return true
	}
	if p == nil {
		return false
	}
	if p.ended != nil && p.ended.Get() {
		return true
	}
	if p.live != nil && !p.live.Get() {
		return true
	}
	if v.snapshotGen > 0 && p.generation != nil && p.generation.Get() > v.snapshotGen {
		return true
	}
	return false
}

func (v *cardView) snapshotBadge(p *sheet) string {
	if !v.isHistoricalSnapshot(p) {
		return ""
	}
	if v.snapshotOnly {
		if v.snapshotGen > 0 {
			return fmt.Sprintf("归档快照 · VM 代次 %d（只读）", v.snapshotGen)
		}
		return "归档快照 · 只读"
	}
	if v.snapshotGen > 0 {
		return fmt.Sprintf("历史快照 · VM 代次 %d（独立于当前活 VM）", v.snapshotGen)
	}
	return "历史快照"
}

func (v *cardView) snapshotCitationTag(p *sheet) string {
	if v == nil {
		return ""
	}
	historical := v.snapshotOnly
	if !historical && p != nil {
		if (p.ended != nil && p.ended.Peek()) || (p.live != nil && !p.live.Peek()) || (v.snapshotGen > 0 && p.generation != nil && p.generation.Peek() > v.snapshotGen) {
			historical = true
		}
	}
	if !historical {
		return ""
	}
	if v.snapshotGen > 0 {
		return fmt.Sprintf("历史快照 · VM 代次 %d", v.snapshotGen)
	}
	return "历史快照"
}

func (v *cardView) state(n *deepview.Node) *cardControls {
	if st := v.controls[n]; st != nil {
		return st
	}
	st := &cardControls{
		tabular:     ui.NewSignal(false),
		expanded:    ui.NewSignal(false),
		point:       ui.NewSignal(-1),
		selectedRow: ui.NewSignal(-1),
		sort:        ui.NewSignal(ui.SortOrder{}),
		layout:      ui.NewSignalFunc(ui.TableLayout{}, ui.TableLayout.Equal),
		page:        ui.NewSignal(0),
		tab:         ui.NewSignal(0),
	}
	v.controls[n] = st
	return st
}

func (p *sheet) resultCard(v any) *cardView {
	c, err := deepview.FromResult(v)
	if err != nil || c.Interactive || len(c.InputNodes()) > 0 || !c.Visible(p.redact) {
		return nil
	}
	view := newCard(c, "")
	view.redact = p.redact
	if p != nil && p.generation != nil {
		view.snapshotGen = max(1, p.generation.Peek())
	}
	return view
}

type fenceMeta struct {
	marker          string
	quotes          int
	preQuoteIndent  int
	postQuoteIndent int
}

// peelContainer strips any nested sequence of blockquote (`>`) and Markdown
// list markers (`- `, `+ `, `* `, `1. `, `1) `) to recover container nesting
// and required continuation indentation before and after blockquote markers.
func peelContainer(line string) (rest string, quotes int, preQuoteIndent int, postQuoteIndent int) {
	cur := line
	col := 0
	for {
		trimmed := strings.TrimLeft(cur, " \t")
		col += len(cur) - len(trimmed)
		cur = trimmed
		if strings.HasPrefix(cur, ">") {
			quotes++
			cur = cur[1:]
			col = 0
			if strings.HasPrefix(cur, " ") || strings.HasPrefix(cur, "\t") {
				cur = cur[1:]
			}
			continue
		}
		if n := strings.IndexAny(cur, " \t"); n > 0 {
			prefix := cur[:n]
			isList := prefix == "-" || prefix == "+" || prefix == "*" ||
				(len(prefix) > 1 && strings.ContainsAny(prefix[len(prefix)-1:], ".)") && strings.Trim(prefix[:len(prefix)-1], "0123456789") == "")
			if isList {
				after := cur[n:]
				ws := len(after) - len(strings.TrimLeft(after, " \t"))
				col += n + ws
				if quotes == 0 {
					preQuoteIndent = col
				} else {
					postQuoteIndent = col
				}
				cur = after[ws:]
				continue
			}
		}
		break
	}
	return cur, quotes, preQuoteIndent, postQuoteIndent
}

func fenceStartMeta(line string) (fenceMeta, bool) {
	rest, quotes, preQuoteIndent, postQuoteIndent := peelContainer(line)
	if !strings.HasPrefix(rest, "```") && !strings.HasPrefix(rest, "~~~") {
		return fenceMeta{}, false
	}
	n := len(rest) - len(strings.TrimLeft(rest, rest[:1]))
	if strings.TrimSpace(rest[n:]) != "deepui" {
		return fenceMeta{}, false
	}
	return fenceMeta{
		marker:          rest[:n],
		quotes:          quotes,
		preQuoteIndent:  preQuoteIndent,
		postQuoteIndent: postQuoteIndent,
	}, true
}

func fenceStart(s string) string {
	m, ok := fenceStartMeta(s)
	if !ok {
		return ""
	}
	return m.marker
}

func normalizedLines(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func hasDeepFence(text string) bool {
	for s := range strings.SplitSeq(normalizedLines(text), "\n") {
		if fenceStart(s) != "" {
			return true
		}
	}
	return false
}

// closingFenceMatches verifies that a closing fence line stays inside the
// same blockquote depth and (for list-item fences) satisfies list continuation
// indentation rather than matching an outer column-0 fence.
func closingFenceMatches(line string, open fenceMeta) bool {
	if open.preQuoteIndent > 0 {
		leadIndent := len(line) - len(strings.TrimLeft(line, " \t"))
		if leadIndent < open.preQuoteIndent {
			return false
		}
	}
	cur := line
	quotes := 0
	for {
		trimmed := strings.TrimLeft(cur, " \t")
		if strings.HasPrefix(trimmed, ">") {
			quotes++
			cur = trimmed[1:]
			if strings.HasPrefix(cur, " ") || strings.HasPrefix(cur, "\t") {
				cur = cur[1:]
			}
			continue
		}
		break
	}
	if quotes != open.quotes {
		return false
	}
	if open.postQuoteIndent > 0 {
		indent := len(cur) - len(strings.TrimLeft(cur, " \t"))
		if indent < open.postQuoteIndent {
			return false
		}
	}
	trim := strings.TrimSpace(cur)
	return strings.HasPrefix(trim, open.marker) && strings.Trim(trim, open.marker[:1]) == ""
}

// Identify a block by its ordinal, so adding introductory prose to the
// final response doesn't reset the reader's point selection. The closing
// delimiter must be immediately after the lines consumed by this block.
func fenceSlot(text string, line int, code string) int {
	if line <= 0 {
		return 0
	}
	remaining := strings.Count(code, "\n")
	if code != "" && !strings.HasSuffix(code, "\n") {
		remaining++
	}
	var open fenceMeta
	ordinal := 0
	for s := range strings.SplitSeq(normalizedLines(text), "\n") {
		line--
		if line >= 0 {
			m, ok := fenceStartMeta(s)
			if ok {
				ordinal++
			}
			if line == 0 {
				if !ok {
					return 0
				}
				open = m
			}
			continue
		}
		if remaining > 0 {
			remaining--
			continue
		}
		if closingFenceMatches(s, open) {
			return ordinal
		}
		return 0
	}
	return 0
}

type closedFence struct {
	slot int
	code string
}

// scanClosedDeepFences finds all closed deepui fences in document order so
// stream-to-final reconciliation can match cards in one pass without aliasing.
func scanClosedDeepFences(text string) []closedFence {
	lines := strings.Split(normalizedLines(text), "\n")
	var out []closedFence
	ordinal := 0
	for i := 0; i < len(lines); i++ {
		meta, ok := fenceStartMeta(lines[i])
		if !ok {
			continue
		}
		ordinal++
		var body []string
		closed := false
		for j := i + 1; j < len(lines); j++ {
			if closingFenceMatches(lines[j], meta) {
				closed = true
				i = j
				break
			}
			body = append(body, stripFenceBodyPrefix(lines[j], meta))
		}
		if closed {
			code := strings.Join(body, "\n")
			if len(body) > 0 {
				code += "\n"
			}
			out = append(out, closedFence{slot: ordinal, code: code})
		}
	}
	return out
}

func stripFenceBodyPrefix(line string, open fenceMeta) string {
	cur := line
	if open.preQuoteIndent > 0 {
		stripped := 0
		for stripped < open.preQuoteIndent && len(cur) > 0 && (cur[0] == ' ' || cur[0] == '\t') {
			cur = cur[1:]
			stripped++
		}
	}
	for range open.quotes {
		cur = strings.TrimLeft(cur, " \t")
		if strings.HasPrefix(cur, ">") {
			cur = cur[1:]
			if strings.HasPrefix(cur, " ") {
				cur = cur[1:]
			}
		}
	}
	if open.postQuoteIndent > 0 {
		stripped := 0
		for stripped < open.postQuoteIndent && len(cur) > 0 && (cur[0] == ' ' || cur[0] == '\t') {
			cur = cur[1:]
			stripped++
		}
	}
	return cur
}

// reconcileRowCards updates r.cards in one deterministic pass: existing cards
// are grouped by source in ascending slot order so prepending or shifting
// blocks preserves each card's interactive state in order without aliasing.
func reconcileRowCards(r *row, text string) {
	if r.reconciledText == text && r.cards != nil {
		return
	}
	r.reconciledText = text
	fences := scanClosedDeepFences(text)
	old := r.cards
	oldSlots := make([]int, 0, len(old))
	for k := range old {
		oldSlots = append(oldSlots, k)
	}
	slices.Sort(oldSlots)
	queues := make(map[string][]*cardView, len(old))
	for _, k := range oldSlots {
		if v := old[k]; v != nil {
			queues[v.src] = append(queues[v.src], v)
		}
	}
	next := make(map[int]*cardView, len(fences))
	for _, f := range fences {
		if q := queues[f.code]; len(q) > 0 {
			next[f.slot] = q[0]
			queues[f.code] = q[1:]
		}
	}
	r.cards = next
}

func (a *workspace) deepFence(p *sheet, r *row, b *markdown.CodeBlockView) {
	type phase struct {
		code    string
		waiting bool
		slot    int
		text    string
	}
	ui.DynamicOn(func() phase {
		// Do not reparse a growing incomplete expression on every token.
		if b.Open() && !r.done.Get() {
			return phase{waiting: true}
		}
		src := b.Code()
		if len(src) > deepview.MaxBytes {
			return phase{code: src}
		}
		full := r.live.Peek()
		return phase{code: src, slot: fenceSlot(full, b.SourceLine(), src), text: full}
	}, func(state phase) {
		if state.waiting {
			ui.Row().Style(s.Padding(15), s.Background(side), s.Gap(8), s.Radius(8)).Children(func() {
				ui.Text("正在接收数据视图…").Style(muted, s.FontSize(13))
			})
			return
		}
		fallback := func() {
			if r.filter != nil && r.filter(state.code) != state.code {
				// Never pass unredacted code containing secrets to DefaultCodeBlock.
				ui.Column().Style(s.Width(s.Fill), s.Padding(12), s.Background(side), s.Radius(8)).Children(func() {
					ui.Text(r.filter(state.code)).Style(s.Font(mono), s.FontSize(13)).Selectable()
				})
				return
			}
			markdown.DefaultCodeBlock(b)
		}
		if state.slot == 0 {
			fallback()
			return
		}
		reconcileRowCards(r, state.text)
		slot := state.slot
		v := r.cards[slot]
		if v == nil || v.src != state.code {
			card, err := deepview.Parse(state.code)
			// Fenced blocks in prose are display-only; interactive/input forms must go through ask_view.
			if err != nil || card.Interactive || len(card.InputNodes()) > 0 || !card.Visible(r.filter) {
				fallback()
				return
			}
			v = newCard(card, state.code)
			v.redact = r.filter
			if r.vmGeneration > 0 {
				v.snapshotGen = r.vmGeneration
				if p != nil && p.generation != nil && p.generation.Peek() > r.vmGeneration {
					v.snapshotOnly = true
				}
			} else if p != nil && p.generation != nil {
				v.snapshotGen = max(1, p.generation.Peek())
			}
			r.cards[slot] = v
		}
		a.drawCard(p, v, func() string { return state.code })
	})
}

func (a *workspace) drawCard(p *sheet, v *cardView, source func() string) {
	if v == nil || v.card == nil {
		return
	}
	if v.snapshotGen == 0 && !v.snapshotOnly && p != nil && p.generation != nil {
		v.snapshotGen = max(1, p.generation.Peek())
	}
	// Single visual boundary: all inner Deep View nodes render flat inside this
	// single container so rich views have at most ONE necessary visual border.
	ui.Column().Label(v.safe(v.card.AccessibleText())).Style(
		s.Width(s.Fill), s.MinWidth(0), s.Padding(12, 14),
		s.Background(side), s.BorderWidth(1), s.BorderColor(s.Palette.Border),
		s.Gap(10), s.Radius(8),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(v.safe(v.card.Title)).Style(s.Grow(1), s.MinWidth(0), s.FontWeight(s.Semibold), s.FontSize(15)).Selectable()
			ui.DynamicOn(func() string { return v.snapshotBadge(p) }, func(badge string) {
				if badge == "" {
					return
				}
				ui.Text(badge).Unselectable().
					Tooltip("此视图展示捕获时的静态数据快照，不会绑定或读取当前活 VM 中的同名变量").
					Style(s.FontSize(11), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Warning), s.NoWrap(true))
			})
			ui.DynamicOn(v.raw.Get, func(raw bool) {
				label := "查看原文"
				if raw {
					label = "返回视图"
				}
				action("braces", label, label, func() { flip(v.raw) }).KeepFocus()
			})
		})
		ui.DynamicOn(v.raw.Get, func(raw bool) {
			if raw {
				ui.Text(func() string { return v.redactText(source()) }).Style(s.Font(mono), s.FontSize(13)).Selectable()
				return
			}
			a.drawNode(p, v, &v.card.View)
		})
	})
}

func (a *workspace) drawNode(p *sheet, v *cardView, n *deepview.Node) {
	switch n.Type {
	case "row", "stack":
		// Keep narrow windows readable. Larger data components always use
		// the available column and scroll horizontally inside their table.
		horizontal := n.Type == "row" && len(n.Children) <= 3
		for _, child := range n.Children {
			horizontal = horizontal && (child.Type == "metric" || child.Type == "text" || child.Type == "badge")
		}
		children := func(row bool) {
			if row {
				ui.Row().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(12)).Children(func() {
					for i := range n.Children {
						ui.Column().Style(s.MinWidth(0), s.Grow(1), s.Width(0), s.Gap(4)).Children(func() { a.drawNode(p, v, &n.Children[i]) })
					}
				})
				return
			}
			ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(10)).Children(func() {
				for i := range n.Children {
					ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(4)).Children(func() { a.drawNode(p, v, &n.Children[i]) })
				}
			})
		}
		if horizontal {
			ui.DynamicOn(a.narrow, func(narrow bool) { children(!narrow) })
		} else {
			children(false)
		}
	case "tabs":
		st := v.state(n)
		ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(8)).Children(func() {
			ui.Row().Style(s.Gap(6)).Children(func() {
				for i := range n.Children {
					idx := i
					label := n.Children[i].Label
					ui.Button(label).OnClick(func() { st.tab.Set(idx) }).KeepFocus().Style(s.FontSize(13), s.Padding(4, 10))
				}
			})
			ui.DynamicOn(st.tab.Get, func(idx int) {
				if idx < 0 || idx >= len(n.Children) {
					idx = 0
				}
				a.drawNode(p, v, &n.Children[idx])
			})
		})
	case "metric":
		// Flat inside the card's single visual boundary (no nested inner card box).
		ui.Column().Style(s.Padding(4, 2), s.Gap(2), s.Width(s.Fill)).Children(func() {
			kit.Muted(n.Label).Style(s.FontSize(12))
			ui.Row().Style(s.Gap(5), s.Align(s.Center)).Children(func() {
				ui.Text(deepview.Text(n.Value)).Style(s.FontSize(22), s.FontWeight(s.Bold), s.TextColor(ink), s.MinWidth(0)).Selectable()
				if n.Unit != "" {
					kit.Muted(n.Unit).Style(s.FontSize(13))
				}
			})
		})
	case "progress":
		pct := float64(0)
		if n.Percent != nil {
			pct = *n.Percent
		} else if val, ok := n.Value.(float64); ok && n.Max != nil && *n.Max > 0 {
			pct = min(100, max(0, (val / *n.Max)*100))
		}
		label := n.Label
		if label == "" {
			label = "进度"
		}
		// Flat inside the card's single visual boundary.
		ui.Column().Style(s.Padding(4, 0), s.Gap(6), s.Width(s.Fill)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				ui.Text(label).Style(s.FontSize(13), s.FontWeight(s.Semibold))
				ui.Spacer()
				ui.Text(fmt.Sprintf("%.0f%%", pct)).Style(s.Font(mono), s.FontSize(13), muted)
			})
			feedback.ProgressBar(label, pct/100).Style(s.Width(s.Fill))
		})
	case "table":
		a.cardTable(p, v, *n, v.state(n))
	case "chart":
		a.cardChart(p, v, n)
	case "callout":
		accentColor := ink
		switch n.Tone {
		case "warn":
			accentColor = s.Palette.Warning
		case "bad":
			accentColor = s.Palette.Danger
		case "good":
			accentColor = s.Palette.Success
		}
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(8), s.Padding(2, 0)).Children(func() {
			ui.Box().Unselectable().Style(s.Width(2), s.AlignSelf(s.Stretch), s.Background(accentColor), s.Radius(1), s.Shrink(0))
			ui.Text(deepview.Text(n.Text)).Style(s.Grow(1), s.MinWidth(0), s.FontSize(13)).Selectable()
		})
	case "badge":
		ui.Text(deepview.Text(n.Text)).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(ink)).Selectable()
	default:
		t := ui.Text(deepview.Text(n.Text)).Selectable()
		if n.Tone == "muted" {
			t.Style(muted)
		}
	}
	if n.Caption != "" {
		ui.Text(n.Caption).Style(s.FontSize(12), muted).Selectable()
	}
}

func (a *workspace) cardChart(p *sheet, v *cardView, n *deepview.Node) {
	st := v.state(n)
	ui.DynamicOn(st.tabular.Get, func(table bool) {
		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
			ui.Text(func() string {
				i := st.point.Get()
				if i >= 0 && i < len(n.Categories) {
					return v.safe(pointText(n, i))
				}
				return fmt.Sprintf("%d 个分类 · %d 组数据", len(n.Categories), len(n.Series))
			}).Style(s.Grow(1), s.MinWidth(0), s.FontSize(13), s.TextColor(quiet))
			if !table {
				ui.DynamicOn(st.expanded.Get, func(expanded bool) {
					glyph := "plus"
					zoomLabel := "放大图表"
					if expanded {
						glyph = "minus"
						zoomLabel = "还原尺寸"
					}
					action(glyph, zoomLabel, zoomLabel, func() { flip(st.expanded) }).KeepFocus()
				})
			}
			label := "查看数据"
			if table {
				label = "返回图表"
			}
			action("braces", label, label, func() { flip(st.tabular) }).KeepFocus()
		})
		if table {
			a.cardTable(p, v, n.Table(), st)
			return
		}
		label := v.card.Title
		if n.Label != "" {
			label = n.Label
		}
		ss := make([]chart.Series, len(n.Series))
		for i, series := range n.Series {
			ss[i] = chart.Series{Name: series.Name, Values: series.Values}
		}
		// Render directly inside the card's single visual boundary (no inner card box).
		ui.DynamicOn(st.expanded.Get, func(expanded bool) {
			height := float32(214)
			if expanded {
				height = 380
			}
			opts := chart.LineOptions{Height: height}
			if n.Unit != "" {
				opts.Format = "%g " + strings.ReplaceAll(n.Unit, "%", "%%")
			}
			ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Padding(4, 0)).Children(func() {
				switch {
				case n.Kind == "bar" || len(n.Categories) == 1:
					chart.GroupedBars(label, n.Categories, ss, st.point, opts).Style(s.Width(s.Fill))
				case n.Kind == "area":
					chart.Area(label, n.Categories, ss, st.point, opts).Style(s.Width(s.Fill))
				default:
					chart.Line(label, n.Categories, ss, st.point, opts).Style(s.Width(s.Fill))
				}
			})
		})
		ui.Row().Style(s.Gap(4), s.Align(s.Center)).Children(func() {
			step := func(delta int) {
				i := st.point.Peek()
				if i < 0 {
					if delta < 0 {
						i = 0
					} else {
						i = -1
					}
				}
				st.point.Set((i + delta + len(n.Categories)) % len(n.Categories))
			}
			action("arrow-left", "上一个数据点", "", func() { step(-1) })
			action("chevron-right", "下一个数据点", "", func() { step(1) })
			ui.Spacer()
			if p != nil && p.win != nil && p.win.Doro() != nil {
				action("pencil-line", "追问数据点", "追问这个点", func() {
					i := st.point.Peek()
					if i >= 0 && i < len(n.Categories) {
						title := v.card.Title
						if n.Label != "" && n.Label != title {
							title += " · " + n.Label
						} else if n.ID != "" {
							title += " · " + n.ID
						}
						detail := v.safe(pointText(n, i))
						snapTag := v.snapshotCitationTag(p)
						line := v.safe("请分析图表《" + title + "》中的数据点「" + pointText(n, i) + "」。")
						if snapTag != "" {
							line = v.safe("请分析" + snapTag + "图表《" + title + "》中的数据点「" + pointText(n, i) + "」。")
						}
						a.askAboutDataElement(p, draftCitation{
							Kind:        "chart",
							Title:       v.safe(title),
							Detail:      detail,
							SnapshotTag: snapTag,
							Line:        line,
						})
					}
				}).KeepFocus().Disabled(func() bool { return st.point.Get() < 0 || p.ended.Get() })
			}
		})
	})
}

func (v *cardView) safe(text string) string {
	if v.redact != nil && v.redact(text) != text {
		return "内容已隐藏"
	}
	return text
}

func (v *cardView) redactText(text string) string {
	if v.redact != nil {
		return v.redact(text)
	}
	return text
}

func pointText(n *deepview.Node, i int) string {
	var items []string
	for _, s := range n.Series {
		items = append(items, s.Name+" "+deepview.FormatValueUnit(s.Values[i], n.Unit))
	}
	return n.Categories[i] + " · " + strings.Join(items, "，")
}

func tableRowSummary(n deepview.Node, rowIdx int) string {
	if rowIdx < 0 || rowIdx >= len(n.Rows) {
		return ""
	}
	row := n.Rows[rowIdx]
	var parts []string
	for j, col := range n.Columns {
		if j < len(row) {
			parts = append(parts, col.Label+" "+deepview.Text(row[j]))
		}
	}
	return strings.Join(parts, "，")
}

// Follow-up is an editable AI draft attachment. Never auto-send and never
// overwrite the JS draft. When the sheet currently lacks input turn (running
// execution or active IME composition), queue the follow-up cleanly until
// input turn returns.
func (a *workspace) askAboutPoint(p *sheet, question string) {
	question = strings.TrimSpace(question)
	if question == "" {
		return
	}
	a.askAboutDataElement(p, draftCitation{
		Kind:   "chart",
		Detail: question,
		Line:   question,
	})
}

func (a *workspace) askAboutDataElement(p *sheet, cite draftCitation) {
	if a.closed.Load() || p == nil || a.active() != p || p.ended.Peek() || p.win == nil || p.win.Doro() == nil {
		return
	}
	cite.Line = strings.TrimSpace(cite.Line)
	if cite.Line == "" {
		return
	}
	if cite.ID == "" {
		cite.ID = nextCitationID()
	}
	composing := false
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		composing = true
	}
	if p.run.Peek() != nil || composing {
		p.pendingFollowups.Set(append(slices.Clone(p.pendingFollowups.Peek()), cite.Line))
		p.queuePendingCitation(cite)
		return
	}
	// Preserve chronological order if any follow-ups were queued earlier.
	question := cite.Line
	pendingCites := p.takePendingCitations()
	if queued := p.pendingFollowups.Peek(); len(queued) > 0 {
		p.pendingFollowups.Set(nil)
		question = strings.Join(append(slices.Clone(queued), cite.Line), "\n")
	}
	a.applyFollowupToAIDraft(p, question, append(pendingCites, cite))
}

func (a *workspace) flushPendingFollowups(p *sheet) {
	if a.closed.Load() || p == nil || p.run.Peek() != nil || p.ended.Peek() || p.win == nil || p.win.Doro() == nil {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return
	}
	queued := p.pendingFollowups.Peek()
	if len(queued) == 0 {
		return
	}
	p.pendingFollowups.Set(nil)
	cites := p.takePendingCitations()
	a.applyFollowupToAIDraft(p, strings.Join(queued, "\n"), cites)
}

func (a *workspace) applyFollowupToAIDraft(p *sheet, question string, cites []draftCitation) {
	if !p.ai.Peek() {
		p.toggleMode()
	}
	if !p.ai.Peek() {
		return
	}
	text := p.draft.String()
	if p.pos < len(p.history) && text == p.history[p.pos] {
		text = p.saved
	}
	if text != "" {
		text += "\n"
	}
	p.draft.Set(text + question)
	for _, c := range cites {
		p.addDraftCitation(c)
	}
	if st := p.editors[p.draft]; st != nil {
		st.Select(p.draft.Len(), p.draft.Len())
	}
	p.pos = len(p.history)
	if a.active() == p {
		a.bottom()
		a.c.Post(a.focus)
	} else if p.list != nil && p.list.Valid() {
		p.list.ScrollToEnd()
	}
}

func sortedRows(n deepview.Node, order ui.SortOrder) []int {
	indices := make([]int, len(n.Rows))
	for i := range indices {
		indices[i] = i
	}
	k := slices.IndexFunc(n.Columns, func(c deepview.Column) bool { return c.Key == order.Column })
	if k >= 0 && n.Sortable {
		slices.SortStableFunc(indices, func(i, j int) int {
			a, b := n.Rows[i][k], n.Rows[j][k]
			x, ok := a.(float64)
			y, also := b.(float64)
			var c int
			switch {
			case ok && also:
				c = cmp.Compare(x, y)
			case ok:
				c = -1
			case also:
				c = 1
			default:
				c = strings.Compare(deepview.Text(a), deepview.Text(b))
			}
			if order.Descending {
				return -c
			}
			return c
		})
	}
	return indices
}

func (a *workspace) cardTable(p *sheet, v *cardView, n deepview.Node, st *cardControls) {
	label := v.card.Title
	cols := make([]ui.TableColumn, len(n.Columns))
	for j, c := range n.Columns {
		cols[j] = ui.TableColumn{ID: c.Key, Title: c.Label, MinWidth: 96, Sortable: n.Sortable}
	}
	pageSize := n.PageSize
	totalPages := 1
	if pageSize > 0 && len(n.Rows) > pageSize {
		totalPages = (len(n.Rows) + pageSize - 1) / pageSize
	}
	items := func() []int {
		all := sortedRows(n, st.sort.Get())
		if pageSize <= 0 || len(all) <= pageSize {
			return all
		}
		pg := st.page.Get()
		if pg < 0 {
			pg = 0
		}
		if pg >= totalPages {
			pg = totalPages - 1
		}
		start := pg * pageSize
		end := min(len(all), start+pageSize)
		return all[start:end]
	}
	visibleCount := len(n.Rows)
	if pageSize > 0 && pageSize < visibleCount {
		visibleCount = pageSize
	}
	opts := data.DataTableOptions[int]{Height: float32(50 + min(7, visibleCount)*36), Empty: "没有数据", Layout: st.layout}
	if n.Sortable {
		opts.Sort = st.sort
	}
	data.DataTable(label, items, func(i int) int { return i }, cols, func(i, j int) {
		rowIdx := i
		cellText := deepview.Text(n.Rows[i][j])
		ui.ButtonBase().KeepFocus().Label(cellText).OnClick(func() {
			st.selectedRow.Set(rowIdx)
		}).Style(
			s.Width(s.Fill), s.MinWidth(0), s.Padding(2, 0), s.Justify(s.Start),
			s.When(func() bool { return st.selectedRow.Get() == rowIdx }, s.Of(s.TextColor(pink), s.FontWeight(s.Semibold))),
		).Children(func() {
			ui.Text(cellText).Style(s.MinWidth(0), s.NoWrap(true), s.FontSize(13))
		})
	}, opts).Style(s.Width(s.Fill))
	ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
		ui.Text(func() string {
			sel := st.selectedRow.Get()
			if sel >= 0 && sel < len(n.Rows) {
				return "已选行：" + v.safe(tableRowSummary(n, sel))
			}
			return fmt.Sprintf("%d 行", len(n.Rows))
		}).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12), muted)
		if totalPages > 1 {
			action("arrow-left", "上一页", "", func() {
				if cur := st.page.Peek(); cur > 0 {
					st.page.Set(cur - 1)
				}
			}).KeepFocus().Disabled(func() bool { return st.page.Get() <= 0 })
			ui.Text(func() string {
				return fmt.Sprintf("%d / %d", st.page.Get()+1, totalPages)
			}).Style(s.FontSize(12), muted)
			action("chevron-right", "下一页", "", func() {
				if cur := st.page.Peek(); cur < totalPages-1 {
					st.page.Set(cur + 1)
				}
			}).KeepFocus().Disabled(func() bool { return st.page.Get() >= totalPages-1 })
		}
		if p != nil && p.win != nil && p.win.Doro() != nil {
			action("pencil-line", "追问表格行", "追问此行", func() {
				sel := st.selectedRow.Peek()
				if sel >= 0 && sel < len(n.Rows) {
					title := v.card.Title
					if n.Label != "" && n.Label != title {
						title += " · " + n.Label
					}
					summary := v.safe(tableRowSummary(n, sel))
					snapTag := v.snapshotCitationTag(p)
					line := v.safe("请分析表格《" + title + "》中的数据行「" + tableRowSummary(n, sel) + "」。")
					if snapTag != "" {
						line = v.safe("请分析" + snapTag + "表格《" + title + "》中的数据行「" + tableRowSummary(n, sel) + "」。")
					}
					a.askAboutDataElement(p, draftCitation{
						Kind:        "table",
						Title:       v.safe(title),
						Detail:      summary,
						SnapshotTag: snapTag,
						Line:        line,
					})
				}
			}).KeepFocus().Disabled(func() bool { return st.selectedRow.Get() < 0 || p.ended.Get() })
		}
		action("copy", "复制为 Markdown 表格", "复制表格", func() {
			out := tableText(n, st.sort.Peek(), st.layout.Peek())
			a.c.WriteClipboard(v.safe(out))
		}).KeepFocus()
	})
}

// The desktop advertises an output convention, not another tool. Models can
// build a card or structured form from existing JS bindings inside their normal approved turn.
const viewPrompt = `The doro desktop renders optional native Deep View cards and structured interactive forms inside run_code.
- Display a chart, table, metric, progress, or tabs card non-blockingly via show_view({title:"...", view:{...}}) or return ({deepui:{title:"...",view:{...}}}) using existing JS arrays (never re-type large arrays).
- Ask structured questions or multi-field forms via await ask_view({title:"...", view:{type:"stack", children:[{type:"choice", id:"env", label:"Env", options:[{label:"Staging",value:"staging"},{label:"Prod",value:"prod"}]}, {type:"number", id:"n", label:"Count", value:2, min:1, max:10}, {type:"toggle", id:"ok", label:"Confirm"}, {type:"input", id:"note", label:"Note"}, {type:"submit", id:"go", label:"Submit"}]}}). ask_view blocks until the user submits and returns a validated JS object {id, action, values, selected?}.
- For a short illustrative display card in prose use a fenced deepui block containing one statement per line, e.g. root = Chart("bar",["A","B"],[Series("Count",[3,4])]). No HTML or scripts in cards. Keep ordinary answers in text; don't repeat a rendered card.`

// Preserve the user's visible order without mutating the source snapshot.
func tableText(n deepview.Node, sort ui.SortOrder, layout ui.TableLayout) string {
	out := deepview.Node{Type: "table"}
	order := make([]int, 0, len(n.Columns))
	for _, id := range layout.Order {
		for j, col := range n.Columns {
			if col.Key == id && !slices.Contains(order, j) {
				order = append(order, j)
			}
		}
	}
	for j := range n.Columns {
		if !slices.Contains(order, j) {
			order = append(order, j)
		}
	}
	for _, j := range order {
		out.Columns = append(out.Columns, n.Columns[j])
	}
	for _, i := range sortedRows(n, sort) {
		row := make([]any, len(order))
		for k, j := range order {
			row[k] = n.Rows[i][j]
		}
		out.Rows = append(out.Rows, row)
	}
	return out.Markdown()
}

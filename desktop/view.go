package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/chart"
	"github.com/ELY-Open-Source/CrychicUI/data"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/klarkxy/doro/desktop/internal/deepview"
)

// One card belongs to one immutable result or one fenced block. The list
// can unmount its rows at any time. Local choices survive that virtualization.
type cardView struct {
	card     *deepview.Card
	src      string
	raw      *ui.Signal[bool]
	redact   func(string) string
	controls map[*deepview.Node]*cardControls
}

type cardControls struct {
	tabular *ui.Signal[bool]
	point   *ui.Signal[int]
	sort    *ui.Signal[ui.SortOrder]
	layout  *ui.Signal[ui.TableLayout]
}

func newCard(c *deepview.Card, src string) *cardView {
	return &cardView{card: c, src: src, raw: ui.NewSignal(false), controls: map[*deepview.Node]*cardControls{}}
}

func (v *cardView) state(n *deepview.Node) *cardControls {
	if st := v.controls[n]; st != nil {
		return st
	}
	st := &cardControls{tabular: ui.NewSignal(false), point: ui.NewSignal(-1), sort: ui.NewSignal(ui.SortOrder{}), layout: ui.NewSignalFunc(ui.TableLayout{}, ui.TableLayout.Equal)}
	v.controls[n] = st
	return st
}

func (p *sheet) resultCard(v any) *cardView {
	c, err := deepview.FromResult(v)
	if err != nil || !c.Visible(p.redact) {
		return nil
	}
	view := newCard(c, "")
	view.redact = p.redact
	return view
}

func fenceStart(s string) string {
	trim := strings.TrimLeft(s, " \t>")
	// Markdown allows a fence immediately after a list marker.
	if n := strings.IndexAny(trim, " \t"); n > 0 {
		prefix := trim[:n]
		if prefix == "-" || prefix == "+" || prefix == "*" || (len(prefix) > 1 && strings.ContainsAny(prefix[len(prefix)-1:], ".)") && strings.Trim(prefix[:len(prefix)-1], "0123456789") == "") {
			trim = strings.TrimLeft(trim[n:], " \t")
		}
	}
	if !strings.HasPrefix(trim, "```") && !strings.HasPrefix(trim, "~~~") {
		return ""
	}
	n := len(trim) - len(strings.TrimLeft(trim, trim[:1]))
	if strings.TrimSpace(trim[n:]) != "deepui" {
		return ""
	}
	return trim[:n]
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
	var marker string
	quotes := 0
	ordinal := 0
	for s := range strings.SplitSeq(normalizedLines(text), "\n") {
		line--
		if line >= 0 {
			marker = fenceStart(s)
			if marker != "" {
				ordinal++
			}
			if line == 0 {
				if marker == "" {
					return 0
				}
				quotes = strings.Count(s[:len(s)-len(strings.TrimLeft(s, " \t>"))], ">")
			}
			continue
		}
		if remaining > 0 {
			remaining--
			continue
		}
		if strings.Count(s[:len(s)-len(strings.TrimLeft(s, " \t>"))], ">") != quotes {
			return 0
		}
		trim := strings.TrimSpace(strings.TrimLeft(s, " \t>"))
		if strings.HasPrefix(trim, marker) && strings.Trim(trim, marker[:1]) == "" {
			return ordinal
		}
		return 0
	}
	return 0
}

func (a *workspace) deepFence(p *sheet, r *row, b *markdown.CodeBlockView) {
	type phase struct {
		code    string
		waiting bool
		slot    int
	}
	ui.DynamicOn(func() phase {
		// Do not reparse a growing incomplete expression on every token.
		if b.Open() && !r.done.Get() {
			return phase{waiting: true}
		}
		src := b.Code()
		if len(src) > deepview.MaxBytes {
			return phase{}
		}
		return phase{code: src, slot: fenceSlot(r.live.Peek(), b.SourceLine(), src)}
	}, func(state phase) {
		if state.waiting {
			ui.Row().Style(s.Padding(15), s.Background(side), s.Gap(8), s.Radius(8)).Children(func() {
				ui.Text("正在接收数据视图…").Style(muted, s.FontSize(13))
			})
			return
		}
		if state.slot == 0 {
			markdown.DefaultCodeBlock(b)
			return
		}
		line := state.slot
		if r.cards == nil {
			r.cards = map[int]*cardView{}
		}
		v := r.cards[line]
		if v != nil && v.src != state.code {
			// A provider may finalize streamed parts in a different order.
			// Move matching state, keeping a separate instance per block.
			for old, other := range r.cards {
				if other != nil && other.src == state.code {
					r.cards[line], r.cards[old] = other, v
					v = other
					break
				}
			}
		}
		if v == nil || v.src != state.code {
			card, err := deepview.Parse(state.code)
			if err != nil || !card.Visible(r.filter) {
				markdown.DefaultCodeBlock(b)
				return
			}
			v = newCard(card, state.code)
			v.redact = r.filter
			r.cards[line] = v
		}
		a.drawCard(p, v, func() string { return state.code })
	})
}

func (a *workspace) drawCard(p *sheet, v *cardView, source func() string) {
	ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Padding(14), s.Background(side), s.Gap(12), s.Radius(10)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			ui.Text(v.card.Title).Style(s.Grow(1), s.MinWidth(0), s.FontWeight(s.Semibold), s.FontSize(16)).Selectable()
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
				ui.Text(source).Style(s.Font(mono), s.FontSize(13)).Selectable()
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
				ui.Row().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(10)).Children(func() {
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
	case "metric":
		ui.Column().Style(s.Background(surface), s.Radius(7), s.Padding(12), s.Gap(3), s.Width(s.Fill)).Children(func() {
			kit.Muted(n.Label).Style(s.FontSize(13))
			ui.Row().Style(s.Gap(5), s.Align(s.Center)).Children(func() {
				ui.Text(deepview.Text(n.Value)).Style(s.FontSize(24), s.FontWeight(s.Bold), s.TextColor(ink), s.MinWidth(0)).Selectable()
				if n.Unit != "" {
					kit.Muted(n.Unit).Style(s.FontSize(13))
				}
			})
		})
	case "table":
		a.cardTable(v, *n, v.state(n))
	case "chart":
		a.cardChart(p, v, n)
	default:
		t := ui.Text(deepview.Text(n.Text)).Selectable()
		if n.Type == "badge" || n.Type == "callout" {
			t.Style(s.Background(surface), s.TextColor(ink), s.Radius(6), s.Padding(8))
		}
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
			label := "查看数据"
			if table {
				label = "返回图表"
			}
			action("braces", label, label, func() { flip(st.tabular) }).KeepFocus()
		})
		if table {
			a.cardTable(v, n.Table(), st)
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
		opts := chart.LineOptions{Height: 214}
		if n.Unit != "" {
			opts.Format = "%g " + strings.ReplaceAll(n.Unit, "%", "%%")
		}
		ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Background(surface), s.Radius(7), s.Padding(10)).Children(func() {
			switch {
			case n.Kind == "bar" || len(n.Categories) == 1:
				chart.GroupedBars(label, n.Categories, ss, st.point, opts).Style(s.Width(s.Fill))
			case n.Kind == "area":
				chart.Area(label, n.Categories, ss, st.point, opts).Style(s.Width(s.Fill))
			default:
				chart.Line(label, n.Categories, ss, st.point, opts).Style(s.Width(s.Fill))
			}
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
			if p.win.Doro() != nil {
				action("pencil-line", "追问数据点", "追问这个点", func() {
					i := st.point.Peek()
					if i >= 0 && i < len(n.Categories) {
						title := v.card.Title
						if n.Label != "" && n.Label != title {
							title += " · " + n.Label
						} else if n.ID != "" {
							title += " · " + n.ID
						}
						a.askAboutPoint(p, v.safe("请分析图表《"+title+"》中的数据点「"+pointText(n, i)+"」。"))
					}
				}).KeepFocus().Disabled(func() bool { return st.point.Get() < 0 || p.run.Get() != nil || p.ended.Get() })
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

func pointText(n *deepview.Node, i int) string {
	var items []string
	for _, s := range n.Series {
		items = append(items, s.Name+" "+deepview.Text(s.Values[i])+n.Unit)
	}
	return n.Categories[i] + " · " + strings.Join(items, "，")
}

// Follow-up is an editable draft. Never submit code or a model request.
func (a *workspace) askAboutPoint(p *sheet, question string) {
	if a.closed.Load() || a.active() != p || p.run.Peek() != nil || p.ended.Peek() || p.win.Doro() == nil {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return
	}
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
	if st := p.editors[p.draft]; st != nil {
		st.Select(p.draft.Len(), p.draft.Len())
	}
	p.pos = len(p.history)
	a.bottom()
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

func (a *workspace) cardTable(v *cardView, n deepview.Node, st *cardControls) {
	label := v.card.Title
	cols := make([]ui.TableColumn, len(n.Columns))
	for j, c := range n.Columns {
		cols[j] = ui.TableColumn{ID: c.Key, Title: c.Label, MinWidth: 96, Sortable: n.Sortable}
	}
	items := func() []int { return sortedRows(n, st.sort.Get()) }
	opts := data.DataTableOptions[int]{Height: float32(50 + min(7, len(n.Rows))*36), Empty: "没有数据", Layout: st.layout}
	if n.Sortable {
		opts.Sort = st.sort
	}
	data.DataTable(label, items, func(i int) int { return i }, cols, func(i, j int) {
		ui.Text(deepview.Text(n.Rows[i][j])).Style(s.MinWidth(0), s.NoWrap(true), s.FontSize(13))
	}, opts).Style(s.Width(s.Fill))
	ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
		kit.Muted(fmt.Sprintf("%d 行", len(n.Rows))).Style(s.FontSize(12))
		ui.Spacer()
		action("copy", "复制为 Markdown 表格", "复制表格", func() {
			out := tableText(n, st.sort.Peek(), st.layout.Peek())
			a.c.WriteClipboard(v.safe(out))
		}).KeepFocus()
	})
}

// The desktop advertises an output convention, not another tool. Models can
// build a card from existing JS bindings inside their normal approved turn.
const viewPrompt = `The doro desktop renders optional native Deep View cards. When asked for a plot or table from window data, use the existing run_code tool and return a plain JS expression, for example ({deepui:{title:"Trend",view:{type:"chart",kind:"line",categories:days,series:[{name:"Visits",values:visits}]}}}). Use existing arrays, not a transcript of the data. Chart kinds: line, area, bar. Tables: {type:"table",columns:[{key:"x",label:"Day"}],rows:[[1],[2]],sortable:true}. Metrics: {type:"metric",label:"Total",value:42}. For a short illustrative card in prose use a fenced deepui block containing one statement per line, e.g. root = Chart("bar",["A","B"],[Series("Count",[3,4])]). No HTML or scripts in cards. Keep ordinary answers in text; don't repeat a rendered card.`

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

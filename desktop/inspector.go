package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/data"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/window"
)

type snapshot struct {
	window.Inspection
	at     time.Time
	filter func(string) string
}

func takeSnapshot(parent context.Context, w *window.Window) *snapshot {
	ctx, cancel := context.WithTimeout(parent, 350*time.Millisecond)
	defer cancel()
	info, err := w.Inspect(ctx)
	if err != nil {
		return nil
	}
	return &snapshot{Inspection: info, at: time.Now(), filter: w.DisplayRedactor()}
}

func (a *workspace) openInspector() {
	p := a.active()
	p.refreshStatus()
	if p.historical.Peek() != nil {
		p.historical.Set(nil)
		a.showInspector()
		return
	}
	if a.panel.Peek() == a.variables {
		a.toggleRight()
		return
	}
	a.showInspector()
}

func (a *workspace) showInspector() {
	a.panel.Set(a.variables)
	if a.narrow() {
		a.drawer.Set(false)
		a.inspector.Set(true)
	} else {
		a.right.Set(true)
	}
}

func (a *workspace) inspectorView() {
	ui.DynamicOn(a.current.Get, func(_ string) {
		p := ui.Untrack(a.active)
		ui.DynamicOn(p.historical.Get, func(r *row) {
			if r != nil {
				a.historyDetail(p, r)
				return
			}
			a.liveInspector(p)
		})
	})
}

func (a *workspace) historyDetail(p *sheet, r *row) {
	isInput := r.kind == "input" || r.kind == "tool"
	pairedInput := r
	pairedResult := (*row)(nil)
	if isInput {
		pairedResult = findPairedResultRow(p.rows.Peek(), r)
	} else {
		pairedInput = findPairedInputRow(p.rows.Peek(), r)
	}
	refCaption := r.caption
	refTurn := r.turn
	if isInput {
		refCaption = r.turnLabel
		if pairedResult != nil {
			if pairedResult.caption != "" {
				refCaption = pairedResult.caption
			}
			if pairedResult.turn > 0 {
				refTurn = pairedResult.turn
			}
		}
	}
	dur := r.duration
	if dur == 0 && pairedInput != nil {
		dur = pairedInput.duration
	}

	ui.Column().Style(flex, s.Padding(12), s.Gap(9)).Children(func() {
		action("arrow-left", "返回变量列表", "返回变量列表", func() { p.historical.Set(nil) })
		if isInput {
			title := "执行详情"
			if refCaption != "" {
				title += " " + refCaption
			}
			ui.Text(title).Style(s.FontWeight(s.Semibold), s.FontSize(17))
		} else {
			ui.Text("历史输出 "+r.caption).Style(s.FontWeight(s.Semibold), s.FontSize(17))
		}
		var metaParts []string
		if isInput && r.status != "" {
			metaParts = append(metaParts, traceStatusText(r.status))
		}
		if d := formatTraceDuration(dur); d != "" {
			metaParts = append(metaParts, "耗时 "+d)
		}
		if len(metaParts) > 0 {
			ui.Text(strings.Join(metaParts, " · ")).Style(muted, s.Font(mono), s.FontSize(12))
		}
		ui.Text("这里保留执行时的输出，变量的当前值可能已经改变。").Style(muted, s.FontSize(12))
		ui.Row().Style(s.Gap(6), s.Wrap(true)).Children(func() {
			if isInput {
				action("copy", "复制代码", "复制代码", func() {
					a.c.WriteClipboard(strings.ReplaceAll(r.display(p), "\x1b", "\\x1b"))
				}).KeepFocus()
			} else {
				action("copy", "复制输出", "复制输出", func() {
					a.c.WriteClipboard(r.display(p))
				}).KeepFocus()
			}
			if pairedInput != nil {
				action("pencil-line", "回填代码到提示符", "回填到提示符", func() {
					a.copyRowToDraft(p, pairedInput)
				}).KeepFocus().Disabled(func() bool { return p.run.Get() != nil || p.ended.Get() })
			}
		})
		if refTurn > 0 || !isInput {
			ui.DynamicOn(p.snapshot.Get, func(view *snapshot) {
				if view != nil {
					for _, ref := range view.Results {
						if ref.Turn == refTurn && ref.Name == refCaption {
							action("arrow-down-left", "插入历史编号", "插入 "+ref.Name, func() { a.insertReference(p, view, ref.Name) }).KeepFocus().
								Disabled(func() bool { return p.run.Get() != nil || p.ended.Get() || !p.live.Get() })
							return
						}
					}
				}
				if !isInput {
					ui.Text("当前快照没有这个编号").Style(muted)
				}
			})
		}
		ui.ScrollView().Style(flex).Children(func() {
			if isInput {
				ui.Text("代码").Style(muted, s.FontSize(12))
				ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).Style(s.Font(mono)).Selectable()
				if pairedResult != nil {
					ui.Divider()
					ui.Text("输出").Style(muted, s.FontSize(12))
					ui.Text(func() string { return strings.ReplaceAll(pairedResult.display(p), "\x1b", "\\x1b") }).Style(s.Font(mono)).Selectable()
				}
			} else {
				ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).Style(s.Font(mono)).Selectable()
			}
		})
	})
}

func (a *workspace) liveInspector(p *sheet) {
	ui.DynamicOn(p.snapshot.Get, func(view *snapshot) {
		if view == nil {
			ui.Text("当前没有可用快照").Style(muted, s.Padding(16))
			return
		}
		ui.Column().Style(flex, s.Padding(12), s.Gap(9)).Children(func() {
			ui.Text(func() string {
				when := view.at.Format("15:04:05")
				if p.run.Get() != nil {
					return "运行中，显示上次快照 " + when
				}
				return fmt.Sprintf("VM %d    快照 %s", view.VM.Generation, when)
			}).Style(s.FontSize(12), muted)
			if view.Partial {
				ui.Text("部分条目因显示限制已省略").Style(muted, s.FontSize(12))
			}
			selected := ui.NewSignal("")
			query := ui.NewSignal("")
			ui.DynamicOn(selected.Get, func(name string) {
				if name != "" {
					if v, ok := findVariable(&view.Inspection, name); ok {
						action("arrow-left", "返回变量列表", "返回变量列表", func() { selected.Set("") })
						a.detail(p, view, v)
						return
					}
				}
				ui.TextInput(query).Placeholder("筛选变量").Label("筛选变量")
				ui.ScrollView().Style(flex, s.Gap(6)).Children(func() {
					ui.Text("变量").Style(s.FontWeight(s.Semibold))
					ui.DynamicOn(query.Get, func(q string) {
						var count int
						for _, v := range view.Variables {
							if !strings.Contains(strings.ToLower(v.Name), strings.ToLower(q)) {
								continue
							}
							count++
							ui.ButtonBase().Label("查看 "+v.Name).OnClick(func() { selected.Set(v.Name) }).
								Style(s.Radius(6), s.Padding(8), s.Background(surface), s.Hover(s.Background(s.Palette.SurfaceHover))).Children(func() {
								ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
									ui.Text(v.Name).Style(s.Font(mono), s.FontSize(14), s.Grow(1), s.MinWidth(0), s.NoWrap(true))
									ui.Text(v.Type).Style(muted, s.FontSize(12), s.NoWrap(true))
									ui.Icon(icon.Must("chevron-right")).Style(muted, s.Width(13), s.Height(13))
								})
							})
						}
						if count == 0 {
							ui.Text("没有匹配的变量").Style(muted, s.Padding(6))
						}
					})
					ui.Divider()
					ui.Text("最近结果").Style(s.FontWeight(s.Semibold))
					for _, result := range view.Results[:min(len(view.Results), 24)] {
						label := result.Name
						ui.ButtonBase().KeepFocus().Label("插入 "+label).Disabled(func() bool { return p.run.Get() != nil || p.ended.Get() || !p.live.Get() }).
							OnClick(func() { a.insertReference(p, view, label) }).Style(s.Radius(6), s.Padding(8), s.Background(surface)).Children(func() {
							ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
								ui.Text(label).Style(s.TextColor(pink), s.Font(mono))
								ui.Text(result.Description).Style(s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.FontSize(12))
								ui.Icon(icon.Must("arrow-down-left")).Style(s.Width(14), s.Height(14), muted)
							})
						})
					}
					if len(view.Results) == 0 {
						ui.Text("尚无编号结果").Style(muted, s.Padding(6))
					}
				})
			})
		})
	})
}

func (a *workspace) insertReference(p *sheet, view *snapshot, name string) {
	if a.closed.Load() || a.active() != p || !identifier(name) || !p.matches(view) {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return
	}
	// Re-check live bindings before inserting so a background timer (setTimeout)
	// that deleted or overwrote _n / a variable cannot cause a stale insert.
	if p.win != nil && p.run.Peek() == nil && !p.ended.Peek() {
		fresh := takeSnapshot(context.Background(), p.win)
		if fresh == nil {
			if _, alive := p.win.LiveVM(); !alive {
				p.snapshot.Set(nil)
			}
			return
		}
		if !fresh.Current(p.win) {
			p.snapshot.Set(nil)
			return
		}
		wasResult := slices.ContainsFunc(view.Results, func(r window.ResultReference) bool { return r.Name == name })
		var stillPresent bool
		if wasResult {
			stillPresent = slices.ContainsFunc(fresh.Results, func(r window.ResultReference) bool { return r.Name == name })
		} else {
			stillPresent = slices.ContainsFunc(fresh.Variables, func(v window.Variable) bool { return v.Name == name })
		}
		if !stillPresent {
			p.snapshot.Set(fresh)
			return
		}
	}
	if p.ai.Peek() {
		p.toggleMode()
	}
	if p.ai.Peek() {
		return
	}
	if p.pos < len(p.history) && p.draft.String() == p.history[p.pos] {
		p.draft.Set(p.saved)
		if st := p.editors[p.draft]; st != nil {
			st.Select(p.draft.Len(), p.draft.Len())
		}
	}
	p.pos = len(p.history)
	if st := p.editors[p.draft]; st != nil {
		st.Insert(name)
	} else {
		p.draft.Set(p.draft.String() + name)
	}
	a.inspector.Set(false)
	target := p.draft
	if !p.field.Valid() && p.list != nil {
		p.list.ScrollToEnd()
	}
	a.c.Post(func() {
		if a.closed.Load() || a.current.Peek() != p.id || p.run.Peek() != nil || p.draft != target {
			return
		}
		a.focus()
		if st := p.editors[target]; st != nil {
			a.revealCaret(p, st)
		}
	})
}

func (a *workspace) detail(p *sheet, view *snapshot, v window.Variable) {
	ui.Text(v.Name).Style(s.Font(mono), s.FontWeight(s.Semibold), s.FontSize(17)).Selectable()
	ui.Text(v.Type).Style(muted)
	action("arrow-down-left", "插入变量", "插入 JS 提示符", func() { a.insertReference(p, view, v.Name) }).KeepFocus().
		Disabled(func() bool { return !identifier(v.Name) || p.run.Get() != nil || p.ended.Get() || !p.live.Get() })
	value := v.Value
	if v.Sample != nil {
		value = v.Sample
		ui.Text("只读预览，部分内容已省略。").Style(muted, s.FontSize(12))
	} else if v.Unavailable != "" {
		ui.Text("仅显示类型。该值超出预览范围，或无法安全读取。").Style(muted)
		return
	}
	ui.Divider()
	page := ui.NewSignal(0)
	ui.DynamicOn(page.Get, func(n int) {
		val, start, end, total := valuePage(value, n)
		if total > pageSize {
			rangeText := fmt.Sprintf("%d–%d / %d", start+1, end, total)
			if view.filter != nil {
				rangeText = view.filter(rangeText)
			}
			ui.Row().Style(s.Gap(6)).Children(func() {
				action("arrow-left", "上一页", "", func() { page.Set(n - 1) }).Disabled(n == 0)
				ui.Text(rangeText).Style(muted, s.FontSize(12))
				action("chevron-right", "下一页", "", func() { page.Set(n + 1) }).Disabled(end >= total)
			})
		}
		if page, ok := val.(map[string]any); ok && view.filter != nil {
			for key := range page {
				if view.filter(key) != key {
					ui.Text("本页含受保护的字段，已隐藏。").Style(muted)
					return
				}
			}
		}
		switch val.(type) {
		case []any, map[string]any:
			data.JSONTree("变量内容", func() any { return val }, ui.NewSet("$"), data.JSONTreeOptions{Expand: "展开 %s"}).Style(flex)
		default:
			text, _ := json.Marshal(val)
			ui.ScrollView().Style(flex).Children(func() { ui.Text(string(text)).Style(s.Font(mono)).Selectable() })
		}
	})
}

const pageSize = 40

func valuePage(value any, n int) (any, int, int, int) {
	total := 0
	switch v := value.(type) {
	case []any:
		total = len(v)
	case map[string]any:
		total = len(v)
	}
	if total <= pageSize {
		return value, 0, total, total
	}
	n = max(0, min(n, (total-1)/pageSize))
	start := n * pageSize
	end := min(total, start+pageSize)
	page := map[string]any{}
	switch v := value.(type) {
	case []any:
		// The tree sorts keys lexically, so pad absolute indices to keep
		// the order stable even when a page spans a power of ten.
		width := len(fmt.Sprint(total - 1))
		for i := start; i < end; i++ {
			page[fmt.Sprintf("[%0*d]", width, i)] = v[i]
		}
	case map[string]any:
		keys := slices.Sorted(maps.Keys(v))
		for _, k := range keys[start:end] {
			page[k] = v[k]
		}
	}
	return page, start, end, total
}

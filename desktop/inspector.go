package main

import (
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
	at time.Time
}

func takeSnapshot(w *window.Window) *snapshot {
	info, err := w.Inspect()
	if err != nil {
		return nil
	}
	return &snapshot{Inspection: info, at: time.Now()}
}

func (a *workspace) openInspector() {
	if a.panel.Peek() == a.variables {
		a.toggleRight()
		return
	}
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
						ui.Dynamic(func() {
							items := p.rows.Get()
							gen := p.generation.Get()
							count := 0
							for i := len(items) - 1; i >= 0 && i >= len(items)-512 && count < 24; i-- {
								r := items[i]
								if r.kind != "result" || r.generation != gen || r.generation == 0 || !strings.HasPrefix(r.caption, "_") {
									continue
								}
								count++
								label := r.caption
								ui.ButtonBase().Label("插入 "+label).Disabled(func() bool { return p.run.Get() != nil || p.ended.Get() || !p.live.Get() }).
									OnClick(func() { a.insertReference(p, view, label) }).Style(s.Radius(6), s.Padding(8), s.Background(surface)).Children(func() {
									ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
										ui.Text(label).Style(s.TextColor(pink), s.Font(mono))
										line, _, _ := strings.Cut(r.text, "\n")
										ui.Text(line).Style(s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.FontSize(12))
										ui.Icon(icon.Must("arrow-down-left")).Style(s.Width(14), s.Height(14), muted)
									})
								})
							}
							if count == 0 {
								ui.Text("尚无编号结果").Style(muted, s.Padding(6))
							}
						})
					})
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
	if p.ai.Peek() {
		p.toggleMode()
	}
	if p.ai.Peek() {
		return
	}
	p.pos = len(p.history)
	if st := p.editors[p.draft]; st != nil {
		st.Insert(name)
	} else {
		p.draft.Set(p.draft.String() + name)
	}
	a.inspector.Set(false)
	a.bottom()
}

func (a *workspace) detail(p *sheet, view *snapshot, v window.Variable) {
	ui.Text(v.Name).Style(s.Font(mono), s.FontWeight(s.Semibold), s.FontSize(17)).Selectable()
	ui.Text(v.Type).Style(muted)
	action("arrow-down-left", "插入变量", "插入 JS 提示符", func() { a.insertReference(p, view, v.Name) }).
		Disabled(func() bool { return !identifier(v.Name) || p.run.Get() != nil || p.ended.Get() || !p.live.Get() })
	if v.Unavailable != "" {
		ui.Text("仅显示类型。该值超出预览范围，或无法安全读取。").Style(muted)
		return
	}
	ui.Divider()
	page := ui.NewSignal(0)
	ui.DynamicOn(page.Get, func(n int) {
		val, start, end, total := valuePage(v.Value, n)
		if total > pageSize {
			ui.Row().Style(s.Gap(6)).Children(func() {
				action("arrow-left", "上一页", "", func() { page.Set(n - 1) }).Disabled(n == 0)
				ui.Text(fmt.Sprintf("%d–%d / %d", start+1, end, total)).Style(muted, s.FontSize(12))
				action("chevron-right", "下一页", "", func() { page.Set(n + 1) }).Disabled(end >= total)
			})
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

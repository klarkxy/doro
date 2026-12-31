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
	rows := p.rows.Peek()
	isInput := r.kind == "input" || r.kind == "tool"
	pairedInput := r
	pairedResult := (*row)(nil)
	if isInput {
		pairedResult = findPairedResultRow(rows, r)
	} else {
		pairedInput = findPairedInputRow(rows, r)
		if r.kind == "result" {
			pairedResult = r
		}
	}
	var pairedLogs []*row
	var pairedError *row
	if pairedInput != nil {
		pairedLogs = findPairedLogRows(rows, pairedInput)
		pairedError = findPairedErrorRow(rows, pairedInput)
	}
	if r.kind == "error" && pairedError == nil {
		pairedError = r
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
	if dur == 0 && pairedResult != nil {
		dur = pairedResult.duration
	}
	status := r.status
	if status == "" && pairedInput != nil {
		status = pairedInput.status
	}

	var combinedLogs string
	if len(pairedLogs) > 0 {
		parts := make([]string, 0, len(pairedLogs))
		for _, lg := range pairedLogs {
			if text := lg.display(p); text != "" {
				parts = append(parts, text)
			}
		}
		combinedLogs = strings.Join(parts, "\n")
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
		if refCaption != "" && strings.HasPrefix(refCaption, "_") {
			metaParts = append(metaParts, "编号 "+refCaption)
		} else if refTurn > 0 {
			metaParts = append(metaParts, fmt.Sprintf("轮次 #%d", refTurn))
		}
		if status != "" {
			metaParts = append(metaParts, traceStatusText(status))
		}
		if d := formatTraceDuration(dur); d != "" {
			metaParts = append(metaParts, "耗时 "+d)
		}
		if len(metaParts) > 0 {
			ui.Text(strings.Join(metaParts, " · ")).Style(muted, s.Font(mono), s.FontSize(12))
		}
		if pairedInput != nil {
			rc := summarizeReceiptTurn(pairedInput.receipts)
			if !rc.empty() || len(pairedInput.fileDiffs) > 0 {
				ui.Row().Unselectable().Style(s.Wrap(true), s.Gap(6)).Children(func() {
					if len(pairedInput.fileDiffs) > 0 {
						firstPath := pairedInput.fileDiffs[0].Path
						ui.ButtonBase().KeepFocus().Label("查看变更").Tooltip("打开本次变更与撤销面板").OnClick(func() {
							a.openTraceDiffPanel(p, pairedInput.fileDiffs, firstPath)
						}).Style(s.Padding(2, 8), s.Radius(999), s.Background(s.Palette.Success.Alpha(0.12)), s.Hover(s.Background(s.Palette.Success.Alpha(0.20)))).Children(func() {
							ui.Text(fmt.Sprintf("✓ 修改了 %d 个文件 · 查看变更", len(pairedInput.fileDiffs))).Style(s.FontSize(11), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Success), s.NoWrap(true))
						})
					} else {
						a.renderReceiptBadges(p, rc)
					}
				})
			}
		}
		ui.Text("这里保留执行时的输出，变量的当前值可能已经改变。").Style(muted, s.FontSize(12))
		ui.Row().Style(s.Gap(6), s.Wrap(true)).Children(func() {
			if pairedInput != nil {
				action("copy", "复制代码", "复制代码", func() {
					a.c.WriteClipboard(strings.ReplaceAll(pairedInput.display(p), "\x1b", "\\x1b"))
				}).KeepFocus()
			}
			if pairedResult != nil {
				action("copy", "复制输出", "复制输出", func() {
					a.c.WriteClipboard(pairedResult.display(p))
				}).KeepFocus()
			} else if !isInput {
				action("copy", "复制输出", "复制输出", func() {
					a.c.WriteClipboard(r.display(p))
				}).KeepFocus()
			}
			if combinedLogs != "" {
				action("copy", "复制日志", "复制日志", func() {
					a.c.WriteClipboard(combinedLogs)
				}).KeepFocus()
			}
			if pairedInput != nil {
				action("pencil-line", "回填代码到提示符", "回填到提示符", func() {
					a.copyRowToDraft(p, pairedInput)
				}).KeepFocus().Disabled(func() bool { return p.run.Get() != nil || p.ended.Get() })
			}
		})
		isArchived := r.archivedReplay ||
			(pairedInput != nil && pairedInput.archivedReplay) ||
			(pairedResult != nil && pairedResult.archivedReplay) ||
			(r.card != nil && r.card.snapshotOnly) ||
			(pairedResult != nil && pairedResult.card != nil && pairedResult.card.snapshotOnly)
		if isArchived {
			ui.Text("归档历史快照（只读，不可引用当前活 VM 变量）").Style(muted)
		} else if refTurn > 0 || !isInput {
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
		if pairedResult != nil {
			if hint := resultRetrievalHintText(p, pairedResult); hint != "" {
				ui.Text(hint).Style(s.Font(mono), s.FontSize(12), s.TextColor(pink))
			} else if isLongOrTruncatedResult(pairedResult.display(p)) && !p.ended.Get() {
				if strings.HasPrefix(refCaption, "_") && !pairedResult.expired(p) {
					ui.Text(fmt.Sprintf("完整结果可通过 %s 或 session.show(%d) 取回", refCaption, refTurn)).Style(s.Font(mono), s.FontSize(12), s.TextColor(pink))
				} else if refTurn > 0 {
					ui.Text(fmt.Sprintf("历史完整记录可通过 session.show(%d) 查看", refTurn)).Style(s.Font(mono), s.FontSize(12), muted)
				}
			}
		}
		ui.ScrollView().Style(flex).Children(func() {
			if pairedInput != nil {
				ui.Text("代码").Style(muted, s.FontSize(12))
				ui.Text(func() string { return strings.ReplaceAll(pairedInput.display(p), "\x1b", "\\x1b") }).Style(s.Font(mono)).Selectable()
			}
			if combinedLogs != "" {
				if pairedInput != nil {
					ui.Divider()
				}
				boundedLogs, totalLines, truncated, _ := boundLogText(combinedLogs, false)
				hdr := "日志"
				if truncated {
					hdr = fmt.Sprintf("日志（前 %d / 共 %d 行）", traceLogPreviewLines, totalLines)
				}
				ui.Text(hdr).Style(muted, s.FontSize(12))
				ui.Text(boundedLogs).Style(s.Font(mono), s.TextColor(quiet)).Selectable()
			}
			if pairedResult != nil {
				if pairedInput != nil || combinedLogs != "" {
					ui.Divider()
				}
				ui.Text("输出").Style(muted, s.FontSize(12))
				ui.Text(func() string { return strings.ReplaceAll(pairedResult.display(p), "\x1b", "\\x1b") }).Style(s.Font(mono)).Selectable()
			} else if !isInput && pairedError == nil {
				ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).Style(s.Font(mono)).Selectable()
			}
			if pairedError != nil {
				if pairedInput != nil || combinedLogs != "" || pairedResult != nil {
					ui.Divider()
				}
				title := "错误"
				errColor := s.Palette.Danger
				if pairedError.canceled {
					title = "已取消"
					errColor = s.Palette.Warning
				}
				ui.Text(title).Style(s.FontSize(12), s.TextColor(errColor), s.FontWeight(s.Semibold))
				ui.Text(func() string { return strings.ReplaceAll(pairedError.display(p), "\x1b", "\\x1b") }).Style(s.Font(mono), s.TextColor(errColor)).Selectable()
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

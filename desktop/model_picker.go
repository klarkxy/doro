package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/window"
)

type modelAvailability string

const (
	modelStateReady   modelAvailability = "ready"
	modelStateMissing modelAvailability = "missing"
	modelStateBroken  modelAvailability = "broken"
	modelStateNested  modelAvailability = "nested"
)

var (
	secretBearerRe = regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._\-+/=]{6,}`)
	secretHeaderRe = regexp.MustCompile(`(?i)\b(authorization|x-api-key|api-key)\s*:\s*["']?[^\s"',;}{)]{6,}["']?`)
	secretPrefixRe = regexp.MustCompile(`\b(sk-[A-Za-z0-9._\-]{6,}|AIza[0-9A-Za-z_\-]{12,}|gh[pousr]_[A-Za-z0-9_]{12,})`)
)

// redactErrorLiterals strips ANSI escapes, runs the window's DisplayRedactor,
// and defensively scrubs common bearer/API-key token shapes so credentials
// never leak into error rows, banners, logs, or UI state even when degraded.
func redactErrorLiterals(raw string, redact func(string) string) string {
	clean := strings.ReplaceAll(console.StripANSI(raw), "\x1b", "\\x1b")
	if redact != nil {
		clean = redact(clean)
	}
	clean = secretBearerRe.ReplaceAllString(clean, "${1}[REDACTED]")
	clean = secretHeaderRe.ReplaceAllString(clean, "${1}: [REDACTED]")
	clean = secretPrefixRe.ReplaceAllString(clean, "[REDACTED]")
	return strings.TrimSpace(clean)
}

func (s *sheet) safeErrorMessage(raw string) string {
	return redactErrorLiterals(raw, s.redact)
}

type modelCatalogItem struct {
	ID                string
	Provider          string
	Model             string
	DuplicateName     bool
	DuplicateInGroup  bool
	SupportsReasoning bool
	AllowedEfforts    []llm.ReasoningEffort
	DefaultEffort     llm.ReasoningEffort
	ContextWindow     int
}

type modelProviderGroup struct {
	Provider string
	Items    []modelCatalogItem
}

func effortLabel(e llm.ReasoningEffort) string {
	switch llm.NormalizeEffort(string(e)) {
	case llm.EffortLow:
		return "低"
	case llm.EffortMedium:
		return "中"
	case llm.EffortHigh:
		return "高"
	case llm.EffortXHigh:
		return "极高"
	default:
		return "默认"
	}
}

func effortFromLabel(label string) llm.ReasoningEffort {
	switch strings.TrimSpace(label) {
	case "低", string(llm.EffortLow):
		return llm.EffortLow
	case "中", string(llm.EffortMedium):
		return llm.EffortMedium
	case "高", string(llm.EffortHigh):
		return llm.EffortHigh
	case "极高", string(llm.EffortXHigh):
		return llm.EffortXHigh
	default:
		return llm.EffortDefault
	}
}

func parseModelDisplayParts(rawID, fallbackProvider string) (provider, shortName string) {
	id := strings.TrimSpace(rawID)
	if idx := strings.Index(id, "/"); idx > 0 && idx < len(id)-1 {
		return strings.TrimSpace(id[:idx]), strings.TrimSpace(id[idx+1:])
	}
	p := strings.TrimSpace(fallbackProvider)
	if p == "" {
		p = "默认提供商"
	}
	return p, id
}

// buildModelCatalog constructs the ordered, deduplicated, duplicate-disambiguated
// list of switchable models for one window from host WindowModelInfo + live Doro status.
func buildModelCatalog(info cli.WindowModelInfo, status window.ParticipantStatus) []modelCatalogItem {
	byID := make(map[string]cli.WindowModelChoice, len(info.Models))
	for _, m := range info.Models {
		byID[m.ID] = m
	}

	var orderedIDs []string
	seen := make(map[string]bool)
	addID := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		orderedIDs = append(orderedIDs, id)
	}
	for _, id := range status.AllowedModels {
		addID(id)
	}
	if status.Model != "" {
		addID(status.Model)
	}
	for _, m := range info.Models {
		addID(m.ID)
	}

	defaultProv := strings.TrimSpace(info.Provider)
	if defaultProv == "" {
		defaultProv = strings.TrimSpace(info.Protocol)
	}

	items := make([]modelCatalogItem, 0, len(orderedIDs))
	nameCounts := make(map[string]int, len(orderedIDs))
	provNameCounts := make(map[string]int, len(orderedIDs))
	for _, id := range orderedIDs {
		var item modelCatalogItem
		if meta, ok := byID[id]; ok {
			prov := strings.TrimSpace(meta.Provider)
			short := strings.TrimSpace(meta.Model)
			if prov == "" || short == "" {
				p2, s2 := parseModelDisplayParts(id, defaultProv)
				if prov == "" {
					prov = p2
				}
				if short == "" {
					short = s2
				}
			}
			item = modelCatalogItem{
				ID:                id,
				Provider:          prov,
				Model:             short,
				SupportsReasoning: meta.SupportsReasoning,
				AllowedEfforts:    slices.Clone(meta.AllowedEfforts),
				DefaultEffort:     meta.DefaultEffort,
				ContextWindow:     meta.ContextWindow,
			}
		} else {
			prov, short := parseModelDisplayParts(id, defaultProv)
			item = modelCatalogItem{
				ID:       id,
				Provider: prov,
				Model:    short,
			}
		}
		nameCounts[strings.ToLower(item.Model)]++
		provNameCounts[strings.ToLower(item.Provider)+"\x00"+strings.ToLower(item.Model)]++
		items = append(items, item)
	}
	for i := range items {
		if nameCounts[strings.ToLower(items[i].Model)] > 1 {
			items[i].DuplicateName = true
		}
		if provNameCounts[strings.ToLower(items[i].Provider)+"\x00"+strings.ToLower(items[i].Model)] > 1 {
			items[i].DuplicateInGroup = true
		}
	}
	return items
}

func filterModelCatalog(items []modelCatalogItem, query string) []modelCatalogItem {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return items
	}
	tokens := strings.Fields(q)
	var out []modelCatalogItem
	for _, it := range items {
		hay := strings.ToLower(it.Provider + " " + it.Model + " " + it.ID)
		matched := true
		for _, tok := range tokens {
			if !strings.Contains(hay, tok) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, it)
		}
	}
	return out
}

func groupModelCatalog(items []modelCatalogItem) []modelProviderGroup {
	if len(items) == 0 {
		return nil
	}
	index := make(map[string]int)
	var groups []modelProviderGroup
	for _, it := range items {
		prov := it.Provider
		if prov == "" {
			prov = "默认提供商"
		}
		idx, ok := index[prov]
		if !ok {
			idx = len(groups)
			index[prov] = idx
			groups = append(groups, modelProviderGroup{Provider: prov})
		}
		groups[idx].Items = append(groups[idx].Items, it)
	}
	return groups
}

func flattenModelGroups(groups []modelProviderGroup) []modelCatalogItem {
	total := 0
	for _, g := range groups {
		total += len(g.Items)
	}
	out := make([]modelCatalogItem, 0, total)
	for _, g := range groups {
		out = append(out, g.Items...)
	}
	return out
}

func (p *sheet) catalogItem(id string) (modelCatalogItem, bool) {
	if p == nil || p.win == nil || p.win.Doro() == nil {
		return modelCatalogItem{}, false
	}
	items := buildModelCatalog(p.modelInfo.Peek(), p.win.Doro().Status())
	for _, it := range items {
		if it.ID == id {
			return it, true
		}
	}
	return modelCatalogItem{}, false
}

func (p *sheet) formatModelDisplay(id string) string {
	if it, ok := p.catalogItem(id); ok {
		if it.DuplicateName {
			return fmt.Sprintf("%s · %s", it.Model, it.Provider)
		}
		return it.Model
	}
	if i := strings.LastIndex(id, "/"); i >= 0 && i < len(id)-1 {
		return id[i+1:]
	}
	return id
}

func (p *sheet) targetModelForEffort() string {
	if pending := p.pendingModel.Peek(); pending != "" {
		return pending
	}
	if p.win != nil && p.win.Doro() != nil {
		return p.win.Doro().Status().Model
	}
	return p.model.Peek()
}

func (p *sheet) effortOptionsForModel(modelID string) (supported bool, allowed []llm.ReasoningEffort) {
	if p == nil || p.win == nil || p.win.Doro() == nil {
		return false, nil
	}
	d := p.win.Doro()
	cur := d.Status().Model
	if modelID == "" || modelID == cur {
		if !d.CanSetReasoningEffort() {
			return false, nil
		}
		for _, e := range []llm.ReasoningEffort{llm.EffortDefault, llm.EffortLow, llm.EffortMedium, llm.EffortHigh, llm.EffortXHigh} {
			if d.AllowsReasoningEffort(e) {
				allowed = append(allowed, e)
			}
		}
		return len(allowed) > 0, allowed
	}
	if it, ok := p.catalogItem(modelID); ok {
		return it.SupportsReasoning && len(it.AllowedEfforts) > 0, slices.Clone(it.AllowedEfforts)
	}
	return false, nil
}

// selectModel switches the active window's model immediately when idle, or
// queues it for the next turn when a run is in flight (never interrupting or
// mutating the active request or resetting JS VM variables).
func (p *sheet) selectModel(name string) error {
	if p == nil || p.state.Peek() != stateHot || p.win == nil || p.ended.Peek() {
		return errors.New("当前窗口不可切换模型")
	}
	d := p.win.Doro()
	if d == nil {
		return window.ErrModelNotConfigured
	}
	name = strings.TrimSpace(name)
	status := d.Status()
	if !slices.Contains(status.AllowedModels, name) {
		return errors.New("目标模型不在当前已配置列表中")
	}

	if p.run.Peek() != nil {
		if name == status.Model {
			p.pendingModel.Set("")
		} else {
			p.pendingModel.Set(name)
		}
		// Drop any queued effort that the newly queued target model does not allow.
		if p.pendingEffortSet.Peek() {
			target := p.targetModelForEffort()
			supported, allowed := p.effortOptionsForModel(target)
			if !supported || !slices.Contains(allowed, p.pendingEffort.Peek()) {
				p.pendingEffort.Set("")
				p.pendingEffortSet.Set(false)
				p.pendingEffortTarget = ""
			} else {
				p.pendingEffortTarget = target
			}
		}
		p.modelRevision.Update(func(n int) int { return n + 1 })
		return nil
	}

	if _, err := d.Set(map[string]any{"model": name}); err != nil {
		return errors.New("切换模型失败，请检查模型配置")
	}
	p.pendingModel.Set("")
	p.pendingEffort.Set("")
	p.pendingEffortSet.Set(false)
	p.pendingEffortTarget = ""
	p.modelError.Set("")
	p.model.Set(d.Status().Model)
	p.modelRevision.Update(func(n int) int { return n + 1 })
	return nil
}

// setEffort updates reasoning effort immediately when idle, or queues it for
// the next turn when a run is active. Always validates against the target
// model's transport & budget capabilities.
func (p *sheet) setEffort(e llm.ReasoningEffort) error {
	if p == nil || p.state.Peek() != stateHot || p.win == nil || p.ended.Peek() {
		return errors.New("当前窗口不可调整推理强度")
	}
	d := p.win.Doro()
	if d == nil {
		return window.ErrModelNotConfigured
	}
	e = llm.NormalizeEffort(string(e))
	if e == "" {
		e = llm.EffortDefault
	}

	if p.run.Peek() != nil {
		target := p.targetModelForEffort()
		supported, allowed := p.effortOptionsForModel(target)
		if !supported || !slices.Contains(allowed, e) {
			return errors.New("目标模型不支持该推理强度")
		}
		p.pendingEffort.Set(e)
		p.pendingEffortSet.Set(true)
		p.pendingEffortTarget = target
		p.modelRevision.Update(func(n int) int { return n + 1 })
		return nil
	}

	if err := d.SetReasoningEffort(e); err != nil {
		return errors.New("当前模型不支持这个推理强度")
	}
	p.pendingEffort.Set("")
	p.pendingEffortSet.Set(false)
	p.pendingEffortTarget = ""
	p.modelRevision.Update(func(n int) int { return n + 1 })
	return nil
}

// applyPendingModelSelection commits any model/effort choices queued during an
// active run as soon as that run completes, so they take effect cleanly on the
// next turn without touching the finished turn or resetting the JS VM.
func (p *sheet) applyPendingModelSelection() {
	if p == nil || p.ended.Peek() || p.state.Peek() != stateHot || p.win == nil {
		return
	}
	d := p.win.Doro()
	if d == nil {
		p.pendingModel.Set("")
		p.pendingEffort.Set("")
		p.pendingEffortSet.Set(false)
		p.pendingEffortTarget = ""
		return
	}
	nextModel := p.pendingModel.Peek()
	hasEffort := p.pendingEffortSet.Peek()
	nextEffort := p.pendingEffort.Peek()
	effortTarget := p.pendingEffortTarget
	if nextModel == "" && !hasEffort {
		return
	}
	p.pendingModel.Set("")
	p.pendingEffort.Set("")
	p.pendingEffortSet.Set(false)
	p.pendingEffortTarget = ""

	var applied []string
	var errs []string
	if nextModel != "" && nextModel != d.Status().Model {
		if _, err := d.Set(map[string]any{"model": nextModel}); err != nil {
			errs = append(errs, "模型切换未生效，请重新选择")
		} else {
			p.model.Set(d.Status().Model)
			p.modelError.Set("")
			applied = append(applied, "模型 "+p.formatModelDisplay(d.Status().Model))
		}
	}
	if hasEffort {
		if effortTarget != "" && d.Status().Model != effortTarget {
			errs = append(errs, "本轮执行已切换模型，原预约的推理强度已取消")
		} else if err := d.SetReasoningEffort(nextEffort); err != nil {
			errs = append(errs, "推理强度未生效（当前模型不支持）")
		} else {
			applied = append(applied, "推理强度 "+effortLabel(nextEffort))
		}
	}
	p.modelRevision.Update(func(n int) int { return n + 1 })
	if len(applied) > 0 {
		p.append("note", "模型", fmt.Sprintf("已切换为 %s，将在下一轮生效。", strings.Join(applied, " · ")))
	}
	if len(errs) > 0 {
		p.append("note", "模型", strings.Join(errs, "；"))
	}
}

func (a *workspace) modelErrorBanner() {
	ui.Show(func() bool {
		cur := a.active()
		return cur.state.Get() == stateHot && !cur.ended.Get() && cur.modelError.Get() != ""
	}, func() {
		ui.Row().Style(s.Padding(7, 14), s.Align(s.Center), s.Gap(8), s.Background(side)).Children(func() {
			ui.Icon(icon.Must("wifi-off")).Style(s.Width(15), s.Height(15), s.TextColor(s.Palette.Danger), s.Shrink(0))
			ui.Text(func() string {
				return "模型请求失败（JS 与历史记录已保留）：" + a.active().modelError.Get()
			}).Style(s.FontSize(12), s.TextColor(s.Palette.Danger), s.Grow(1), s.MinWidth(0))
			ui.Show(func() bool {
				cur := a.active()
				return cur.ai.Get() && cur.run.Get() == nil
			}, func() {
				ui.Button("切到 JS 模式").KeepFocus().OnClick(func() {
					cur := a.active()
					if st := cur.editors[cur.draft]; st != nil && st.Composing() {
						return
					}
					if cur.ai.Peek() {
						cur.swapBuffersForMode(false)
					}
					cur.modelError.Set("")
					a.focus()
				}).Style(s.FontSize(12), s.Padding(3, 8))
			})
			ui.Button("切换模型").KeepFocus().OnClick(func() {
				a.picker.Set(true)
			}).Style(s.FontSize(12), s.Padding(3, 8))
			action("x", "关闭模型错误提示", "", func() {
				a.active().modelError.Set("")
				a.focus()
			})
		})
	})
}

func (a *workspace) modelButton() {
	ui.Show(func() bool {
		cur := a.active()
		return cur.state.Get() == stateHot && !cur.ended.Get()
	}, func() {
		button := ui.ButtonBase().KeepFocus().Label("选择模型").Tooltip(func() string {
			cur := a.active()
			cur.modelRevision.Get()
			if m := cur.model.Get(); m != "" {
				if pending := cur.pendingModel.Get(); pending != "" {
					return fmt.Sprintf("当前：%s · 下轮生效：%s", m, pending)
				}
				return m
			}
			switch cur.modelState.Get() {
			case modelStateBroken:
				return "模型配置异常，当前以纯 JS 模式运行"
			case modelStateNested:
				return "嵌套会话已禁用 Agent，当前以纯 JS 模式运行"
			default:
				return "未配置模型，当前以纯 JS 模式运行"
			}
		}).Style(s.Padding(6, 9), s.Radius(6), s.MaxWidth(310),
			s.Hover(s.Background(s.Palette.SurfaceHover)))
		button.Children(func() {
			ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
				ui.Show(func() bool { return a.active().model.Get() != "" }, func() {
					ui.Text(func() string {
						cur := a.active()
						cur.modelRevision.Get()
						return cur.formatModelDisplay(cur.model.Get())
					}).Style(s.NoWrap(true), s.MinWidth(0), s.FontSize(13))
					ui.Show(func() bool {
						cur := a.active()
						cur.modelRevision.Get()
						if cur.win == nil || cur.win.Doro() == nil || !cur.win.Doro().CanSetReasoningEffort() {
							return false
						}
						eff := cur.win.Doro().Status().Effort.Effective()
						return eff != "" && eff != llm.EffortDefault
					}, func() {
						kit.Chip(func() string {
							cur := a.active()
							cur.modelRevision.Get()
							if cur.win == nil || cur.win.Doro() == nil {
								return ""
							}
							return effortLabel(cur.win.Doro().Status().Effort.Effective())
						}, ink)
					})
					ui.Show(func() bool {
						cur := a.active()
						return cur.pendingModel.Get() != "" || cur.pendingEffortSet.Get()
					}, func() {
						kit.Chip("下轮", pink)
					})
				})
				ui.Show(func() bool { return a.active().model.Get() == "" }, func() {
					ui.Icon(icon.Must("cpu")).Style(s.Width(14), s.Height(14), muted)
					ui.Text(func() string {
						switch a.active().modelState.Get() {
						case modelStateBroken:
							return "配置异常 · 仅 JS"
						case modelStateNested:
							return "嵌套 · 仅 JS"
						default:
							return "未配置模型 · 仅 JS"
						}
					}).Style(muted, s.NoWrap(true), s.FontSize(12))
				})
				ui.Icon(icon.Must("chevron-down")).Style(s.Width(14), s.Height(14))
			})
		})

		open := a.picker
		ui.OnCleanup(func() { open.Set(false) })
		ui.Watch(open.Get, func(show, _ bool) {
			if !show && button.Valid() && a.c != nil {
				a.c.Post(func() {
					if button.Valid() && button.Focused() {
						a.focus()
					}
				})
			}
		})
		button.OnClick(func() { flip(open) })

		ui.Popover(button, open, func(panel ui.Element) {
			closePicker := func() {
				open.Set(false)
				if a.c != nil {
					a.c.Post(a.focus)
				}
			}
			panel.OnShortcut(0, ui.KeyEscape, closePicker)

			ui.DynamicOn(a.current.Get, func(_ string) {
				p := ui.Untrack(a.active)
				if p.win == nil || p.win.Doro() == nil {
					a.degradedModelPopover(p, closePicker)
					return
				}

				query := ui.NewSignal("")
				msg := ui.NewSignal("")
				highlightIdx := ui.NewSignal(0)
				ui.Watch(query.Get, func(_, _ string) { highlightIdx.Set(0) })

				filteredItems := func() []modelCatalogItem {
					p.modelRevision.Get()
					items := buildModelCatalog(p.modelInfo.Get(), p.win.Doro().Status())
					return flattenModelGroups(groupModelCatalog(filterModelCatalog(items, query.Get())))
				}

				var searchBox ui.Element
				moveHighlight := func(delta int) {
					list := filteredItems()
					if len(list) == 0 {
						highlightIdx.Set(0)
						return
					}
					next := highlightIdx.Peek() + delta
					if next < 0 {
						next = len(list) - 1
					} else if next >= len(list) {
						next = 0
					}
					highlightIdx.Set(next)
					if searchBox.Valid() {
						searchBox.Focus(ui.FocusOptions{PreventScroll: true})
					}
				}

				pickModel := func(id string, closeAfter bool) {
					if err := p.selectModel(id); err != nil {
						msg.Set(err.Error())
						return
					}
					msg.Set("")
					if closeAfter {
						closePicker()
					}
				}

				pickHighlighted := func() {
					list := filteredItems()
					if len(list) == 0 {
						return
					}
					idx := highlightIdx.Peek()
					if idx < 0 || idx >= len(list) {
						idx = 0
					}
					pickModel(list[idx].ID, true)
				}

				panel.OnShortcut(0, ui.KeyDown, func() { moveHighlight(1) })
				panel.OnShortcut(0, ui.KeyUp, func() { moveHighlight(-1) })

				ui.Column().Style(s.Width(364), s.Gap(10), s.Padding(14)).Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text("模型与推理强度").Style(s.FontSize(14), s.FontWeight(s.Semibold), s.Grow(1))
						ui.Show(func() bool { return p.run.Get() != nil }, func() {
							kit.Chip("运行中 · 下轮生效", pink)
						})
						ui.Show(func() bool { return p.run.Get() == nil }, func() {
							kit.Chip("仅当前窗口", ink)
						})
					})

					ui.Text(func() string {
						p.modelRevision.Get()
						curModel := p.formatModelDisplay(p.win.Doro().Status().Model)
						pendingM := p.pendingModel.Get()
						hasPendingE := p.pendingEffortSet.Get()
						pendingE := p.pendingEffort.Get()
						if p.run.Get() != nil {
							if pendingM != "" || hasPendingE {
								target := curModel
								if pendingM != "" {
									target = p.formatModelDisplay(pendingM)
								}
								extra := ""
								if hasPendingE {
									extra = " · 推理 " + effortLabel(pendingE)
								}
								return fmt.Sprintf("当前请求仍使用 %s，不中断；下一轮将切换为 %s%s。", curModel, target, extra)
							}
							return fmt.Sprintf("当前请求正在使用 %s；现在选择会在下一轮生效，不替换当前请求。", curModel)
						}
						return "切换仅作用于当前窗口，不影响其他窗口，且保留现有 JS 变量。"
					}).Style(muted, s.FontSize(12))

					searchBox = ui.TextInput(query).
						Placeholder("搜索提供商或模型（↑↓ 选择，Enter 确认）").
						OnSubmit(pickHighlighted).
						Label("搜索模型与提供商")
					searchBox.OnShortcut(0, ui.KeyDown, func() { moveHighlight(1) })
					searchBox.OnShortcut(0, ui.KeyUp, func() { moveHighlight(-1) })
					searchBox.AutoFocus()

					ui.DynamicOn(p.modelRevision.Get, func(_ int) {
						status := p.win.Doro().Status()
						allItems := buildModelCatalog(p.modelInfo.Get(), status)
						ui.ScrollView().Style(s.MaxHeight(220), s.Gap(6)).Children(func() {
							ui.DynamicOn(query.Get, func(q string) {
								visible := filterModelCatalog(allItems, q)
								if len(visible) == 0 {
									ui.Text("未找到匹配的提供商或模型").Style(muted, s.FontSize(12), s.Padding(10, 6))
									return
								}
								groups := groupModelCatalog(visible)
								ordered := flattenModelGroups(groups)
								indexByID := make(map[string]int, len(ordered))
								for idx, it := range ordered {
									indexByID[it.ID] = idx
								}
								for _, g := range groups {
									group := g
									ui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
										ui.Text(group.Provider).Style(muted, s.FontSize(11), s.FontWeight(s.Semibold), s.Padding(2, 4))
										for _, item := range group.Items {
											it := item
											flatIdx := indexByID[it.ID]
											isCurrent := it.ID == status.Model
											isPending := it.ID == p.pendingModel.Peek()
											isHighlighted := func() bool {
												h := highlightIdx.Get()
												return h == flatIdx
											}
											label := it.Model
											if it.DuplicateName {
												label = fmt.Sprintf("%s (%s)", it.Model, it.Provider)
											}
											rowBtn := kit.Press(ui.ButtonBase().Label(label).Tooltip(it.ID).OnClick(func() {
												pickModel(it.ID, false)
											}).Style(
												s.Width(s.Fill), s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(8),
												s.Padding(6, 8), s.Radius(6),
												s.Hover(s.Background(s.Palette.SurfaceHover)),
												s.When(isHighlighted, s.Background(s.Palette.SurfaceHover)),
											))
											rowBtn.Children(func() {
												glyph := "circle"
												if isCurrent {
													glyph = "check"
												} else if isPending {
													glyph = "clock"
												}
												ui.Icon(icon.Must(glyph)).Style(s.Width(14), s.Height(14), s.Shrink(0))
												ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
													ui.Text(it.Model).Style(s.FontSize(13), s.NoWrap(true))
													if it.DuplicateInGroup {
														ui.Text(it.ID).Style(muted, s.FontSize(11), s.NoWrap(true))
													} else if it.DuplicateName {
														ui.Text(it.Provider).Style(muted, s.FontSize(11), s.NoWrap(true))
													}
												})
												if it.SupportsReasoning {
													kit.Chip("推理", ink)
												}
												if isPending {
													kit.Chip("下轮", pink)
												}
											})
										}
									})
								}
							})
						})

						targetModel := p.targetModelForEffort()
						supported, allowed := p.effortOptionsForModel(targetModel)
						ui.Divider()
						if supported && len(allowed) > 0 {
							labels := make([]string, len(allowed))
							for i, e := range allowed {
								labels[i] = effortLabel(e)
							}
							curEff := status.Effort.Effective()
							if p.pendingEffortSet.Peek() {
								curEff = p.pendingEffort.Peek()
							} else if targetModel != status.Model {
								if it, ok := p.catalogItem(targetModel); ok && it.DefaultEffort != "" {
									curEff = it.DefaultEffort
								} else {
									curEff = llm.EffortDefault
								}
							}
							if !slices.Contains(allowed, curEff) {
								curEff = allowed[0]
							}
							effSig := ui.NewSignal(effortLabel(curEff))
							ui.Watch(effSig.Get, func(chosen, prev string) {
								if prev == "" || chosen == prev {
									return
								}
								if err := p.setEffort(effortFromLabel(chosen)); err != nil {
									msg.Set(err.Error())
									effSig.Set(prev)
									return
								}
								msg.Set("")
								if a.c != nil {
									a.c.Post(func() {
										if searchBox.Valid() {
											searchBox.Focus(ui.FocusOptions{PreventScroll: true})
										}
									})
								}
							})
							ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
								ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
									ui.Text("推理强度").Style(s.FontSize(12), s.FontWeight(s.Semibold))
									ui.Spacer()
									ui.Text(func() string {
										if p.run.Get() != nil {
											return "下一轮生效"
										}
										return "当前：" + effortLabel(curEff)
									}).Style(muted, s.FontSize(11))
								})
								choice.Segments("推理强度", labels, effSig)
							})
						} else {
							ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
								ui.Icon(icon.Must("info")).Style(s.Width(13), s.Height(13), muted)
								ui.Text("当前模型不支持推理强度设置").Style(muted, s.FontSize(12))
							})
						}
					})

					ui.Show(func() bool { return msg.Get() != "" }, func() {
						ui.Text(msg).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
					})

					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Button("模型与提供商设置…").OnClick(func() {
							closePicker()
							a.openOnboardingDialog()
						}).Style(s.FontSize(12), s.Padding(4, 8))
						ui.Show(func() bool { return p.pendingModel.Get() != "" || p.pendingEffortSet.Get() }, func() {
							ui.Button("取消下轮切换").OnClick(func() {
								p.pendingModel.Set("")
								p.pendingEffort.Set("")
								p.pendingEffortSet.Set(false)
								p.pendingEffortTarget = ""
								p.modelRevision.Update(func(n int) int { return n + 1 })
								msg.Set("")
							}).Style(s.FontSize(12), s.Padding(4, 8))
						})
						ui.Spacer()
						ui.PrimaryButton("完成").OnClick(closePicker)
					})
				})
			})
		})
	})
}

func (a *workspace) degradedModelPopover(p *sheet, closePicker func()) {
	ui.Column().Style(s.Width(340), s.Gap(10), s.Padding(14)).Children(func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Icon(icon.Must("cpu")).Style(s.Width(16), s.Height(16), muted)
			ui.Text("模型未就绪").Style(s.FontSize(14), s.FontWeight(s.Semibold), s.Grow(1))
			kit.Chip("仅 JS 模式", ink)
		})
		switch p.modelState.Get() {
		case modelStateBroken:
			ui.Text("无法加载 doro 模型配置（配置文件语法错误、缺少凭据或协议无效）。出于安全原因未回显配置原文或密钥。").Style(muted, s.FontSize(12))
			ui.Text("当前窗口的本地 JS 执行与历史记录不受影响。修复配置后（可运行 doro doctor 检查），可新建窗口重新检测配置。").Style(muted, s.FontSize(12))
		case modelStateNested:
			ui.Text("检测到当前运行在 doro 子进程中，已自动停用嵌套 Agent；本地 JS 与历史记录仍可正常使用。").Style(muted, s.FontSize(12))
		default:
			ui.Text("首次启动或尚未配置提供商与模型。当前窗口保留完整本地 JS 运行环境与历史记录，不依赖外部账号服务。").Style(muted, s.FontSize(12))
			ui.Text(fmt.Sprintf("配置 %s 或设置 DORO_API_KEY / DORO_MODEL 后，可点击下方按钮新建窗口加载模型。", cli.DefaultConfigPath())).Style(muted, s.FontSize(12))
		}
		ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Padding(4, 0, 0, 0)).Children(func() {
			ui.PrimaryButton("配置模型…").OnClick(func() {
				closePicker()
				a.openOnboardingDialog()
			})
			ui.Button("新建窗口检测配置").OnClick(func() {
				closePicker()
				a.openWindow()
			})
			ui.Spacer()
			ui.Button("关闭").OnClick(closePicker)
		})
	})
}

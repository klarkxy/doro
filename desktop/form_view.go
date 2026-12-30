package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/form"
	"github.com/ELY-Open-Source/CrychicUI/input"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/deepview"
	"github.com/klarkxy/doro/internal/window"
)

const customChoiceSentinel = "__doro_custom_choice__"

// formState stores uncommitted widget signals keyed by request ID so virtual
// list recycling, streaming reflow, and window switches never lose user input.
type formState struct {
	requestID string
	card      *deepview.Card
	redact    func(string) string

	textVals   map[string]*ui.Signal[string]
	numVals    map[string]*ui.Signal[float64]
	boolVals   map[string]*ui.Signal[bool]
	singleVals map[string]*ui.Signal[string]
	multiVals  map[string]*ui.Signal[[]string]
	customVals map[string]*ui.Signal[string]
	fieldErrs  map[string]*ui.Signal[string]

	formErr   *ui.Signal[string]
	status    *ui.Signal[string] // "", "submitted", "cancelled", "timed_out", "readonly"
	summary   *ui.Signal[string]
	committed bool

	composing map[string]func() bool
	controls  *cardView
}

func (p *sheet) formStateFor(requestID string, card *deepview.Card, redact func(string) string) *formState {
	if p.forms == nil {
		p.forms = map[string]*formState{}
	}
	if existing := p.forms[requestID]; existing != nil {
		return existing
	}
	st := &formState{
		requestID:  requestID,
		card:       card,
		redact:     redact,
		textVals:   map[string]*ui.Signal[string]{},
		numVals:    map[string]*ui.Signal[float64]{},
		boolVals:   map[string]*ui.Signal[bool]{},
		singleVals: map[string]*ui.Signal[string]{},
		multiVals:  map[string]*ui.Signal[[]string]{},
		customVals: map[string]*ui.Signal[string]{},
		fieldErrs:  map[string]*ui.Signal[string]{},
		formErr:    ui.NewSignal(""),
		status:     ui.NewSignal(""),
		summary:    ui.NewSignal(""),
		composing:  map[string]func() bool{},
		controls:   newCard(card, ""),
	}
	st.controls.redact = redact
	st.initFromCard()
	p.forms[requestID] = st
	return st
}

func newReadOnlyFormState(requestID string, card *deepview.Card, status, summary string, redact func(string) string) *formState {
	if status == "" {
		status = "readonly"
	}
	st := &formState{
		requestID: requestID,
		card:      card,
		redact:    redact,
		formErr:   ui.NewSignal(""),
		status:    ui.NewSignal(status),
		summary:   ui.NewSignal(summary),
		committed: true,
		controls:  newCard(card, ""),
	}
	st.controls.redact = redact
	return st
}

func (st *formState) initFromCard() {
	st.card.View.Walk(func(n *deepview.Node) {
		switch n.Type {
		case "input":
			sVal, _ := n.DefaultValue().(string)
			st.textVals[n.ID] = ui.NewSignal(sVal)
			st.fieldErrs[n.ID] = ui.NewSignal("")
		case "number":
			def := n.DefaultValue()
			if f, ok := def.(float64); ok && n.Value != nil {
				st.textVals[n.ID] = ui.NewSignal(deepview.Text(f))
				st.numVals[n.ID] = ui.NewSignal(f)
			} else {
				initial := float64(0)
				if n.Min != nil {
					initial = *n.Min
				}
				st.textVals[n.ID] = ui.NewSignal("")
				st.numVals[n.ID] = ui.NewSignal(initial)
			}
			st.fieldErrs[n.ID] = ui.NewSignal("")
		case "slider":
			f, _ := n.DefaultValue().(float64)
			st.numVals[n.ID] = ui.NewSignal(f)
			st.fieldErrs[n.ID] = ui.NewSignal("")
		case "toggle":
			b, _ := n.DefaultValue().(bool)
			st.boolVals[n.ID] = ui.NewSignal(b)
			st.fieldErrs[n.ID] = ui.NewSignal("")
		case "choice":
			if n.Multi {
				var initLabels []string
				customText := ""
				if arr, ok := n.DefaultValue().([]any); ok {
					for _, item := range arr {
						matched := false
						for _, opt := range n.Options {
							if deepview.ScalarKey(opt.EffectiveValue()) == deepview.ScalarKey(item) {
								initLabels = append(initLabels, opt.Label)
								matched = true
								break
							}
						}
						if !matched && n.AllowCustom {
							if cs, ok := item.(string); ok {
								customText = cs
							}
						}
					}
				}
				st.multiVals[n.ID] = ui.NewSignalFunc(initLabels, slices.Equal)
				st.customVals[n.ID] = ui.NewSignal(customText)
			} else {
				initLabel := ""
				customText := ""
				def := n.DefaultValue()
				for _, opt := range n.Options {
					if deepview.ScalarKey(opt.EffectiveValue()) == deepview.ScalarKey(def) {
						initLabel = opt.Label
						break
					}
				}
				if initLabel == "" && n.AllowCustom {
					if cs, ok := def.(string); ok && strings.TrimSpace(cs) != "" {
						initLabel = customChoiceSentinel
						customText = cs
					}
				}
				if initLabel == "" && len(n.Options) > 0 {
					initLabel = n.Options[0].Label
				}
				st.singleVals[n.ID] = ui.NewSignal(initLabel)
				st.customVals[n.ID] = ui.NewSignal(customText)
			}
			st.fieldErrs[n.ID] = ui.NewSignal("")
		case "options":
			if n.Multi {
				st.multiVals[n.ID] = ui.NewSignalFunc([]string(nil), slices.Equal)
			} else {
				st.singleVals[n.ID] = ui.NewSignal("")
			}
			st.customVals[n.ID] = ui.NewSignal("")
			st.fieldErrs[n.ID] = ui.NewSignal("")
		}
	})
}

func (st *formState) safe(text string) string {
	if st.redact != nil && st.redact(text) != text {
		return "内容已隐藏"
	}
	return text
}

func (st *formState) anyComposing() bool {
	for _, fn := range st.composing {
		if fn != nil && fn() {
			return true
		}
	}
	return false
}

func (st *formState) collectInputs() map[string]any {
	inputs := st.card.InputNodes()
	raw := make(map[string]any, len(inputs))
	for _, n := range inputs {
		switch n.Type {
		case "input":
			raw[n.ID] = st.textVals[n.ID].Peek()
		case "number":
			raw[n.ID] = st.textVals[n.ID].Peek()
		case "slider":
			raw[n.ID] = st.numVals[n.ID].Peek()
		case "toggle":
			raw[n.ID] = st.boolVals[n.ID].Peek()
		case "choice":
			if n.Multi {
				picked := st.multiVals[n.ID].Peek()
				out := make([]any, 0, len(picked)+1)
				for _, label := range picked {
					for _, opt := range n.Options {
						if opt.Label == label {
							out = append(out, opt.EffectiveValue())
							break
						}
					}
				}
				if n.AllowCustom {
					if custom := strings.TrimSpace(st.customVals[n.ID].Peek()); custom != "" {
						out = append(out, custom)
					}
				}
				raw[n.ID] = out
			} else {
				label := st.singleVals[n.ID].Peek()
				if n.AllowCustom && label == customChoiceSentinel {
					raw[n.ID] = st.customVals[n.ID].Peek()
				} else {
					var val any = label
					for _, opt := range n.Options {
						if opt.Label == label {
							val = opt.EffectiveValue()
							break
						}
					}
					raw[n.ID] = val
				}
			}
		}
	}
	return raw
}

func (st *formState) collectOptionsSelection(n *deepview.Node, quickLabel string) []string {
	if quickLabel != "" {
		return []string{quickLabel}
	}
	if n.Multi {
		sel := slices.Clone(st.multiVals[n.ID].Peek())
		if n.AllowCustom {
			if custom := strings.TrimSpace(st.customVals[n.ID].Peek()); custom != "" {
				sel = append(sel, custom)
			}
		}
		return sel
	}
	label := st.singleVals[n.ID].Peek()
	if n.AllowCustom && label == customChoiceSentinel {
		if custom := strings.TrimSpace(st.customVals[n.ID].Peek()); custom != "" {
			return []string{custom}
		}
		return nil
	}
	if label == "" {
		return nil
	}
	return []string{label}
}

func (st *formState) clearFieldError(id string) {
	if sig := st.fieldErrs[id]; sig != nil && sig.Peek() != "" {
		sig.Set("")
	}
	if st.formErr.Peek() != "" {
		st.formErr.Set("")
	}
}

func (st *formState) clearErrors() {
	st.formErr.Set("")
	for _, sig := range st.fieldErrs {
		sig.Set("")
	}
}

func (st *formState) defaultSubmitAction() string {
	answers := st.card.AnswerNodes()
	for _, a := range answers {
		if a.Type == "submit" {
			return a.ID
		}
	}
	if len(answers) == 1 {
		return answers[0].ID
	}
	return ""
}

func (st *formState) submit(p *sheet, v *interaction, actionID string, selected []string) bool {
	// Security boundary: ordinary Deep View forms can ONLY settle a ViewPrompt
	// and must NEVER answer or bypass permission/action approval/secret prompts.
	if v == nil || v.viewPrompt == nil || v.confirm != nil || v.actionApproval != nil || v.secretPrompt != nil || st.status.Peek() != "" || st.anyComposing() {
		return false
	}
	st.clearErrors()
	ans, fieldErrs, err := st.card.ValidateAnswer(st.requestID, actionID, st.collectInputs(), selected)
	if err != nil {
		for k, msg := range fieldErrs {
			if sig := st.fieldErrs[k]; sig != nil {
				sig.Set(msg)
			}
		}
		if len(fieldErrs) > 0 {
			st.formErr.Set("请先修正表单中的错误项。")
		} else {
			st.formErr.Set(err.Error())
		}
		return false
	}
	if !v.submitView(ans.ToMap()) {
		st.formErr.Set("该请求已结束或失效，无法重复提交。")
		return false
	}
	st.status.Set("submitted")
	st.summary.Set(st.safe(st.card.AnswerSummary(ans)))
	st.commitHistoryRow(p)
	return true
}

func (st *formState) cancel(p *sheet, v *interaction) bool {
	if v == nil || v.viewPrompt == nil || v.confirm != nil || v.actionApproval != nil || v.secretPrompt != nil || st.status.Peek() != "" {
		return false
	}
	if !v.cancelView() {
		return false
	}
	st.status.Set("cancelled")
	st.commitHistoryRow(p)
	return true
}

func (st *formState) settleClosed(p *sheet, err error) {
	if st.status.Peek() == "" {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, window.ErrViewTimeout) {
			st.status.Set("timed_out")
		} else {
			st.status.Set("cancelled")
		}
	}
	st.commitHistoryRow(p)
}

func (st *formState) commitHistoryRow(p *sheet) {
	if st.committed {
		return
	}
	st.committed = true
	p.number++
	p.beforeTail(&row{
		id:      p.number,
		kind:    "form",
		caption: "表单",
		text:    st.safe(st.card.AccessibleText()),
		form:    st,
	})
}

func formStatusLabel(status string) (string, s.Color) {
	switch status {
	case "submitted":
		return "已提交", s.Palette.Accent
	case "cancelled":
		return "已取消", s.Palette.TextMuted
	case "timed_out":
		return "已超时", s.Palette.Danger
	case "readonly":
		return "历史只读", s.Palette.TextMuted
	default:
		return "等待回答", pink
	}
}

func (a *workspace) drawFormCard(p *sheet, st *formState, v *interaction, readOnly bool) {
	live := !readOnly && v != nil && v.viewPrompt != nil && v.confirm == nil && v.actionApproval == nil && v.secretPrompt == nil
	// Single visual boundary: render all form controls flat inside one container.
	ui.Column().Label(st.safe(st.card.AccessibleText())).Style(
		s.Width(s.Fill), s.MinWidth(0), s.Padding(12, 14),
		s.Background(side), s.BorderWidth(1), s.BorderColor(s.Palette.Border),
		s.Gap(10), s.Radius(8),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(st.safe(st.card.Title)).Style(s.Grow(1), s.MinWidth(0), s.FontWeight(s.Semibold), s.FontSize(15)).Selectable()
			ui.DynamicOn(st.status.Get, func(status string) {
				if readOnly && status == "" {
					status = "readonly"
				}
				label, color := formStatusLabel(status)
				ui.Text(label).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(color), s.NoWrap(true))
			})
		})
		ui.DynamicOn(st.status.Get, func(status string) {
			if !live || status != "" {
				if readOnly && status == "" {
					status = "readonly"
				}
				msg := st.summary.Get()
				if msg == "" {
					switch status {
					case "cancelled":
						msg = "已取消，未提交答案。"
					case "timed_out":
						msg = "请求已超时，该卡片已转为只读。"
					default:
						msg = "历史交互卡片（只读，不可再提交）。"
					}
				}
				ui.Text(st.safe(msg)).Style(s.FontSize(13), muted).Selectable()
				return
			}

			ui.Text("普通交互表单 · 仅收集输入数据，不授予高风险或系统操作权限").Unselectable().Style(s.FontSize(11), muted)
			firstAssigned := false
			a.drawFormNode(p, st, v, &st.card.View, &firstAssigned)

			ui.DynamicOn(st.formErr.Get, func(errText string) {
				if errText != "" {
					ui.Text(errText).Style(s.TextColor(s.Palette.Danger), s.FontSize(13))
				}
			})
		})
	})
}

func (a *workspace) drawFormNode(p *sheet, st *formState, v *interaction, n *deepview.Node, firstAssigned *bool) {
	switch n.Type {
	case "stack":
		ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(10)).Children(func() {
			for i := range n.Children {
				a.drawFormNode(p, st, v, &n.Children[i], firstAssigned)
			}
		})
	case "row":
		ui.Row().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(10)).Children(func() {
			for i := range n.Children {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(4)).Children(func() {
					a.drawFormNode(p, st, v, &n.Children[i], firstAssigned)
				})
			}
		})
	case "tabs":
		ctl := st.controls.state(n)
		ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(8)).Children(func() {
			ui.Row().Style(s.Gap(6)).Children(func() {
				for i := range n.Children {
					idx := i
					label := n.Children[i].Label
					b := ui.Button(label).OnClick(func() { ctl.tab.Set(idx) }).KeepFocus()
					b.Style(s.FontSize(13), s.Padding(4, 10))
				}
			})
			ui.DynamicOn(ctl.tab.Get, func(idx int) {
				if idx < 0 || idx >= len(n.Children) {
					idx = 0
				}
				a.drawFormNode(p, st, v, &n.Children[idx], firstAssigned)
			})
		})
	case "choice":
		a.drawFormChoice(p, st, v, n, firstAssigned)
	case "input":
		a.drawFormInput(p, st, v, n, firstAssigned)
	case "number":
		a.drawFormNumber(p, st, v, n, firstAssigned)
	case "slider":
		a.drawFormSlider(st, n)
	case "toggle":
		a.drawFormToggle(st, n)
	case "options":
		a.drawFormOptions(p, st, v, n, firstAssigned)
	case "submit":
		a.drawFormSubmit(p, st, v, n)
	default:
		a.drawNode(p, st.controls, n)
	}
}

func fieldHeading(label string, required bool) string {
	if required {
		return label + " *"
	}
	return label
}

func (a *workspace) drawFormChoice(p *sheet, st *formState, v *interaction, n *deepview.Node, firstAssigned *bool) {
	errSig := st.fieldErrs[n.ID]
	form.FieldBox(fieldHeading(n.Label, n.Required), func() {
		if n.Caption != "" {
			kit.Muted(n.Caption).Style(s.FontSize(12))
		}
		if n.Multi {
			sig := st.multiVals[n.ID]
			ui.Column().Style(s.Gap(6), s.Width(s.Fill)).Children(func() {
				for _, opt := range n.Options {
					label := opt.Label
					checked := ui.NewSignal(slices.Contains(sig.Peek(), label))
					syncing := false
					ui.Watch(checked.Get, func(on, _ bool) {
						if syncing {
							return
						}
						syncing = true
						cur := slices.Clone(sig.Peek())
						idx := slices.Index(cur, label)
						if on && idx < 0 {
							sig.Set(append(cur, label))
						} else if !on && idx >= 0 {
							sig.Set(slices.Delete(cur, idx, idx+1))
						}
						st.clearFieldError(n.ID)
						syncing = false
					})
					ui.Watch(func() bool { return slices.Contains(sig.Get(), label) }, func(on, _ bool) {
						if syncing {
							return
						}
						syncing = true
						checked.Set(on)
						st.clearFieldError(n.ID)
						syncing = false
					})
					choice.Check(label, checked)
					if opt.Description != "" {
						kit.Muted(opt.Description).Style(s.FontSize(12), s.Padding(0, 0, 2, 24))
					}
				}
			})
			if n.AllowCustom {
				a.drawCustomInput(p, st, v, n, false, firstAssigned)
			}
		} else {
			sig := st.singleVals[n.ID]
			hasDesc := false
			for _, opt := range n.Options {
				if opt.Description != "" {
					hasDesc = true
					break
				}
			}
			if hasDesc || n.AllowCustom {
				ui.RadioGroup(func() {
					ui.Column().Style(s.Gap(6), s.Width(s.Fill)).Children(func() {
						for _, opt := range n.Options {
							if opt.Description != "" {
								choice.OptionCard(opt.Label, opt.Description, opt.Label, sig).OnChange(func() { st.clearFieldError(n.ID) })
							} else {
								choice.Option(opt.Label, opt.Label, sig).OnChange(func() { st.clearFieldError(n.ID) })
							}
						}
						if n.AllowCustom {
							choice.Option("其他（自定义）", customChoiceSentinel, sig).OnChange(func() { st.clearFieldError(n.ID) })
						}
					})
				}).Label(n.Label)
				if n.AllowCustom {
					ui.Show(func() bool { return sig.Get() == customChoiceSentinel }, func() {
						a.drawCustomInput(p, st, v, n, false, firstAssigned)
					})
				}
			} else {
				labels := make([]string, len(n.Options))
				for i, opt := range n.Options {
					labels[i] = opt.Label
				}
				choice.OptionGroup(n.Label, labels, sig, choice.OptionGroupOptions{}).OnChange(func() { st.clearFieldError(n.ID) })
			}
		}
		ui.DynamicOn(errSig.Get, func(msg string) {
			if msg != "" {
				ui.Text(msg).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
			}
		})
	})
}

func (a *workspace) drawCustomInput(p *sheet, st *formState, v *interaction, n *deepview.Node, isOptions bool, firstAssigned *bool) {
	placeholder := n.CustomPlaceholder
	if placeholder == "" {
		placeholder = "输入自定义内容…"
	}
	sig := st.customVals[n.ID]
	in := ui.TextInput(sig).Placeholder(placeholder)
	in.Label(n.ID + " 自定义").Style(s.Width(s.Fill))
	compKey := n.ID + ":custom"
	st.composing[compKey] = in.Composing
	ui.OnCleanup(func() { delete(st.composing, compKey) })
	in.OnSubmit(func() {
		if in.Composing() || st.anyComposing() {
			return
		}
		if isOptions {
			st.submit(p, v, n.ID, st.collectOptionsSelection(n, ""))
			return
		}
		if act := st.defaultSubmitAction(); act != "" {
			st.submit(p, v, act, nil)
		}
	})
	if !*firstAssigned {
		*firstAssigned = true
		v.field = in.Element
		if a.current.Peek() == p.id && !a.picker.Peek() && !a.drawer.Peek() && !a.inspector.Peek() {
			v.field.AutoFocus(ui.FocusOptions{PreventScroll: true})
		}
	}
}

func (a *workspace) drawFormInput(p *sheet, st *formState, v *interaction, n *deepview.Node, firstAssigned *bool) {
	sig := st.textVals[n.ID]
	errSig := st.fieldErrs[n.ID]
	ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
		ui.Text(fieldHeading(n.Label, n.Required)).Style(s.FontSize(13), s.FontWeight(s.Semibold))
		if n.Caption != "" {
			kit.Muted(n.Caption).Style(s.FontSize(12))
		}
		if n.Multiline {
			area := ui.TextArea(sig).Lines(3, 8).Placeholder(n.Placeholder).ReadOnly(n.ReadOnly)
			area.Label(n.Label).Style(s.Width(s.Fill))
			st.composing[n.ID] = area.Composing
			ui.OnCleanup(func() { delete(st.composing, n.ID) })
			area.OnSubmit(func() {
				if area.Composing() || st.anyComposing() {
					return
				}
				if act := st.defaultSubmitAction(); act != "" {
					st.submit(p, v, act, nil)
				}
			})
			if !*firstAssigned && !n.ReadOnly {
				*firstAssigned = true
				v.field = area.Element
				if a.current.Peek() == p.id && !a.picker.Peek() && !a.drawer.Peek() && !a.inspector.Peek() {
					v.field.AutoFocus(ui.FocusOptions{PreventScroll: true})
				}
			}
		} else {
			in := ui.TextInput(sig).Placeholder(n.Placeholder).ReadOnly(n.ReadOnly)
			in.Label(n.Label).Style(s.Width(s.Fill))
			st.composing[n.ID] = in.Composing
			ui.OnCleanup(func() { delete(st.composing, n.ID) })
			in.OnSubmit(func() {
				if in.Composing() || st.anyComposing() {
					return
				}
				if act := st.defaultSubmitAction(); act != "" {
					st.submit(p, v, act, nil)
				}
			})
			if !*firstAssigned && !n.ReadOnly {
				*firstAssigned = true
				v.field = in.Element
				if a.current.Peek() == p.id && !a.picker.Peek() && !a.drawer.Peek() && !a.inspector.Peek() {
					v.field.AutoFocus(ui.FocusOptions{PreventScroll: true})
				}
			}
		}
		ui.Watch(sig.Get, func(_, _ string) { st.clearFieldError(n.ID) })
		ui.DynamicOn(errSig.Get, func(msg string) {
			if msg != "" {
				ui.Text(msg).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
			}
		})
	})
}

func (a *workspace) drawFormNumber(p *sheet, st *formState, v *interaction, n *deepview.Node, firstAssigned *bool) {
	textSig := st.textVals[n.ID]
	numSig := st.numVals[n.ID]
	errSig := st.fieldErrs[n.ID]
	ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
		heading := fieldHeading(n.Label, n.Required)
		if n.Unit != "" {
			heading += " (" + n.Unit + ")"
		}
		ui.Text(heading).Style(s.FontSize(13), s.FontWeight(s.Semibold))
		if n.Caption != "" {
			kit.Muted(n.Caption).Style(s.FontSize(12))
		}
		ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
			in := ui.TextInput(textSig).Placeholder("输入数字")
			in.Label(n.Label).Style(s.Grow(1), s.MinWidth(0))
			st.composing[n.ID] = in.Composing
			ui.OnCleanup(func() { delete(st.composing, n.ID) })
			in.OnSubmit(func() {
				if in.Composing() || st.anyComposing() {
					return
				}
				if act := st.defaultSubmitAction(); act != "" {
					st.submit(p, v, act, nil)
				}
			})
			if !*firstAssigned {
				*firstAssigned = true
				v.field = in.Element
				if a.current.Peek() == p.id && !a.picker.Peek() && !a.drawer.Peek() && !a.inspector.Peek() {
					v.field.AutoFocus(ui.FocusOptions{PreventScroll: true})
				}
			}
			// CrychicUI NumberField defaults Max==0 to 100, so only mount it when Max > 0.
			if n.Min != nil && n.Max != nil && *n.Max > 0 {
				step := float64(1)
				if n.Step != nil {
					step = *n.Step
				}
				syncing := false
				ui.Watch(textSig.Get, func(raw, _ string) {
					st.clearFieldError(n.ID)
					if syncing {
						return
					}
					if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && f >= *n.Min && f <= *n.Max {
						syncing = true
						numSig.Set(f)
						syncing = false
					}
				})
				input.NumberField(n.Label, numSig, input.NumberFieldOptions{Min: *n.Min, Max: *n.Max, Step: step}).OnChange(func() {
					if syncing {
						return
					}
					syncing = true
					textSig.Set(deepview.Text(numSig.Peek()))
					st.clearFieldError(n.ID)
					syncing = false
				})
			} else {
				ui.Watch(textSig.Get, func(_, _ string) { st.clearFieldError(n.ID) })
			}
		})
		ui.DynamicOn(errSig.Get, func(msg string) {
			if msg != "" {
				ui.Text(msg).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
			}
		})
	})
}

func (a *workspace) drawFormSlider(st *formState, n *deepview.Node) {
	numSig := st.numVals[n.ID]
	errSig := st.fieldErrs[n.ID]
	step := float64(1)
	if n.Step != nil {
		step = *n.Step
	}
	ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
			ui.Text(n.Label).Style(s.FontSize(13), s.FontWeight(s.Semibold))
			ui.Spacer()
			ui.Text(func() string {
				return st.safe(deepview.FormatValueUnit(numSig.Get(), n.Unit))
			}).Style(s.Font(mono), s.FontSize(13), muted)
		})
		choice.ValueSlider(n.Label, numSig, *n.Min, *n.Max, choice.ValueSliderOptions{Step: step})
		ui.DynamicOn(errSig.Get, func(msg string) {
			if msg != "" {
				ui.Text(msg).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
			}
		})
	})
}

func (a *workspace) drawFormToggle(st *formState, n *deepview.Node) {
	sig := st.boolVals[n.ID]
	errSig := st.fieldErrs[n.ID]
	ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
		if n.Required {
			choice.Check(fieldHeading(n.Label, true), sig).OnChange(func() { st.clearFieldError(n.ID) })
			if n.Caption != "" {
				kit.Muted(n.Caption).Style(s.FontSize(12), s.Padding(0, 0, 0, 24))
			}
		} else {
			choice.ToggleRow(n.Label, n.Caption, sig).OnChange(func() { st.clearFieldError(n.ID) })
		}
		ui.DynamicOn(errSig.Get, func(msg string) {
			if msg != "" {
				ui.Text(msg).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
			}
		})
	})
}

func (a *workspace) drawFormOptions(p *sheet, st *formState, v *interaction, n *deepview.Node, firstAssigned *bool) {
	errSig := st.fieldErrs[n.ID]
	quickClick := !n.Multi && !n.AllowCustom && len(st.card.InputNodes()) == 0
	ui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
		if n.Label != "" {
			ui.Text(n.Label).Style(s.FontSize(13), s.FontWeight(s.Semibold))
		}
		if n.Caption != "" {
			kit.Muted(n.Caption).Style(s.FontSize(12))
		}
		if quickClick {
			ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				for _, opt := range n.Options {
					label := opt.Label
					desc := opt.Description
					btn := ui.ButtonBase().KeepFocus().Label(label).OnClick(func() {
						st.submit(p, v, n.ID, []string{label})
					}).Disabled(func() bool { return st.anyComposing() || st.status.Get() != "" }).Style(
						s.Width(s.Fill), s.Padding(10, 12), s.Radius(8),
						s.Background(surface), s.BorderWidth(1), s.BorderColor(s.Palette.Border),
						s.Hover(s.BorderColor(s.Palette.Accent)),
					)
					btn.Children(func() {
						ui.Column().Style(s.Gap(2), s.Width(s.Fill)).Children(func() {
							ui.Text(label).Style(s.FontWeight(s.Semibold), s.FontSize(14))
							if desc != "" {
								kit.Muted(desc).Style(s.FontSize(12))
							}
						})
					})
				}
			})
			ui.Row().Style(s.Gap(10), s.Justify(s.End)).Children(func() {
				ui.Button("取消").OnClick(func() { st.cancel(p, v) })
			})
		} else {
			if n.Multi {
				sig := st.multiVals[n.ID]
				for _, opt := range n.Options {
					label := opt.Label
					checked := ui.NewSignal(slices.Contains(sig.Peek(), label))
					syncing := false
					ui.Watch(checked.Get, func(on, _ bool) {
						if syncing {
							return
						}
						syncing = true
						cur := slices.Clone(sig.Peek())
						idx := slices.Index(cur, label)
						if on && idx < 0 {
							sig.Set(append(cur, label))
						} else if !on && idx >= 0 {
							sig.Set(slices.Delete(cur, idx, idx+1))
						}
						st.clearFieldError(n.ID)
						syncing = false
					})
					ui.Watch(func() bool { return slices.Contains(sig.Get(), label) }, func(on, _ bool) {
						if syncing {
							return
						}
						syncing = true
						checked.Set(on)
						st.clearFieldError(n.ID)
						syncing = false
					})
					choice.Check(label, checked)
				}
			} else {
				sig := st.singleVals[n.ID]
				ui.RadioGroup(func() {
					ui.Column().Style(s.Gap(6), s.Width(s.Fill)).Children(func() {
						for _, opt := range n.Options {
							if opt.Description != "" {
								choice.OptionCard(opt.Label, opt.Description, opt.Label, sig).OnChange(func() { errSig.Set("") })
							} else {
								choice.Option(opt.Label, opt.Label, sig).OnChange(func() { errSig.Set("") })
							}
						}
						if n.AllowCustom {
							choice.Option("其他（自定义）", customChoiceSentinel, sig).OnChange(func() { errSig.Set("") })
						}
					})
				}).Label(n.ID)
			}
			if n.AllowCustom {
				if n.Multi {
					a.drawCustomInput(p, st, v, n, true, firstAssigned)
				} else {
					ui.Show(func() bool { return st.singleVals[n.ID].Get() == customChoiceSentinel }, func() {
						a.drawCustomInput(p, st, v, n, true, firstAssigned)
					})
				}
			}
			ui.Row().Style(s.Gap(10), s.Justify(s.End)).Children(func() {
				ui.Button("取消").KeepFocus().OnClick(func() { st.cancel(p, v) })
				ui.PrimaryButton("确认选择").KeepFocus().OnClick(func() {
					sel := st.collectOptionsSelection(n, "")
					st.submit(p, v, n.ID, sel)
				}).Disabled(func() bool { return st.anyComposing() || st.status.Get() != "" })
			})
		}
		ui.DynamicOn(errSig.Get, func(msg string) {
			if msg != "" {
				ui.Text(msg).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
			}
		})
	})
}

func (a *workspace) drawFormSubmit(p *sheet, st *formState, v *interaction, n *deepview.Node) {
	submitLabel := n.Label
	if submitLabel == "" {
		submitLabel = "提交"
	}
	cancelLabel := n.CancelLabel
	if cancelLabel == "" {
		cancelLabel = "取消"
	}
	ui.Row().Style(s.Width(s.Fill), s.Gap(10), s.Justify(s.End)).Children(func() {
		ui.Button(cancelLabel).KeepFocus().OnClick(func() { st.cancel(p, v) })
		ui.PrimaryButton(submitLabel).KeepFocus().OnClick(func() {
			st.submit(p, v, n.ID, nil)
		}).Disabled(func() bool { return st.anyComposing() || st.status.Get() != "" })
	})
}

// formatPendingFollowupBanner summarizes queued follow-up drafts waiting for input turn.
func formatPendingFollowupBanner(items []string) string {
	if len(items) == 0 {
		return ""
	}
	if len(items) == 1 {
		return fmt.Sprintf("已暂存追问草稿（本轮结束后填入 AI 输入框）：%s", items[0])
	}
	return fmt.Sprintf("已暂存 %d 条追问草稿（本轮结束后填入 AI 输入框）：%s", len(items), items[len(items)-1])
}

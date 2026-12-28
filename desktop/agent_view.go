package main

import (
	"fmt"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/klarkxy/doro/internal/llm"
)

func (a *workspace) busy(p *sheet) {
	ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(8)).Children(func() {
		ui.DynamicOn(p.waiting.Get, func(v *interaction) {
			if v == nil {
				ui.Row().Style(s.Gap(8), s.Padding(8, 0, 12, 90)).Children(func() {
					ui.Icon(icon.Must("clock")).Style(muted, s.Width(15), s.Height(15))
					ui.Text(func() string {
						if e := p.run.Get(); e != nil && e.stopping.Get() {
							return "正在停止…"
						}
						return "运行中…"
					}).Style(muted)
				})
				return
			}
			if v.viewPrompt != nil && v.formCard != nil {
				st := p.formStateFor(v.viewPrompt.Request.RequestID, v.formCard, v.formRedact)
				a.drawFormCard(p, st, v, false)
				return
			}
			ui.Column().Style(s.Padding(14, 16), s.Gap(10), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
				if v.confirm != nil {
					ui.Text("允许这次执行吗？").Style(s.FontWeight(s.Semibold))
					ui.Text("代码可使用当前窗口的本机权限，包括文件和命令。").Style(muted)
					ui.Text("执行代码").Style(s.FontWeight(s.Semibold))
					ui.Text(strings.ReplaceAll(v.detail, "\x1b", "\\x1b")).Style(s.Font(mono), s.FontSize(14), s.Background(surface), s.Padding(8)).Selectable()
					ui.Divider()
					if v.inputs == "" {
						ui.Text("未传入参数").Style(muted)
					} else {
						ui.Text("输入参数").Style(s.FontWeight(s.Semibold))
						ui.Text(v.inputs).Style(s.Font(mono), s.FontSize(14), s.Background(surface), s.Padding(8)).Selectable()
					}
					ui.Row().Style(s.Gap(12)).Children(func() {
						ui.Button("拒绝").OnClick(func() { v.decide(false) })
						ui.PrimaryButton("仅允许这次").OnClick(func() { v.decide(true) })
					})
					return
				}
				ui.Text("回答这次追问").Style(s.FontWeight(s.Semibold))
				if v.reply == nil {
					v.reply = ui.NewSignal("")
					v.asJS = ui.NewSignal(false)
				}
				var box *ui.TextAreaElement
				send := func() {
					if box != nil && box.Composing() {
						return
					}
					v.answer(v.reply.Peek(), v.asJS.Peek())
				}
				box = ui.TextArea(v.reply).Lines(1, 10).OnSubmit(send)
				v.field = box.Label("回答问题")
				if a.current.Peek() == p.id && !a.picker.Peek() && !a.drawer.Peek() && !a.inspector.Peek() && !a.addProjectOpen.Peek() && !a.renameOpen.Peek() && !a.isSearchFocused() {
					v.field.AutoFocus(ui.FocusOptions{PreventScroll: true})
				}
				ui.Row().Style(s.Gap(10)).Children(func() {
					ui.Checkbox(v.asJS, "按 JavaScript 求值")
					ui.Spacer()
					ui.Button("取消本轮").OnClick(p.stop)
					ui.PrimaryButton("回答").OnClick(send)
				})
			})
		})
		ui.DynamicOn(func() string { return formatPendingFollowupBanner(p.pendingFollowups.Get()) }, func(banner string) {
			if banner == "" {
				return
			}
			ui.Row().Unselectable().Style(s.Width(s.Fill), s.Padding(8, 12), s.Background(side), s.Radius(8), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text(banner).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12), muted)
				ui.Button("清除暂存").OnClick(func() { p.pendingFollowups.Set(nil) }).KeepFocus().Style(s.FontSize(12), s.Padding(3, 8))
			})
		})
	})
}

func (a *workspace) formRow(p *sheet, r *row) {
	if r.form == nil {
		return
	}
	ui.Row().Style(s.Width(s.Fill), s.Padding(8, 0), s.Align(s.Start), s.Gap(10)).Children(func() {
		ui.Text(r.caption).Unselectable().Style(s.Width(90), s.Shrink(0), s.Font(mono), s.FontSize(14), s.LineHeight(1.6), s.FontWeight(s.Semibold), s.TextColor(quiet), s.TextAlign(s.End))
		ui.Column().Style(flex).Children(func() {
			a.drawFormCard(p, r.form, nil, true)
		})
	})
}

func (a *workspace) markdownRow(p *sheet, r *row) {
	ui.Row().Style(s.Width(s.Fill), s.Padding(13, 0), s.Align(s.Start), s.Gap(10)).Children(func() {
		ui.Text("doro ›").Unselectable().Style(s.Width(90), s.Font(mono), s.FontWeight(s.Semibold), s.TextColor(ink), s.TextAlign(s.End))
		ui.Column().Style(flex).Children(func() {
			markdown.Stream(r.live, r.done, &markdown.Options{ShareSelection: true, Code: map[string]func(*markdown.CodeBlockView){
				"deepui": func(b *markdown.CodeBlockView) { a.deepFence(p, r, b) },
			}})
		})
	})
}

func (a *workspace) modelButton() {
	ui.Show(func() bool {
		cur := a.active()
		return cur.state.Get() == stateHot && !cur.ended.Get() && cur.model.Get() != ""
	}, func() {
		button := ui.ButtonBase().KeepFocus().Label("选择模型").Tooltip(func() string { return a.active().model.Get() }).Style(s.Padding(6, 9), s.Radius(6), s.MaxWidth(255),
			s.Hover(s.Background(s.Palette.SurfaceHover)))
		button.Children(func() {
			ui.Row().Style(s.Gap(6)).Children(func() {
				ui.Text(func() string {
					m := a.active().model.Get()
					if i := strings.LastIndex(m, "/"); i >= 0 {
						return m[i+1:]
					}
					return m
				}).Style(s.NoWrap(true), s.MinWidth(0))
				ui.Icon(icon.Must("chevron-down")).Style(s.Width(14), s.Height(14))
			})
		})
		open := a.picker
		ui.OnCleanup(func() { open.Set(false) })
		ui.Watch(open.Get, func(show, _ bool) {
			if !show && button.Valid() {
				a.c.Post(func() {
					if button.Valid() && button.Focused() {
						a.focus()
					}
				})
			}
		})
		button.OnClick(func() { flip(open) })
		ui.Popover(button, open, func(panel ui.Element) {
			panel.OnShortcut(0, ui.KeyEscape, func() { open.Set(false); a.c.Post(a.focus) })
			ui.DynamicOn(a.current.Get, func(_ string) {
				p := ui.Untrack(a.active)
				if p.win.Doro() == nil {
					return
				}
				query := ui.NewSignal("")
				msg := ui.NewSignal("")
				ui.Column().Style(s.Width(318), s.Gap(10), s.Padding(14)).Children(func() {
					ui.TextInput(query).Placeholder("搜索已配置的模型").AutoFocus()
					ui.DynamicOn(p.modelRevision.Get, func(_ int) {
						status := p.win.Doro().Status()
						ui.ScrollView().Style(s.MaxHeight(224), s.Gap(4)).Children(func() {
							ui.DynamicOn(query.Get, func(q string) {
								for _, model := range status.AllowedModels {
									if !strings.Contains(strings.ToLower(model), strings.ToLower(q)) {
										continue
									}
									glyph := "circle"
									if model == status.Model {
										glyph = "check"
									}
									action(glyph, model, model, func() {
										if err := p.selectModel(model); err != nil {
											msg.Set(err.Error())
											return
										}
										msg.Set("")
									}).Style(s.Justify(s.Start), s.Width(s.Fill)).Disabled(func() bool { return p.run.Get() != nil || p.ended.Get() })
								}
							})
						})
						if p.win.Doro().CanSetReasoningEffort() {
							ui.Text("推理强度").Style(muted)
							ui.Row().Style(s.Gap(3)).Children(func() {
								for _, e := range []llm.ReasoningEffort{llm.EffortDefault, llm.EffortLow, llm.EffortMedium, llm.EffortHigh, llm.EffortXHigh} {
									ui.Button(string(e)).OnClick(func() {
										if err := p.setEffort(e); err != nil {
											msg.Set(err.Error())
											return
										}
										msg.Set("")
									}).Style(s.FontSize(12), s.Padding(5)).Disabled(func() bool { return p.run.Get() != nil || p.ended.Get() || !p.win.Doro().AllowsReasoningEffort(e) })
								}
							})
						}
						if p.win.Doro().CanSetReasoningEffort() {
							ui.Text(fmt.Sprintf("当前推理强度 %s", status.Effort.Effective())).Style(muted, s.FontSize(12))
						}
					})
					ui.Text(msg).Style(s.TextColor(s.Palette.Danger))
					ui.Button("完成").OnClick(func() { open.Set(false); a.focus() })
				})
			})
		})
	})
}

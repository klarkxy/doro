package main

import (
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

func (a *workspace) busy(p *sheet) {
	ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(8)).Children(func() {
		ui.DynamicOn(p.waiting.Get, func(v *interaction) {
			if v == nil {
				ui.Row().Style(s.Gap(8), s.Padding(8, 0, 12, 90)).Children(func() {
					ui.Icon(icon.Must("clock")).Style(muted, s.Width(15), s.Height(15))
					ui.Text(func() string {
						stopping := false
						if e := p.run.Get(); e != nil && e.stopping.Get() {
							stopping = true
						}
						return runningStatusText(stopping, p.runningAI, p.runningRecipient)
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
				if v.actionApproval != nil {
					act := v.actionApproval
					ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Wrap(true)).Children(func() {
						ui.Icon(icon.Must("shield-alert")).Style(s.Width(16), s.Height(16), s.TextColor(s.Palette.Warning))
						if act.TaskID != "" {
							ui.Text("跨任务审批 · 确认子任务宿主操作").Style(s.FontWeight(s.Semibold))
						} else {
							ui.Text("确认本次宿主操作").Style(s.FontWeight(s.Semibold))
						}
						kit.Chip(string(act.Kind), ink)
						if act.TaskID != "" {
							kit.Chip("子任务 "+act.TaskID, pink)
						}
						if act.OutOfWorkspace {
							kit.Chip("工作区外", s.Palette.Danger)
						}
					})
					if act.TaskID != "" {
						dispatcher := act.Dispatcher
						if dispatcher == "" {
							dispatcher = "user"
						}
						taskDesc := act.TaskID
						if act.TaskTitle != "" {
							taskDesc += " · " + act.TaskTitle
						}
						scopeDesc := act.ImpactScope
						if scopeDesc == "" {
							scopeDesc = "受限子任务写入范围"
						}
						ui.Text("派发者："+dispatcher).Style(s.FontSize(12), s.FontWeight(s.Semibold))
						ui.Text("子任务：" + taskDesc).Style(s.FontSize(12))
						ui.Text("影响范围："+scopeDesc).Style(s.FontSize(12), muted)
						if act.Precondition != "" {
							ui.Text("前置校验："+act.Precondition).Style(s.Font(mono), s.FontSize(11), muted)
						}
					}
					if act.Target != "" {
						ui.Text("目标路径").Style(s.FontSize(12), s.FontWeight(s.Semibold))
						ui.Text(strings.ReplaceAll(act.Target, "\x1b", "\\x1b")).Style(s.Font(mono), s.FontSize(13), s.Background(surface), s.Padding(8), s.Radius(6)).Selectable()
					}
					if act.Detail != "" {
						ui.Text("详情").Style(s.FontSize(12), s.FontWeight(s.Semibold))
						ui.Text(strings.ReplaceAll(act.Detail, "\x1b", "\\x1b")).Style(s.Font(mono), s.FontSize(13), s.Background(surface), s.Padding(8), s.Radius(6)).Selectable()
					}
					if len(act.SecretEnvNames) > 0 {
						ui.Text("将注入密文环境变量（仅名称）："+strings.Join(act.SecretEnvNames, ", ")).Style(s.FontSize(12), s.TextColor(pink))
					}
					if act.BoundaryNote != "" {
						ui.Text(act.BoundaryNote).Style(muted, s.FontSize(12))
					}
					ui.Row().Style(s.Gap(12)).Children(func() {
						ui.Button("拒绝本次").KeepFocus().OnClick(func() { v.decideAction(false) })
						ui.PrimaryButton("允许本次").KeepFocus().OnClick(func() { v.decideAction(true) })
					})
					return
				}
				if v.secretPrompt != nil {
					ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Icon(icon.Must("lock")).Style(s.Width(16), s.Height(16), s.TextColor(pink))
						ui.Text("受保护的密文输入").Style(s.FontWeight(s.Semibold))
						kit.Chip("仅内存 Vault", pink)
					})
					ui.Text(v.secretQuestion).Style(s.FontSize(13))
					ui.Text("输入值已遮罩，仅存入当前窗口内存 Vault 句柄，不会写入对话记录、终端日志或配置文件。").Style(muted, s.FontSize(12))
					if v.reply == nil {
						v.reply = ui.NewSignal("")
					}
					var box *ui.TextInputElement
					send := func() {
						if box != nil && box.Composing() {
							return
						}
						raw := v.reply.Peek()
						if raw == "" {
							return
						}
						v.reply.Set("")
						v.answerSecret(raw)
					}
					box = ui.TextInput(v.reply).Password(true).Placeholder("输入敏感值（不会以明文回显）").OnSubmit(send)
					v.field = box.Label("密文输入")
					if a.current.Peek() == p.id && !a.picker.Peek() && !a.drawer.Peek() && !a.inspector.Peek() && !a.addProjectOpen.Peek() && !a.renameOpen.Peek() && !a.onboardingOpen.Peek() && !a.isSearchFocused() {
						v.field.AutoFocus(ui.FocusOptions{PreventScroll: true})
					}
					ui.Row().Style(s.Gap(10)).Children(func() {
						ui.Spacer()
						ui.Button("取消本轮").OnClick(func() {
							v.reply.Set("")
							v.cancelSecret()
							p.stop()
						})
						ui.PrimaryButton("提交密文").OnClick(send)
					})
					return
				}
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
				if a.current.Peek() == p.id && !a.picker.Peek() && !a.drawer.Peek() && !a.inspector.Peek() && !a.addProjectOpen.Peek() && !a.renameOpen.Peek() && !a.onboardingOpen.Peek() && !a.isSearchFocused() {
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
				ui.Button("清除暂存").OnClick(func() {
					p.pendingFollowups.Set(nil)
					p.clearPendingCitations()
				}).KeepFocus().Style(s.FontSize(12), s.Padding(3, 8))
			})
		})
	})
}

func (a *workspace) formRow(p *sheet, r *row) {
	if r.form == nil {
		return
	}
	ui.Column().Style(s.Width(s.Fill)).Children(func() {
		a.speakerHeader(r)
		ui.Row().Style(s.Width(s.Fill), s.Padding(6, 0), s.Align(s.Start)).Children(func() {
			ui.Column().Style(flex).Children(func() {
				a.drawFormCard(p, r.form, nil, true)
			})
		})
	})
}

func (a *workspace) markdownRow(p *sheet, r *row) {
	ui.Column().Style(s.Width(s.Fill)).Children(func() {
		a.speakerHeader(r)
		ui.Row().Style(s.Width(s.Fill), s.Padding(6, 0, 10, 0), s.Align(s.Start), s.Gap(10)).Children(func() {
			ui.Column().Style(flex).Children(func() {
				markdown.Stream(r.live, r.done, &markdown.Options{ShareSelection: true, Code: map[string]func(*markdown.CodeBlockView){
					"deepui": func(b *markdown.CodeBlockView) { a.deepFence(p, r, b) },
				}})
			})
		})
	})
}

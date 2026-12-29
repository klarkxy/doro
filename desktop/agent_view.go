package main

import (
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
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

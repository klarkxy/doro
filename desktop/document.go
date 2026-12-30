package main

import (
	"fmt"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/console"
)

// The prompt occupies a normal row. It disappears while a turn is running.
// CrychicUI's VirtualList wraps ui.List in a fixed-height container and doesn't
// expose FollowEnd, HoldPlace or ScrollToEnd. Keep those controls here.
func (a *workspace) document(p *sheet) {
	ui.Box().Style(flex, s.Width(s.Fill), s.Position(s.Relative)).Hidden(func() bool { return a.current.Get() != p.id }).Children(func() {
		ui.Column().Selectable().Style(full).Children(func() {
			a.inlineRecoveryBanner(p)
			p.list = ui.List(p.projectedItems, func(it docItem) string { return it.key }, func(it docItem, _ ui.ListRow) {
				ui.Column().Style(s.Width(s.Fill), s.Padding(0, 18)).Children(func() {
					switch it.kind {
					case docItemTraceSummary:
						a.traceSummaryRow(p, it.groupID)
					case docItemTraceStep:
						a.traceStepRow(p, it.groupID, it.eventID)
					default:
						r := it.raw
						switch r.kind {
						case "prompt":
							a.prompt(p, r)
						case "busy":
							a.busy(p)
						case "markdown":
							a.markdownRow(p, r)
						case "form":
							a.formRow(p, r)
						default:
							a.speakerHeader(r)
							a.line(p, r)
						}
					}
				})
			}).Label("交互记录").FollowEnd().EstimatedRowHeight(52).
				RowStyle(s.Of(s.Padding(0), s.Background(surface))).
				Style(flex, s.Width(s.Fill), s.Background(surface), s.BorderWidth(0), s.Radius(0))
		})
		ui.Show(func() bool { return p.list != nil && p.list.Valid() && !p.list.AtEnd() }, func() {
			ui.Column().Unselectable().Style(s.Position(s.Absolute), s.Bottom(16), s.Right(24)).Children(func() {
				ui.DynamicOn(func() bool { return p.run.Get() != nil }, func(running bool) {
					label := "回到活动提示符"
					if running {
						label = "回到最新输出"
					}
					action("arrow-down-to-line", label, label, a.bottom).KeepFocus().Unselectable().Style(
						s.Background(side), s.BorderWidth(1), s.BorderColor(s.Palette.Border),
						s.Radius(999), s.Padding(6, 12), s.TextColor(pink),
					)
				})
			})
		})
	})
	ui.OnCleanup(func() { p.list = nil; p.field = ui.Element{} })
}

func (a *workspace) line(p *sheet, r *row) {
	color := quiet
	pad := float32(4)
	if r.kind == "input" || r.kind == "question" || r.kind == "tool" {
		pad = 18
		color = ink
	}
	if r.kind == "result" {
		color = pink
	}
	if r.kind == "error" {
		color = s.Palette.Danger
	}
	ui.Row().Style(s.Width(s.Fill), s.Padding(pad, 0, 5, 0), s.Align(s.Start), s.Gap(10)).Children(func() {
		caption := r.caption
		switch r.kind {
		case "input", "tool":
			caption += "  JS ›"
		case "question":
			caption += "  AI ›"
		}
		ui.Text(func() string {
			if r.expired(p) {
				return "历史"
			}
			return caption
		}).Unselectable().Style(s.Width(90), s.Shrink(0), s.Font(mono), s.FontSize(14), s.LineHeight(1.6), s.FontWeight(s.Semibold), s.TextColor(color), s.TextAlign(s.End))
		if r.card != nil {
			ui.Column().Style(s.MinWidth(0), s.Grow(1)).Children(func() {
				a.drawCard(p, r.card, func() string { return r.display(p) })
			})
		} else if r.kind == "log" {
			logKey := fmt.Sprintf("log:row:%d", r.id)
			ui.DynamicOn(func() bool {
				if p.traceRev != nil {
					p.traceRev.Get()
				}
				return p.traceExpanded != nil && p.traceExpanded[logKey]
			}, func(expanded bool) {
				bounded, totalLines, truncated, canExpandMore := boundLogText(r.display(p), expanded)
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(4)).Children(func() {
					ui.Text(bounded).Style(s.Width(s.Fill), s.Font(mono), s.LineHeight(1.5), s.FontSize(func() float32 { return float32(a.font.Get()) }), s.TextColor(color))
					if truncated {
						ui.Row().Unselectable().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
							msg := fmt.Sprintf("日志已按上限截断展示（共 %d 行）", totalLines)
							if canExpandMore {
								msg = fmt.Sprintf("长日志已折叠（共 %d 行）", totalLines)
							}
							ui.Text(msg).Style(muted, s.FontSize(12), s.Grow(1), s.MinWidth(0))
							if canExpandMore {
								ui.Button("展开更多日志").KeepFocus().OnClick(func() {
									p.toggleTraceOpen(logKey, true)
								}).Style(s.FontSize(12), s.Padding(3, 8))
							}
						})
					}
				})
			})
		} else {
			text := ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).Style(s.Grow(1), s.MinWidth(0), s.Font(mono), s.LineHeight(1.5), s.FontSize(func() float32 { return float32(a.font.Get()) }))
			if r.kind == "error" || r.kind == "note" {
				text.Style(s.TextColor(color))
			}
			if r.kind == "error" {
				rowKey := fmt.Sprintf("row:%d", r.id)
				text.Style(s.When(func() bool { return p.focusedFailure.Get() == rowKey }, s.Of(s.Background(s.Palette.Danger.Alpha(0.10)), s.Radius(6), s.Padding(4, 8))))
			}
		}
		if r.kind == "input" || r.kind == "question" || r.kind == "tool" {
			ui.DynamicOn(func() receiptCounts {
				if p.traceRev != nil {
					p.traceRev.Get()
				}
				return summarizeReceiptTurn(r.receipts)
			}, func(rc receiptCounts) {
				a.renderReceiptBadges(p, rc)
			})
			action("pencil-line", "复制到提示符", "", func() {
				a.copyRowToDraft(p, r)
			}).KeepFocus().Unselectable()
		} else {
			if r.kind == "result" && r.turn > 0 {
				action("braces", "检查历史结果 "+r.caption, "", func() {
					if st := p.editors[p.draft]; st != nil && st.Composing() {
						return
					}
					p.historical.Set(r)
					a.showInspector()
				}).KeepFocus().Unselectable()
			}
			action("copy", "复制输出", "", func() { a.c.WriteClipboard(r.display(p)) }).KeepFocus().Unselectable()
		}
	})
}

func (a *workspace) prompt(p *sheet, r *row) {
	if r.id == 1 {
		ui.Column().Unselectable().Style(s.Padding(28, 10, 7, 24), s.Gap(6)).Children(func() {
			ui.Text(func() string {
				if p.ai.Get() {
					return "向 " + p.activeRecipientReactive() + " 提问"
				}
				return "JavaScript"
			}).Style(s.FontWeight(s.Semibold), s.FontSize(19))
			ui.Text(func() string {
				if p.model.Get() != "" {
					return "Enter 提交，Shift + Enter 换行，Ctrl + / 切换 AI 和 JS。"
				}
				return "Enter 运行，Shift + Enter 换行，Tab 补全，Ctrl + J 查看变量。"
			}).Style(muted, s.FontSize(13))
		})
	}
	ui.Column().Style(s.Width(s.Fill), s.Padding(18, 0, 70, 0), s.Gap(6)).Children(func() {
		a.renderRecipientSelector(p)
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(10)).Children(func() {
			mode := ui.ButtonBase().KeepFocus().Unselectable().Label("切换 AI 和 JS").Tooltip(func() string {
				return modeToggleTooltip(p.ai.Get(), p.activeRecipientReactive(), p.model.Get() != "")
			}).OnClick(func() { p.togglePromptMode(); a.c.Post(a.focus) }).Style(s.MinWidth(90), s.Shrink(0))
			mode.DimDisabled(false).Disabled(func() bool { return p.model.Get() == "" && !p.ai.Get() })
			mode.Children(func() {
				ui.Text(func() string {
					return activePromptText(p.ai.Get(), p.activeRecipientReactive())
				}).Style(s.MinWidth(90), s.Shrink(0), s.Font(mono), s.FontSize(14), s.LineHeight(1.6), s.TextAlign(s.End), s.FontWeight(s.Bold), s.TextColor(pink), s.NoWrap(true))
			})
			ui.Column().Style(flex).Children(func() {
				type key struct {
					font      int
					ai        bool
					recipient string
				}
				ui.DynamicOn(func() key { return key{a.font.Get(), p.ai.Get(), p.activeRecipientReactive()} }, func(k key) {
					font := k.font
					// The full CrychicUI CodeEditor always adds a status bar and
					// fixed height. Use the same editor engine with FitContent.
					st := p.editors[p.draft]
					if st == nil {
						st = &editor.State{
							Buffer: p.draft, Label: promptEditorAccessibleName(k.ai, k.recipient), Font: editor.Font{Size: float32(font)},
							LineNumbers: editor.LineNumbersOff, FitContent: true, SoftWrap: true,
							GutterPadding: -1, NoStickyScroll: true, NoIndentGuides: true, NoActiveLine: true, NoFolding: true,
							Placeholder: "1 + 2",
						}
						p.editors[p.draft] = st
						// The inspector can insert a reference before the first JS mount.
						if end := p.draft.Len(); end > 0 {
							st.Select(end, end)
						}
					}
					st.Label = promptEditorAccessibleName(k.ai, k.recipient)
					if k.ai {
						st.NoAutoClose = true
						st.Placeholder = fmt.Sprintf("向 %s 提问…", k.recipient)
						st.Font.Family = ui.Untrack(a.c.Theme).Font
					} else {
						st.NoAutoClose = false
						st.Placeholder = "1 + 2"
					}
					st.Font.Size = float32(font)
					ui.Watch(st.Composing, func(composing, _ bool) {
						if !composing && len(p.pendingFollowups.Peek()) > 0 {
							a.c.Post(func() { a.flushPendingFollowups(p) })
						}
					})
					var checkCompletion func(editor.InputEvent) (bool, bool)
					if !k.ai {
						checkCompletion = a.hookCompletion(p, st)
					}
					st.OnInput = func(ev editor.InputEvent) bool {
						if ev.Kind == editor.InputKeyDown && ev.Key == ui.KeyE && ev.Mods == ui.Cmd && !st.Composing() {
							if a.failedCount(p) > 0 {
								if !ev.Repeat {
									a.jumpToFailedStep(p, "")
								}
								return true
							}
						}
						if ev.Kind == editor.InputKeyDown || ev.Kind == editor.InputText || ev.Kind == editor.InputCommand {
							a.revealCaret(p, st)
						}
						if ev.Kind != editor.InputKeyDown {
							if checkCompletion != nil && (ev.Kind == editor.InputCommand || ev.Kind == editor.InputText) {
								checkCompletion(ev)
							}
							if !st.Composing() && len(p.pendingFollowups.Peek()) > 0 {
								a.c.Post(func() { a.flushPendingFollowups(p) })
							}
							return false
						}
						if st.Composing() {
							return ev.Mods == ui.Cmd && (ev.Key == ui.KeyEnter || ev.Key == ui.KeySlash)
						}
						if checkCompletion != nil {
							if take, handled := checkCompletion(ev); handled {
								return take
							}
						}
						switch {
						case ev.Key == ui.KeyJ && ev.Mods == ui.Cmd:
							if !ev.Repeat {
								a.openInspector()
							}
							return true
						case ev.Key == ui.KeyK && ev.Mods == ui.Cmd:
							if !ev.Repeat {
								a.focusSearch()
							}
							return true
						case ev.Key == ui.KeySlash && ev.Mods == ui.Cmd:
							if !ev.Repeat {
								p.togglePromptMode()
							}
							return true
						case ev.Key == ui.KeyEnd && ev.Mods == ui.Cmd:
							a.bottom()
							return true
						case ev.Key == ui.KeyEnter && (ev.Mods == 0 || ev.Mods == ui.Cmd):
							if ev.Repeat {
								return true
							}
							if !k.ai && ev.Mods == 0 && console.IsIncompleteJS(p.draft.String()) {
								return false
							}
							a.submit(p)
							return true
						case ev.Key == ui.KeyC && ev.Mods == ui.Cmd && st.SelectedText() == "":
							p.draft.Reset("")
							p.pos = len(p.history)
							return true
						case ev.Mods == 0 && (ev.Key == ui.KeyUp || ev.Key == ui.KeyDown) && st.SelectedText() == "":
							if len(st.Selections()) != 1 {
								return false
							}
							caret, ok := st.Rect(st.Cursor())
							edge := 0
							if ev.Key == ui.KeyDown {
								edge = p.draft.Len()
							}
							limit, shown := st.Rect(edge)
							// Delegate to the editor between visual rows, even on
							// a single logical line wrapped across the viewport.
							if !ok || !shown || caret.Y != limit.Y {
								return false
							}
							if ev.Key == ui.KeyUp && p.pos > 0 {
								p.recall(-1)
							} else if ev.Key == ui.KeyDown && p.pos < len(p.history) {
								p.recall(1)
							} else {
								return false
							}
							st.Select(p.draft.Len(), p.draft.Len())
							return true
						}
						return false
					}
					p.field = editor.View(st).Style(s.Width(s.Fill), s.MinHeight(26))
					if !a.picker.Peek() && !a.drawer.Peek() && !a.inspector.Peek() && !a.addProjectOpen.Peek() && !a.renameOpen.Peek() && !a.isSearchFocused() {
						if p.suppressPromptAutoFocus {
							p.suppressPromptAutoFocus = false
						} else if a.current.Peek() == p.id {
							p.field.AutoFocus(ui.FocusOptions{PreventScroll: true})
						}
					}
				})
			})
			buttonLabel := "运行代码"
			if p.win.Doro() != nil {
				buttonLabel = "提交"
			}
			action("play", buttonLabel, "", func() {
				if strings.TrimSpace(p.draft.String()) != "" {
					a.submit(p)
				}
			}).KeepFocus().Unselectable().Disabled(func() bool { st := p.editors[p.draft]; return st != nil && st.Composing() }).Style(s.TextColor(pink))
		})
		a.renderPromptNotice(p)
	})
}

// Only a user edit or a movement key requests a reveal. Scrolling through
// the transcript or receiving output must leave the reader's place alone.
func (a *workspace) revealCaret(p *sheet, st *editor.State) {
	a.c.Post(func() {
		if a.closed.Load() || a.current.Peek() != p.id || p.run.Peek() != nil || p.list == nil ||
			!p.field.Valid() || p.editors[p.draft] != st || !st.Focused() {
			return
		}
		caret, ok := st.Rect(st.Cursor())
		if !ok {
			return
		}
		viewport := p.list.Bounds()
		y := p.field.Bounds().Y + caret.Y
		if y < viewport.Y {
			p.list.ScrollBy(y - viewport.Y - 6)
		} else if y+caret.H > viewport.Y+viewport.H {
			p.list.ScrollBy(y + caret.H - viewport.Y - viewport.H + 6)
		}
	})
}

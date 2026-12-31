package main

import (
	"fmt"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/syntax"

	"github.com/klarkxy/doro/internal/console"
)

// The prompt occupies a normal row. It disappears while a turn is running.
// CrychicUI's VirtualList wraps ui.List in a fixed-height container and doesn't
// expose FollowEnd, HoldPlace or ScrollToEnd. Keep those controls here.
func (a *workspace) document(p *sheet) {
	ui.Box().Style(flex, s.Width(s.Fill), s.Position(s.Relative)).Hidden(func() bool { return a.current.Get() != p.id }).Children(func() {
		ui.Column().Selectable().Style(full).Children(func() {
			a.inlineRecoveryBanner(p)
			a.renderPendingSubagentApprovals(p)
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
						case "subagent_task":
							a.renderSubagentTaskRow(p, r)
						default:
							a.speakerHeader(r)
							a.line(p, r)
						}
					}
				})
			}).Label("交互记录").FollowEnd().EstimatedRowHeight(28).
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

const maxMultilineContinuationRows = 64

func rowAction(glyph, label string, click func(), onFocus func(bool)) ui.Element {
	b := ui.ButtonBase().KeepFocus().Unselectable().Label(label).Tooltip(label).OnClick(click).OnFocus(onFocus).Style(
		s.Direction(s.Horizontal), s.Align(s.Center), s.Justify(s.Center),
		s.Width(20), s.Height(20), s.Radius(4),
		s.TextColor(quiet),
		s.Hover(s.Of(s.Background(s.Palette.SurfaceHover), s.TextColor(ink))),
		s.Pressed(s.Background(s.Palette.SurfacePressed)),
	)
	b.Children(func() {
		ui.Icon(icon.Must(glyph)).Style(s.Width(13), s.Height(13))
	})
	return b
}

func (a *workspace) inspectRow(p *sheet, r *row) {
	if p == nil || r == nil {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return
	}
	target := r
	if r.kind == "input" || r.kind == "tool" {
		if paired := findPairedResultRow(p.rows.Peek(), r); paired != nil && paired.turn > 0 {
			target = paired
		}
	}
	p.historical.Set(target)
	a.showInspector()
}

func canReferenceRowResult(p *sheet, r *row, paired *row) (string, bool) {
	if p == nil || r == nil || p.ended.Peek() || !p.live.Peek() || p.snapshot.Peek() == nil {
		return "", false
	}
	if r.archivedReplay || r.expired(p) || (r.card != nil && r.card.snapshotOnly) {
		return "", false
	}
	switch r.kind {
	case "input", "tool":
		if paired != nil && (paired.archivedReplay || paired.expired(p) || (paired.card != nil && paired.card.snapshotOnly)) {
			return "", false
		}
		if r.turnLabel != "" && strings.HasPrefix(r.turnLabel, "_") {
			return r.turnLabel, true
		}
	case "result":
		if r.turn > 0 && strings.HasPrefix(r.caption, "_") {
			return r.caption, true
		}
	}
	return "", false
}

func (a *workspace) buildRowContextMenu(p *sheet, r *row, m *ui.Menu) {
	if p == nil || r == nil || m == nil {
		return
	}
	switch r.kind {
	case "input", "tool":
		code := strings.ReplaceAll(r.display(p), "\x1b", "\\x1b")
		m.Item("复制代码").OnClick(func() { a.c.WriteClipboard(code) })
		m.Item("回填到提示符").Disabled(p.run.Peek() != nil || p.ended.Peek()).OnClick(func() {
			a.copyRowToDraft(p, r)
		})
		paired := findPairedResultRow(p.rows.Peek(), r)
		if paired != nil && paired.turn > 0 {
			lbl := "检查结果"
			if paired.caption != "" {
				lbl += " " + paired.caption
			}
			m.Item(lbl).OnClick(func() { a.inspectRow(p, paired) })
		} else {
			m.Item("查看执行详情").OnClick(func() { a.inspectRow(p, r) })
		}
		if refName, ok := canReferenceRowResult(p, r, paired); ok {
			if snap := p.snapshot.Peek(); snap != nil {
				m.Item("引用结果 " + refName).Disabled(p.run.Peek() != nil).OnClick(func() {
					a.insertReference(p, snap, refName)
				})
			}
		}
		var meta []string
		if r.turnLabel != "" {
			meta = append(meta, "编号 "+r.turnLabel)
		}
		if dur := formatTraceDuration(r.duration); dur != "" {
			meta = append(meta, "耗时 "+dur)
		}
		if len(meta) > 0 {
			m.Separator()
			m.Item(strings.Join(meta, " · ")).Disabled(true)
		}
	case "question":
		m.Item("复制问题").OnClick(func() { a.c.WriteClipboard(r.display(p)) })
		m.Item("回填到提示符").Disabled(p.run.Peek() != nil || p.ended.Peek()).OnClick(func() {
			a.copyRowToDraft(p, r)
		})
	case "result":
		m.Item("复制输出").OnClick(func() { a.c.WriteClipboard(r.display(p)) })
		if r.turn > 0 {
			m.Item("在检查器中查看").OnClick(func() { a.inspectRow(p, r) })
		}
		if refName, ok := canReferenceRowResult(p, r, nil); ok {
			if snap := p.snapshot.Peek(); snap != nil {
				m.Item("插入引用 " + refName).Disabled(p.run.Peek() != nil).OnClick(func() {
					a.insertReference(p, snap, refName)
				})
			}
		}
		if pairedIn := findPairedInputRow(p.rows.Peek(), r); pairedIn != nil {
			m.Item("回填对应代码到提示符").Disabled(p.run.Peek() != nil || p.ended.Peek()).OnClick(func() {
				a.copyRowToDraft(p, pairedIn)
			})
		}
		var meta []string
		if r.caption != "" {
			lbl := r.caption
			if r.expired(p) {
				lbl = "历史"
			}
			meta = append(meta, lbl)
		}
		if dur := formatTraceDuration(r.duration); dur != "" {
			meta = append(meta, "耗时 "+dur)
		}
		if len(meta) > 0 {
			m.Separator()
			m.Item(strings.Join(meta, " · ")).Disabled(true)
		}
	case "error":
		m.Item("复制错误").OnClick(func() { a.c.WriteClipboard(r.display(p)) })
		if pairedIn := findPairedInputRow(p.rows.Peek(), r); pairedIn != nil {
			m.Item("回填对应代码到提示符").Disabled(p.run.Peek() != nil || p.ended.Peek()).OnClick(func() {
				a.copyRowToDraft(p, pairedIn)
			})
		}
		if dur := formatTraceDuration(r.duration); dur != "" {
			m.Separator()
			m.Item("耗时 " + dur).Disabled(true)
		}
	case "log":
		m.Item("复制完整日志").OnClick(func() { a.c.WriteClipboard(r.display(p)) })
	default:
		m.Item("复制内容").OnClick(func() { a.c.WriteClipboard(r.display(p)) })
	}
	m.Separator()
	m.EditItems()
}

func (a *workspace) renderRowHoverOverlay(p *sheet, r *row, topPad float32, hovered, focused *ui.Signal[bool]) {
	show := func() bool { return hovered.Get() || focused.Get() }
	onFocus := func(in bool) { focused.Set(in) }
	overlayTop := max(float32(0), topPad-2)
	ui.Row().Unselectable().Style(
		s.Position(s.Absolute), s.Top(overlayTop), s.Right(0),
		s.Align(s.Center), s.Gap(2),
		s.Padding(0, 4), s.Radius(6),
		s.Background(side.Alpha(0.94)),
		s.BorderWidth(1), s.BorderColor(s.Palette.Border),
		s.Opacity(func() float32 {
			if show() {
				return 1
			}
			return 0
		}),
	).Children(func() {
		// Metadata tags (_n, duration) only mount while hovered or keyboard-focused
		// so idle rows have zero metadata clutter in layout, text, or accessibility.
		ui.Show(show, func() {
			switch r.kind {
			case "input", "tool":
				ui.DynamicOn(func() [2]string {
					if p.traceRev != nil {
						p.traceRev.Get()
					}
					return [2]string{r.turnLabel, formatTraceDuration(r.duration)}
				}, func(meta [2]string) {
					if meta[0] != "" {
						ui.Text(meta[0]).Style(s.Font(mono), s.FontSize(11), s.FontWeight(s.Semibold), s.TextColor(pink), s.NoWrap(true), s.Padding(0, 2))
					}
					if meta[1] != "" {
						ui.Text(meta[1]).Style(s.Font(mono), s.FontSize(11), muted, s.NoWrap(true), s.Padding(0, 2))
					}
				})
			case "result":
				ui.DynamicOn(func() [2]string {
					if p.traceRev != nil {
						p.traceRev.Get()
					}
					lbl := r.caption
					if r.expired(p) {
						lbl = "历史"
					}
					return [2]string{lbl, formatTraceDuration(r.duration)}
				}, func(meta [2]string) {
					if meta[0] != "" && meta[0] != "结果" {
						ui.Text(meta[0]).Style(s.Font(mono), s.FontSize(11), s.FontWeight(s.Semibold), s.TextColor(pink), s.NoWrap(true), s.Padding(0, 2))
					}
					if meta[1] != "" {
						ui.Text(meta[1]).Style(s.Font(mono), s.FontSize(11), muted, s.NoWrap(true), s.Padding(0, 2))
					}
				})
			case "error":
				if dur := formatTraceDuration(r.duration); dur != "" {
					ui.Text(dur).Style(s.Font(mono), s.FontSize(11), muted, s.NoWrap(true), s.Padding(0, 2))
				}
			}
		})

		switch r.kind {
		case "input", "tool":
			rowAction("copy", "复制代码", func() {
				a.c.WriteClipboard(strings.ReplaceAll(r.display(p), "\x1b", "\\x1b"))
			}, onFocus)
			rowAction("pencil-line", "复制到提示符", func() {
				a.copyRowToDraft(p, r)
			}, onFocus)
			rowAction("braces", "查看执行详情", func() {
				a.inspectRow(p, r)
			}, onFocus)
		case "question":
			rowAction("copy", "复制问题", func() {
				a.c.WriteClipboard(r.display(p))
			}, onFocus)
			rowAction("pencil-line", "复制到提示符", func() {
				a.copyRowToDraft(p, r)
			}, onFocus)
		case "result":
			if r.turn > 0 {
				rowAction("braces", "检查历史结果 "+r.caption, func() {
					a.inspectRow(p, r)
				}, onFocus)
			}
			rowAction("copy", "复制输出", func() {
				a.c.WriteClipboard(r.display(p))
			}, onFocus)
		case "error":
			rowAction("copy", "复制错误", func() {
				a.c.WriteClipboard(r.display(p))
			}, onFocus)
		case "log":
			rowAction("copy", "复制日志", func() {
				a.c.WriteClipboard(r.display(p))
			}, onFocus)
		default:
			rowAction("copy", "复制输出", func() {
				a.c.WriteClipboard(r.display(p))
			}, onFocus)
		}
	})
}

func (a *workspace) renderLightweightJSCode(r *row, p *sheet, glyph string, glyphColor s.Color, speaker string) {
	code := strings.ReplaceAll(r.display(p), "\x1b", "\\x1b")
	lines := strings.Split(code, "\n")
	fontSize := func() float32 { return float32(a.font.Get()) }
	const lh = 1.4

	if len(lines) <= maxMultilineContinuationRows {
		toksByLine := tokenizeJSLines(lines)
		ui.Column().Style(s.Width(s.Fill), s.MinWidth(0)).Children(func() {
			for idx, rawLine := range lines {
				lineStr := rawLine
				var lineToks []syntax.Token
				if idx < len(toksByLine) {
					lineToks = toksByLine[idx]
				}
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(6)).Children(func() {
					if idx == 0 {
						if speaker != "" {
							ui.Text(speaker).Unselectable().Style(s.Shrink(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh), s.TextColor(quiet), s.NoWrap(true))
						}
						ui.Text(glyph).Unselectable().Style(s.Width(12), s.Shrink(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh), s.FontWeight(s.Semibold), s.TextColor(glyphColor), s.NoWrap(true))
					} else {
						if speaker != "" {
							ui.Text(strings.Repeat(" ", len([]rune(speaker)))).Unselectable().Style(s.Shrink(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh), s.NoWrap(true))
						}
						ui.Text("·").Unselectable().Style(s.Width(12), s.Shrink(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh), s.TextColor(quiet), s.NoWrap(true))
					}
					if lineStr == "" {
						ui.Text("").Style(s.Grow(1), s.MinWidth(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh), s.MinHeight(func() float32 { return float32(a.font.Get()) * lh }))
					} else {
						ui.Spans(func() []ui.Span {
							return colorizeLineTokens(lineStr, lineToks, editor.DefaultTheme(a.c.Theme()))
						}).Style(s.Grow(1), s.MinWidth(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh))
					}
				})
			}
		})
		return
	}

	ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(6)).Children(func() {
		if speaker != "" {
			ui.Text(speaker).Unselectable().Style(s.Shrink(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh), s.TextColor(quiet), s.NoWrap(true))
		}
		ui.Text(glyph).Unselectable().Style(s.Width(12), s.Shrink(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh), s.FontWeight(s.Semibold), s.TextColor(glyphColor), s.NoWrap(true))
		ui.Text(code).Style(s.Grow(1), s.MinWidth(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(lh))
	})
}

func (a *workspace) line(p *sheet, r *row) {
	hovered := ui.NewSignal(false)
	focused := ui.NewSignal(false)
	fontSize := func() float32 { return float32(a.font.Get()) }

	var topPad, botPad float32
	switch r.kind {
	case "input":
		topPad, botPad = 6, 1
	case "tool":
		topPad, botPad = 5, 1
	case "question":
		topPad, botPad = 10, 3
	case "result":
		if r.card != nil {
			topPad, botPad = 4, 6
		} else {
			topPad, botPad = 0, 2
		}
	case "error":
		topPad, botPad = 3, 4
	case "log":
		topPad, botPad = 1, 2
	case "view":
		topPad, botPad = 4, 6
	default:
		topPad, botPad = 3, 3
	}

	box := ui.Box().Style(s.Width(s.Fill), s.Position(s.Relative), s.Padding(topPad, 0, botPad, 0)).
		OnHover(hovered.Set).
		ContextMenu(func(m *ui.Menu) { a.buildRowContextMenu(p, r, m) })

	box.Children(func() {
		switch r.kind {
		case "input":
			ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(2)).Children(func() {
				a.renderLightweightJSCode(r, p, "›", pink, "")
				ui.DynamicOn(func() receiptCounts {
					if p.traceRev != nil {
						p.traceRev.Get()
					}
					return summarizeReceiptTurn(r.receipts)
				}, func(rc receiptCounts) {
					if !rc.empty() {
						ui.Row().Unselectable().Style(s.Padding(2, 0, 0, 18)).Children(func() {
							a.renderReceiptBadges(p, rc)
						})
					}
				})
			})
		case "tool":
			ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(2)).Children(func() {
				speaker := r.caption
				if speaker == "user" {
					speaker = ""
				}
				a.renderLightweightJSCode(r, p, "›", ink, speaker)
				ui.DynamicOn(func() receiptCounts {
					if p.traceRev != nil {
						p.traceRev.Get()
					}
					return summarizeReceiptTurn(r.receipts)
				}, func(rc receiptCounts) {
					if !rc.empty() {
						ui.Row().Unselectable().Style(s.Padding(2, 0, 0, 18)).Children(func() {
							a.renderReceiptBadges(p, rc)
						})
					}
				})
			})
		case "question":
			ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(6)).Children(func() {
					ui.Text("?").Unselectable().Style(s.Width(12), s.Shrink(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(1.45), s.FontWeight(s.Semibold), s.TextColor(ink), s.NoWrap(true))
					ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
						Style(s.Grow(1), s.MinWidth(0), s.FontSize(fontSize), s.LineHeight(1.45))
				})
				ui.DynamicOn(func() receiptCounts {
					if p.traceRev != nil {
						p.traceRev.Get()
					}
					return summarizeReceiptTurn(r.receipts)
				}, func(rc receiptCounts) {
					if !rc.empty() {
						ui.Row().Unselectable().Style(s.Padding(2, 0, 0, 18)).Children(func() {
							a.renderReceiptBadges(p, rc)
						})
					}
				})
			})
		case "result":
			if r.card != nil {
				ui.Column().Style(s.Width(s.Fill), s.MinWidth(0)).Children(func() {
					a.drawCard(p, r.card, func() string { return r.display(p) })
				})
			} else {
				ui.Spans(func() []ui.Span {
					text := strings.ReplaceAll(r.display(p), "\x1b", "\\x1b")
					return highlightValueSpans(text, editor.DefaultTheme(a.c.Theme()))
				}).Style(s.Width(s.Fill), s.MinWidth(0), s.Font(mono), s.LineHeight(1.4), s.FontSize(fontSize))
			}
		case "log":
			logKey := fmt.Sprintf("log:row:%d", r.id)
			ui.DynamicOn(func() bool {
				if p.traceRev != nil {
					p.traceRev.Get()
				}
				return p.traceExpanded != nil && p.traceExpanded[logKey]
			}, func(expanded bool) {
				bounded, totalLines, truncated, canExpandMore := boundLogText(r.display(p), expanded)
				ui.Column().Style(s.Width(s.Fill), s.MinWidth(0), s.Gap(3)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(6)).Children(func() {
						if r.caption == "后台" || r.detached {
							ui.Text("后台").Unselectable().Style(s.Shrink(0), s.Font(mono), s.FontSize(11), s.FontWeight(s.Semibold), muted, s.Padding(1, 5), s.Radius(4), s.Background(side), s.NoWrap(true))
						}
						ui.Text(bounded).Style(s.Grow(1), s.MinWidth(0), s.Font(mono), s.LineHeight(1.4), s.FontSize(fontSize), s.TextColor(quiet))
					})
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
		case "error":
			errColor := s.Palette.Danger
			if r.canceled {
				errColor = s.Palette.Warning
			}
			rowKey := fmt.Sprintf("row:%d", r.id)
			isFocused := func() bool { return p.focusedFailure != nil && p.focusedFailure.Get() == rowKey }
			ui.Row().Style(
				s.Width(s.Fill), s.Align(s.Start), s.Gap(8),
				s.Padding(3, 8), s.Radius(5),
				s.Background(errColor.Alpha(0.06)),
				s.When(isFocused, s.Of(s.Background(s.Palette.Danger.Alpha(0.14)), s.BorderWidth(1), s.BorderColor(s.Palette.Danger))),
			).Children(func() {
				ui.Box().Unselectable().Style(s.Width(2), s.AlignSelf(s.Stretch), s.Background(errColor), s.Radius(1), s.Shrink(0))
				ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
					Style(s.Grow(1), s.MinWidth(0), s.Font(mono), s.LineHeight(1.45), s.FontSize(fontSize), s.TextColor(errColor))
			})
		case "view":
			if r.card != nil {
				ui.Column().Style(s.Width(s.Fill), s.MinWidth(0)).Children(func() {
					a.drawCard(p, r.card, func() string { return r.display(p) })
				})
			} else {
				ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
					Style(s.Width(s.Fill), s.MinWidth(0), s.Font(mono), s.LineHeight(1.4), s.FontSize(fontSize))
			}
		case "approval_history":
			// Strictly read-only archived approval record (single visual boundary, zero buttons).
			ui.Column().Label("历史审批只读记录").Style(
				s.Width(s.Fill), s.MinWidth(0), s.Padding(10, 14), s.Gap(4),
				s.Background(side), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Radius(8),
			).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
					ui.Icon(icon.Must("shield-alert")).Style(s.Width(14), s.Height(14), muted, s.Shrink(0))
					ui.Text("历史审批").Style(s.FontSize(13), s.FontWeight(s.Semibold), muted)
					ui.Spacer()
					ui.Text("历史只读").Unselectable().Style(s.FontSize(11), s.FontWeight(s.Semibold), muted, s.NoWrap(true))
				})
				ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
					Style(s.Width(s.Fill), s.MinWidth(0), s.FontSize(13), muted).Selectable()
			})
		case "reply":
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(8)).Children(func() {
				if r.caption != "" {
					ui.Text(r.caption+" ›").Unselectable().Style(s.Shrink(0), s.Font(mono), s.FontSize(fontSize), s.LineHeight(1.45), s.FontWeight(s.Semibold), s.TextColor(quiet), s.NoWrap(true))
				}
				ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
					Style(s.Grow(1), s.MinWidth(0), s.Font(mono), s.LineHeight(1.45), s.FontSize(fontSize))
			})
		default:
			// System notices ("note") and any other lightweight rows.
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(8)).Children(func() {
				if r.caption != "" {
					ui.Text(r.caption).Unselectable().Style(s.Shrink(0), s.Font(mono), s.FontSize(12), s.LineHeight(1.5), s.FontWeight(s.Semibold), muted, s.NoWrap(true))
				}
				ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
					Style(s.Grow(1), s.MinWidth(0), s.Font(mono), s.LineHeight(1.5), s.FontSize(13), muted)
			})
		}

		// Render zero-height floating hover/focus actions on interactive rows
		// (omitted on Deep View cards and read-only historical approval rows).
		if r.card == nil && r.kind != "approval_history" {
			a.renderRowHoverOverlay(p, r, topPad, hovered, focused)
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
	p.reconcileDraftCitations()
	ui.Column().Style(s.Width(s.Fill), s.Padding(18, 0, 70, 0), s.Gap(6)).Children(func() {
		a.renderRecipientSelector(p)
		a.renderDraftCitations(p)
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

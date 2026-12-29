package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/mode"
)

const (
	previewTabFile = "文件预览"
	previewTabDiff = "本次变更"

	maxDiffRenderLines = 400
)

func (s *sheet) mergeFileDiffs(incoming []filediff.FileDiff) {
	if s == nil || len(incoming) == 0 || s.fileDiffs == nil {
		return
	}
	cur := slices.Clone(s.fileDiffs.Peek())
	byPath := make(map[string]int, len(cur))
	for i, d := range cur {
		byPath[d.Path] = i
	}
	for _, d := range incoming {
		if d.Path == "" {
			continue
		}
		if idx, ok := byPath[d.Path]; ok {
			cur[idx] = d
		} else {
			byPath[d.Path] = len(cur)
			cur = append(cur, d)
		}
	}
	s.fileDiffs.Set(cur)
	if s.diffSelectedPath != nil && s.diffSelectedPath.Peek() == "" && len(cur) > 0 {
		s.diffSelectedPath.Set(cur[0].Path)
	}
}

func (s *sheet) removeFileDiff(targetPath string) {
	if s == nil || s.fileDiffs == nil {
		return
	}
	cur := s.fileDiffs.Peek()
	next := make([]filediff.FileDiff, 0, len(cur))
	for _, d := range cur {
		if d.Path == targetPath {
			continue
		}
		next = append(next, d)
	}
	s.fileDiffs.Set(next)
	if s.diffSelectedPath != nil && s.diffSelectedPath.Peek() == targetPath {
		if len(next) > 0 {
			s.diffSelectedPath.Set(next[0].Path)
		} else {
			s.diffSelectedPath.Set("")
		}
	}
}

func (s *sheet) markDiffExternalDrift(targetPath string) {
	if s == nil || s.fileDiffs == nil {
		return
	}
	cur := slices.Clone(s.fileDiffs.Peek())
	changed := false
	for i := range cur {
		if cur[i].Path == targetPath {
			cur[i].ExternalDrift = true
			changed = true
		}
	}
	if changed {
		s.fileDiffs.Set(cur)
	}
}

// openDiffPanel opens the right-hand preview pane directly on the "本次变更"
// (per-file diff & conflict-checked undo) tab without modifying the active
// prompt draft or scrolling the central document.
func (a *workspace) openDiffPanel(p *sheet, selectPath string) {
	if a.preview == nil || a.preview.panel == nil || p == nil {
		return
	}
	st := a.previewState(p)
	if st != nil && st.tab != nil {
		st.tab.Set(previewTabDiff)
	}
	if selectPath != "" && p.diffSelectedPath != nil {
		p.diffSelectedPath.Set(selectPath)
	}
	a.openPanel(a.preview.panel)
}

func diffChangeTag(changeType string) (string, s.Color) {
	switch strings.ToLower(strings.TrimSpace(changeType)) {
	case "created":
		return "A", s.Palette.Success
	case "deleted":
		return "D", s.Palette.Danger
	default:
		return "M", pink
	}
}

func preTaskGitLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "clean":
		return "git 干净"
	case "unstaged":
		return "原有未暂存变更"
	case "staged":
		return "原有已暂存变更"
	case "staged_and_unstaged":
		return "原有暂存+未暂存变更"
	case "untracked":
		return "原未跟踪"
	case "non_git":
		return "非 Git 目录"
	default:
		return ""
	}
}

// undoTrackedFile invokes `await session.undo(targetPath)` against the active
// window WITHOUT touching user drafts (`p.draft`/`p.alternate`) or mode (`p.ai`).
// Because it runs via the sheet's execution pipeline, any active dispatch-time
// approval.Engine confirmation card renders inline cleanly (zero deadlock), and
// ErrUndoConflict is surfaced explicitly without overwriting external edits.
func (a *workspace) undoTrackedFile(p *sheet, targetPath string) {
	if a.closed.Load() || p == nil || p.state.Peek() != stateHot || p.ended.Peek() || p.backend == nil || p.win == nil {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		p.diffUndoErr.Set("正在输入法组合中，请完成后再撤销。")
		return
	}
	if p.run.Peek() != nil || p.diffUndoing.Peek() {
		p.diffUndoErr.Set("当前窗口正在执行任务，请等待完成后再撤销。")
		return
	}
	encodedPath, err := json.Marshal(targetPath)
	if err != nil {
		p.diffUndoErr.Set("文件路径编码失败。")
		return
	}
	safePath := redactPreviewText(p, targetPath)
	p.diffUndoErr.Set("")
	p.diffUndoStatus.Set("正在撤销 " + safePath + "…")
	p.diffUndoing.Set(true)

	code := fmt.Sprintf("await session.undo(%s)", string(encodedPath))
	a.runNoDraftJS(p, "撤销变更", code, func(errMsg string) {
		p.diffUndoing.Set(false)
		if errMsg == "" {
			p.removeFileDiff(targetPath)
			p.diffUndoErr.Set("")
			p.diffUndoStatus.Set("已撤销对 " + safePath + " 的本次修改。")
			if st := a.previewState(p); st != nil && st.doc != nil && st.doc.RelPath == targetPath {
				a.refreshPreview(p)
			}
			return
		}
		p.diffUndoStatus.Set("")
		lower := strings.ToLower(errMsg)
		switch {
		case strings.Contains(lower, "conflict") || strings.Contains(lower, "modified externally") || strings.Contains(lower, "external"):
			p.markDiffExternalDrift(targetPath)
			p.diffUndoErr.Set(fmt.Sprintf("撤销受阻（外部冲突）：%s 在 doro 修改后被外部修改，已保留当前文件未覆盖。", safePath))
		case strings.Contains(lower, "too large") || strings.Contains(lower, "snapshot"):
			p.diffUndoErr.Set(fmt.Sprintf("无法撤销 %s：原始文件快照超出大小上限。", safePath))
		case strings.Contains(lower, "denied") || strings.Contains(lower, "拒绝") || strings.Contains(lower, "cancel"):
			p.diffUndoErr.Set("已取消撤销 " + safePath + "。")
		default:
			p.diffUndoErr.Set("撤销失败：" + p.safeErrorMessage(errMsg))
		}
	})
}

// runNoDraftJS executes a host-initiated JS command (such as per-file Undo)
// through the active sheet backend without modifying p.draft, p.alternate,
// p.ai, p.history, or p.title.
func (a *workspace) runNoDraftJS(s *sheet, caption, code string, onDone func(errMsg string)) {
	if a.closed.Load() || s.state.Peek() != stateHot || s.backend == nil || s.run.Peek() != nil || s.ended.Peek() {
		if onDone != nil {
			onDone("当前窗口不可执行撤销")
		}
		return
	}
	a.ownedWindows[s.id] = true
	s.lastActiveAt = time.Now()
	s.streamUnread = false
	s.lastEnd = nil
	s.suppressPromptAutoFocus = true
	s.comment = false
	s.answerDisplayed = false

	rs := s.rows.Peek()
	if len(rs) > 0 && rs[len(rs)-1].kind == "prompt" {
		s.rows.Set(rs[: len(rs)-1 : len(rs)-1])
	}
	s.number++
	r := &row{
		id:        s.number,
		kind:      "input",
		caption:   caption,
		text:      code,
		eventID:   fmt.Sprintf("exec:%d", s.number),
		status:    traceStatusRunning,
		startedAt: time.Now(),
	}
	s.activeHumanExec = r
	s.rows.Set(append(s.rows.Peek(), r))
	s.append("busy", "", "")

	ctx, cancel := context.WithCancel(context.Background())
	e := &execution{cancel: cancel, done: make(chan struct{}), stopping: ui.NewSignal(false), escalate: make(chan struct{}, 1)}
	s.run.Set(e)
	post := a.c.Post

	go func() {
		defer close(e.done)
		var target atomic.Pointer[mode.Session]
		var resolved atomic.Bool
		var interrupts sync.WaitGroup
		interrupts.Add(1)
		finished := make(chan struct{})
		go func() {
			defer interrupts.Done()
			select {
			case <-finished:
				return
			case <-ctx.Done():
			}
			timer := time.NewTimer(mode.DefaultInterruptGrace)
			defer timer.Stop()
			select {
			case <-finished:
				return
			case <-timer.C:
			case <-e.escalate:
			}
			if original := target.Load(); original != nil && resolved.CompareAndSwap(false, true) {
				_ = original.Close()
			}
		}()

		var toolErrMu sync.Mutex
		var toolErrMsg string
		emit := func(ev console.WindowEvent) error {
			if a.closed.Load() {
				return context.Canceled
			}
			if ev.Type == console.EventInput && ev.FloorDepth == 0 {
				target.Store(s.win.Session())
				return nil
			}
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.ToolResult.Error != nil {
				toolErrMu.Lock()
				toolErrMsg = ev.ToolResult.Error.Message
				toolErrMu.Unlock()
			}
			post(func() {
				if !a.closed.Load() && s.state.Peek() == stateHot && s.run.Peek() == e {
					s.consume(ev)
				}
			})
			return nil
		}

		out, err := s.backend.Submit(ctx, console.SubmitRequest{
			Code:           code,
			Classification: console.ClassifyInput(code),
		}, emit)
		resolved.Store(true)
		close(finished)
		interrupts.Wait()

		var captured *snapshot
		if !out.SessionClosed && !out.ResetPending && !out.Exit && !a.closed.Load() && ctx.Err() == nil {
			captured = takeSnapshot(ctx, s.win)
		}
		cancel()
		if a.closed.Load() {
			return
		}
		toolErrMu.Lock()
		finalErr := toolErrMsg
		toolErrMu.Unlock()
		if finalErr == "" && err != nil {
			if errors.Is(err, context.Canceled) {
				finalErr = "canceled"
			} else {
				finalErr = err.Error()
			}
		}

		post(func() {
			if a.closed.Load() {
				return
			}
			if s.state.Peek() != stateHot || s.run.Peek() != e {
				if onDone != nil {
					if finalErr != "" {
						onDone(finalErr)
					} else {
						onDone("canceled")
					}
				}
				return
			}
			s.snapshot.Set(captured)
			s.finish(out, err)
			if onDone != nil {
				onDone(finalErr)
			}
			a.persistState()
		})
	}()
}

type diffPanelKey struct {
	count      int
	selected   string
	status     string
	errText    string
	undoing    bool
	driftCount int
}

func (a *workspace) diffPanelView(p *sheet) {
	ui.DynamicOn(func() diffPanelKey {
		diffs := p.fileDiffs.Get()
		drift := 0
		for _, d := range diffs {
			if d.ExternalDrift {
				drift++
			}
		}
		return diffPanelKey{
			count:      len(diffs),
			selected:   p.diffSelectedPath.Get(),
			status:     p.diffUndoStatus.Get(),
			errText:    p.diffUndoErr.Get(),
			undoing:    p.diffUndoing.Get(),
			driftCount: drift,
		}
	}, func(_ diffPanelKey) {
		diffs := p.fileDiffs.Peek()
		var totalAdd, totalDel int
		for _, d := range diffs {
			totalAdd += d.Additions
			totalDel += d.Deletions
		}

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(fmt.Sprintf("本次变更（%d 个文件）", len(diffs))).Style(s.FontWeight(s.Semibold), s.FontSize(13), s.Grow(1), s.MinWidth(0))
			if len(diffs) > 0 {
				ui.Text(fmt.Sprintf("+%d", totalAdd)).Style(s.Font(mono), s.FontSize(12), s.TextColor(s.Palette.Success), s.NoWrap(true))
				ui.Text(fmt.Sprintf("-%d", totalDel)).Style(s.Font(mono), s.FontSize(12), s.TextColor(s.Palette.Danger), s.NoWrap(true))
			}
		})
		ui.Text("展示当前任务内由 doro 修改的文件差异；撤销前执行冲突检查，绝不覆盖你在外部编辑的内容。").Style(muted, s.FontSize(11))

		if msg := p.diffUndoStatus.Peek(); msg != "" {
			ui.Row().Style(s.Width(s.Fill), s.Padding(8, 10), s.Radius(6), s.Background(s.Palette.Success.Alpha(0.10)), s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Icon(icon.Must("check-circle-2")).Style(s.Width(14), s.Height(14), s.TextColor(s.Palette.Success), s.Shrink(0))
				ui.Text(msg).Style(s.FontSize(12), s.TextColor(s.Palette.Success), s.Grow(1), s.MinWidth(0))
			})
		}
		if errMsg := p.diffUndoErr.Peek(); errMsg != "" {
			ui.Row().Style(s.Width(s.Fill), s.Padding(8, 10), s.Radius(6), s.Background(s.Palette.Danger.Alpha(0.10)), s.BorderWidth(1), s.BorderColor(s.Palette.Danger.Alpha(0.35)), s.Align(s.Start), s.Gap(6)).Children(func() {
				ui.Icon(icon.Must("alert-triangle")).Style(s.Width(14), s.Height(14), s.TextColor(s.Palette.Danger), s.Shrink(0))
				ui.Text(errMsg).Style(s.FontSize(12), s.TextColor(s.Palette.Danger), s.Grow(1), s.MinWidth(0))
			})
		}

		if len(diffs) == 0 {
			kit.Card().Style(s.Width(s.Fill), s.Padding(12), s.Gap(6)).Children(func() {
				ui.Text("当前任务尚无文件变更").Style(s.FontWeight(s.Semibold), s.FontSize(13))
				ui.Text("当 AI 或 JS 执行 fs.write、fs.edit 或 fs.remove 后，将在此列出每个变更文件、统一差异（Unified Diff）与逐文件撤销按钮。").Style(muted, s.FontSize(12))
			})
			return
		}

		selectedPath := p.diffSelectedPath.Peek()
		var selected *filediff.FileDiff
		for i := range diffs {
			if diffs[i].Path == selectedPath {
				selected = &diffs[i]
				break
			}
		}
		if selected == nil {
			selected = &diffs[0]
			selectedPath = selected.Path
		}

		// Changed file list.
		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			for _, item := range diffs {
				d := item
				tag, tagColor := diffChangeTag(d.ChangeType)
				safePath := redactPreviewText(p, d.Path)
				isSel := d.Path == selectedPath
				rowBtn := kit.Press(ui.ButtonBase().KeepFocus().Label("查看变更 "+safePath).Tooltip(safePath).OnClick(func() {
					p.diffSelectedPath.Set(d.Path)
					p.diffUndoErr.Set("")
				}).Style(
					s.Width(s.Fill), s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(6),
					s.Radius(6), s.Padding(6, 8),
					s.Background(surface),
					s.BorderWidth(1), s.BorderColor(func() s.Color {
						if isSel {
							return pink
						}
						return s.Palette.Border
					}),
					s.Hover(s.Background(s.Palette.SurfaceHover)),
				))
				rowBtn.Children(func() {
					ui.Text(tag).Style(s.Font(mono), s.FontSize(11), s.FontWeight(s.Semibold), s.TextColor(tagColor), s.NoWrap(true))
					ui.Text(safePath).Style(s.Font(mono), s.FontSize(12), s.Grow(1), s.MinWidth(0), s.SingleLine(true), s.Overflow(s.Clip))
					if d.ExternalDrift {
						kit.Chip("外部改动", s.Palette.Warning)
					}
					ui.Text(fmt.Sprintf("+%d/-%d", d.Additions, d.Deletions)).Style(s.Font(mono), s.FontSize(11), muted, s.NoWrap(true))
				})
			}
		})

		ui.Divider()

		// Selected file detail + unified diff + per-file Undo button.
		sel := *selected
		safeSelPath := redactPreviewText(p, sel.Path)
		kit.Card().Style(s.Width(s.Fill), s.Padding(10), s.Gap(8)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				tag, tagColor := diffChangeTag(sel.ChangeType)
				kit.Chip(tag, tagColor)
				ui.Text(safeSelPath).Style(s.Font(mono), s.FontWeight(s.Semibold), s.FontSize(12), s.Grow(1), s.MinWidth(0)).Selectable()
			})

			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(6)).Children(func() {
				ui.Text(fmt.Sprintf("+%d / -%d", sel.Additions, sel.Deletions)).Style(s.Font(mono), s.FontSize(11), muted)
				if gitLbl := preTaskGitLabel(string(sel.PreTaskGit)); gitLbl != "" {
					kit.Chip(gitLbl, quiet)
				}
				if sel.ExternalDrift {
					kit.Chip("外部已修改 · 撤销将受阻", s.Palette.Warning)
				}
			})
			if !sel.CanUndo && strings.TrimSpace(sel.UndoBlockedWhy) != "" {
				ui.Text("撤销受限："+redactPreviewText(p, sel.UndoBlockedWhy)).Style(s.FontSize(11), s.TextColor(s.Palette.Warning))
			}

			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Button(func() string {
					if p.diffUndoing.Get() {
						return "正在撤销…"
					}
					return "撤销此文件更改"
				}).KeepFocus().Disabled(func() bool {
					return p.run.Get() != nil || p.diffUndoing.Get() || p.ended.Get() || p.state.Get() != stateHot
				}).OnClick(func() {
					a.undoTrackedFile(p, sel.Path)
				}).Style(s.FontSize(12), s.Padding(4, 10))
				if sel.ChangeType != "deleted" {
					ui.Button("查看全文").KeepFocus().OnClick(func() {
						if st := a.previewState(p); st != nil && st.tab != nil {
							st.tab.Set(previewTabFile)
						}
						a.openPreviewPath(p, sel.Path)
					}).Style(s.FontSize(12), s.Padding(4, 10))
				}
			})

			if sel.Binary {
				ui.Text("二进制文件差异（不展开原始字节）。").Style(muted, s.FontSize(12), s.Padding(6, 0))
				return
			}

			rawDiff := redactPreviewText(p, strings.ReplaceAll(sel.Unified, "\x1b", "\\x1b"))
			if strings.TrimSpace(rawDiff) == "" {
				ui.Text("（无文本行差异）").Style(muted, s.FontSize(12))
				return
			}
			lines := strings.Split(strings.TrimRight(rawDiff, "\n"), "\n")
			clipped := false
			if len(lines) > maxDiffRenderLines {
				lines = lines[:maxDiffRenderLines]
				clipped = true
			}
			ui.Column().Style(s.Width(s.Fill), s.Background(surface), s.Radius(6), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Padding(6, 8), s.Gap(1)).Children(func() {
				for _, ln := range lines {
					lineText := ln
					lineStyle := []s.Attr{s.Width(s.Fill), s.Font(mono), s.FontSize(11), s.LineHeight(1.45), s.Padding(0, 4)}
					switch {
					case strings.HasPrefix(lineText, "+++") || strings.HasPrefix(lineText, "---"):
						lineStyle = append(lineStyle, muted, s.FontWeight(s.Semibold))
					case strings.HasPrefix(lineText, "@@"):
						lineStyle = append(lineStyle, s.TextColor(ink), s.Background(side), s.Radius(3))
					case strings.HasPrefix(lineText, "+"):
						lineStyle = append(lineStyle, s.TextColor(s.Palette.Success), s.Background(s.Palette.Success.Alpha(0.10)))
					case strings.HasPrefix(lineText, "-"):
						lineStyle = append(lineStyle, s.TextColor(s.Palette.Danger), s.Background(s.Palette.Danger.Alpha(0.10)))
					}
					ui.Text(lineText).Style(lineStyle...).Selectable()
				}
			})
			if sel.Truncated || clipped {
				kit.Muted("差异已按安全上限截断展示。").Style(s.FontSize(11))
			}
		})
	})
}

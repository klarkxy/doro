package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/subagent"
)

type subagentSheetState struct {
	mu             sync.RWMutex
	mgr            *subagent.Manager
	archived       []subagent.ArchivedTaskRecord
	selectedTaskID *ui.Signal[string]
	revision       *ui.Signal[int]
}

var (
	subagentStateMu         sync.Mutex
	subagentSheetStates     = map[string]*subagentSheetState{}
	subagentPanelsByWS      = map[*workspace]*panel{}
	archivedSubagentRecords = map[string][]subagent.ArchivedTaskRecord{}
)

func getSubagentSheetState(sheetID string, create bool) *subagentSheetState {
	if sheetID == "" {
		return nil
	}
	subagentStateMu.Lock()
	defer subagentStateMu.Unlock()
	st := subagentSheetStates[sheetID]
	if st == nil && create {
		st = &subagentSheetState{
			selectedTaskID: ui.NewSignal(""),
			revision:       ui.NewSignal(0),
		}
		subagentSheetStates[sheetID] = st
	}
	return st
}

func (a *workspace) subagentPanel() *panel {
	if a == nil {
		return nil
	}
	subagentStateMu.Lock()
	defer subagentStateMu.Unlock()
	if p := subagentPanelsByWS[a]; p != nil {
		return p
	}
	p := &panel{
		id:    "subagents",
		title: "子任务",
		glyph: "cpu",
		render: func() {
			a.renderSubagentPanel()
		},
	}
	subagentPanelsByWS[a] = p
	return p
}

func (a *workspace) openSubagentsPanel() {
	p := a.subagentPanel()
	if p == nil {
		return
	}
	if a.panel.Peek() == p {
		a.toggleRight()
		return
	}
	a.openPanel(p)
}

func (a *workspace) openSubagentTask(sh *sheet, taskID string) {
	if a == nil || sh == nil {
		return
	}
	st := getSubagentSheetState(sh.id, true)
	st.selectedTaskID.Set(taskID)
	st.revision.Update(func(n int) int { return n + 1 })
	if p := a.subagentPanel(); p != nil {
		a.openPanel(p)
	}
}

// attachSubagentManager binds a live *subagent.Manager to sheet sh so:
//   - Main window shows ONLY a lightweight task entry row per spawned task.
//   - Subagent execution logs stay strictly inside the independent sub-window panel.
//   - Background task completion NEVER steals focus and NEVER mutates main VM _/_n.
func (a *workspace) attachSubagentManager(sh *sheet, mgr *subagent.Manager) {
	if a == nil || sh == nil || mgr == nil {
		return
	}
	st := getSubagentSheetState(sh.id, true)
	st.mu.Lock()
	st.mgr = mgr
	st.mu.Unlock()
	st.revision.Update(func(n int) int { return n + 1 })
}

// handleSubagentTaskEvent delivers an immutable subagent.TaskEvent onto the UI
// thread without ever stealing focus or executing JS in the main VM.
func (a *workspace) handleSubagentTaskEvent(sh *sheet, ev subagent.TaskEvent) {
	if a == nil || sh == nil || a.closed.Load() {
		return
	}
	apply := func() {
		if a.closed.Load() {
			return
		}
		st := getSubagentSheetState(sh.id, true)
		if ev.Kind == "spawned" {
			a.ensureSubagentTaskRow(sh, ev.Snapshot)
		} else {
			a.updateSubagentTaskRowStatus(sh, ev.Snapshot)
		}
		st.revision.Update(func(n int) int { return n + 1 })
		if ev.Kind == "opened" {
			a.openSubagentTask(sh, ev.Snapshot.ID)
		}
	}
	if a.c != nil {
		a.c.Post(apply)
		return
	}
	apply()
}

func (a *workspace) ensureSubagentTaskRow(sh *sheet, snap subagent.TaskSnapshot) {
	rs := sh.rows.Peek()
	for _, r := range rs {
		if r != nil && r.kind == "subagent_task" && r.eventID == snap.ID {
			r.status = string(snap.Status)
			return
		}
	}
	sh.number++
	entry := &row{
		id:       sh.number,
		kind:     "subagent_task",
		eventID:  snap.ID,
		caption:  snap.ID,
		text:     snap.Title,
		status:   string(snap.Status),
		archived: "",
		filter:   sh.redact,
	}
	if snap.Archived {
		entry.archived = "readonly"
	}
	if len(rs) > 0 && rs[len(rs)-1].kind == "prompt" {
		tail := rs[len(rs)-1]
		sh.rows.Set(append(slices.Clone(rs[:len(rs)-1]), entry, tail))
	} else {
		sh.rows.Set(append(slices.Clone(rs), entry))
	}
}

func (a *workspace) updateSubagentTaskRowStatus(sh *sheet, snap subagent.TaskSnapshot) {
	rs := sh.rows.Peek()
	for _, r := range rs {
		if r != nil && r.kind == "subagent_task" && r.eventID == snap.ID {
			r.status = string(snap.Status)
			if snap.Archived {
				r.archived = "readonly"
			}
			return
		}
	}
}

func (a *workspace) subagentTaskCountsReactive(sh *sheet) (total int, running int) {
	if sh == nil {
		return 0, 0
	}
	st := getSubagentSheetState(sh.id, false)
	if st == nil {
		if arch := peekArchivedSubagentTasks(sh.id); len(arch) > 0 {
			return len(arch), 0
		}
		return 0, 0
	}
	st.revision.Get()
	tasks := st.allSnapshots()
	for _, tk := range tasks {
		total++
		if !tk.Archived && (tk.Status == subagent.StatusRunning || tk.Status == subagent.StatusQueued) {
			running++
		}
	}
	return total, running
}

func (st *subagentSheetState) allSnapshots() []subagent.TaskSnapshot {
	if st == nil {
		return nil
	}
	st.mu.RLock()
	mgr := st.mgr
	archived := slices.Clone(st.archived)
	st.mu.RUnlock()

	var out []subagent.TaskSnapshot
	seen := make(map[string]bool)
	if mgr != nil {
		for _, snap := range mgr.List() {
			out = append(out, snap)
			seen[snap.ID] = true
		}
	}
	for _, ar := range archived {
		if seen[ar.Snapshot.ID] {
			continue
		}
		cp := ar.Snapshot
		cp.Archived = true
		out = append(out, cp)
	}
	return out
}

func (st *subagentSheetState) lookupSnapshotAndTranscript(id string) (subagent.TaskSnapshot, []subagent.TranscriptEntry, bool) {
	if st == nil || id == "" {
		return subagent.TaskSnapshot{}, nil, false
	}
	st.mu.RLock()
	mgr := st.mgr
	archived := slices.Clone(st.archived)
	st.mu.RUnlock()

	if mgr != nil {
		if entries, _, snap, err := mgr.Transcript(id, 0, 128); err == nil {
			return snap, entries, true
		}
	}
	for _, ar := range archived {
		if ar.Snapshot.ID == id {
			cp := ar.Snapshot
			cp.Archived = true
			return cp, slices.Clone(ar.Transcript), true
		}
	}
	return subagent.TaskSnapshot{}, nil, false
}

func subagentStatusDisplay(status subagent.TaskStatus, archived bool) (label, glyph string, tint s.Color) {
	switch status {
	case subagent.StatusRunning, subagent.StatusQueued:
		if archived {
			return "已归档(中止)", "archive", quiet
		}
		return "运行中", "clock", ink
	case subagent.StatusCompleted:
		return "已完成", "check-circle-2", s.Palette.Success
	case subagent.StatusCanceled:
		return "已取消", "x", quiet
	case subagent.StatusTimeout:
		return "已超时", "alert-triangle", s.Palette.Warning
	case subagent.StatusFailed:
		return "已失败", "alert-triangle", s.Palette.Danger
	default:
		return string(status), "cpu", mutedColor()
	}
}

func mutedColor() s.Color { return quiet }

// renderSubagentTaskRow renders ONLY a lightweight, single-line task entry in
// the main document. Execution logs remain inside the independent sub-window
// panel and archived rows are strictly read-only with zero re-dispatch actions.
func (a *workspace) renderSubagentTaskRow(p *sheet, r *row) {
	taskID := r.eventID
	if taskID == "" {
		taskID = r.caption
	}
	st := getSubagentSheetState(p.id, true)
	isArchivedRow := r.archived != ""

	ui.DynamicOn(func() int {
		return st.revision.Get()
	}, func(_ int) {
		snap, _, found := st.lookupSnapshotAndTranscript(taskID)
		status := subagent.TaskStatus(r.status)
		title := r.text
		archived := isArchivedRow
		readOnly := true
		if found {
			status = snap.Status
			if snap.Title != "" {
				title = snap.Title
			}
			archived = archived || snap.Archived
			readOnly = snap.ReadOnly
		}
		if archived && !status.IsTerminal() {
			status = subagent.StatusCanceled
		}
		stLabel, glyph, tint := subagentStatusDisplay(status, archived)

		ui.Row().Label("子任务 "+taskID+" "+title).Style(
			s.Width(s.Fill), s.Align(s.Center), s.Gap(8),
			s.Padding(6, 10), s.Radius(6),
			s.Background(side), s.BorderWidth(1), s.BorderColor(s.Palette.Border),
		).Children(func() {
			ui.Icon(icon.Must(glyph)).Style(s.Width(14), s.Height(14), s.TextColor(tint), s.Shrink(0))
			ui.Text(taskID).Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(pink), s.NoWrap(true))
			ui.Text(title).Style(s.FontSize(13), s.NoWrap(true), s.Grow(1), s.MinWidth(0))
			kit.Chip(stLabel, tint)
			if readOnly {
				kit.Chip("只读", quiet)
			}
			if archived {
				kit.Chip("归档只读", quiet)
			}
			ui.Button("查看子窗口").KeepFocus().Unselectable().OnClick(func() {
				a.openSubagentTask(p, taskID)
			}).Style(s.Padding(2, 8), s.FontSize(12))
			if !archived && (status == subagent.StatusRunning || status == subagent.StatusQueued) {
				ui.Button("取消").KeepFocus().Unselectable().OnClick(func() {
					st.mu.RLock()
					mgr := st.mgr
					st.mu.RUnlock()
					if mgr != nil {
						_, _, _, _ = mgr.Cancel(taskID, "canceled from desktop")
					}
				}).Style(s.Padding(2, 8), s.FontSize(12))
			}
		})
	})
}

func (a *workspace) renderSubagentPanel() {
	ui.Column().Style(full, s.Background(side), s.Padding(12), s.Gap(10)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Icon(icon.Must("cpu")).Style(s.Width(16), s.Height(16), s.TextColor(pink))
			ui.Text("独立子任务").Style(s.FontWeight(s.Semibold), s.FontSize(14))
			ui.Spacer()
			action("x", "关闭子任务面板", "", func() { a.closePanel(a.subagentPanel()) })
		})
		ui.Divider()

		ui.DynamicOn(func() string { return a.current.Get() }, func(curID string) {
			sh := a.sheetByID(curID)
			if sh == nil {
				ui.Text("未选中活动窗口").Style(muted, s.FontSize(12))
				return
			}
			st := getSubagentSheetState(sh.id, true)
			ui.DynamicOn(func() int { return st.revision.Get() }, func(_ int) {
				tasks := st.allSnapshots()
				if len(tasks) == 0 {
					ui.Column().Style(s.Padding(8, 4), s.Gap(6)).Children(func() {
						ui.Text("当前窗口暂无独立子任务").Style(s.FontSize(13), s.FontWeight(s.Semibold))
						ui.Text("通过 require(\"subagent\").spawn(...) 派发的只读子任务会在此显示独立状态与子窗口日志，不会污染主窗口变量或 _/_n。").Style(muted, s.FontSize(12))
					})
					return
				}

				selected := st.selectedTaskID.Get()
				validSelection := false
				for _, tk := range tasks {
					if tk.ID == selected {
						validSelection = true
						break
					}
				}
				if !validSelection {
					selected = tasks[len(tasks)-1].ID
				}

				ui.ScrollView().Style(flex, s.Gap(10)).Children(func() {
					ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
						for _, tk := range tasks {
							cur := tk
							isSel := cur.ID == selected
							stLabel, glyph, tint := subagentStatusDisplay(cur.Status, cur.Archived)
							rowBtn := kit.Press(ui.ButtonBase().
								Label("选择子任务 "+cur.ID).
								Checked(isSel).
								OnClick(func() {
									st.selectedTaskID.Set(cur.ID)
									st.revision.Update(func(n int) int { return n + 1 })
								}).
								Style(
									s.Width(s.Fill), s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(6),
									s.Padding(6, 8), s.Radius(6),
									s.Hover(s.Background(s.Palette.SurfaceHover)),
									s.Checked(s.Background(s.Palette.Accent.Alpha(0.16))),
								))
							rowBtn.Children(func() {
								ui.Icon(icon.Must(glyph)).Style(s.Width(13), s.Height(13), s.TextColor(tint))
								ui.Text(cur.ID).Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold))
								ui.Text(cur.Title).Style(s.FontSize(12), s.NoWrap(true), s.Grow(1), s.MinWidth(0))
								kit.Chip(stLabel, tint)
							})
						}
					})

					ui.Divider()

					snap, entries, ok := st.lookupSnapshotAndTranscript(selected)
					if !ok {
						return
					}
					stLabel, _, tint := subagentStatusDisplay(snap.Status, snap.Archived)
					ui.Column().Style(s.Width(s.Fill), s.Gap(6), s.Padding(8), s.Background(surface), s.Radius(8)).Children(func() {
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
							ui.Text(snap.ID+" · "+snap.Title).Style(s.FontSize(13), s.FontWeight(s.Semibold), s.Grow(1), s.MinWidth(0))
							kit.Chip(stLabel, tint)
						})
						metaParts := []string{fmt.Sprintf("模式：%s", snap.Mode)}
						if snap.ChildSessionID != "" {
							metaParts = append(metaParts, "子会话："+snap.ChildSessionID)
						}
						metaParts = append(metaParts, fmt.Sprintf("耗时：%dms", snap.DurationMs))
						ui.Text(strings.Join(metaParts, " · ")).Style(muted, s.Font(mono), s.FontSize(11))

						if snap.Archived {
							ui.Text("历史归档子任务（只读快照，不自动重派、不执行代码）").Style(muted, s.FontSize(11))
						} else if snap.Status == subagent.StatusRunning || snap.Status == subagent.StatusQueued {
							ui.Row().Style(s.Gap(6)).Children(func() {
								ui.Button("取消此子任务").OnClick(func() {
									st.mu.RLock()
									mgr := st.mgr
									st.mu.RUnlock()
									if mgr != nil {
										_, _, _, _ = mgr.Cancel(snap.ID, "canceled from subagent panel")
									}
								})
							})
						}

						if snap.Error != nil {
							ui.Text(fmt.Sprintf("错误 [%s]: %s", snap.Error.Code, snap.Error.Message)).Style(s.Font(mono), s.FontSize(12), s.TextColor(s.Palette.Danger))
						}
						if snap.HasResult && snap.ResultPreview != "" {
							ui.Text("结果预览（只读）："+snap.ResultPreview).Style(s.Font(mono), s.FontSize(12), s.TextColor(ink))
						}

						ui.Divider()
						ui.Text(fmt.Sprintf("独立子窗口日志（%d）", len(entries))).Style(s.FontSize(12), s.FontWeight(s.Semibold))
						if len(entries) == 0 {
							ui.Text("暂无日志").Style(muted, s.FontSize(12))
						} else {
							for _, e := range entries {
								line := fmt.Sprintf("#%d [%s] %s", e.Seq, e.Kind, e.Text)
								ui.Text(line).Style(s.Font(mono), s.FontSize(11), muted).Selectable()
							}
						}
					})
				})
			})
		})
	})
}

// snapshotSubagentsForArchive captures read-only ArchivedTaskRecords for p and
// cleanly tears down any live subagent.Manager so archiving never leaks
// goroutines and reopening never re-dispatches tasks.
func snapshotSubagentsForArchive(p *sheet) {
	if p == nil {
		return
	}
	st := getSubagentSheetState(p.id, false)
	if st == nil {
		return
	}
	st.mu.Lock()
	mgr := st.mgr
	st.mgr = nil
	existingArchived := slices.Clone(st.archived)
	st.mu.Unlock()

	var exported []subagent.ArchivedTaskRecord
	if mgr != nil {
		exported = mgr.ExportArchivedTasks()
		_ = mgr.Close()
	}
	combined := append(existingArchived, exported...)
	for i := range combined {
		combined[i].Snapshot.Archived = true
		if !combined[i].Snapshot.Status.IsTerminal() {
			combined[i].Snapshot.Status = subagent.StatusCanceled
		}
	}

	st.mu.Lock()
	st.archived = slices.Clone(combined)
	st.mu.Unlock()

	subagentStateMu.Lock()
	if len(combined) > 0 {
		archivedSubagentRecords[p.id] = slices.Clone(combined)
	} else {
		delete(archivedSubagentRecords, p.id)
	}
	subagentStateMu.Unlock()
}

func peekArchivedSubagentTasks(windowID string) []subagent.ArchivedTaskRecord {
	subagentStateMu.Lock()
	defer subagentStateMu.Unlock()
	return slices.Clone(archivedSubagentRecords[windowID])
}

func cleanupSubagentsOnClose(windowID string) {
	subagentStateMu.Lock()
	st := subagentSheetStates[windowID]
	delete(subagentSheetStates, windowID)
	delete(archivedSubagentRecords, windowID)
	subagentStateMu.Unlock()

	if st != nil {
		st.mu.Lock()
		mgr := st.mgr
		st.mgr = nil
		st.archived = nil
		st.mu.Unlock()
		if mgr != nil {
			_ = mgr.Close()
		}
	}
}

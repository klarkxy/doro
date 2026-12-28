package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/host"
)

type windowState string

const (
	stateHot      windowState = "hot"
	stateArchived windowState = "archived"
	stateClosed   windowState = "closed"
)

func windowStateLabel(st windowState) string {
	switch st {
	case stateHot:
		return "仍热"
	case stateArchived:
		return "已归档"
	case stateClosed:
		return "已关闭"
	default:
		return string(st)
	}
}

type archiveRecoveryState struct {
	vmGeneration      int
	archivedAt        time.Time
	reason            host.ArchiveReason
	restorable        []host.BindingSummary
	skipped           []host.BindingSummary
	filteredEnv       []string
	history           []host.TurnRecord
	selected          map[string]*ui.Signal[bool]
	restored          map[string]bool
	boundaryChanged   bool
	boundaryDiff      []string
	prevBoundary      capabilityBoundary
	curBoundary       capabilityBoundary
	cwdFallbackNotice string
	dismissed         *ui.Signal[bool]
	statusMessage     *ui.Signal[string]
	revision          *ui.Signal[int]
}

func (r *archiveRecoveryState) selectedNames() []string {
	if r == nil {
		return nil
	}
	var names []string
	for _, b := range r.restorable {
		if r.restored[b.Name] {
			continue
		}
		if sig := r.selected[b.Name]; sig != nil && sig.Peek() {
			names = append(names, b.Name)
		}
	}
	return names
}

func (r *archiveRecoveryState) remainingRestorableCount() int {
	if r == nil {
		return 0
	}
	n := 0
	for _, b := range r.restorable {
		if !r.restored[b.Name] {
			n++
		}
	}
	return n
}

func (a *workspace) buildArchiveRecoveryState(p *sheet) *archiveRecoveryState {
	proj := a.projectByID(p.projectID)
	curBoundary := p.boundary
	if proj != nil {
		curBoundary = proj.Boundary.normalize()
	}
	prevBoundary := p.boundary.normalize()
	boundaryChanged := p.boundaryChanged.Peek() || prevBoundary.fingerprint() != curBoundary.fingerprint()
	var diff []string
	if boundaryChanged {
		diff = describeBoundaryDiff(prevBoundary, curBoundary)
	}

	bindings := slices.Clone(p.archivedBindings)
	filteredEnv := slices.Clone(p.filteredEnvKeys)
	history := slices.Clone(p.archivedHistory)
	archivedAt := p.archivedAt
	reason := p.archiveReason
	vmGen := p.generation.Peek()

	// Only load cold archive details from FileArchiveStore when the capability
	// boundary matches. Never read or offer bindings from a mismatched boundary.
	if !boundaryChanged && a.archiveStore != nil && p.sessionKey.Name != "" {
		if persisted, err := a.archiveStore.Load(context.Background(), p.sessionKey); err == nil && persisted != nil {
			if len(persisted.Archive.Bindings) > 0 {
				bindings = slices.Clone(persisted.Archive.Bindings)
			}
			if len(persisted.Archive.FilteredEnvKeys) > 0 {
				filteredEnv = slices.Clone(persisted.Archive.FilteredEnvKeys)
			}
			if len(persisted.History) > 0 {
				history = slices.Clone(persisted.History)
			}
			if !persisted.Archive.ArchivedAt.IsZero() {
				archivedAt = persisted.Archive.ArchivedAt
			}
			if persisted.Archive.Reason != "" {
				reason = persisted.Archive.Reason
			}
			if persisted.VMGeneration > 0 {
				vmGen = persisted.VMGeneration
			}
		}
	}

	rec := &archiveRecoveryState{
		vmGeneration:    vmGen,
		archivedAt:      archivedAt,
		reason:          reason,
		filteredEnv:     filteredEnv,
		history:         history,
		selected:        make(map[string]*ui.Signal[bool]),
		restored:        make(map[string]bool),
		boundaryChanged: boundaryChanged,
		boundaryDiff:    diff,
		prevBoundary:    prevBoundary,
		curBoundary:     curBoundary,
		dismissed:       ui.NewSignal(false),
		statusMessage:   ui.NewSignal(""),
		revision:        ui.NewSignal(0),
	}
	if !boundaryChanged {
		for _, b := range bindings {
			if b.Restorable {
				rec.restorable = append(rec.restorable, b)
				rec.selected[b.Name] = ui.NewSignal(false)
			} else {
				rec.skipped = append(rec.skipped, b)
			}
		}
	} else {
		// Under a changed capability boundary, mark every prior binding as
		// skipped and never restorable.
		for _, b := range bindings {
			skipped := b
			skipped.Restorable = false
			skipped.DroppedReason = "能力边界已变更，已隔离旧归档绑定"
			rec.skipped = append(rec.skipped, skipped)
		}
	}
	return rec
}

func validateRestoreCWD(savedCWD, projectDir string, confine bool) (string, string) {
	base := canonicalProjectDir(projectDir)
	saved := strings.TrimSpace(savedCWD)
	if saved == "" {
		return base, ""
	}
	resolved := canonicalProjectDir(saved)
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return base, fmt.Sprintf("原工作目录 %s 已不存在，已退回项目根目录 %s。", filepath.ToSlash(saved), filepath.ToSlash(base))
	}
	if confine && base != "" {
		rel, relErr := filepath.Rel(base, resolved)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return base, fmt.Sprintf("原工作目录 %s 超出当前受限项目范围，已退回项目根目录 %s。", filepath.ToSlash(saved), filepath.ToSlash(base))
		}
	}
	return resolved, ""
}

// archiveSheet manually archives an idle HOT window via host.Manager so its
// serializable bindings and public history are persisted to FileArchiveStore
// and its physical VM is released. Never cancels an active run.
func (a *workspace) archiveSheet(windowID string) error {
	p := a.sheetByID(windowID)
	if p == nil {
		return errors.New("未找到目标窗口")
	}
	if p.state.Peek() != stateHot {
		return errors.New("只有仍热窗口可以归档")
	}
	if p.run.Peek() != nil {
		return errors.New("窗口仍在运行，请先停止或等待结束后再归档")
	}
	if err := p.archiveAndDetach(host.ArchiveReasonManual); err != nil {
		return err
	}
	p.state.Set(stateArchived)
	p.live.Set(false)
	p.snapshot.Set(nil)
	p.waiting.Set(nil)
	p.unread.Set(0)
	p.recovery.Set(a.buildArchiveRecoveryState(p))
	a.persistState()
	return nil
}

// closeSheet permanently closes a HOT or ARCHIVED window, deleting any
// persisted archive so reopening clearly shows the CLOSED state with no
// restorable bindings.
func (a *workspace) closeSheet(windowID string) error {
	p := a.sheetByID(windowID)
	if p == nil {
		return errors.New("未找到目标窗口")
	}
	st := p.state.Peek()
	if st == stateClosed {
		return nil
	}
	if st == stateHot {
		if e := p.run.Peek(); e != nil {
			e.cancel()
			<-e.done
		}
		p.closeAndPurge()
	} else if st == stateArchived {
		if a.archiveStore != nil && p.sessionKey.Name != "" && !p.boundaryChanged.Peek() {
			_ = a.archiveStore.Delete(context.Background(), p.sessionKey)
		}
	}
	p.state.Set(stateClosed)
	p.ended.Set(true)
	p.live.Set(false)
	p.snapshot.Set(nil)
	p.waiting.Set(nil)
	p.unread.Set(0)
	p.archivedBindings = nil
	p.filteredEnvKeys = nil
	p.recovery.Set(nil)
	a.persistState()
	return nil
}

// reopenArchivedSheet wakes an archived window into a brand-new VM without
// replaying historical code, and restores ONLY the user-selected binding values.
func (a *workspace) reopenArchivedSheet(windowID string, selectedBindings []string) error {
	p := a.sheetByID(windowID)
	if p == nil {
		return errors.New("未找到目标窗口")
	}
	if p.state.Peek() != stateArchived {
		return errors.New("目标窗口不是已归档状态")
	}
	proj := a.projectByID(p.projectID)
	if proj == nil {
		return errors.New("目标窗口所属项目未授权")
	}
	curBoundary := proj.Boundary.normalize()
	if p.boundary.normalize().fingerprint() != curBoundary.fingerprint() || p.boundaryChanged.Peek() {
		p.boundaryChanged.Set(true)
		p.boundaryDiff = describeBoundaryDiff(p.boundary, curBoundary)
		p.recovery.Set(a.buildArchiveRecoveryState(p))
		return errors.New("能力边界已变更，无法恢复旧归档；请在当前能力边界新建窗口")
	}

	effectiveCWD, cwdNotice := validateRestoreCWD(p.cwd.Peek(), proj.Dir, curBoundary.ConfineWorkDir)
	prevProject := p.project
	prevBoundary := p.boundary
	prevKey := p.sessionKey
	var savedPersisted *host.PersistedSession
	if cwdNotice != "" && a.archiveStore != nil {
		if persisted, err := a.archiveStore.Load(context.Background(), host.SessionKey{Namespace: curBoundary.namespace(), Name: p.id}); err == nil && persisted != nil {
			cp := clonePersistedSession(*persisted)
			savedPersisted = &cp
			persisted.CWD = effectiveCWD
			persisted.InitialCWD = effectiveCWD
			_, _ = a.archiveStore.Save(context.Background(), *persisted, nil)
		}
	}

	p.project = proj.Dir
	p.boundary = curBoundary
	p.sessionKey = host.SessionKey{Namespace: curBoundary.namespace(), Name: p.id}
	p.reopening = true
	openErr := a.open(a, p)
	p.reopening = false
	if openErr != nil {
		p.project = prevProject
		p.boundary = prevBoundary
		p.sessionKey = prevKey
		if savedPersisted != nil && a.archiveStore != nil {
			_, _ = a.archiveStore.Save(context.Background(), *savedPersisted, nil)
		}
		return openErr
	}

	p.rows.Set(nil)
	p.number = 0
	p.ended.Set(false)
	p.waiting.Set(nil)
	p.stream = nil
	p.historical.Set(nil)
	if effectiveCWD != "" && p.mgr != nil {
		_, _ = p.mgr.UpdateEnvironment(p.sessionKey, &effectiveCWD, nil, nil)
		p.cwd.Set(effectiveCWD)
	}
	p.win.Renderer().LockColorOff()
	p.redact = p.win.DisplayRedactor()
	if id, ok := p.win.LiveVM(); ok {
		p.generation.Set(id.Generation)
		p.live.Set(true)
	}
	if p.ai.Peek() {
		p.alternate.SetLanguage(editorLanguageJS())
	} else {
		p.draft.SetLanguage(editorLanguageJS())
	}

	rec := a.buildArchiveRecoveryState(p)
	rec.vmGeneration = p.generation.Peek()
	rec.cwdFallbackNotice = cwdNotice
	for _, name := range selectedBindings {
		if sig := rec.selected[name]; sig != nil {
			sig.Set(true)
		}
	}

	p.append("note", "恢复", fmt.Sprintf("已从归档重新打开 · 新 VM（代次 %d），历史代码未重放。", p.generation.Peek()))
	if cwdNotice != "" {
		p.append("note", "目录", cwdNotice)
	}
	if len(rec.history) > 0 {
		p.append("note", "历史", fmt.Sprintf("已保留 %d 条只读历史记录（可通过 session.history() 查看，不会自动执行）。", len(rec.history)))
	}
	p.append("prompt", "", "")
	p.state.Set(stateHot)
	p.lastActiveAt = time.Now()
	p.recovery.Set(rec)

	if len(selectedBindings) > 0 {
		if _, err := a.restoreSelectedBindings(p, selectedBindings); err != nil {
			rec.statusMessage.Set(err.Error())
		}
	}
	p.snapshot.Set(takeSnapshot(context.Background(), p.win))
	a.selectWindow(p.id)
	a.persistState()
	return nil
}

// restoreSelectedBindings restores ONLY the explicitly selected bindings from
// the session's archive into the live fresh VM via host.SessionControl.Restore.
func (a *workspace) restoreSelectedBindings(p *sheet, names []string) (host.RestoreReport, error) {
	if p == nil || p.state.Peek() != stateHot || p.ctrl == nil {
		return host.RestoreReport{}, errors.New("当前窗口没有可恢复的宿主会话")
	}
	if p.run.Peek() != nil {
		return host.RestoreReport{}, errors.New("窗口正在运行，请等待当前执行结束后再恢复变量")
	}
	if p.ended.Peek() {
		return host.RestoreReport{}, errors.New("窗口已关闭，无法恢复变量")
	}
	if len(names) == 0 {
		return host.RestoreReport{}, errors.New("请先勾选至少一个可恢复的变量")
	}
	rep, err := p.ctrl.Restore(context.Background(), names)
	if err != nil {
		return rep, err
	}
	p.snapshot.Set(takeSnapshot(context.Background(), p.win))

	rec := p.recovery.Peek()
	if rec != nil {
		for _, name := range rep.Restored {
			rec.restored[name] = true
			if sig := rec.selected[name]; sig != nil {
				sig.Set(false)
			}
		}
		var parts []string
		if len(rep.Restored) > 0 {
			parts = append(parts, "已恢复变量："+strings.Join(rep.Restored, ", "))
		}
		if len(rep.Skipped) > 0 {
			var skipped []string
			for _, sk := range rep.Skipped {
				skipped = append(skipped, fmt.Sprintf("%s（%s）", sk.Name, sk.Reason))
			}
			parts = append(parts, "已跳过："+strings.Join(skipped, "；"))
		}
		msg := strings.Join(parts, " · ")
		rec.statusMessage.Set(msg)
		rec.revision.Update(func(n int) int { return n + 1 })
		if msg != "" {
			p.insertNoteBeforePrompt("恢复", msg)
		}
	}
	return rep, nil
}

func (p *sheet) insertNoteBeforePrompt(caption, text string) {
	if text == "" {
		return
	}
	rs := p.rows.Peek()
	p.number++
	note := &row{id: p.number, kind: "note", caption: caption, text: text}
	if len(rs) > 0 && rs[len(rs)-1].kind == "prompt" {
		tail := rs[len(rs)-1]
		p.rows.Set(append(slices.Clone(rs[:len(rs)-1]), note, tail))
		return
	}
	p.rows.Set(append(slices.Clone(rs), note))
}

func (a *workspace) reopenClosedAsNew(windowID string) error {
	p := a.sheetByID(windowID)
	if p == nil {
		return errors.New("未找到目标窗口")
	}
	return a.addSheetInProject(p.projectID)
}

func formatBytes(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func (a *workspace) archivedView(p *sheet) {
	ui.Column().Style(flex, s.Width(s.Fill), s.Padding(24), s.Gap(14)).Hidden(func() bool { return a.current.Get() != p.id }).Children(func() {
		ui.ScrollView().Style(flex, s.Gap(14)).Children(func() {
			ui.DynamicOn(p.recovery.Get, func(rec *archiveRecoveryState) {
				if rec == nil {
					rec = a.buildArchiveRecoveryState(p)
				}
				ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
					ui.Icon(icon.Must("archive")).Style(s.Width(20), s.Height(20), s.TextColor(ink))
					ui.Text("已归档窗口").Style(s.FontSize(18), s.FontWeight(s.Semibold))
					kit.Chip("已归档", ink)
				})
				meta := fmt.Sprintf("项目：%s · 上次 VM 代次：%d", a.projectLabel(p.projectID), max(1, rec.vmGeneration))
				if !rec.archivedAt.IsZero() {
					meta += " · 归档时间：" + rec.archivedAt.Local().Format("2006-01-02 15:04:05")
				}
				if rec.reason != "" {
					meta += " · 原因：" + string(rec.reason)
				}
				ui.Text(meta).Style(muted, s.FontSize(13))

				if rec.boundaryChanged {
					ui.Column().Style(s.Padding(14), s.Gap(8), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
							ui.Icon(icon.Must("shield-alert")).Style(s.Width(18), s.Height(18), s.TextColor(s.Palette.Danger))
							ui.Text("能力边界已变更，无法直接恢复旧归档").Style(s.FontWeight(s.Semibold), s.TextColor(s.Palette.Danger))
						})
						ui.Text("为避免权限越界或不同作用域数据混淆，旧能力边界下的归档绑定与环境变量已隔离，不会自动载入。").Style(muted, s.FontSize(13))
						ui.Text("原边界：" + rec.prevBoundary.summary()).Style(s.Font(mono), s.FontSize(12), muted)
						ui.Text("现边界：" + rec.curBoundary.summary()).Style(s.Font(mono), s.FontSize(12), muted)
						for _, d := range rec.boundaryDiff {
							ui.Text("• " + d).Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
						}
						ui.Row().Style(s.Gap(10), s.Padding(6, 0, 0, 0)).Children(func() {
							ui.PrimaryButton("在当前边界新建窗口").OnClick(func() {
								if err := a.addSheetInProject(p.projectID); err != nil {
									a.errorText.Set(err.Error())
								}
							})
							ui.Button("标记为已关闭").OnClick(func() {
								if err := a.closeSheet(p.id); err != nil {
									a.errorText.Set(err.Error())
								}
							})
						})
					})
					return
				}

				ui.Column().Style(s.Padding(14), s.Gap(8), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
					ui.Text("新 VM 恢复说明").Style(s.FontWeight(s.Semibold))
					ui.Text("重新打开将创建新的执行环境（新 VM），不会重放任何历史代码。仅恢复你在下方勾选的已序列化变量值；未勾选或不可恢复的绑定将被跳过。").Style(muted, s.FontSize(13))
				})

				ui.Column().Style(s.Padding(14), s.Gap(8), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text(fmt.Sprintf("可恢复绑定（%d）", len(rec.restorable))).Style(s.FontWeight(s.Semibold))
						ui.Spacer()
						if len(rec.restorable) > 0 {
							ui.Button("全选").OnClick(func() {
								for _, b := range rec.restorable {
									if sig := rec.selected[b.Name]; sig != nil {
										sig.Set(true)
									}
								}
							})
							ui.Button("清空").OnClick(func() {
								for _, b := range rec.restorable {
									if sig := rec.selected[b.Name]; sig != nil {
										sig.Set(false)
									}
								}
							})
						}
					})
					if len(rec.restorable) == 0 {
						ui.Text("本次归档没有可恢复的变量快照。").Style(muted, s.FontSize(13))
					} else {
						for _, b := range rec.restorable {
							sig := rec.selected[b.Name]
							kind := "let"
							if b.IsConst {
								kind = "const"
							}
							label := fmt.Sprintf("%s  (%s · %s · %s)", b.Name, kind, b.Type, formatBytes(b.SizeBytes))
							ui.Checkbox(sig, label)
						}
					}
				})

				if len(rec.skipped) > 0 {
					ui.Column().Style(s.Padding(14), s.Gap(6), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
						ui.Text(fmt.Sprintf("跳过的绑定（%d）", len(rec.skipped))).Style(s.FontWeight(s.Semibold))
						for _, b := range rec.skipped {
							reason := b.DroppedReason
							if reason == "" {
								reason = "不可序列化或未保存快照"
							}
							ui.Text(fmt.Sprintf("• %s (%s) — %s", b.Name, b.Type, reason)).Style(muted, s.Font(mono), s.FontSize(12))
						}
					})
				}

				if len(rec.filteredEnv) > 0 {
					ui.Text("归档时已过滤敏感环境变量："+strings.Join(rec.filteredEnv, ", ")).Style(muted, s.FontSize(12))
				}

				if len(rec.history) > 0 {
					ui.Column().Style(s.Padding(14), s.Gap(6), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
						ui.Text(fmt.Sprintf("历史记录摘要（共 %d 条，只读，不重放；重新打开后可通过 session.history() 查看）", len(rec.history))).Style(s.FontWeight(s.Semibold))
						start := max(0, len(rec.history)-5)
						for _, h := range rec.history[start:] {
							actor := h.Participant
							if actor == "" {
								actor = "user"
							}
							line := fmt.Sprintf("#%d  [%s · %s]", h.Turn, actor, h.Status)
							if !h.Timestamp.IsZero() {
								line += "  " + h.Timestamp.Local().Format("15:04:05")
							}
							ui.Text(line).Style(muted, s.Font(mono), s.FontSize(12))
						}
					})
				}

				ui.Show(func() bool { return rec.statusMessage.Get() != "" }, func() {
					ui.Text(rec.statusMessage).Style(s.TextColor(s.Palette.Danger), s.FontSize(13))
				})

				ui.Row().Style(s.Gap(10), s.Padding(4, 0, 0, 0)).Children(func() {
					ui.PrimaryButton("重新打开（创建新 VM）").OnClick(func() {
						chosen := rec.selectedNames()
						if err := a.reopenArchivedSheet(p.id, chosen); err != nil {
							rec.statusMessage.Set(err.Error())
						}
					})
					ui.Button("永久关闭窗口").OnClick(func() {
						if err := a.closeSheet(p.id); err != nil {
							rec.statusMessage.Set(err.Error())
						}
					})
				})
			})
		})
	})
}

func (a *workspace) closedView(p *sheet) {
	ui.Column().Style(flex, s.Width(s.Fill), s.Padding(24), s.Gap(14)).Hidden(func() bool { return a.current.Get() != p.id }).Children(func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Icon(icon.Must("archive-x")).Style(s.Width(20), s.Height(20), muted)
			ui.Text("已关闭窗口").Style(s.FontSize(18), s.FontWeight(s.Semibold))
			kit.Chip("已关闭", quiet)
		})
		ui.Text(fmt.Sprintf("所属项目：%s", a.projectLabel(p.projectID))).Style(muted, s.FontSize(13))
		ui.Column().Style(s.Padding(14), s.Gap(8), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
			ui.Text("该窗口已关闭，原 VM 与归档快照均已清理，没有可恢复的变量绑定。").Style(muted, s.FontSize(13))
			ui.Text("你可以基于同一项目打开一个全新的空白窗口。").Style(muted, s.FontSize(13))
			ui.Row().Style(s.Gap(10), s.Padding(6, 0, 0, 0)).Children(func() {
				ui.PrimaryButton("在同项目新建窗口").OnClick(func() {
					if err := a.reopenClosedAsNew(p.id); err != nil {
						a.errorText.Set(err.Error())
					}
				})
			})
		})
	})
}

func (a *workspace) inlineRecoveryBanner(p *sheet) {
	ui.DynamicOn(p.recovery.Get, func(rec *archiveRecoveryState) {
		if rec == nil {
			return
		}
		ui.Show(func() bool { return !rec.dismissed.Get() }, func() {
			ui.DynamicOn(rec.revision.Get, func(_ int) {
				ui.Column().Style(s.Padding(12, 16), s.Gap(8), s.Background(side), s.Width(s.Fill)).Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Icon(icon.Must("archive-restore")).Style(s.Width(16), s.Height(16), s.TextColor(ink))
						ui.Text(fmt.Sprintf("已从归档唤醒 · 新 VM（代次 %d）· 未重放历史代码", rec.vmGeneration)).Style(s.FontWeight(s.Semibold), s.FontSize(13))
						ui.Spacer()
						action("x", "关闭恢复提示", "", func() { rec.dismissed.Set(true) })
					})
					if len(rec.restorable) > 0 {
						ui.Column().Style(s.Gap(4)).Children(func() {
							ui.Text("按需恢复归档变量（仅恢复你勾选的值）：").Style(muted, s.FontSize(12))
							for _, b := range rec.restorable {
								if rec.restored[b.Name] {
									ui.Text(fmt.Sprintf("✓ %s (%s) — 已恢复", b.Name, b.Type)).Style(s.Font(mono), s.FontSize(12), s.TextColor(ink))
									continue
								}
								sig := rec.selected[b.Name]
								ui.Checkbox(sig, fmt.Sprintf("%s (%s · %s)", b.Name, b.Type, formatBytes(b.SizeBytes)))
							}
						})
					}
					if len(rec.skipped) > 0 {
						var items []string
						for _, b := range rec.skipped {
							reason := b.DroppedReason
							if reason == "" {
								reason = "不可恢复"
							}
							items = append(items, fmt.Sprintf("%s（%s）", b.Name, reason))
						}
						ui.Text("已跳过绑定："+strings.Join(items, "；")).Style(muted, s.FontSize(12))
					}
					ui.Show(func() bool { return rec.statusMessage.Get() != "" }, func() {
						ui.Text(rec.statusMessage).Style(s.FontSize(12), s.TextColor(ink))
					})
					ui.Row().Style(s.Gap(8)).Children(func() {
						if rec.remainingRestorableCount() > 0 {
							ui.PrimaryButton("恢复所选变量").Disabled(func() bool { return p.run.Get() != nil || p.ended.Get() }).OnClick(func() {
								chosen := rec.selectedNames()
								if _, err := a.restoreSelectedBindings(p, chosen); err != nil {
									rec.statusMessage.Set(err.Error())
									return
								}
								a.c.Post(a.focus)
							})
						}
						ui.Button("暂不恢复").OnClick(func() { rec.dismissed.Set(true) })
					})
				})
				ui.Divider()
			})
		})
	})
}

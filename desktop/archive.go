package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/deepview"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

const maxArchivedReplayRows = 40

type archivedReplaySnapshot struct {
	totalRows int
	vmGen     int
	rows      []*row
}

var (
	archivedReplayMu    sync.Mutex
	archivedReplayStore = map[string]*archivedReplaySnapshot{}
)

func cloneRowReadOnlyForArchive(r *row, fallbackGen int, redact func(string) string) *row {
	if r == nil {
		return nil
	}
	gen := r.vmGeneration
	if gen <= 0 {
		gen = r.generation
	}
	if gen <= 0 {
		gen = fallbackGen
	}
	safeText := func(txt string) string {
		if redact != nil {
			return redact(txt)
		}
		return txt
	}

	cp := &row{
		kind:           r.kind,
		caption:        r.caption,
		text:           safeText(r.text),
		actor:          r.actor,
		actorKind:      r.actorKind,
		floorDepth:     r.floorDepth,
		sessionID:      r.sessionID,
		vmGeneration:   gen,
		generation:     gen,
		archivedReplay: true,
		turn:           r.turn,
		archived:       safeText(r.archived),
		turnLabel:      r.turnLabel,
		status:         r.status,
		duration:       r.duration,
		detached:       r.detached || r.kind == "tool",
		canceled:       r.canceled,
		filter:         redact,
	}

	switch {
	case r.kind == "form" && r.form != nil && r.form.card != nil:
		status := r.form.status.Peek()
		if status == "" {
			status = "readonly"
		}
		summary := r.form.summary.Peek()
		if summary == "" {
			summary = "归档历史表单（只读，不可再提交）。"
		}
		cp.form = newReadOnlyFormState(r.form.requestID, r.form.card.Clone(), status, safeText(summary), redact)
		cp.text = cp.form.safe(cp.form.card.AccessibleText())

	case r.kind == "subagent_task":
		cp.kind = "subagent_task"
		cp.eventID = r.eventID
		cp.archived = "readonly"
		if cp.status == "" || cp.status == "running" || cp.status == "queued" {
			cp.status = "canceled"
		}

	case r.kind == "approval_history" || (r.kind == "note" && r.caption == "授权"):
		cp.kind = "approval_history"
		cp.caption = "历史审批"
		if strings.TrimSpace(cp.text) == "" {
			cp.text = "历史宿主审批记录（只读，不可重新审批）"
		}

	case r.kind == "markdown":
		mdText := r.text
		if r.live != nil {
			if cur := r.live.Peek(); cur != "" {
				mdText = cur
			}
		}
		mdText = safeText(mdText)
		cp.text = mdText
		cp.live = ui.NewSignal(mdText)
		cp.done = ui.NewSignal(true)
		if len(r.cards) > 0 {
			cp.cards = make(map[int]*cardView, len(r.cards))
			for slot, cv := range r.cards {
				if cloned := cv.cloneSnapshot(gen); cloned != nil {
					cp.cards[slot] = cloned
				}
			}
		}

	case r.card != nil:
		cp.card = r.card.cloneSnapshot(gen)
	}
	return cp
}

func captureArchivedReplayRows(p *sheet) {
	if p == nil {
		return
	}
	snapshotSubagentsForArchive(p)
	raw := p.rows.Peek()
	prevGen := 1
	if p.generation != nil {
		prevGen = max(1, p.generation.Peek())
	}
	var filtered []*row
	for _, r := range raw {
		if r == nil || r.kind == "prompt" || r.kind == "busy" {
			continue
		}
		if r.card != nil && r.card.snapshotGen == 0 {
			r.card.snapshotGen = prevGen
		}
		filtered = append(filtered, r)
	}
	if len(filtered) == 0 {
		return
	}
	total := len(filtered)
	start := 0
	if len(filtered) > maxArchivedReplayRows {
		start = len(filtered) - maxArchivedReplayRows
	}
	cloned := make([]*row, 0, len(filtered)-start)
	for _, r := range filtered[start:] {
		if c := cloneRowReadOnlyForArchive(r, prevGen, p.redact); c != nil {
			cloned = append(cloned, c)
		}
	}
	archivedReplayMu.Lock()
	archivedReplayStore[p.id] = &archivedReplaySnapshot{
		totalRows: total,
		vmGen:     prevGen,
		rows:      cloned,
	}
	archivedReplayMu.Unlock()
}

func peekArchivedReplayRows(windowID string) *archivedReplaySnapshot {
	archivedReplayMu.Lock()
	defer archivedReplayMu.Unlock()
	return archivedReplayStore[windowID]
}

func takeArchivedReplayRows(windowID string) *archivedReplaySnapshot {
	archivedReplayMu.Lock()
	defer archivedReplayMu.Unlock()
	snap := archivedReplayStore[windowID]
	delete(archivedReplayStore, windowID)
	return snap
}

func clearArchivedReplayRows(windowID string) {
	archivedReplayMu.Lock()
	delete(archivedReplayStore, windowID)
	archivedReplayMu.Unlock()
}

func buildReadOnlyRowsFromHistory(history []host.TurnRecord, redact func(string) string) ([]*row, int) {
	if len(history) == 0 {
		return nil, 0
	}
	safeText := func(txt string) string {
		if redact != nil {
			return redact(txt)
		}
		return txt
	}
	var out []*row
	for _, h := range history {
		gen := max(1, h.VMGeneration)
		actor := strings.TrimSpace(h.Participant)
		if actor == "" {
			actor = "user"
		}
		actorKind := console.ActorHuman
		rowKind := "input"
		if actor != "user" {
			actorKind = console.ActorAgent
			rowKind = "tool"
		}
		code := strings.TrimSpace(h.Code)
		if code != "" {
			out = append(out, &row{
				kind:           rowKind,
				caption:        actor,
				text:           safeText(code),
				actor:          actor,
				actorKind:      actorKind,
				vmGeneration:   gen,
				generation:     gen,
				archivedReplay: true,
				detached:       rowKind == "tool",
				filter:         redact,
			})
		}

		// Reconstruct read-only Deep View form record without re-executing or allowing re-submission.
		resSummaryTrim := strings.TrimSpace(h.ResultSummary)
		isFormTurn := strings.Contains(code, "ask_view(") ||
			(strings.Contains(resSummaryTrim, "action:") &&
				strings.Contains(resSummaryTrim, "values:") &&
				(strings.Contains(resSummaryTrim, "id: 'ask-") || strings.Contains(resSummaryTrim, `id: "ask-`)))
		if isFormTurn {
			status := "readonly"
			summary := "历史交互表单（归档只读，不可再提交）。"
			switch h.Status {
			case mode.StatusCompleted:
				status = "submitted"
				if resSummaryTrim != "" {
					summary = "历史已提交：" + safeText(resSummaryTrim)
				}
			case mode.StatusCanceled, mode.StatusInterrupted:
				status = "cancelled"
				summary = "历史已取消（归档只读）。"
			case mode.StatusTimeout:
				status = "timed_out"
				summary = "历史已超时（归档只读）。"
			}
			roCard, err := deepview.ParseValue(fmt.Sprintf("历史表单 #%d", h.Turn), map[string]any{
				"type": "text",
				"text": summary,
			})
			if err == nil {
				roState := newReadOnlyFormState(fmt.Sprintf("archive-turn-%d", h.Turn), roCard, status, summary, redact)
				out = append(out, &row{
					kind:           "form",
					caption:        "表单",
					text:           roState.safe(roCard.AccessibleText()),
					form:           roState,
					vmGeneration:   gen,
					generation:     gen,
					archivedReplay: true,
					detached:       true,
					filter:         redact,
				})
			}
		}

		if h.HasResult && resSummaryTrim != "" && !isFormTurn {
			resSummary := resSummaryTrim
			var card *cardView
			// Strictly static JSON decode only (never executes JS or accesses live VM).
			if strings.HasPrefix(resSummary, "{") {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(resSummary), &parsed); err == nil {
					if dvCard, err := deepview.FromResult(parsed); err == nil && !dvCard.Interactive && len(dvCard.InputNodes()) == 0 && dvCard.Visible(redact) {
						card = newCard(dvCard, "")
						card.redact = redact
						card.snapshotGen = gen
						card.snapshotOnly = true
					}
				}
			}
			out = append(out, &row{
				kind:           "result",
				caption:        fmt.Sprintf("历史 #%d", h.Turn),
				text:           safeText(resSummary),
				card:           card,
				vmGeneration:   gen,
				generation:     gen,
				archivedReplay: true,
				detached:       true,
				filter:         redact,
			})
		}
		if strings.TrimSpace(h.ErrorMessage) != "" {
			out = append(out, &row{
				kind:           "error",
				caption:        "错误",
				text:           safeText(h.ErrorMessage),
				vmGeneration:   gen,
				generation:     gen,
				archivedReplay: true,
				detached:       true,
				canceled:       h.Status == mode.StatusCanceled || h.Status == mode.StatusInterrupted,
				filter:         redact,
			})
		}
	}
	omitted := 0
	if len(out) > maxArchivedReplayRows {
		omitted = len(out) - maxArchivedReplayRows
		out = out[omitted:]
	}
	return out, omitted
}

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

type archiveLoadStatus int

const (
	archiveStatusAvailable archiveLoadStatus = iota
	archiveStatusMissing
	archiveStatusLoadError
	archiveStatusBoundaryChanged
)

type archiveRecoveryState struct {
	status            archiveLoadStatus
	loadError         string
	saveFailed        bool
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
	reconcile         *host.ReconcileReport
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
	newKey := host.SessionKey{Namespace: curBoundary.namespace(), Name: p.id}
	identityMismatch := !p.matchesExpectedIdentity(curBoundary)
	boundaryChanged := p.boundaryChanged.Peek() || prevBoundary.fingerprint() != curBoundary.fingerprint() || identityMismatch
	var diff []string
	if boundaryChanged {
		diff = describeBoundaryDiff(prevBoundary, curBoundary)
		if identityMismatch {
			diff = append(diff, "归档会话键与窗口身份不一致，已隔离")
		}
	}

	var bindings []host.BindingSummary
	var filteredEnv []string
	var history []host.TurnRecord
	archivedAt := p.archivedAt
	reason := p.archiveReason
	vmGen := p.generation.Peek()
	status := archiveStatusAvailable
	loadErrText := ""

	// Treat FileArchiveStore.Load as the authoritative source for restorable
	// bindings. Never load archives when boundary or identity mismatches.
	if boundaryChanged {
		status = archiveStatusBoundaryChanged
		bindings = sanitizeBindingSummaries(p.archivedBindings, p.redact)
	} else if a.archiveStore != nil {
		persisted, migratedOnDisk, err := a.loadCompatibleArchive(newKey, p.legacyArchiveKey)
		if err != nil {
			status = archiveStatusLoadError
			loadErrText = "读取归档失败，请稍后重试"
		} else if persisted == nil {
			status = archiveStatusMissing
			p.archivedBindings = nil
			p.archivedHistory = nil
			p.filteredEnvKeys = nil
		} else {
			status = archiveStatusAvailable
			if migratedOnDisk {
				p.legacyArchiveKey = host.SessionKey{}
				p.legacyPresets = nil
				p.sessionKey = newKey
				a.ownedWindows[p.id] = true
				a.persistState()
			}
			bindings = sanitizeBindingSummaries(persisted.Archive.Bindings, p.redact)
			filteredEnv = slices.Clone(persisted.Archive.FilteredEnvKeys)
			history = slices.Clone(persisted.History)
			p.archivedBindings = bindings
			p.archivedHistory = history
			p.filteredEnvKeys = filteredEnv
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
	} else {
		bindings = sanitizeBindingSummaries(p.archivedBindings, p.redact)
		filteredEnv = slices.Clone(p.filteredEnvKeys)
		history = slices.Clone(p.archivedHistory)
	}

	rec := &archiveRecoveryState{
		status:          status,
		loadError:       loadErrText,
		saveFailed:      p.archiveSaveFailed,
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
	if status == archiveStatusAvailable {
		for _, b := range bindings {
			if b.Restorable {
				rec.restorable = append(rec.restorable, b)
				rec.selected[b.Name] = ui.NewSignal(false)
			} else {
				rec.skipped = append(rec.skipped, b)
			}
		}
	} else if status == archiveStatusBoundaryChanged {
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

// buildLiveWakeRecoveryState builds the inline recovery banner directly from
// the ArchiveRecord and History captured during host.Manager.Acquire so the
// checkboxes always match the exact snapshot held by the live SessionControl.
func (a *workspace) buildLiveWakeRecoveryState(p *sheet, cwdNotice string) *archiveRecoveryState {
	bindings := sanitizeBindingSummaries(p.archivedBindings, p.redact)
	filteredEnv := slices.Clone(p.filteredEnvKeys)
	history := slices.Clone(p.wokeHistory)
	archivedAt := p.archivedAt
	reason := p.archiveReason
	if p.wokeArchive != nil {
		bindings = sanitizeBindingSummaries(p.wokeArchive.Bindings, p.redact)
		filteredEnv = slices.Clone(p.wokeArchive.FilteredEnvKeys)
		if !p.wokeArchive.ArchivedAt.IsZero() {
			archivedAt = p.wokeArchive.ArchivedAt
		}
		if p.wokeArchive.Reason != "" {
			reason = p.wokeArchive.Reason
		}
	}
	rec := &archiveRecoveryState{
		status:            archiveStatusAvailable,
		vmGeneration:      p.generation.Peek(),
		archivedAt:        archivedAt,
		reason:            reason,
		filteredEnv:       filteredEnv,
		history:           history,
		selected:          make(map[string]*ui.Signal[bool]),
		restored:          make(map[string]bool),
		cwdFallbackNotice: cwdNotice,
		reconcile:         p.wokeReconcile.Clone(),
		dismissed:         ui.NewSignal(false),
		statusMessage:     ui.NewSignal(""),
		revision:          ui.NewSignal(0),
	}
	for _, b := range bindings {
		if b.Restorable {
			rec.restorable = append(rec.restorable, b)
			rec.selected[b.Name] = ui.NewSignal(false)
		} else {
			rec.skipped = append(rec.skipped, b)
		}
	}
	return rec
}

// archiveSheet manually archives an idle HOT window via host.Manager so its
// serializable bindings and public history are persisted to FileArchiveStore
// and its physical VM is released. Never cancels an active run, and never
// leaves a window HOT with a nil/detached backend if persistence fails.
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
	p.clearDraftCitations()
	archived, err := p.archiveAndDetach(host.ArchiveReasonManual)
	if !archived {
		return err
	}
	snapshotSubagentsForArchive(p)
	captureArchivedReplayRows(p)
	a.picker.Set(false)
	p.archiveSaveFailed = err != nil
	p.state.Set(stateArchived)
	p.live.Set(false)
	p.snapshot.Set(nil)
	p.clearAllInteractions()
	p.unread.Set(0)
	a.ownedWindows[p.id] = true
	if proj := a.projectByID(p.projectID); proj != nil {
		a.refreshArchiveBoundary(p, proj.Boundary)
	} else {
		p.recovery.Set(a.buildArchiveRecoveryState(p))
	}
	a.searchRev.Update(func(n int) int { return n + 1 })
	a.persistState()
	if err != nil {
		return fmt.Errorf("归档持久化失败（VM 已释放）：%w", err)
	}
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
	a.picker.Set(false)
	var closeErr error
	if st == stateHot {
		// Invalidate p.run BEFORE canceling so any late queued worker callbacks
		// cannot mutate rows or re-mark unread after close starts.
		e := p.run.Peek()
		p.run.Set(nil)
		p.clearAllInteractions()
		p.endStream()
		p.state.Set(stateClosed)
		if e != nil {
			// Escalate any run already in stopping/waiting state so closeSheet
			// can never hang waiting for cooperative release (#464).
			select {
			case e.escalate <- struct{}{}:
			default:
			}
			e.cancel()
			<-e.done
		}
		closeErr = p.closeAndPurge()
	} else if st == stateArchived {
		proj := a.projectByID(p.projectID)
		curBoundary := p.boundary.normalize()
		if proj != nil {
			curBoundary = proj.Boundary.normalize()
		}
		expectedKey := host.SessionKey{Namespace: curBoundary.namespace(), Name: p.id}
		archiveKey := p.expectedArchiveKey()
		compatible := p.matchesExpectedIdentity(curBoundary) && !p.boundaryChanged.Peek() &&
			p.boundary.normalize().fingerprint() == curBoundary.fingerprint()
		if a.archiveStore != nil && compatible {
			lease, err := tryAcquireSessionLease(archiveStoreDir(a.path), expectedKey)
			if err != nil {
				return err
			}
			defer lease.Release()
			var legacyLease *sessionLease
			if archiveKey != expectedKey {
				legacyLease, err = tryAcquireSessionLease(archiveStoreDir(a.path), archiveKey)
				if err != nil {
					return err
				}
				defer legacyLease.Release()
			}
			newErr := a.archiveStore.Delete(context.Background(), expectedKey)
			var legacyErr error
			if archiveKey != expectedKey {
				legacyErr = a.archiveStore.Delete(context.Background(), archiveKey)
				if newErr == nil && legacyErr == nil {
					p.legacyArchiveKey = host.SessionKey{}
					p.legacyPresets = nil
				}
			}
			if delErr := errors.Join(newErr, legacyErr); delErr != nil {
				return fmt.Errorf("删除归档文件失败：%w", delErr)
			}
		} else {
			p.legacyArchiveKey = host.SessionKey{}
			p.legacyPresets = nil
		}
	}
	p.state.Set(stateClosed)
	p.ended.Set(true)
	p.live.Set(false)
	p.snapshot.Set(nil)
	p.clearAllInteractions()
	p.unread.Set(0)
	p.archivedBindings = nil
	p.archivedHistory = nil
	p.filteredEnvKeys = nil
	p.archiveSaveFailed = false
	p.recovery.Set(nil)
	clearArchivedReplayRows(p.id)
	cleanupSubagentsOnClose(p.id)
	p.releaseDraftCitations()
	a.ownedWindows[p.id] = true
	a.persistState()
	return closeErr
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
	expectedKey := host.SessionKey{Namespace: curBoundary.namespace(), Name: p.id}
	archiveKey := p.expectedArchiveKey()
	if p.identityCorrupt || p.boundary.normalize().fingerprint() != curBoundary.fingerprint() || p.boundaryChanged.Peek() ||
		(p.sessionKey.Name != "" && p.sessionKey.Normalize() != archiveKey && p.sessionKey.Normalize() != expectedKey) {
		a.refreshArchiveBoundary(p, curBoundary)
		return errBoundaryMismatch
	}

	lease, err := tryAcquireSessionLease(archiveStoreDir(a.path), expectedKey)
	if err != nil {
		return err
	}
	var legacyLease *sessionLease
	if archiveKey != expectedKey {
		legacyLease, err = tryAcquireSessionLease(archiveStoreDir(a.path), archiveKey)
		if err != nil {
			lease.Release()
			return err
		}
	}

	prevProject := p.project
	prevBoundary := p.boundary
	prevKey := p.sessionKey

	p.project = proj.Dir
	p.boundary = curBoundary
	p.sessionKey = expectedKey
	p.reopenCWDNotice = ""
	p.reopening = true
	openErr := a.open(a, p)
	p.reopening = false
	if openErr != nil {
		lease.Release()
		legacyLease.Release()
		p.project = prevProject
		p.boundary = prevBoundary
		p.sessionKey = prevKey
		if latest := a.projectByID(p.projectID); latest != nil {
			a.refreshArchiveBoundary(p, latest.Boundary)
			a.bumpSearchRevIfActive()
		}
		return openErr
	}
	p.sessionLease = lease
	p.legacySessionLease = legacyLease

	cwdNotice := p.reopenCWDNotice
	p.commitFullMutation(nil)
	a.bumpSearchRevIfActive()
	p.number = 0
	p.ended.Set(false)
	p.clearAllInteractions()
	p.clearFileDiffs()
	clear(p.forms)
	p.pendingFollowups.Set(nil)
	p.clearDraftCitations()
	p.stream = nil
	p.streamUnread = false
	p.historical.Set(nil)
	p.archiveSaveFailed = false
	if dir := p.win.WorkDir(); dir != "" {
		p.cwd.Set(dir)
	} else {
		p.cwd.Set(proj.Dir)
	}
	p.win.Renderer().LockColorOff()
	p.setRedact(p.win.DisplayRedactor())
	if id, ok := p.win.LiveVM(); ok {
		p.generation.Set(id.Generation)
		p.live.Set(true)
	}
	if p.ai.Peek() {
		p.alternate.SetLanguage(editorLanguageJS())
	} else {
		p.draft.SetLanguage(editorLanguageJS())
	}

	var rec *archiveRecoveryState
	if p.wokeFromArchive {
		rec = a.buildLiveWakeRecoveryState(p, cwdNotice)
		for _, name := range selectedBindings {
			if sig := rec.selected[name]; sig != nil {
				sig.Set(true)
			}
		}
		p.append("note", "恢复", fmt.Sprintf("已从归档重新打开 · 新 VM（代次 %d），历史代码未重放。", p.generation.Peek()))
		if cwdNotice != "" {
			p.append("note", "目录", cwdNotice)
		}
		if p.wokeReconcile != nil && p.wokeReconcile.Notice() != "" {
			p.append("note", "对账", p.wokeReconcile.Notice())
		}
		// Hydrate bounded read-only historical replay records strictly without
		// executing JS, making network requests, or re-submitting forms/approvals.
		if snap := takeArchivedReplayRows(p.id); snap != nil && len(snap.rows) > 0 {
			if snap.totalRows > len(snap.rows) {
				p.append("note", "历史", fmt.Sprintf("已按上限展示最近 %d 条历史记录（共 %d 条，全部只读、不执行代码/网络请求，表单与审批不可再提交）。", len(snap.rows), snap.totalRows))
			} else {
				p.append("note", "历史", fmt.Sprintf("已载入 %d 条只读历史快照（VM 代次 %d，独立于当前活 VM，表单与审批不可再提交）。", len(snap.rows), snap.vmGen))
			}
			for _, hr := range snap.rows {
				p.number++
				hr.id = p.number
				p.rows.Set(append(slices.Clone(p.rows.Peek()), hr))
			}
			a.bumpSearchRevIfActive()
		} else if len(rec.history) > 0 {
			histRows, omitted := buildReadOnlyRowsFromHistory(rec.history, p.redact)
			if omitted > 0 {
				p.append("note", "历史", fmt.Sprintf("已按上限展示最近 %d 条历史记录（省略更早 %d 条；全部只读，不执行代码或网络请求，可通过 session.history() 查看）。", len(histRows), omitted))
			} else {
				p.append("note", "历史", fmt.Sprintf("已保留 %d 条只读历史记录（可通过 session.history() 查看，不会自动执行）。", len(histRows)))
			}
			for _, hr := range histRows {
				p.number++
				hr.id = p.number
				p.rows.Set(append(slices.Clone(p.rows.Peek()), hr))
			}
			a.bumpSearchRevIfActive()
		}
	} else {
		clearArchivedReplayRows(p.id)
		p.append("note", "新建", fmt.Sprintf("原磁盘归档已过期或不存在，已创建全新空白会话（VM 代次 %d）。", p.generation.Peek()))
	}
	p.append("prompt", "", "")
	p.state.Set(stateHot)
	p.lastActiveAt = time.Now()
	p.recovery.Set(rec)
	a.ownedWindows[p.id] = true

	if p.wokeFromArchive && len(selectedBindings) > 0 {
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
	oldRows := p.rows.Peek()
	p.number++
	note := &row{id: p.number, kind: "note", caption: caption, text: text}
	if len(oldRows) > 0 && oldRows[len(oldRows)-1] != nil && oldRows[len(oldRows)-1].kind == "prompt" {
		tail := oldRows[len(oldRows)-1]
		next := append(oldRows, tail)
		next[len(next)-2] = note
		p.commitTailMutation(oldRows, next, len(next)-2)
	} else {
		next := append(oldRows, note)
		p.commitTailMutation(oldRows, next, len(oldRows))
	}
	if p.ws != nil {
		p.ws.bumpSearchRevIfActive()
	}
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
						ui.Text("原边界："+rec.prevBoundary.summary()).Style(s.Font(mono), s.FontSize(12), muted)
						ui.Text("现边界："+rec.curBoundary.summary()).Style(s.Font(mono), s.FontSize(12), muted)
						for _, d := range rec.boundaryDiff {
							ui.Text("• "+d).Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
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

				if rec.status == archiveStatusLoadError {
					ui.Column().Style(s.Padding(14), s.Gap(8), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
						ui.Text("归档读取失败").Style(s.FontWeight(s.Semibold), s.TextColor(s.Palette.Danger))
						ui.Text(rec.loadError).Style(muted, s.FontSize(13))
						ui.Show(func() bool { return rec.statusMessage.Get() != "" }, func() {
							ui.Text(rec.statusMessage).Style(s.TextColor(s.Palette.Danger), s.FontSize(13))
						})
						ui.Row().Style(s.Gap(10), s.Padding(4, 0, 0, 0)).Children(func() {
							ui.PrimaryButton("重试加载归档").OnClick(func() {
								p.recovery.Set(a.buildArchiveRecoveryState(p))
								a.searchRev.Update(func(n int) int { return n + 1 })
							})
							ui.Button("永久关闭窗口").OnClick(func() {
								if err := a.closeSheet(p.id); err != nil {
									rec.statusMessage.Set(err.Error())
								}
							})
						})
					})
					return
				}

				if rec.status == archiveStatusMissing {
					ui.Column().Style(s.Padding(14), s.Gap(8), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
						ui.Text("归档快照已过期或不存在").Style(s.FontWeight(s.Semibold))
						ui.Text("该窗口的磁盘归档已过期、被清理或未能持久化保存，无可恢复变量。重新打开将在同一项目中创建全新空白会话（新 VM）。").Style(muted, s.FontSize(13))
						ui.Show(func() bool { return rec.statusMessage.Get() != "" }, func() {
							ui.Text(rec.statusMessage).Style(s.TextColor(s.Palette.Danger), s.FontSize(13))
						})
						ui.Row().Style(s.Gap(10), s.Padding(4, 0, 0, 0)).Children(func() {
							ui.PrimaryButton("打开空白会话（新 VM）").OnClick(func() {
								if err := a.reopenArchivedSheet(p.id, nil); err != nil {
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
					return
				}

				if rec.saveFailed {
					ui.Text("提示：上次退出或归档时持久化写入未成功，下方展示最后一次成功保存的归档信息。").Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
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
						ui.Text(fmt.Sprintf("历史记录摘要（共 %d 条，只读，不重放；重新打开后展示有界只读记录，表单与审批保持只读）", len(rec.history))).Style(s.FontWeight(s.Semibold))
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
				if snap := peekArchivedReplayRows(p.id); snap != nil && len(snap.rows) > 0 {
					var formCount, approvalCount, cardCount int
					for _, hr := range snap.rows {
						if hr.kind == "form" {
							formCount++
						}
						if hr.kind == "approval_history" {
							approvalCount++
						}
						if hr.card != nil {
							cardCount++
						}
					}
					if formCount > 0 || approvalCount > 0 || cardCount > 0 {
						ui.Column().Style(s.Padding(12, 14), s.Gap(4), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
							ui.Text(fmt.Sprintf("归档只读快照包含：%d 个数据视图 · %d 个只读表单 · %d 条只读历史审批", cardCount, formCount, approvalCount)).Style(s.FontSize(12), s.FontWeight(s.Semibold))
							ui.Text("重新打开时仅以静态快照呈现在正文中，不会执行 JS、发起网络请求、重新提交表单或重新触发审批。").Style(muted, s.FontSize(12))
						})
					}
				}

				if archTasks := peekArchivedSubagentTasks(p.id); len(archTasks) > 0 {
					ui.Column().Style(s.Padding(12, 14), s.Gap(4), s.Background(side), s.Radius(8), s.Width(s.Fill)).Children(func() {
						ui.Text(fmt.Sprintf("历史子任务（%d · 只读归档，不自动重派）", len(archTasks))).Style(s.FontSize(12), s.FontWeight(s.Semibold))
						for _, at := range archTasks {
							ui.Text(fmt.Sprintf("• %s [%s] %s", at.Snapshot.ID, at.Snapshot.Status, at.Snapshot.Title)).Style(muted, s.Font(mono), s.FontSize(12))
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
					if rec.reconcile != nil && !rec.reconcile.IsEmpty() {
						rr := rec.reconcile
						ui.Column().Style(s.Width(s.Fill), s.Padding(8, 10), s.Radius(6), s.Background(surface), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Gap(4)).Children(func() {
							ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
								glyph := "check-circle-2"
								tint := s.Palette.Success
								title := "磁盘对账完成"
								if rr.HasIssues() {
									glyph = "alert-triangle"
									tint = s.Palette.Warning
									title = "磁盘与会话状态对账提示"
								}
								ui.Icon(icon.Must(glyph)).Style(s.Width(14), s.Height(14), s.TextColor(tint))
								ui.Text(title).Style(s.FontWeight(s.Semibold), s.FontSize(12), s.TextColor(tint))
							})
							if len(rr.ExternallyModified) > 0 {
								ui.Text("归档后被外部修改："+strings.Join(rr.ExternallyModified, ", ")).Style(s.Font(mono), s.FontSize(11), s.TextColor(s.Palette.Warning))
							}
							if len(rr.Missing) > 0 {
								ui.Text("归档后磁盘缺失："+strings.Join(rr.Missing, ", ")).Style(s.Font(mono), s.FontSize(11), s.TextColor(s.Palette.Warning))
							}
							if len(rr.OutOfBounds) > 0 {
								ui.Text("跳过越界/符号链接路径："+strings.Join(rr.OutOfBounds, ", ")).Style(s.Font(mono), s.FontSize(11), s.TextColor(s.Palette.Danger))
							}
							if rr.StoppedBGProcs > 0 {
								ui.Text(fmt.Sprintf("归档时已终止 %d 个后台进程，唤醒后不会自动重启。", rr.StoppedBGProcs)).Style(s.FontSize(11), muted)
							}
							if rr.HadUnknownReceipts {
								ui.Text("上次会话结束前存在未知结果的宿主写操作，请在继续修改前核对当前磁盘状态。").Style(s.FontSize(11), s.TextColor(s.Palette.Danger))
							}
							if len(rr.Unchanged) > 0 && !rr.HasIssues() {
								ui.Text(fmt.Sprintf("已核对 %d 个历史变更文件，磁盘内容与归档时一致。", len(rr.Unchanged))).Style(s.FontSize(11), muted)
							}
							ui.Text("唤醒仅创建新 VM，绝不会自动重放历史写入或命令。").Style(s.FontSize(11), muted)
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

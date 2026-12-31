package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	ccagent "github.com/ELY-Open-Source/CrychicUI/agent"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/syntax"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
)

const (
	traceStatusRunning  = "running"
	traceStatusDone     = "done"
	traceStatusFailed   = "failed"
	traceStatusCanceled = "canceled"

	// Shared display-budget thresholds for folding Agent execution traces (#451).
	// Single short Agent steps stay inline; contiguous multi-step Agent runs
	// (>= traceGroupMinSteps) or single Agent steps exceeding the code/output
	// line budgets collapse to a lightweight trace summary.
	traceGroupMinSteps           = console.DefaultAgentTraceStepThreshold
	traceSingleStepCodeFoldLines = console.DefaultAgentSingleStepCodeFoldLines
	traceSingleStepOutFoldLines  = console.DefaultAgentSingleStepOutputFoldLines

	traceLogPreviewLines = 250
	traceLogPreviewBytes = 16 << 10
	traceLogHardMaxLines = 1000
	traceLogHardMaxBytes = 64 << 10
)

type docItemKind uint8

const (
	docItemRow docItemKind = iota
	docItemTraceSummary
	docItemTraceStep
)

type receiptCounts struct {
	edits           int
	cmds            int
	denied          int
	hasUnknownWrite bool
}

func summarizeReceiptTurn(sum *receipts.TurnSummary) receiptCounts {
	se := console.SummarizeReceipts(sum)
	return receiptCounts{
		edits:           se.Edits,
		cmds:            se.Commands,
		denied:          se.Denied,
		hasUnknownWrite: se.HasUnknownWrite,
	}
}

func (c receiptCounts) add(other receiptCounts) receiptCounts {
	return receiptCounts{
		edits:           c.edits + other.edits,
		cmds:            c.cmds + other.cmds,
		denied:          c.denied + other.denied,
		hasUnknownWrite: c.hasUnknownWrite || other.hasUnknownWrite,
	}
}

func (c receiptCounts) empty() bool {
	return c.edits == 0 && c.cmds == 0 && c.denied == 0 && !c.hasUnknownWrite
}

func (a *workspace) renderReceiptBadges(p *sheet, c receiptCounts) {
	if c.empty() {
		return
	}
	ui.Row().Unselectable().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
		var parts []string
		if c.edits > 0 {
			parts = append(parts, fmt.Sprintf("%d 修改", c.edits))
		}
		if c.cmds > 0 {
			parts = append(parts, fmt.Sprintf("%d 命令", c.cmds))
		}
		if len(parts) > 0 {
			label := strings.Join(parts, " · ")
			if c.edits > 0 {
				ui.ButtonBase().KeepFocus().Label("查看变更 "+label).Tooltip("打开本次变更与撤销面板").OnClick(func() {
					a.openDiffPanel(p, "")
				}).Style(s.Padding(2, 6), s.Radius(999), s.Background(ink.Alpha(0.12)), s.Hover(s.Background(ink.Alpha(0.20)))).Children(func() {
					ui.Text(label).Style(s.FontSize(11), s.FontWeight(s.Semibold), s.TextColor(ink), s.NoWrap(true))
				})
			} else {
				kit.Chip(label, ink)
			}
		}
		if c.denied > 0 {
			kit.Chip(fmt.Sprintf("%d 拒绝", c.denied), s.Palette.Warning)
		}
		if c.hasUnknownWrite {
			kit.Chip("含未知写入", s.Palette.Danger)
		}
	})
}

type traceStep struct {
	eventID       string
	callID        string
	actor         string
	code          string
	status        string
	duration      time.Duration
	turnLabel     string
	showIndex     int64
	startRow      *row
	outcomes      []*row
	lastResultRow *row
	hasError      bool
	hasCard       bool
	receiptCounts receiptCounts
	fileDiffs     []filediff.FileDiff
	mutatedFiles  []string
	deletedFiles  int
}

type traceGroup struct {
	groupID         string
	steps           []*traceStep
	stepByID        map[string]*traceStep
	stepOrder       map[string]int
	failedIndices   []int
	canceledIndices []int
	totalDuration   time.Duration
	resultLabels    []string
	executors       string
	status          string
	defaultOpen     bool
	receiptCounts   receiptCounts
	fileDiffs       []filediff.FileDiff
	mutatedFiles    []string
	deletedCount    int
}

func (g *traceGroup) editedFileCount() int {
	n := len(g.mutatedFiles)
	if len(g.fileDiffs) > n {
		n = len(g.fileDiffs)
	}
	if g.receiptCounts.edits > n {
		n = g.receiptCounts.edits
	}
	return n
}

func (g *traceGroup) firstDiffPath() string {
	if len(g.fileDiffs) > 0 {
		return g.fileDiffs[0].Path
	}
	if len(g.mutatedFiles) > 0 {
		return g.mutatedFiles[0]
	}
	return ""
}

func (g *traceGroup) fileChangeSummaryLabel() string {
	edits := g.editedFileCount()
	if edits == 0 && g.deletedCount == 0 {
		return ""
	}
	if g.deletedCount > 0 && edits <= g.deletedCount {
		return fmt.Sprintf("删除了 %d 个文件", g.deletedCount)
	}
	if g.deletedCount > 0 {
		return fmt.Sprintf("变更了 %d 个文件（含 %d 删除）", edits, g.deletedCount)
	}
	return fmt.Sprintf("修改了 %d 个文件", edits)
}

type docItem struct {
	key     string
	kind    docItemKind
	raw     *row
	groupID string
	eventID string
}

func (s *traceStep) failed() bool {
	return s.status == traceStatusFailed || (s.hasError && s.status != traceStatusCanceled)
}

func (s *traceStep) ccState() ccagent.StepState {
	switch {
	case s.failed():
		return ccagent.StepFailed
	case s.status == traceStatusRunning:
		return ccagent.StepRunning
	case s.status == traceStatusCanceled:
		return ccagent.StepPending
	default:
		return ccagent.StepDone
	}
}

func (g *traceGroup) isOpen(expanded map[string]bool) bool {
	if expanded != nil {
		if v, ok := expanded[g.groupID]; ok {
			return v
		}
	}
	return g.defaultOpen
}

func (st *traceStep) isOpen(expanded map[string]bool) bool {
	if expanded != nil {
		if v, ok := expanded[st.eventID]; ok {
			return v
		}
	}
	// Once a trace group is expanded, show each step's details by default so
	// interactive results, logs, and errors are immediately readable (each step
	// remains individually collapsible via click or keyboard).
	return true
}

func rowEventID(r *row) string {
	if r == nil {
		return ""
	}
	if r.eventID != "" {
		return r.eventID
	}
	if r.callID != "" {
		return "call:" + r.callID
	}
	return fmt.Sprintf("exec:%d", r.id)
}

func isAgentExecStartRow(r *row) bool {
	return r != nil && r.kind == "tool" && !r.detached && !r.late
}

func sameTraceRunContext(first, cur *row) bool {
	if first == nil || cur == nil {
		return false
	}
	if stepActorForRow(first) != stepActorForRow(cur) {
		return false
	}
	if first.sessionID != cur.sessionID {
		return false
	}
	if first.vmGeneration != cur.vmGeneration {
		return false
	}
	if first.floorDepth != cur.floorDepth {
		return false
	}
	return true
}

func stepActorForRow(r *row) string {
	if r == nil {
		return ""
	}
	if r.caption != "" {
		return r.caption
	}
	if r.kind == "tool" {
		return "doro"
	}
	return "user"
}

func isExecOutcomeKind(r *row) bool {
	if r == nil || r.detached || r.late {
		return false
	}
	switch r.kind {
	case "log":
		return r.caption != "后台"
	case "result", "error":
		return true
	case "reply":
		return r.caption == "user"
	case "note":
		// Approval notes ("授权") are intentionally excluded so trace groups
		// never merge across or hide approval/authorization events (#451).
		switch r.caption {
		case "追问", "提示", "重试", "停止":
			return true
		}
	}
	return false
}

func outcomeBelongsToStep(r *row, sameRunByEvent map[string]*traceStep, sameRunByCall map[string]*traceStep) *traceStep {
	if r == nil || !isExecOutcomeKind(r) {
		return nil
	}
	// Strict causality: prefer exact parentEventID, then CallID. Never attach
	// unattributed outcomes (such as turn-level errors or detached nested turns)
	// to an unrelated preceding step.
	if r.parentEventID != "" {
		return sameRunByEvent[r.parentEventID]
	}
	if r.callID != "" {
		return sameRunByCall[r.callID]
	}
	return nil
}

func buildStepFromStart(r *row) *traceStep {
	actor := r.caption
	if actor == "" {
		if r.kind == "tool" {
			actor = "doro"
		} else {
			actor = "user"
		}
	}
	status := r.status
	if status == "" {
		status = traceStatusDone
	}
	se := console.SummarizeSideEffects(r.receipts, r.fileDiffs)
	mutated := make([]string, 0, len(se.MutatedPaths)+len(se.DiffPaths))
	for _, p := range se.MutatedPaths {
		if p != "" && !slices.Contains(mutated, p) {
			mutated = append(mutated, p)
		}
	}
	for _, p := range se.DiffPaths {
		if p != "" && !slices.Contains(mutated, p) {
			mutated = append(mutated, p)
		}
	}
	deleted := 0
	deletedSeen := map[string]bool{}
	for _, d := range r.fileDiffs {
		if strings.EqualFold(strings.TrimSpace(d.ChangeType), "deleted") {
			key := d.Path
			if key == "" {
				key = d.ID
			}
			if key == "" || !deletedSeen[key] {
				if key != "" {
					deletedSeen[key] = true
				}
				deleted++
			}
		}
	}
	if r.receipts != nil {
		for _, it := range r.receipts.Items {
			if it.Kind == receipts.KindFSRemove && it.Status == receipts.StatusCompleted {
				if it.Target == "" || !deletedSeen[it.Target] {
					if it.Target != "" {
						deletedSeen[it.Target] = true
					}
					deleted++
				}
			}
		}
	}
	return &traceStep{
		eventID:       rowEventID(r),
		callID:        r.callID,
		actor:         actor,
		code:          r.text,
		status:        status,
		duration:      r.duration,
		turnLabel:     r.turnLabel,
		showIndex:     r.turn,
		startRow:      r,
		receiptCounts: summarizeReceiptTurn(r.receipts),
		fileDiffs:     slices.Clone(r.fileDiffs),
		mutatedFiles:  mutated,
		deletedFiles:  deleted,
	}
}

func attachOutcomeToStep(st *traceStep, r *row) {
	st.outcomes = append(st.outcomes, r)
	switch r.kind {
	case "result":
		st.lastResultRow = r
		if r.card != nil {
			st.hasCard = true
		}
		if strings.HasPrefix(r.caption, "_") {
			st.turnLabel = r.caption
		}
		if r.turn > 0 {
			st.showIndex = r.turn
		}
		if st.duration == 0 && r.duration > 0 {
			st.duration = r.duration
		}
	case "error":
		if r.canceled {
			st.status = traceStatusCanceled
		} else {
			st.hasError = true
			st.status = traceStatusFailed
		}
		if st.duration == 0 && r.duration > 0 {
			st.duration = r.duration
		}
	case "note":
		if r.caption == "停止" && st.status == traceStatusRunning {
			st.status = traceStatusCanceled
		}
	}
}

func finalizeTraceGroup(steps []*traceStep) *traceGroup {
	g := &traceGroup{
		groupID:   "group:" + steps[0].eventID,
		steps:     steps,
		stepByID:  make(map[string]*traceStep, len(steps)),
		stepOrder: make(map[string]int, len(steps)),
	}
	actorCounts := map[string]int{}
	var actorOrder []string
	var anyRunning, anyFailed, anyCanceled bool
	diffByKey := map[string]int{}
	for i, st := range steps {
		g.stepByID[st.eventID] = st
		g.stepOrder[st.eventID] = i + 1
		if _, seen := actorCounts[st.actor]; !seen {
			actorOrder = append(actorOrder, st.actor)
		}
		actorCounts[st.actor]++
		g.totalDuration += st.duration
		g.receiptCounts = g.receiptCounts.add(st.receiptCounts)
		g.deletedCount += st.deletedFiles
		for _, p := range st.mutatedFiles {
			if p != "" && !slices.Contains(g.mutatedFiles, p) {
				g.mutatedFiles = append(g.mutatedFiles, p)
			}
		}
		for _, d := range st.fileDiffs {
			k := diffStableKey(d)
			if k == "" {
				continue
			}
			if idx, ok := diffByKey[k]; ok {
				g.fileDiffs[idx] = d
			} else {
				diffByKey[k] = len(g.fileDiffs)
				g.fileDiffs = append(g.fileDiffs, d)
			}
		}
		if st.turnLabel != "" {
			g.resultLabels = append(g.resultLabels, st.turnLabel)
		}
		if st.failed() {
			anyFailed = true
			g.failedIndices = append(g.failedIndices, i)
		}
		if st.status == traceStatusRunning {
			anyRunning = true
		}
		if st.status == traceStatusCanceled {
			anyCanceled = true
			g.canceledIndices = append(g.canceledIndices, i)
		}
	}
	parts := make([]string, 0, len(actorOrder))
	for _, actor := range actorOrder {
		if actorCounts[actor] > 1 {
			parts = append(parts, fmt.Sprintf("%s ×%d", actor, actorCounts[actor]))
		} else {
			parts = append(parts, actor)
		}
	}
	g.executors = strings.Join(parts, " · ")
	switch {
	case anyRunning:
		g.status = traceStatusRunning
	case anyFailed:
		g.status = traceStatusFailed
	case anyCanceled:
		g.status = traceStatusCanceled
	default:
		g.status = traceStatusDone
	}
	// Multi-step or budget-exceeding Agent runs collapse by default to keep the
	// continuous transcript scannable (matching console.ProjectView); human JS
	// executions never enter trace groups.
	g.defaultOpen = false
	return g
}

func isTrailingIndicatorRow(r *row) bool {
	return r != nil && (r.kind == "busy" || r.kind == "prompt")
}

func sameSliceHeader(a, b []*row) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

func stepExceedsSingleStepBudget(st *traceStep) bool {
	if st == nil || st.hasCard {
		return false
	}
	codeLines := console.CountDisplayLines(st.code)
	logLines := 0
	resultLines := 0
	for _, out := range st.outcomes {
		if out == nil {
			continue
		}
		switch out.kind {
		case "log":
			logLines += console.CountDisplayLines(out.text)
		case "result":
			n := console.CountDisplayLines(out.text)
			if n > resultLines {
				resultLines = n
			}
			if isLongOrTruncatedResult(out.text) && resultLines <= traceSingleStepOutFoldLines {
				resultLines = traceSingleStepOutFoldLines + 1
			}
		}
	}
	return console.ExceedsSingleStepDisplayBudget(
		codeLines, logLines, resultLines,
		traceSingleStepCodeFoldLines,
		traceSingleStepOutFoldLines,
	)
}

func isLongOrTruncatedResult(text string) bool {
	if text == "" {
		return false
	}
	if strings.Contains(text, "…已折叠 ") || strings.Contains(text, "[truncated]") || strings.Contains(text, "[preview, truncated]") {
		return true
	}
	return console.CountDisplayLines(text) > traceSingleStepOutFoldLines
}

// projectDocumentItems derives a virtual-list-friendly view over immutable raw rows
// without mutating stored history, model context, or active drafts.
// Returned docItem values are comparable and stable across re-projections so
// ui.List never remounts unchanged rows (preserving focus, IME, and card state).
//
// Alignment with console.ProjectView (#448/#449/#451):
//   - Human JS executions (`kind == "input"`) always render as standalone
//     lightweight REPL rows and are never wrapped into execution trace cards.
//   - Single short Agent JS steps stay inline (zero card chrome).
//   - Contiguous Agent tool runs (`kind == "tool"`) sharing identical actor,
//     session, VM generation, and floor depth (without crossing Deep View rich
//     outputs, questions, approvals, or human turns) collapse into a trace
//     summary once len(steps) >= traceGroupMinSteps (2) or a single step exceeds
//     traceSingleStepCodeFoldLines (15) / traceSingleStepOutFoldLines (20).
func projectDocumentItems(rows []*row, expanded map[string]bool) ([]docItem, map[string]*traceGroup, []failureTarget) {
	items := make([]docItem, 0, len(rows))
	groups := make(map[string]*traceGroup)
	var failures []failureTarget
	items, failures, _, _, _, _ = projectDocumentItemsInto(rows, 0, expanded, items, groups, failures, nil)
	return items, groups, failures
}

func projectDocumentItemsInto(
	rows []*row,
	startRow int,
	expanded map[string]bool,
	items []docItem,
	groups map[string]*traceGroup,
	failures []failureTarget,
	tailGroupIDs []string,
) (
	outItems []docItem,
	outFailures []failureTarget,
	tailRowStart int,
	tailItemStart int,
	tailFailureStart int,
	outTailGroupIDs []string,
) {
	tailRowStart = startRow
	tailItemStart = len(items)
	tailFailureStart = len(failures)
	emitRawRow := func(r *row) {
		items = append(items, docItem{
			key:  fmt.Sprintf("row:%d", r.id),
			kind: docItemRow,
			raw:  r,
		})
		if r != nil && r.kind == "error" && !r.canceled {
			failures = append(failures, failureTarget{
				eventID: fmt.Sprintf("row:%d", r.id),
				rowID:   r.id,
			})
		}
	}
	emitStepsAsGroup := func(runSteps []*traceStep) {
		group := finalizeTraceGroup(runSteps)
		groups[group.groupID] = group
		tailGroupIDs = append(tailGroupIDs, group.groupID)
		for _, idx := range group.failedIndices {
			st := group.steps[idx]
			failures = append(failures, failureTarget{
				groupID: group.groupID,
				eventID: st.eventID,
				rowID:   st.startRow.id,
			})
		}
		items = append(items, docItem{
			key:     "trace:" + group.groupID,
			kind:    docItemTraceSummary,
			groupID: group.groupID,
		})
		if group.isOpen(expanded) {
			for _, st := range group.steps {
				items = append(items, docItem{
					key:     "step:" + st.eventID,
					kind:    docItemTraceStep,
					groupID: group.groupID,
					eventID: st.eventID,
				})
			}
		}
	}
	emitStepSegment := func(seg []*traceStep) {
		if len(seg) == 0 {
			return
		}
		if len(seg) >= traceGroupMinSteps || (len(seg) == 1 && stepExceedsSingleStepBudget(seg[0])) {
			emitStepsAsGroup(seg)
			return
		}
		for _, st := range seg {
			if st.startRow != nil {
				emitRawRow(st.startRow)
			}
			for _, out := range st.outcomes {
				emitRawRow(out)
			}
		}
	}
	i := startRow
	for i < len(rows) {
		spanStartRow := i
		spanStartItem := len(items)
		spanStartFailure := len(failures)
		if !isAgentExecStartRow(rows[i]) {
			r := rows[i]
			emitRawRow(r)
			i++
			// Keep the preceding tail span boundary intact when emitting the final
			// trailing "busy" or "prompt" indicator, because subsequent tail
			// insertions place new rows immediately before that indicator.
			if !(i == len(rows) && isTrailingIndicatorRow(r)) {
				tailRowStart = i
				tailItemStart = len(items)
				tailFailureStart = len(failures)
				tailGroupIDs = tailGroupIDs[:0]
			}
			continue
		}

		// Collect a maximal contiguous run of same-actor/session/VM/floor Agent
		// tool steps + strictly associated outcomes.
		tailGroupIDs = tailGroupIDs[:0]
		firstRow := rows[i]
		var steps []*traceStep
		var rawSpan []*row
		byEventID := map[string]*traceStep{}
		byCallID := map[string]*traceStep{}

		for i < len(rows) {
			r := rows[i]
			if isAgentExecStartRow(r) {
				if !sameTraceRunContext(firstRow, r) {
					break
				}
				st := buildStepFromStart(r)
				steps = append(steps, st)
				byEventID[st.eventID] = st
				if st.callID != "" {
					byCallID[st.callID] = st
				}
				rawSpan = append(rawSpan, r)
				i++
				continue
			}
			target := outcomeBelongsToStep(r, byEventID, byCallID)
			if target != nil {
				attachOutcomeToStep(target, r)
				rawSpan = append(rawSpan, r)
				i++
				continue
			}
			break
		}

		tailRowStart = spanStartRow
		tailItemStart = spanStartItem
		tailFailureStart = spanStartFailure

		// Single short standalone execution renders raw rows directly so single-turn UX,
		// inline Deep View cards, and existing shortcuts stay zero-overhead.
		if len(steps) < traceGroupMinSteps && (len(steps) != 1 || !stepExceedsSingleStepBudget(steps[0])) {
			for _, r := range rawSpan {
				emitRawRow(r)
			}
			continue
		}

		// Never collapse across Deep View rich outputs (matches console.ProjectView).
		hasAnyCard := false
		for _, st := range steps {
			if st.hasCard {
				hasAnyCard = true
				break
			}
		}
		if hasAnyCard {
			var pending []*traceStep
			for _, st := range steps {
				if st.hasCard {
					emitStepSegment(pending)
					pending = nil
					if st.startRow != nil {
						emitRawRow(st.startRow)
					}
					for _, out := range st.outcomes {
						emitRawRow(out)
					}
					continue
				}
				pending = append(pending, st)
			}
			emitStepSegment(pending)
			continue
		}

		emitStepsAsGroup(steps)
	}
	return items, failures, tailRowStart, tailItemStart, tailFailureStart, tailGroupIDs
}

// projectedItems returns a UI-thread-owned view of the projected document items
// backed by p.cachedItems. Incremental updates mutate p.cachedItems in place,
// so callers must consume the returned slice synchronously and never retain it
// across subsequent projectedItems() calls or row mutations.
func (p *sheet) projectedItems() []docItem {
	rows := p.rows.Get()
	rev := 0
	if p.traceRev != nil {
		rev = p.traceRev.Get()
	}
	var lastRow *row
	if len(rows) > 0 {
		lastRow = rows[len(rows)-1]
	}
	sameHeader := sameSliceHeader(rows, p.lastManagedRows)
	sameLastRow := len(rows) == 0 || lastRow == p.cachedLastRow
	if p.cachedItems != nil && p.cachedTraceRev == rev && p.cachedRowGen == p.rowGen && sameHeader && sameLastRow {
		return p.cachedItems
	}
	if p.cachedItems != nil && p.cachedTraceRev == rev && p.cachedRowGen != p.rowGen &&
		p.tailIncrementalOK && sameHeader &&
		p.tailRowStart <= len(rows) && p.tailRowStart <= p.tailDirtyFrom {
		clear(p.cachedItems[p.tailItemStart:])
		p.cachedItems = p.cachedItems[:p.tailItemStart]
		clear(p.cachedFailures[p.tailFailureStart:])
		p.cachedFailures = p.cachedFailures[:p.tailFailureStart]
		for _, gid := range p.tailGroupIDs {
			delete(p.cachedGroups, gid)
		}
		p.tailGroupIDs = p.tailGroupIDs[:0]
		p.cachedItems, p.cachedFailures, p.tailRowStart, p.tailItemStart, p.tailFailureStart, p.tailGroupIDs =
			projectDocumentItemsInto(rows, p.tailRowStart, p.traceExpanded, p.cachedItems, p.cachedGroups, p.cachedFailures, p.tailGroupIDs)
		p.cachedRowGen = p.rowGen
		p.cachedLastRow = lastRow
		p.tailDirtyFrom = len(rows)
		p.tailIncrementalOK = true
		return p.cachedItems
	}
	groups := make(map[string]*traceGroup)
	p.tailGroupIDs = p.tailGroupIDs[:0]
	p.cachedItems, p.cachedFailures, p.tailRowStart, p.tailItemStart, p.tailFailureStart, p.tailGroupIDs =
		projectDocumentItemsInto(rows, 0, p.traceExpanded, make([]docItem, 0, len(rows)), groups, nil, p.tailGroupIDs)
	p.cachedGroups = groups
	p.lastManagedRows = rows
	p.cachedRowGen = p.rowGen
	p.cachedLastRow = lastRow
	p.cachedTraceRev = rev
	p.tailDirtyFrom = len(rows)
	p.tailIncrementalOK = true
	return p.cachedItems
}

func (p *sheet) toggleTraceOpen(key string, open bool) {
	p.toggleTraceOpenKeepFocus(key, open, ui.Element{})
}

func (p *sheet) toggleTraceOpenKeepFocus(key string, open bool, focusEl ui.Element) {
	if key == "" {
		return
	}
	if p.list != nil && p.list.Valid() {
		p.list.HoldPlace()
	}
	if focusEl.Valid() && focusEl.Focused() {
		p.suppressPromptAutoFocus = true
	}
	if p.traceExpanded == nil {
		p.traceExpanded = map[string]bool{}
	}
	p.traceExpanded[key] = open
	if p.traceRev != nil {
		p.traceRev.Update(func(n int) int { return n + 1 })
	}
}

func (p *sheet) flipTraceOpen(key string, current bool) {
	p.toggleTraceOpen(key, !current)
}

type failureTarget struct {
	groupID string // empty for standalone error rows
	eventID string // step eventID or "row:<id>"
	rowID   int
}

func (a *workspace) failedCount(p *sheet) int {
	if p == nil {
		return 0
	}
	p.projectedItems()
	return len(p.cachedFailures)
}

// jumpToFailedStep locates a failed step (either within specificGroupID or
// across the whole sheet, cycling most-recent first), expands its container
// without disturbing unrelated folds, highlights it, and scrolls directly to it.
func (a *workspace) jumpToFailedStep(p *sheet, specificGroupID string) bool {
	if p == nil {
		return false
	}
	p.projectedItems()
	targets := p.cachedFailures
	if specificGroupID != "" {
		filtered := make([]failureTarget, 0, len(targets))
		for _, t := range targets {
			if t.groupID == specificGroupID {
				filtered = append(filtered, t)
			}
		}
		targets = filtered
	}
	if len(targets) == 0 {
		return false
	}

	// Default to the latest failure; repeat clicks cycle backwards through earlier failures.
	pick := len(targets) - 1
	if cur := p.focusedFailure.Peek(); cur != "" {
		for i, t := range targets {
			if t.eventID == cur {
				pick = (i - 1 + len(targets)) % len(targets)
				break
			}
		}
	}
	target := targets[pick]

	if p.traceExpanded == nil {
		p.traceExpanded = map[string]bool{}
	}
	changed := false
	if target.groupID != "" && !p.traceExpanded[target.groupID] {
		p.traceExpanded[target.groupID] = true
		changed = true
	}
	if target.groupID != "" && !p.traceExpanded[target.eventID] {
		p.traceExpanded[target.eventID] = true
		changed = true
	}
	if changed {
		if p.traceRev != nil {
			p.traceRev.Update(func(n int) int { return n + 1 })
		} else {
			p.cachedItems = nil
		}
	}
	p.focusedFailure.Set(target.eventID)

	items := p.projectedItems()
	targetIdx := -1
	for i, it := range items {
		if it.kind == docItemTraceStep && it.eventID == target.eventID {
			targetIdx = i
			break
		}
		if it.kind == docItemRow && it.raw != nil && it.raw.id == target.rowID {
			targetIdx = i
			break
		}
	}
	if targetIdx >= 0 && p.list != nil && p.list.Valid() {
		p.list.ScrollTo(targetIdx, s.Center)
		if changed && a.c != nil {
			want := target.eventID
			a.c.Post(func() {
				if a.closed.Load() || p.list == nil || !p.list.Valid() || p.focusedFailure.Peek() != want {
					return
				}
				p.list.ScrollTo(targetIdx, s.Center)
			})
		}
	}
	return targetIdx >= 0
}

func formatTraceDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d < time.Millisecond {
		return "<1ms"
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

func traceStatusText(status string) string {
	switch status {
	case traceStatusRunning:
		return "运行中"
	case traceStatusFailed:
		return "失败"
	case traceStatusCanceled:
		return "已取消"
	default:
		return "已完成"
	}
}

func traceStatusColor(status string) s.Color {
	switch status {
	case traceStatusRunning:
		return s.Palette.Accent
	case traceStatusFailed:
		return s.Palette.Danger
	case traceStatusCanceled:
		return s.Palette.Warning
	default:
		return s.Palette.Success
	}
}

// boundLogText enforces bounded line/byte limits on displayed logs so massive
// console output never freezes layout or bloats memory.
func boundLogText(raw string, expanded bool) (text string, totalLines int, truncated bool, canExpandMore bool) {
	if raw == "" {
		return "", 0, false, false
	}
	clean := strings.ReplaceAll(raw, "\x1b", "\\x1b")
	counted := strings.TrimSuffix(clean, "\n")
	totalLines = strings.Count(counted, "\n") + 1

	maxLines := traceLogPreviewLines
	maxBytes := traceLogPreviewBytes
	if expanded {
		maxLines = traceLogHardMaxLines
		maxBytes = traceLogHardMaxBytes
	}

	out := clean
	lineCut := false
	if totalLines > maxLines {
		lines := strings.Split(clean, "\n")
		if len(lines) > maxLines {
			out = strings.Join(lines[:maxLines], "\n")
			lineCut = true
		}
	}
	byteCut := false
	if len(out) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut]
		byteCut = true
	}
	truncated = lineCut || byteCut
	if truncated && !expanded {
		canExpandMore = true
	}
	return out, totalLines, truncated, canExpandMore
}

func (p *sheet) findProjectedGroup(groupID string) *traceGroup {
	p.projectedItems()
	if p.cachedGroups != nil {
		return p.cachedGroups[groupID]
	}
	return nil
}

func (p *sheet) findProjectedStep(groupID, eventID string) (*traceGroup, *traceStep, int) {
	g := p.findProjectedGroup(groupID)
	if g == nil {
		return nil, nil, 0
	}
	if st, ok := g.stepByID[eventID]; ok {
		return g, st, g.stepOrder[eventID]
	}
	return g, nil, 0
}

func (a *workspace) traceSummaryRow(p *sheet, groupID string) {
	fallback := &traceGroup{groupID: groupID, status: traceStatusDone}
	if g := p.findProjectedGroup(groupID); g != nil {
		fallback = g
	}
	currentGroup := func() *traceGroup {
		if g := p.findProjectedGroup(groupID); g != nil {
			return g
		}
		return fallback
	}
	isOpen := func() bool {
		if p.traceRev != nil {
			p.traceRev.Get()
		}
		return currentGroup().isOpen(p.traceExpanded)
	}

	ui.Column().Style(s.Width(s.Fill), s.Padding(6, 0, 3, 0), s.Gap(4)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			var btn ui.Element
			toggleKeep := func(open bool) {
				p.toggleTraceOpenKeepFocus(groupID, open, btn)
			}
			btn = ui.ButtonBase().KeepFocus().Unselectable().
				Label(func() string {
					g := currentGroup()
					return fmt.Sprintf("执行了 %d 步 JavaScript %s", len(g.steps), g.executors)
				}).
				Expanded(isOpen).
				OnClick(func() { toggleKeep(!currentGroup().isOpen(p.traceExpanded)) }).
				OnKey(func(ev ui.KeyEvent) bool {
					if ev.Mods != 0 {
						return false
					}
					switch ev.Key {
					case ui.KeyRight:
						toggleKeep(true)
						return true
					case ui.KeyLeft:
						toggleKeep(false)
						return true
					}
					return false
				}).
				Style(flex, s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(6), s.Padding(3, 6), s.Radius(6), s.Hover(s.Background(s.Palette.SurfaceHover)))
			btn.Children(func() {
				ui.Icon(icon.Must("chevron-right")).Style(s.Width(14), s.Height(14), muted, s.When(isOpen, s.Rotate(90)))
				ui.Text(func() string {
					return fmt.Sprintf("执行了 %d 步 JavaScript", len(currentGroup().steps))
				}).Style(s.FontSize(13), s.FontWeight(s.Semibold), s.TextColor(ink), s.NoWrap(true))
				ui.Text(func() string { return currentGroup().executors }).Style(muted, s.FontSize(12), s.NoWrap(true))
				ui.Show(func() bool { return currentGroup().status == traceStatusRunning }, func() {
					ui.Text("运行中…").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Accent), s.NoWrap(true))
				})
				ui.Text(func() string { return formatTraceDuration(currentGroup().totalDuration) }).Style(muted, s.Font(mono), s.FontSize(12), s.NoWrap(true))
				ui.Text(func() string {
					refs := currentGroup().resultLabels
					if len(refs) == 0 {
						return ""
					}
					if len(refs) > 4 {
						refs = append(slices.Clone(refs[:3]), fmt.Sprintf("…+%d", len(refs)-3))
					}
					return strings.Join(refs, ", ")
				}).Style(s.Font(mono), s.FontSize(12), s.TextColor(pink), s.NoWrap(true))
			})
		})

		// Always-visible impact bar: errors, cancellations, file writes/deletes,
		// and important side effects remain visibly surfaced and jumpable even
		// while the surrounding trace group is collapsed (#451).
		type impactSig struct {
			edits        int
			deleted      int
			cmds         int
			denied       int
			unknownWrite bool
			failed       int
			canceled     int
		}
		ui.DynamicOn(func() impactSig {
			if p.traceRev != nil {
				p.traceRev.Get()
			}
			g := currentGroup()
			return impactSig{
				edits:        g.editedFileCount(),
				deleted:      g.deletedCount,
				cmds:         g.receiptCounts.cmds,
				denied:       g.receiptCounts.denied,
				unknownWrite: g.receiptCounts.hasUnknownWrite,
				failed:       len(g.failedIndices),
				canceled:     len(g.canceledIndices),
			}
		}, func(sig impactSig) {
			if sig.edits == 0 && sig.deleted == 0 && sig.cmds == 0 && sig.denied == 0 &&
				!sig.unknownWrite && sig.failed == 0 && sig.canceled == 0 {
				return
			}
			g := currentGroup()
			ui.Row().Unselectable().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Padding(0, 0, 0, 20), s.Gap(8)).Children(func() {
				if fileLbl := g.fileChangeSummaryLabel(); fileLbl != "" {
					ui.ButtonBase().KeepFocus().Unselectable().
						Label("查看变更 "+fileLbl).
						Tooltip("打开本次变更与撤销面板").
						OnClick(func() {
							cur := currentGroup()
							a.openTraceDiffPanel(p, cur.fileDiffs, cur.firstDiffPath())
						}).
						Style(s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(6), s.Padding(2, 8), s.Radius(999),
							s.Background(s.Palette.Success.Alpha(0.10)), s.Hover(s.Background(s.Palette.Success.Alpha(0.18)))).
						Children(func() {
							ui.Text("✓ "+fileLbl).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Success), s.NoWrap(true))
							ui.Text("查看变更").Style(s.FontSize(12), s.TextColor(ink), s.NoWrap(true))
						})
				}
				if sig.cmds > 0 {
					kit.Chip(fmt.Sprintf("%d 命令", sig.cmds), ink)
				}
				if sig.denied > 0 {
					kit.Chip(fmt.Sprintf("%d 拒绝", sig.denied), s.Palette.Warning)
				}
				if sig.unknownWrite {
					kit.Chip("含未知写入", s.Palette.Danger)
				}
				if sig.canceled > 0 {
					kit.Chip(fmt.Sprintf("⊘ %d 步已取消", sig.canceled), s.Palette.Warning)
				}
				if sig.failed > 0 {
					ui.ButtonBase().KeepFocus().Unselectable().
						Label("定位失败步骤").
						Tooltip("展开并跳转到失败步骤").
						OnClick(func() {
							a.jumpToFailedStep(p, groupID)
						}).
						Style(s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(6), s.Padding(2, 8), s.Radius(999),
							s.Background(s.Palette.Danger.Alpha(0.10)), s.Hover(s.Background(s.Palette.Danger.Alpha(0.18)))).
						Children(func() {
							ui.Text(fmt.Sprintf("✗ %d 处失败", sig.failed)).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Danger), s.NoWrap(true))
							ui.Text("查看错误").Style(s.FontSize(12), s.TextColor(s.Palette.Danger), s.NoWrap(true))
						})
				}
			})
		})

		// When expanded, render a compact CrychicUI RunTimeline waterfall when 2..24 steps exist.
		type timelineSig struct {
			open   bool
			steps  int
			status string
			dur    time.Duration
		}
		ui.DynamicOn(func() timelineSig {
			g := currentGroup()
			return timelineSig{open: isOpen(), steps: len(g.steps), status: g.status, dur: g.totalDuration}
		}, func(sig timelineSig) {
			if !sig.open || sig.steps < 2 || sig.steps > 24 {
				return
			}
			g := currentGroup()
			timelineSteps := make([]ccagent.RunStep, 0, len(g.steps))
			for idx, st := range g.steps {
				dur := st.duration
				if dur <= 0 {
					dur = time.Millisecond
				}
				name := fmt.Sprintf("#%d %s", idx+1, st.actor)
				if st.turnLabel != "" {
					name += " " + st.turnLabel
				}
				timelineSteps = append(timelineSteps, ccagent.RunStep{
					ID:       st.eventID,
					Name:     name,
					Duration: dur,
					State:    st.ccState(),
				})
			}
			ui.Column().Unselectable().Style(s.Width(s.Fill), s.Padding(2, 0, 2, 18)).Children(func() {
				ccagent.RunTimeline("执行时间线", timelineSteps, ccagent.RunTimelineOptions{Format: "%d 步 · %s"})
			})
		})
	})
}

func (a *workspace) traceStepRow(p *sheet, groupID, eventID string) {
	fallback := &traceStep{eventID: eventID, status: traceStatusDone}
	if _, st, _ := p.findProjectedStep(groupID, eventID); st != nil {
		fallback = st
	}
	currentStep := func() (*traceStep, int) {
		_, st, idx := p.findProjectedStep(groupID, eventID)
		if st != nil {
			return st, idx
		}
		return fallback, 1
	}
	isOpen := func() bool {
		if p.traceRev != nil {
			p.traceRev.Get()
		}
		st, _ := currentStep()
		return st.isOpen(p.traceExpanded)
	}
	isFocusedFailure := func() bool {
		return p.focusedFailure != nil && p.focusedFailure.Get() == eventID
	}

	guideColor := func() s.Color {
		st, _ := currentStep()
		if isFocusedFailure() {
			return s.Palette.Danger
		}
		if st.failed() {
			return s.Palette.Danger.Alpha(0.75)
		}
		if st.status == traceStatusCanceled {
			return s.Palette.Warning.Alpha(0.75)
		}
		return s.Palette.Border
	}

	ui.Row().Style(s.Width(s.Fill), s.Padding(2, 0, 4, 18), s.Align(s.Start), s.Gap(8)).Children(func() {
		ui.Box().Unselectable().Style(s.Width(2), s.AlignSelf(s.Stretch), s.Background(guideColor), s.Radius(1), s.Shrink(0))
		ui.Column().Style(
			flex, s.MinWidth(0), s.Radius(6), s.Padding(3, 6), s.Gap(5),
			s.When(isFocusedFailure, s.Of(s.Background(s.Palette.Danger.Alpha(0.08)), s.BorderWidth(1), s.BorderColor(s.Palette.Danger))),
		).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				var btn ui.Element
				toggleStep := func(open bool) {
					p.toggleTraceOpenKeepFocus(eventID, open, btn)
				}
				btn = ui.ButtonBase().KeepFocus().Unselectable().
					Label(func() string {
						st, idx := currentStep()
						return fmt.Sprintf("步骤 %d %s", idx, st.actor)
					}).
					Expanded(isOpen).
					OnClick(func() {
						st, _ := currentStep()
						toggleStep(!st.isOpen(p.traceExpanded))
					}).
					OnKey(func(ev ui.KeyEvent) bool {
						if ev.Mods != 0 {
							return false
						}
						switch ev.Key {
						case ui.KeyRight:
							toggleStep(true)
							return true
						case ui.KeyLeft:
							toggleStep(false)
							return true
						}
						return false
					}).
					Style(flex, s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(6), s.Padding(2, 4), s.Radius(5), s.Hover(s.Background(s.Palette.SurfaceHover)))
				btn.Children(func() {
					ui.Icon(icon.Must("chevron-right")).Style(s.Width(13), s.Height(13), muted, s.When(isOpen, s.Rotate(90)))
					ui.Text(func() string {
						_, idx := currentStep()
						return fmt.Sprintf("#%d", idx)
					}).Style(s.Font(mono), s.FontSize(11), s.FontWeight(s.Semibold), muted, s.NoWrap(true))
					ui.Text(func() string {
						st, _ := currentStep()
						return st.actor + " ›"
					}).Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(ink), s.NoWrap(true))
					ui.Text(func() string {
						st, _ := currentStep()
						firstLine := firstNonEmptyLine(stepDisplayCode(p, st))
						if len(firstLine) > 72 {
							cut := 72
							for cut > 0 && !utf8.RuneStart(firstLine[cut]) {
								cut--
							}
							firstLine = firstLine[:cut] + "…"
						}
						return firstLine
					}).Style(s.Font(mono), s.FontSize(12), muted, s.Grow(1), s.MinWidth(0), s.SingleLine(true), s.Overflow(s.Clip))
					ui.Show(func() bool {
						st, _ := currentStep()
						return st.status != traceStatusDone
					}, func() {
						ui.Text(func() string {
							st, _ := currentStep()
							return traceStatusText(st.status)
						}).Style(s.FontSize(11), s.FontWeight(s.Semibold), s.TextColor(func() s.Color {
							st, _ := currentStep()
							return traceStatusColor(st.status)
						}), s.NoWrap(true))
					})
					ui.Text(func() string {
						st, _ := currentStep()
						return formatTraceDuration(st.duration)
					}).Style(muted, s.Font(mono), s.FontSize(11), s.NoWrap(true))
					ui.Text(func() string {
						st, _ := currentStep()
						return st.turnLabel
					}).Style(s.Font(mono), s.FontSize(11), s.TextColor(pink), s.NoWrap(true))
				})
				ui.DynamicOn(func() receiptCounts {
					if p.traceRev != nil {
						p.traceRev.Get()
					}
					st, _ := currentStep()
					return st.receiptCounts
				}, func(rc receiptCounts) {
					a.renderReceiptBadges(p, rc)
				})
				action("pencil-line", "复制到提示符", "", func() {
					st, _ := currentStep()
					if st.startRow != nil {
						a.copyRowToDraft(p, st.startRow)
					}
				}).KeepFocus().Unselectable()
				action("braces", "查看执行详情", "", func() {
					st, _ := currentStep()
					if ed := p.editors[p.draft]; ed != nil && ed.Composing() {
						return
					}
					if st.lastResultRow != nil && st.lastResultRow.turn > 0 {
						p.historical.Set(st.lastResultRow)
					} else if st.startRow != nil {
						p.historical.Set(st.startRow)
					} else {
						return
					}
					a.showInspector()
				}).KeepFocus().Unselectable()
			})

			type bodySig struct {
				open        bool
				logExpanded bool
				status      string
				outcomes    int
			}
			logKey := "log:" + eventID
			ui.DynamicOn(func() bodySig {
				open := isOpen()
				st, _ := currentStep()
				return bodySig{
					open:        open,
					logExpanded: p.traceExpanded != nil && p.traceExpanded[logKey],
					status:      st.status,
					outcomes:    len(st.outcomes),
				}
			}, func(sig bodySig) {
				if !sig.open {
					return
				}
				st, _ := currentStep()
				fontSize := func() float32 { return float32(a.font.Get()) }

				// Render syntax-highlighted code with unselectable chrome so
				// cross-block selection copies pure JS code in reading order.
				if displayCode := stepDisplayCode(p, st); strings.TrimSpace(displayCode) != "" {
					ui.Box().Style(s.Width(s.Fill), s.Position(s.Relative), s.Background(side.Alpha(0.55)), s.Radius(6), s.Padding(6, 10)).Children(func() {
						ui.Spans(func() []ui.Span {
							return highlightJSSpans(displayCode, editor.DefaultTheme(a.c.Theme()))
						}).Style(s.Width(s.Fill), s.Font(mono), s.FontSize(fontSize), s.LineHeight(1.45))
						ui.Row().Unselectable().Style(s.Position(s.Absolute), s.Top(4), s.Right(4)).Children(func() {
							action("copy", "复制代码", "", func() { a.c.WriteClipboard(displayCode) }).KeepFocus().Unselectable()
						})
					})
				}

				// Render outcomes in exact chronological ingestion order so nested
				// prompts, replies, logs, intermediate results, and errors are never
				// reordered or overwritten.
				for _, outRow := range st.outcomes {
					r := outRow
					switch r.kind {
					case "log":
						fullLog := r.display(p)
						bounded, totalLines, truncated, canExpandMore := boundLogText(fullLog, sig.logExpanded)
						if bounded == "" {
							continue
						}
						if truncated || sig.logExpanded {
							logOpen := ui.NewSignal(true)
							ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
								ui.Column().Unselectable().Style(s.Width(s.Fill)).Children(func() {
									ccagent.ToolResult("执行日志", bounded, logOpen, ccagent.ToolResultOptions{
										Lines: fmt.Sprintf("%%d / %d 行", totalLines),
										Copy:  "复制展示",
									})
								})
								ui.Row().Unselectable().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
									msg := fmt.Sprintf("已展开全部日志（共 %d 行）", totalLines)
									if truncated {
										if canExpandMore {
											msg = fmt.Sprintf("长日志已折叠（共 %d 行）", totalLines)
										} else {
											msg = fmt.Sprintf("日志已按上限截断展示（共 %d 行）", totalLines)
										}
									}
									ui.Text(msg).Style(muted, s.FontSize(12), s.Grow(1), s.MinWidth(0))
									action("copy", "复制完整日志", "复制完整日志", func() { a.c.WriteClipboard(fullLog) }).KeepFocus().Unselectable().Style(s.FontSize(12), s.Padding(3, 8))
									if canExpandMore {
										ui.Button("展开更多日志").KeepFocus().OnClick(func() {
											p.toggleTraceOpen(logKey, true)
										}).Style(s.FontSize(12), s.Padding(3, 8))
									}
								})
							})
						} else {
							ui.Text(bounded).Style(s.Width(s.Fill), s.Font(mono), s.LineHeight(1.45), s.FontSize(fontSize), s.TextColor(quiet))
						}
					case "result":
						ui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(8)).Children(func() {
								ui.Text(func() string {
									if r.expired(p) {
										return "历史"
									}
									return r.caption
								}).Unselectable().Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(pink), s.Shrink(0))
								if r.card != nil {
									ui.Column().Style(flex).Children(func() {
										a.drawCard(p, r.card, func() string { return r.display(p) })
									})
								} else {
									ui.Spans(func() []ui.Span {
										text := strings.ReplaceAll(r.display(p), "\x1b", "\\x1b")
										return highlightValueSpans(text, editor.DefaultTheme(a.c.Theme()))
									}).Style(flex, s.Font(mono), s.LineHeight(1.45), s.FontSize(fontSize))
								}
								if r.turn > 0 {
									action("braces", "检查历史结果 "+r.caption, "", func() {
										if ed := p.editors[p.draft]; ed != nil && ed.Composing() {
											return
										}
										p.historical.Set(r)
										a.showInspector()
									}).KeepFocus().Unselectable()
								}
								action("copy", "复制输出", "", func() { a.c.WriteClipboard(r.display(p)) }).KeepFocus().Unselectable()
							})
							if hint := resultRetrievalHintText(p, r); hint != "" {
								ui.Text(hint).Unselectable().Style(s.Font(mono), s.FontSize(11), muted, s.Padding(0, 0, 0, 24))
							}
						})
					case "error":
						errColor := s.Palette.Danger
						title := "执行失败"
						if r.canceled {
							errColor = s.Palette.Warning
							title = "已取消"
						}
						ui.Row().Style(s.Width(s.Fill), s.Background(errColor.Alpha(0.08)), s.Radius(6), s.Padding(6, 10), s.Gap(8), s.Align(s.Start)).Children(func() {
							ui.Box().Unselectable().Style(s.Width(2), s.AlignSelf(s.Stretch), s.Background(errColor), s.Radius(1), s.Shrink(0))
							ui.Column().Style(flex, s.MinWidth(0), s.Gap(3)).Children(func() {
								ui.Row().Unselectable().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
									ui.Icon(icon.Must("alert-triangle")).Style(s.Width(13), s.Height(13), s.TextColor(errColor))
									ui.Text(title).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(errColor))
									ui.Spacer()
									action("copy", "复制错误", "", func() { a.c.WriteClipboard(r.display(p)) }).KeepFocus().Unselectable()
								})
								ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
									Style(s.Width(s.Fill), s.Font(mono), s.FontSize(13), s.LineHeight(1.45), s.TextColor(errColor))
							})
						})
					case "reply":
						ui.Row().Style(s.Width(s.Fill), s.Padding(4, 8), s.Background(side), s.Radius(6), s.Gap(8)).Children(func() {
							ui.Text(r.caption).Unselectable().Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold), muted, s.Shrink(0))
							ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).Style(flex, s.Font(mono), s.FontSize(13))
						})
					case "note":
						if r.caption == "追问" || r.caption == "授权" {
							ui.Row().Style(s.Width(s.Fill), s.Padding(4, 8), s.Background(side), s.Radius(6), s.Gap(8)).Children(func() {
								ui.Text(r.caption).Unselectable().Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold), muted, s.Shrink(0))
								ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).Style(flex, s.Font(mono), s.FontSize(13))
							})
						} else {
							ui.Text(func() string { return r.caption + "：" + strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
								Style(s.FontSize(12), muted)
						}
					}
				}
			})
		})
	})
}

func stepDisplayCode(p *sheet, st *traceStep) string {
	if st == nil {
		return ""
	}
	code := st.code
	if st.startRow != nil {
		code = st.startRow.display(p)
	}
	code = strings.ReplaceAll(code, "\x1b", "\\x1b")
	if p != nil && p.redact != nil {
		code = p.redact(code)
	}
	return code
}

func firstNonEmptyLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// copyRowToDraft populates the active draft from a historical input/question/tool row
// without mutating stored history; submitting appends a brand-new turn.
func (a *workspace) copyRowToDraft(p *sheet, r *row) {
	if p == nil || r == nil || p.win == nil {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return
	}
	if p.run.Peek() != nil || p.ended.Peek() {
		return
	}
	wantAI := r.kind == "question"
	if p.ai.Peek() != wantAI {
		p.toggleMode()
	}
	if p.ai.Peek() != wantAI {
		return
	}
	// Restore unsubmitted draft if the user was mid-history recall.
	if p.pos < len(p.history) && p.draft.String() == p.history[p.pos] {
		p.draft.Set(p.saved)
	}
	old := p.draft.String()
	if old != "" {
		old += "\n"
	}
	p.draft.Set(old + r.text)
	target := p.draft
	a.c.Post(func() {
		if a.closed.Load() || p.draft != target || p.run.Peek() != nil {
			return
		}
		if st := p.editors[target]; st != nil {
			st.Select(target.Len(), target.Len())
		}
	})
	p.pos = len(p.history)
	if st := p.editors[p.draft]; st != nil {
		st.Select(p.draft.Len(), p.draft.Len())
	}
	a.bottom()
}

// extractReadableDocumentText joins visible transcript content in reading order
// without button labels or gutter chrome.
func extractReadableDocumentText(rows []*row, p *sheet) string {
	var parts []string
	for _, r := range rows {
		if r == nil {
			continue
		}
		switch r.kind {
		case "prompt", "busy":
			continue
		case "markdown":
			if r.live != nil {
				if text := strings.TrimSpace(r.live.Peek()); text != "" {
					parts = append(parts, text)
				}
			}
		case "form":
			if r.form != nil && r.form.card != nil && r.form.card.Title != "" {
				parts = append(parts, r.form.card.Title)
			}
		default:
			if text := strings.TrimSpace(r.display(p)); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// findPairedResultRow locates the result row causally associated with an input/tool row.
func findPairedResultRow(rows []*row, inputRow *row) *row {
	if inputRow == nil {
		return nil
	}
	evID := rowEventID(inputRow)
	var matched *row
	for _, r := range rows {
		if r == nil || r.kind != "result" || r.detached {
			continue
		}
		if r.parentEventID != "" && r.parentEventID == evID {
			matched = r
		} else if inputRow.callID != "" && r.callID == inputRow.callID {
			matched = r
		}
	}
	return matched
}

// findPairedInputRow locates the input/tool row causally associated with an outcome row.
func findPairedInputRow(rows []*row, outRow *row) *row {
	if outRow == nil || outRow.detached {
		return nil
	}
	for _, r := range rows {
		if r == nil || (r.kind != "input" && r.kind != "tool") {
			continue
		}
		if outRow.parentEventID != "" && rowEventID(r) == outRow.parentEventID {
			return r
		}
		if outRow.callID != "" && r.callID == outRow.callID {
			return r
		}
	}
	return nil
}

// findPairedLogRows locates non-detached console log rows causally associated
// with an input/tool row (in chronological order).
func findPairedLogRows(rows []*row, execRow *row) []*row {
	if execRow == nil {
		return nil
	}
	evID := rowEventID(execRow)
	var out []*row
	for _, r := range rows {
		if r == nil || r.kind != "log" || r.detached || r.caption == "后台" {
			continue
		}
		if r.parentEventID != "" && r.parentEventID == evID {
			out = append(out, r)
		} else if execRow.callID != "" && r.callID == execRow.callID {
			out = append(out, r)
		}
	}
	return out
}

// findPairedErrorRow locates a non-detached error row causally associated with
// an input/tool row.
func findPairedErrorRow(rows []*row, execRow *row) *row {
	if execRow == nil {
		return nil
	}
	evID := rowEventID(execRow)
	var matched *row
	for _, r := range rows {
		if r == nil || r.kind != "error" || r.detached {
			continue
		}
		if r.parentEventID != "" && r.parentEventID == evID {
			matched = r
		} else if execRow.callID != "" && r.callID == execRow.callID {
			matched = r
		}
	}
	return matched
}

// resultRetrievalHintText returns a clear `_n` / `session.show(n)` retrieval
// hint whenever a long, folded, or truncated result is still retrievable.
func resultRetrievalHintText(p *sheet, r *row) string {
	if r == nil || r.kind != "result" {
		return ""
	}
	disp := r.display(p)
	if !isLongOrTruncatedResult(disp) {
		return ""
	}
	hasVarRef := strings.HasPrefix(r.caption, "_") && !r.expired(p)
	if p != nil && p.ended != nil && p.ended.Get() {
		return ""
	}
	hasShow := r.turn > 0
	// If RenderResult already embedded the `_n 取全部` or `session.show(n)` line,
	// avoid duplicating it verbatim unless we add a clearer hint when truncated without fold notice.
	if strings.Contains(disp, "取全部") || strings.Contains(disp, "session.show(") {
		return ""
	}
	switch {
	case hasVarRef && hasShow:
		return fmt.Sprintf("长结果可用 %s 取完整值，或 session.show(%d) 回看", r.caption, r.turn)
	case hasVarRef:
		return fmt.Sprintf("长结果可用 %s 取完整值", r.caption)
	case hasShow:
		return fmt.Sprintf("历史完整结果可用 session.show(%d) 回看", r.turn)
	default:
		return ""
	}
}

var jsSyntaxLang = syntax.LanguageFor("prompt.js")

const maxHighlightBytes = 4096

func tokenSpanStyle(ct *editor.Theme, kind syntax.TokenKind) s.Attr {
	if ct == nil {
		return s.Attr{}
	}
	var attrs []s.Attr
	if c := ct.TokenColor(kind); c != (s.Color{}) {
		attrs = append(attrs, s.TextColor(c))
	}
	if int(kind) < len(ct.Tokens) {
		ts := ct.Tokens[kind]
		if ts.Bold {
			attrs = append(attrs, s.FontWeight(s.Semibold))
		}
		if ts.Italic {
			attrs = append(attrs, s.Italic(true))
		}
	}
	if len(attrs) == 0 {
		return s.Attr{}
	}
	return s.Of(attrs...)
}

func tokenizeJSLines(lines []string) [][]syntax.Token {
	if jsSyntaxLang == nil || jsSyntaxLang.Tokenizer == nil {
		return nil
	}
	out := make([][]syntax.Token, len(lines))
	var state uint64
	total := 0
	for i, line := range lines {
		total += len(line)
		if total > maxHighlightBytes {
			break
		}
		if line == "" {
			continue
		}
		var toks []syntax.Token
		toks, state = jsSyntaxLang.Tokenizer.Tokenize(line, state, nil)
		out[i] = toks
	}
	return out
}

func colorizeLineTokens(line string, toks []syntax.Token, ct *editor.Theme) []ui.Span {
	if line == "" {
		return nil
	}
	if len(toks) == 0 || ct == nil {
		return []ui.Span{{Text: line}}
	}
	spans := make([]ui.Span, 0, len(toks))
	pos := 0
	for _, tk := range toks {
		end := min(tk.End, len(line))
		if end <= pos {
			continue
		}
		spans = append(spans, ui.Span{
			Text:  line[pos:end],
			Style: tokenSpanStyle(ct, tk.Kind),
		})
		pos = end
	}
	if pos < len(line) {
		spans = append(spans, ui.Span{Text: line[pos:]})
	}
	return spans
}

func highlightJSLineSpans(line string, state uint64, ct *editor.Theme) ([]ui.Span, uint64) {
	if line == "" {
		return []ui.Span{{Text: " "}}, state
	}
	if jsSyntaxLang == nil || jsSyntaxLang.Tokenizer == nil || ct == nil || len(line) > maxHighlightBytes {
		return []ui.Span{{Text: line}}, state
	}
	toks, nextState := jsSyntaxLang.Tokenizer.Tokenize(line, state, nil)
	if len(toks) == 0 {
		return []ui.Span{{Text: line}}, nextState
	}
	spans := make([]ui.Span, 0, len(toks))
	pos := 0
	for _, tk := range toks {
		end := min(tk.End, len(line))
		if end <= pos {
			continue
		}
		spans = append(spans, ui.Span{
			Text:  line[pos:end],
			Style: tokenSpanStyle(ct, tk.Kind),
		})
		pos = end
	}
	if pos < len(line) {
		spans = append(spans, ui.Span{Text: line[pos:]})
	}
	return spans, nextState
}

func highlightJSSpans(code string, ct *editor.Theme) []ui.Span {
	if code == "" {
		return nil
	}
	if jsSyntaxLang == nil || jsSyntaxLang.Tokenizer == nil || ct == nil || len(code) > maxHighlightBytes {
		return []ui.Span{{Text: code}}
	}
	lines := strings.Split(code, "\n")
	spans := make([]ui.Span, 0, len(lines)*3)
	var state uint64
	for i, line := range lines {
		if i > 0 {
			spans = append(spans, ui.Span{Text: "\n"})
		}
		if line == "" {
			continue
		}
		lineSpans, nextState := highlightJSLineSpans(line, state, ct)
		state = nextState
		spans = append(spans, lineSpans...)
	}
	return spans
}

func highlightValueSpans(text string, ct *editor.Theme) []ui.Span {
	if text == "" {
		return nil
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "undefined" || trimmed == "null" {
		return []ui.Span{{Text: text, Style: muted}}
	}
	if len(text) > maxHighlightBytes || ct == nil {
		return []ui.Span{{Text: text}}
	}
	return highlightJSSpans(text, ct)
}

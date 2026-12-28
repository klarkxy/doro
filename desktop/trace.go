package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	ccagent "github.com/ELY-Open-Source/CrychicUI/agent"
	cccode "github.com/ELY-Open-Source/CrychicUI/code"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

const (
	traceStatusRunning  = "running"
	traceStatusDone     = "done"
	traceStatusFailed   = "failed"
	traceStatusCanceled = "canceled"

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

type traceStep struct {
	eventID   string
	callID    string
	actor     string
	code      string
	status    string
	duration  time.Duration
	turnLabel string
	showIndex int64
	startRow  *row
	logRows   []*row
	resultRow *row
	errorRow  *row
	askRows   []*row
	noteRows  []*row
	hasCard   bool
}

type traceGroup struct {
	groupID       string
	steps         []*traceStep
	failedIndices []int
	totalDuration time.Duration
	resultLabels  []string
	executors     string
	status        string
	defaultOpen   bool
}

type docItem struct {
	key     string
	kind    docItemKind
	raw     *row
	groupID string
	eventID string
}

func (s *traceStep) failed() bool {
	return s.status == traceStatusFailed || s.errorRow != nil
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

func isExecStartRow(r *row) bool {
	return r != nil && (r.kind == "input" || r.kind == "tool")
}

func isExecOutcomeKind(r *row) bool {
	if r == nil || r.detached {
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
		switch r.caption {
		case "追问", "授权", "提示", "重试", "停止":
			return true
		}
	}
	return false
}

func outcomeBelongsToStep(r *row, st *traceStep, sameRun map[string]*traceStep) *traceStep {
	if r == nil || !isExecOutcomeKind(r) {
		return nil
	}
	// Strict causality: if the outcome carries an explicit CallID, match ONLY that step.
	if r.callID != "" {
		return sameRun[r.callID]
	}
	// If the outcome carries an explicit parentEventID, match ONLY that step.
	if r.parentEventID != "" {
		if st != nil && st.eventID == r.parentEventID {
			return st
		}
		for _, candidate := range sameRun {
			if candidate.eventID == r.parentEventID {
				return candidate
			}
		}
		return nil
	}
	// Legacy/synthetic rows without explicit IDs attach to the immediately preceding
	// step in the same run only when that step also has no explicit CallID or
	// matches synchronous sequential output.
	return st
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
	return &traceStep{
		eventID:   rowEventID(r),
		callID:    r.callID,
		actor:     actor,
		code:      r.text,
		status:    status,
		duration:  r.duration,
		turnLabel: r.turnLabel,
		showIndex: r.turn,
		startRow:  r,
	}
}

func attachOutcomeToStep(st *traceStep, r *row) {
	switch r.kind {
	case "log":
		st.logRows = append(st.logRows, r)
	case "result":
		st.resultRow = r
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
		st.errorRow = r
		st.status = traceStatusFailed
		if st.duration == 0 && r.duration > 0 {
			st.duration = r.duration
		}
	case "reply":
		st.askRows = append(st.askRows, r)
	case "note":
		if r.caption == "追问" || r.caption == "授权" {
			st.askRows = append(st.askRows, r)
		} else {
			if r.caption == "停止" && st.status == traceStatusRunning {
				st.status = traceStatusCanceled
			}
			st.noteRows = append(st.noteRows, r)
		}
	}
}

func finalizeTraceGroup(steps []*traceStep) *traceGroup {
	g := &traceGroup{
		groupID: "group:" + steps[0].eventID,
		steps:   steps,
	}
	actorCounts := map[string]int{}
	var actorOrder []string
	var anyRunning, anyFailed, anyCanceled, anyHuman, anyCard bool
	for i, st := range steps {
		if _, seen := actorCounts[st.actor]; !seen {
			actorOrder = append(actorOrder, st.actor)
		}
		actorCounts[st.actor]++
		if st.startRow != nil && st.startRow.kind == "input" {
			anyHuman = true
		}
		if st.hasCard {
			anyCard = true
		}
		g.totalDuration += st.duration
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
	// Multi-step pure Agent tool runs collapse by default to keep the continuous
	// transcript scannable; human JS runs or runs displaying interactive Deep View
	// cards stay expanded by default (and remain one-click collapsible).
	g.defaultOpen = anyHuman || anyCard
	return g
}

// projectDocumentItems derives a virtual-list-friendly view over immutable raw rows
// without mutating stored history, model context, or active drafts.
// Returned docItem values are comparable and stable across re-projections so
// ui.List never remounts unchanged rows (preserving focus, IME, and card state).
func projectDocumentItems(rows []*row, expanded map[string]bool) ([]docItem, map[string]*traceGroup) {
	items := make([]docItem, 0, len(rows))
	groups := make(map[string]*traceGroup)
	i := 0
	for i < len(rows) {
		if !isExecStartRow(rows[i]) {
			r := rows[i]
			items = append(items, docItem{
				key:  fmt.Sprintf("row:%d", r.id),
				kind: docItemRow,
				raw:  r,
			})
			i++
			continue
		}

		// Collect a maximal contiguous run of execution steps + strictly associated outcomes.
		var steps []*traceStep
		var rawSpan []*row
		byCallID := map[string]*traceStep{}
		var currentStep *traceStep

		for i < len(rows) {
			r := rows[i]
			if isExecStartRow(r) {
				st := buildStepFromStart(r)
				steps = append(steps, st)
				if st.callID != "" {
					byCallID[st.callID] = st
				}
				currentStep = st
				rawSpan = append(rawSpan, r)
				i++
				continue
			}
			target := outcomeBelongsToStep(r, currentStep, byCallID)
			if target != nil {
				attachOutcomeToStep(target, r)
				rawSpan = append(rawSpan, r)
				i++
				continue
			}
			break
		}

		// Single standalone execution renders raw rows directly so single-turn UX,
		// inline Deep View cards, and existing shortcuts stay zero-overhead.
		if len(steps) < 2 {
			for _, r := range rawSpan {
				items = append(items, docItem{
					key:  fmt.Sprintf("row:%d", r.id),
					kind: docItemRow,
					raw:  r,
				})
			}
			continue
		}

		group := finalizeTraceGroup(steps)
		groups[group.groupID] = group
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
	return items, groups
}

func (p *sheet) projectedItems() []docItem {
	rows := p.rows.Get()
	rev := 0
	if p.traceRev != nil {
		rev = p.traceRev.Get()
	}
	if p.cachedItems != nil && p.cachedTraceRev == rev && len(rows) == len(p.cachedRows) &&
		(len(rows) == 0 || (&rows[0] == &p.cachedRows[0] && rows[len(rows)-1] == p.cachedRows[len(rows)-1])) {
		return p.cachedItems
	}
	p.cachedRows = rows
	p.cachedTraceRev = rev
	p.cachedItems, p.cachedGroups = projectDocumentItems(rows, p.traceExpanded)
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

func collectFailureTargets(rows []*row) []failureTarget {
	items, groups := projectDocumentItems(rows, nil)
	var out []failureTarget
	for _, it := range items {
		switch it.kind {
		case docItemRow:
			if it.raw != nil && it.raw.kind == "error" {
				out = append(out, failureTarget{
					eventID: fmt.Sprintf("row:%d", it.raw.id),
					rowID:   it.raw.id,
				})
			}
		case docItemTraceSummary:
			if g := groups[it.groupID]; g != nil {
				for _, idx := range g.failedIndices {
					st := g.steps[idx]
					out = append(out, failureTarget{
						groupID: g.groupID,
						eventID: st.eventID,
						rowID:   st.startRow.id,
					})
				}
			}
		}
	}
	return out
}

func (a *workspace) failedCount(p *sheet) int {
	if p == nil {
		return 0
	}
	return len(collectFailureTargets(p.rows.Get()))
}

// jumpToFailedStep locates a failed step (either within specificGroupID or
// across the whole sheet, cycling most-recent first), expands its container
// without disturbing unrelated folds, highlights it, and scrolls directly to it.
func (a *workspace) jumpToFailedStep(p *sheet, specificGroupID string) bool {
	if p == nil {
		return false
	}
	targets := collectFailureTargets(p.rows.Peek())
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
	if changed && p.traceRev != nil {
		p.traceRev.Update(func(n int) int { return n + 1 })
	}
	p.focusedFailure.Set(target.eventID)

	items, _ := projectDocumentItems(p.rows.Peek(), p.traceExpanded)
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
	totalLines = strings.Count(strings.TrimRight(clean, "\n"), "\n") + 1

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
	for i, st := range g.steps {
		if st.eventID == eventID {
			return g, st, i + 1
		}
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

	ui.Row().Style(s.Width(s.Fill), s.Padding(12, 0, 4, 0), s.Align(s.Start), s.Gap(10)).Children(func() {
		ui.Text("轨迹").Unselectable().Style(s.Width(90), s.Shrink(0), s.Font(mono), s.FontSize(13), s.LineHeight(1.6), s.FontWeight(s.Semibold), s.TextColor(quiet), s.TextAlign(s.End))
		ui.Column().Style(flex, s.Background(side), s.Radius(8), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Padding(8, 12), s.Gap(8)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				var btn ui.Element
				toggleKeep := func(open bool) {
					p.toggleTraceOpenKeepFocus(groupID, open, btn)
				}
				btn = ui.ButtonBase().KeepFocus().Unselectable().
					Label(func() string {
						g := currentGroup()
						return fmt.Sprintf("执行轨迹 %d 步 %s", len(g.steps), g.executors)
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
					Style(flex, s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(8), s.Padding(2, 4), s.Radius(6), s.Hover(s.Background(s.Palette.SurfaceHover)))
				btn.Children(func() {
					ui.Icon(icon.Must("chevron-right")).Style(s.Width(15), s.Height(15), muted, s.When(isOpen, s.Rotate(90)))
					ui.Text(func() string { return fmt.Sprintf("执行轨迹 · %d 步", len(currentGroup().steps)) }).Style(s.FontWeight(s.Semibold), s.FontSize(13))
					ui.Text(func() string { return currentGroup().executors }).Style(muted, s.FontSize(12), s.NoWrap(true))
					ui.Text(func() string {
						g := currentGroup()
						if len(g.failedIndices) > 0 {
							return fmt.Sprintf("含 %d 处失败", len(g.failedIndices))
						}
						return traceStatusText(g.status)
					}).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(func() s.Color { return traceStatusColor(currentGroup().status) }), s.NoWrap(true))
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
				ui.Show(func() bool { return len(currentGroup().failedIndices) > 0 }, func() {
					action("alert-circle", "定位失败步骤", "定位失败步骤", func() {
						a.jumpToFailedStep(p, groupID)
					}).KeepFocus().Unselectable().Style(s.TextColor(s.Palette.Danger), s.FontSize(12), s.Padding(3, 8))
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
				ui.Column().Unselectable().Style(s.Width(s.Fill)).Children(func() {
					ccagent.RunTimeline("执行时间线", timelineSteps, ccagent.RunTimelineOptions{Format: "%d 步 · %s"})
				})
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

	ui.Row().Style(s.Width(s.Fill), s.Padding(3, 0, 5, 0), s.Align(s.Start), s.Gap(10)).Children(func() {
		ui.Text(func() string {
			st, idx := currentStep()
			if st.turnLabel != "" {
				return st.turnLabel
			}
			return fmt.Sprintf("#%d", idx)
		}).Unselectable().Style(s.Width(90), s.Shrink(0), s.Font(mono), s.FontSize(13), s.LineHeight(1.6), s.FontWeight(s.Semibold), s.TextColor(func() s.Color {
			st, _ := currentStep()
			if st.failed() {
				return s.Palette.Danger
			}
			if st.turnLabel != "" {
				return pink
			}
			return quiet
		}), s.TextAlign(s.End))

		borderColor := func() s.Color {
			st, _ := currentStep()
			if p.focusedFailure != nil && p.focusedFailure.Get() == eventID {
				return s.Palette.Danger
			}
			if st.failed() {
				return s.Palette.Danger.Alpha(0.55)
			}
			return s.Palette.Border
		}
		ui.Column().Style(flex, s.Background(surface), s.Radius(8), s.BorderWidth(1), s.BorderColor(borderColor), s.Padding(6, 10), s.Gap(6)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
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
					Style(flex, s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(8), s.Padding(2, 4), s.Radius(6), s.Hover(s.Background(s.Palette.SurfaceHover)))
				btn.Children(func() {
					ui.Icon(icon.Must("chevron-right")).Style(s.Width(14), s.Height(14), muted, s.When(isOpen, s.Rotate(90)))
					ui.Text(func() string {
						st, _ := currentStep()
						return st.actor + "  JS ›"
					}).Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(ink), s.NoWrap(true))
					ui.Text(func() string {
						st, _ := currentStep()
						firstLine := firstNonEmptyLine(st.code)
						if len(firstLine) > 72 {
							cut := 72
							for cut > 0 && !utf8.RuneStart(firstLine[cut]) {
								cut--
							}
							firstLine = firstLine[:cut] + "…"
						}
						return firstLine
					}).Style(s.Font(mono), s.FontSize(12), muted, s.Grow(1), s.MinWidth(0), s.NoWrap(true))
					ui.Text(func() string {
						st, _ := currentStep()
						return traceStatusText(st.status)
					}).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(func() s.Color {
						st, _ := currentStep()
						return traceStatusColor(st.status)
					}), s.NoWrap(true))
					ui.Text(func() string {
						st, _ := currentStep()
						return formatTraceDuration(st.duration)
					}).Style(muted, s.Font(mono), s.FontSize(12), s.NoWrap(true))
					ui.Text(func() string {
						st, _ := currentStep()
						return st.turnLabel
					}).Style(s.Font(mono), s.FontSize(12), s.TextColor(pink), s.NoWrap(true))
				})
				action("pencil-line", "复制到提示符", "", func() {
					st, _ := currentStep()
					if st.startRow != nil {
						a.copyRowToDraft(p, st.startRow)
					}
				}).KeepFocus().Unselectable()
				ui.Show(func() bool {
					st, _ := currentStep()
					return st.resultRow != nil && st.resultRow.turn > 0
				}, func() {
					stNow, _ := currentStep()
					lbl := "检查历史结果"
					if stNow.resultRow != nil && stNow.resultRow.caption != "" {
						lbl += " " + stNow.resultRow.caption
					}
					action("braces", lbl, "", func() {
						st, _ := currentStep()
						if st.resultRow == nil {
							return
						}
						if ed := p.editors[p.draft]; ed != nil && ed.Composing() {
							return
						}
						p.historical.Set(st.resultRow)
						a.showInspector()
					}).KeepFocus().Unselectable()
				})
			})

			type bodySig struct {
				open        bool
				logExpanded bool
				status      string
				logs        int
				hasResult   bool
				hasError    bool
				asks        int
				notes       int
			}
			logKey := "log:" + eventID
			ui.DynamicOn(func() bodySig {
				open := isOpen()
				st, _ := currentStep()
				return bodySig{
					open:        open,
					logExpanded: p.traceExpanded != nil && p.traceExpanded[logKey],
					status:      st.status,
					logs:        len(st.logRows),
					hasResult:   st.resultRow != nil,
					hasError:    st.errorRow != nil,
					asks:        len(st.askRows),
					notes:       len(st.noteRows),
				}
			}, func(sig bodySig) {
				if !sig.open {
					return
				}
				st, stepIndex := currentStep()

				// Expanded body: highlighted code, bounded logs, result/card, error, nested prompts.
				if strings.TrimSpace(st.code) != "" {
					cccode.CodeBlock("javascript", st.code, cccode.CodeBlockOptions{
						Title: fmt.Sprintf("%s · 步骤 %d", st.actor, stepIndex),
						Copy:  "复制代码",
					})
				}

				if len(st.logRows) > 0 {
					var buf strings.Builder
					for idx, lr := range st.logRows {
						if idx > 0 {
							buf.WriteByte('\n')
						}
						buf.WriteString(lr.display(p))
					}
					fullLog := buf.String()
					bounded, totalLines, truncated, canExpandMore := boundLogText(fullLog, sig.logExpanded)
					if bounded != "" {
						if truncated || sig.logExpanded {
							logOpen := ui.NewSignal(true)
							ccagent.ToolResult("执行日志", bounded, logOpen, ccagent.ToolResultOptions{
								Lines: fmt.Sprintf("%%d / %d 行", totalLines),
								Copy:  "复制日志",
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
						} else {
							ui.Text(bounded).Style(s.Width(s.Fill), s.Font(mono), s.LineHeight(1.5), s.FontSize(func() float32 { return float32(a.font.Get()) }), s.TextColor(quiet))
						}
					}
				}

				if st.resultRow != nil {
					r := st.resultRow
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
							ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
								Style(flex, s.Font(mono), s.LineHeight(1.5), s.FontSize(func() float32 { return float32(a.font.Get()) }))
						}
						action("copy", "复制输出", "", func() { a.c.WriteClipboard(r.display(p)) }).KeepFocus().Unselectable()
					})
				}

				if st.errorRow != nil {
					r := st.errorRow
					ui.Column().Style(s.Width(s.Fill), s.Background(s.Palette.Danger.Alpha(0.08)), s.BorderWidth(1), s.BorderColor(s.Palette.Danger.Alpha(0.35)), s.Radius(6), s.Padding(8, 10), s.Gap(4)).Children(func() {
						ui.Row().Unselectable().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
							ui.Icon(icon.Must("alert-triangle")).Style(s.Width(14), s.Height(14), s.TextColor(s.Palette.Danger))
							ui.Text("执行失败").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Danger))
							ui.Spacer()
							action("copy", "复制错误", "", func() { a.c.WriteClipboard(r.display(p)) }).KeepFocus().Unselectable()
						})
						ui.Text(func() string { return strings.ReplaceAll(r.display(p), "\x1b", "\\x1b") }).
							Style(s.Width(s.Fill), s.Font(mono), s.FontSize(13), s.LineHeight(1.5), s.TextColor(s.Palette.Danger))
					})
				}

				for _, ar := range st.askRows {
					rowRef := ar
					ui.Row().Style(s.Width(s.Fill), s.Padding(4, 8), s.Background(side), s.Radius(6), s.Gap(8)).Children(func() {
						ui.Text(rowRef.caption).Unselectable().Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold), muted, s.Shrink(0))
						ui.Text(func() string { return strings.ReplaceAll(rowRef.display(p), "\x1b", "\\x1b") }).Style(flex, s.Font(mono), s.FontSize(13))
					})
				}

				for _, nr := range st.noteRows {
					rowRef := nr
					ui.Text(func() string { return rowRef.caption + "：" + strings.ReplaceAll(rowRef.display(p), "\x1b", "\\x1b") }).
						Style(s.FontSize(12), muted)
				}
			})
		})
	})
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

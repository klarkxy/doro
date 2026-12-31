package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/console"
)

// draftCitation represents one removable data-element source/citation attached
// to a specific window's AI question draft for a specific recipient (never
// touching the JS draft or other recipients' drafts).
type draftCitation struct {
	ID          string
	Recipient   string
	Kind        string // "chart" | "table"
	Title       string
	Detail      string
	SnapshotTag string
	Line        string
}

var (
	citationIDSeq            atomic.Uint64
	sheetCitationsMu         sync.Mutex
	sheetCitationsMap        = map[*sheet]*ui.Signal[[]draftCitation]{}
	sheetPendingCitationsMap = map[*sheet][]draftCitation{}
)

func nextCitationID() string {
	return fmt.Sprintf("cite-%d", citationIDSeq.Add(1))
}

func (p *sheet) draftCitationsSignal() *ui.Signal[[]draftCitation] {
	if p == nil {
		return nil
	}
	sheetCitationsMu.Lock()
	defer sheetCitationsMu.Unlock()
	sig := sheetCitationsMap[p]
	if sig == nil {
		sig = ui.NewSignalFunc([]draftCitation(nil), slices.Equal)
		sheetCitationsMap[p] = sig
	}
	return sig
}

func (p *sheet) draftCitationsList() []draftCitation {
	if p == nil {
		return nil
	}
	sheetCitationsMu.Lock()
	sig := sheetCitationsMap[p]
	sheetCitationsMu.Unlock()
	if sig == nil {
		return nil
	}
	return slices.Clone(sig.Peek())
}

func (p *sheet) addDraftCitation(c draftCitation) {
	if p == nil || strings.TrimSpace(c.Line) == "" {
		return
	}
	if c.ID == "" {
		c.ID = nextCitationID()
	}
	if strings.TrimSpace(c.Recipient) == "" {
		c.Recipient = p.activeRecipient()
	} else {
		c.Recipient = console.NormalizeRecipient(c.Recipient)
	}
	sig := p.draftCitationsSignal()
	cur := slices.Clone(sig.Peek())
	for _, existing := range cur {
		if console.NormalizeRecipient(existing.Recipient) == c.Recipient && existing.Line == c.Line {
			return
		}
	}
	sig.Set(append(cur, c))
}

func (p *sheet) queuePendingCitation(c draftCitation) {
	if p == nil || strings.TrimSpace(c.Line) == "" {
		return
	}
	if c.ID == "" {
		c.ID = nextCitationID()
	}
	if strings.TrimSpace(c.Recipient) == "" {
		c.Recipient = p.activeRecipient()
	} else {
		c.Recipient = console.NormalizeRecipient(c.Recipient)
	}
	sheetCitationsMu.Lock()
	sheetPendingCitationsMap[p] = append(sheetPendingCitationsMap[p], c)
	sheetCitationsMu.Unlock()
}

func (p *sheet) takePendingCitations() []draftCitation {
	if p == nil {
		return nil
	}
	sheetCitationsMu.Lock()
	items := slices.Clone(sheetPendingCitationsMap[p])
	delete(sheetPendingCitationsMap, p)
	sheetCitationsMu.Unlock()
	return items
}

func (p *sheet) clearPendingCitations() {
	if p == nil {
		return
	}
	sheetCitationsMu.Lock()
	delete(sheetPendingCitationsMap, p)
	sheetCitationsMu.Unlock()
}

func (p *sheet) clearDraftCitations() {
	if p == nil {
		return
	}
	sheetCitationsMu.Lock()
	sig := sheetCitationsMap[p]
	delete(sheetPendingCitationsMap, p)
	sheetCitationsMu.Unlock()
	if sig != nil {
		sig.Set(nil)
	}
}

func (p *sheet) releaseDraftCitations() {
	if p == nil {
		return
	}
	sheetCitationsMu.Lock()
	sig := sheetCitationsMap[p]
	delete(sheetCitationsMap, p)
	delete(sheetPendingCitationsMap, p)
	sheetCitationsMu.Unlock()
	if sig != nil {
		sig.Set(nil)
	}
}

func (p *sheet) aiDraftBuffer() *editor.Buffer {
	if p == nil {
		return nil
	}
	if p.ai != nil && p.ai.Peek() {
		return p.draft
	}
	return p.alternate
}

func (p *sheet) aiDraftBufferFor(recipient string) *editor.Buffer {
	if p == nil {
		return nil
	}
	target := console.NormalizeRecipient(recipient)
	if target == p.activeRecipient() {
		return p.aiDraftBuffer()
	}
	if p.recipientDrafts != nil {
		if slot := p.recipientDrafts[target]; slot != nil {
			return slot.buf
		}
	}
	return nil
}

func removeCitationLineFromText(text, line string) string {
	if line == "" || text == "" {
		return text
	}
	if text == line {
		return ""
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	removed := false
	for _, l := range lines {
		if !removed && l == line {
			removed = true
			continue
		}
		out = append(out, l)
	}
	if removed {
		return strings.Join(out, "\n")
	}
	return strings.TrimSpace(strings.Replace(text, line, "", 1))
}

// removeDraftCitation removes one attached citation chip and strips its exact
// citation line from this window's AI draft buffer without touching the JS draft
// or any user-typed question text.
func (p *sheet) removeDraftCitation(id string) bool {
	if p == nil || id == "" {
		return false
	}
	sig := p.draftCitationsSignal()
	cur := slices.Clone(sig.Peek())
	idx := slices.IndexFunc(cur, func(c draftCitation) bool { return c.ID == id })
	if idx < 0 {
		return false
	}
	target := cur[idx]
	cur = slices.Delete(cur, idx, idx+1)
	sig.Set(cur)

	if buf := p.aiDraftBufferFor(target.Recipient); buf != nil {
		next := removeCitationLineFromText(buf.String(), target.Line)
		buf.Set(next)
		if st := p.editors[buf]; st != nil {
			st.Select(buf.Len(), buf.Len())
		}
	}
	return true
}

// reconcileDraftCitations drops citations whose line is no longer in their
// owning recipient's AI draft buffer (for example after the user submits that
// recipient's AI question), while preserving citations belonging to inactive
// recipients whose drafts remain intact.
func (p *sheet) reconcileDraftCitations() {
	if p == nil {
		return
	}
	sheetCitationsMu.Lock()
	sig := sheetCitationsMap[p]
	sheetCitationsMu.Unlock()
	if sig == nil {
		return
	}
	cur := sig.Peek()
	if len(cur) == 0 {
		return
	}
	kept := make([]draftCitation, 0, len(cur))
	changed := false
	for _, c := range cur {
		buf := p.aiDraftBufferFor(c.Recipient)
		if buf != nil && c.Line != "" && strings.Contains(buf.String(), c.Line) {
			kept = append(kept, c)
		} else {
			changed = true
		}
	}
	if changed {
		sig.Set(kept)
	}
}

func (a *workspace) renderDraftCitations(p *sheet) {
	if p == nil {
		return
	}
	sig := p.draftCitationsSignal()
	ui.DynamicOn(func() string {
		if !p.ai.Get() {
			return ""
		}
		activeRec := p.activeRecipientReactive()
		items := sig.Get()
		if len(items) == 0 {
			return ""
		}
		// Keep chips synchronized with the active recipient's live AI draft text.
		bufText := ""
		if p.draft != nil {
			bufText = p.draft.String()
		}
		var keys []string
		for _, c := range items {
			if console.NormalizeRecipient(c.Recipient) == activeRec && c.Line != "" && strings.Contains(bufText, c.Line) {
				keys = append(keys, c.ID)
			}
		}
		if len(keys) == 0 {
			return ""
		}
		return activeRec + "\x00" + strings.Join(keys, "\x00")
	}, func(key string) {
		if key == "" {
			return
		}
		activeRec := p.activeRecipient()
		bufText := ""
		if p.draft != nil {
			bufText = p.draft.String()
		}
		var visible []draftCitation
		for _, c := range sig.Peek() {
			if console.NormalizeRecipient(c.Recipient) == activeRec && c.Line != "" && strings.Contains(bufText, c.Line) {
				visible = append(visible, c)
			}
		}
		if len(visible) == 0 {
			return
		}
		ui.Row().Unselectable().Label("追问数据来源").Style(
			s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Padding(0, 0, 4, 96), s.Wrap(true),
		).Children(func() {
			ui.Text("来源").Style(muted, s.FontSize(11), s.NoWrap(true))
			for _, item := range visible {
				c := item
				kindLabel := "图表"
				if c.Kind == "table" {
					kindLabel = "表格"
				}
				chipText := kindLabel + " · " + c.Detail
				if c.Title != "" && !strings.Contains(c.Detail, c.Title) {
					chipText = kindLabel + " · " + c.Title + " · " + c.Detail
				}
				if c.SnapshotTag != "" {
					chipText += "（" + c.SnapshotTag + "）"
				}
				ui.Row().Unselectable().Style(
					s.Align(s.Center), s.Gap(5), s.Padding(2, 6, 2, 8), s.Radius(999),
					s.Background(side), s.BorderWidth(1), s.BorderColor(s.Palette.Border),
				).Children(func() {
					ui.Icon(icon.Must("sparkles")).Style(s.Width(11), s.Height(11), s.TextColor(pink), s.Shrink(0))
					ui.Text(chipText).Style(s.FontSize(11), s.TextColor(ink), s.NoWrap(true))
					ui.ButtonBase().KeepFocus().Unselectable().
						Label("移除来源 "+c.Detail).
						Tooltip("移除此数据来源引用（保留已输入的其他内容）").
						OnClick(func() {
							p.removeDraftCitation(c.ID)
							a.c.Post(a.focus)
						}).Style(
						s.Direction(s.Horizontal), s.Align(s.Center), s.Justify(s.Center),
						s.Width(16), s.Height(16), s.Radius(999),
						s.TextColor(quiet),
						s.Hover(s.Of(s.Background(s.Palette.SurfaceHover), s.TextColor(ink))),
					).Children(func() {
						ui.Icon(icon.Must("x")).Style(s.Width(11), s.Height(11))
					})
				})
			}
			if len(visible) > 1 {
				ui.Button("清除全部来源").KeepFocus().Unselectable().OnClick(func() {
					for _, c := range slices.Clone(visible) {
						p.removeDraftCitation(c.ID)
					}
					a.c.Post(a.focus)
				}).Style(s.FontSize(11), s.Padding(2, 6))
			}
		})
	})
}

// recipientDraftSlot preserves an AI recipient's isolated draft buffer,
// command history, recall position, and saved draft. Cursor and selection
// stay bound to the buffer's dedicated *editor.State inside sheet.editors.
type recipientDraftSlot struct {
	buf     *editor.Buffer
	history []string
	pos     int
	saved   string
}

// activePromptText formats the explicit active prompt text for GUI:
//   - JS mode: "JS ›"
//   - AI mode (default doro): "问 doro ›"
//   - AI mode (specific recipient): "问 <recipient> ›"
func activePromptText(ai bool, recipient string) string {
	return console.ActivePromptLabel(ai, recipient) + " " + console.PromptGlyph
}

// historicalPromptGlyph returns the lightweight display glyph for submitted
// historical rows ("›" for JS, "?" for AI questions).
func historicalPromptGlyph(kind string) string {
	switch kind {
	case "question":
		return console.QuestionGlyph
	case "input", "tool":
		return console.PromptGlyph
	default:
		return ""
	}
}

func modeToggleTooltip(ai bool, recipient string, modelReady bool) string {
	rec := console.NormalizeRecipient(recipient)
	if !modelReady {
		return "当前模式：JS（未配置模型，暂不可切换到 AI）"
	}
	if ai {
		return fmt.Sprintf("当前模式：问 %s（点击或按 Ctrl + / 切换到 JS，保留草稿）", rec)
	}
	return fmt.Sprintf("当前模式：JS（点击或按 Ctrl + / 切换到 问 %s，保留草稿）", rec)
}

func promptEditorAccessibleName(ai bool, recipient string) string {
	if ai {
		rec := console.NormalizeRecipient(recipient)
		return fmt.Sprintf("向 %s 提问输入框", rec)
	}
	return "JavaScript 输入框"
}

func runningStatusText(stopping, ai bool, recipient string) string {
	if stopping {
		return "正在停止…"
	}
	if ai {
		return fmt.Sprintf("正在向 %s 提问…", console.NormalizeRecipient(recipient))
	}
	return "正在运行 JS…"
}

func speakerHeaderText(r *row) string {
	if r == nil || !r.showSpeaker {
		return ""
	}
	return console.FormatSpeakerHeader(r.actor, 0, r.late, console.DefaultTheme(false))
}

func (a *workspace) speakerHeader(r *row) {
	hdr := speakerHeaderText(r)
	if hdr == "" {
		return
	}
	color := ink
	if r.late {
		color = s.Palette.Warning
	}
	ui.Row().Unselectable().Label("发言者 "+strings.TrimSpace(r.actor)).Style(
		s.Width(s.Fill), s.Padding(12, 0, 2, 0), s.Align(s.Center), s.Gap(6),
	).Children(func() {
		ui.Text(hdr).Style(
			s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(color), s.NoWrap(true),
		)
	})
}

func (p *sheet) activeRecipient() string {
	if p == nil || p.recipient == nil {
		return console.DefaultAgentRecipient
	}
	return console.NormalizeRecipient(p.recipient.Peek())
}

func (p *sheet) activeRecipientReactive() string {
	if p == nil || p.recipient == nil {
		return console.DefaultAgentRecipient
	}
	return console.NormalizeRecipient(p.recipient.Get())
}

func (p *sheet) setAvailableRecipients(names []string) {
	if p == nil || p.availableRecipients == nil {
		return
	}
	var cleaned []string
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name != "" && !slices.Contains(cleaned, name) {
			cleaned = append(cleaned, name)
		}
	}
	// Never silently reroute p.recipient when the active recipient is removed;
	// validateActiveRecipient will report unavailability while preserving draft.
	p.availableRecipients.Set(cleaned)
}

func (p *sheet) setRecipientValidator(fn func(string) (bool, string)) {
	if p == nil {
		return
	}
	p.recipientValidator = fn
}

func (p *sheet) validateRecipient(name string) (bool, string) {
	target := strings.TrimSpace(name)
	if target == "" {
		return false, "未指定收件人"
	}
	if p == nil || p.win == nil || p.win.Doro() == nil || p.model.Peek() == "" {
		return false, "未配置模型"
	}
	if p.recipientValidator != nil {
		ok, reason := p.recipientValidator(target)
		if !ok && strings.TrimSpace(reason) == "" {
			reason = "收件人不可用"
		}
		return ok, reason
	}
	if p.availableRecipients != nil {
		if avail := p.availableRecipients.Peek(); avail != nil {
			if !slices.Contains(avail, target) {
				return false, "不在当前可用收件人列表中"
			}
			return true, ""
		}
	}
	if target != console.DefaultAgentRecipient {
		return false, "未找到该收件人"
	}
	return true, ""
}

func (p *sheet) validateActiveRecipient() (bool, string) {
	return p.validateRecipient(p.activeRecipient())
}

func (p *sheet) selectRecipient(name string) error {
	if p == nil || p.state.Peek() != stateHot || p.run.Peek() != nil || p.ended.Peek() {
		return fmt.Errorf("window is not ready to switch recipient")
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return fmt.Errorf("cannot switch recipient while IME composition is active")
	}
	target := strings.TrimSpace(name)
	if ok, reason := p.validateRecipient(target); !ok {
		label := target
		if label == "" {
			label = "(空)"
		}
		if p.promptNotice != nil {
			p.promptNotice.Set(fmt.Sprintf("收件人 %s 当前不可用（%s），未自动改投其他收件人，草稿已保留。", label, reason))
		}
		return fmt.Errorf("recipient %q unavailable: %s", target, reason)
	}
	cur := p.activeRecipient()
	if cur == target {
		if p.promptNotice != nil {
			p.promptNotice.Set("")
		}
		return nil
	}
	if p.recipientDrafts == nil {
		p.recipientDrafts = make(map[string]*recipientDraftSlot)
	}
	next, exists := p.recipientDrafts[target]
	if !exists || next == nil {
		next = &recipientDraftSlot{buf: editor.NewBuffer("")}
		p.recipientDrafts[target] = next
	}
	if p.ai.Peek() {
		p.recipientDrafts[cur] = &recipientDraftSlot{
			buf:     p.draft,
			history: p.history,
			pos:     p.pos,
			saved:   p.saved,
		}
		p.draft, p.history, p.pos, p.saved = next.buf, next.history, next.pos, next.saved
	} else {
		p.recipientDrafts[cur] = &recipientDraftSlot{
			buf:     p.alternate,
			history: p.otherHistory,
			pos:     p.otherPos,
			saved:   p.otherSaved,
		}
		p.alternate, p.otherHistory, p.otherPos, p.otherSaved = next.buf, next.history, next.pos, next.saved
	}
	if p.recipient != nil {
		p.recipient.Set(target)
	}
	if p.promptNotice != nil {
		p.promptNotice.Set("")
	}
	return nil
}

func (p *sheet) togglePromptMode() {
	if p == nil || p.state.Peek() != stateHot || p.run.Peek() != nil || p.ended.Peek() {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return
	}
	if p.ai.Peek() {
		if p.promptNotice != nil {
			p.promptNotice.Set("")
		}
		p.swapBuffersForMode(false)
		return
	}
	if ok, reason := p.validateActiveRecipient(); !ok {
		if p.promptNotice != nil {
			if p.win == nil || p.win.Doro() == nil || p.model.Peek() == "" {
				p.promptNotice.Set("未配置模型，无法切换到 AI。当前仍为 JS 模式，草稿已保留。")
			} else {
				p.promptNotice.Set(fmt.Sprintf("收件人 %s 当前不可用（%s），未自动改投其他收件人，草稿已保留。", p.activeRecipient(), reason))
			}
		}
		return
	}
	if p.promptNotice != nil {
		p.promptNotice.Set("")
	}
	p.swapBuffersForMode(true)
}

func (p *sheet) applyRowSpeakerSegment(r *row) {
	if p == nil || r == nil {
		return
	}
	dec := p.speakerTracker.Observe(console.SpeakerSegmentInput{
		Actor:        r.actor,
		ActorKind:    r.actorKind,
		SessionID:    r.sessionID,
		VMGeneration: r.vmGeneration,
		FloorDepth:   r.floorDepth,
		Detached:     r.detached,
		Late:         r.late,
	})
	r.segmentID = dec.SegmentID
	r.showSpeaker = dec.ShowSpeaker
}

func (p *sheet) breakSpeakerSegment() {
	if p == nil {
		return
	}
	p.speakerTracker.Observe(console.SpeakerSegmentInput{BreakOnly: true})
}

func (p *sheet) isEventStale(ev console.WindowEvent, vmGen int) bool {
	if p == nil {
		return false
	}
	if p.activeSessionID != "" && ev.SessionID != "" && ev.SessionID != p.activeSessionID {
		return true
	}
	if p.activeVMGen > 0 && vmGen > 0 && vmGen < p.activeVMGen {
		if p.activeSessionID == "" || ev.SessionID == "" || ev.SessionID == p.activeSessionID {
			return true
		}
	}
	return false
}

func (p *sheet) stampRowAttribution(r *row, ev console.WindowEvent, defaultActor string, defaultKind console.ActorKind, forceDetached bool) {
	if p == nil || r == nil {
		return
	}
	vmGen := ev.VMGeneration
	if vmGen == 0 && ev.ToolResult != nil && ev.ToolResult.VMGeneration > 0 {
		vmGen = ev.ToolResult.VMGeneration
	}
	actor := strings.TrimSpace(ev.Actor)
	kind := ev.ActorKind
	if actor == "" && defaultActor != "" {
		actor = defaultActor
	}
	if kind == console.ActorUnknown {
		if ev.IsHuman || actor == "user" {
			kind = console.ActorHuman
		} else if actor != "" {
			kind = defaultKind
		}
	}
	detached := forceDetached || ev.Detached
	late := p.isEventStale(ev, vmGen)
	if late {
		detached = true
	} else if !detached {
		if ev.SessionID != "" && p.activeSessionID == "" {
			p.activeSessionID = ev.SessionID
		}
		if vmGen > p.activeVMGen && (p.activeSessionID == "" || ev.SessionID == "" || ev.SessionID == p.activeSessionID) {
			p.activeVMGen = vmGen
		}
	}
	r.actor = actor
	r.actorKind = kind
	r.floorDepth = ev.FloorDepth
	r.sessionID = ev.SessionID
	r.vmGeneration = vmGen
	r.detached = r.detached || detached
	r.late = late
	p.applyRowSpeakerSegment(r)
}

func (a *workspace) renderPromptNotice(p *sheet) {
	if p == nil || p.promptNotice == nil {
		return
	}
	ui.DynamicOn(p.promptNotice.Get, func(msg string) {
		if strings.TrimSpace(msg) == "" {
			return
		}
		ui.Row().Unselectable().Label("输入提示："+msg).Style(
			s.Width(s.Fill), s.Padding(6, 10), s.Background(side), s.Radius(6),
			s.BorderWidth(1), s.BorderColor(s.Palette.Warning.Alpha(0.55)),
			s.Align(s.Center), s.Gap(8),
		).Children(func() {
			ui.Icon(icon.Must("alert-circle")).Style(s.Width(14), s.Height(14), s.TextColor(s.Palette.Warning), s.Shrink(0))
			ui.Text(msg).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12), s.TextColor(s.Palette.Warning))
			action("x", "关闭输入提示", "", func() { p.promptNotice.Set("") }).KeepFocus().Unselectable()
		})
	})
}

func (a *workspace) renderRecipientSelector(p *sheet) {
	if p == nil || p.availableRecipients == nil {
		return
	}
	ui.DynamicOn(func() string {
		if !p.ai.Get() {
			return ""
		}
		avail := p.availableRecipients.Get()
		if len(avail) <= 1 {
			return ""
		}
		return p.activeRecipientReactive() + "\x00" + strings.Join(avail, "\x00")
	}, func(key string) {
		if key == "" {
			return
		}
		avail := p.availableRecipients.Peek()
		cur := p.activeRecipient()
		ui.Row().Unselectable().Label("收件人选择").Style(s.Align(s.Center), s.Gap(6), s.Padding(0, 0, 6, 0)).Children(func() {
			ui.Text("收件人").Style(muted, s.FontSize(11), s.NoWrap(true))
			for _, name := range avail {
				target := name
				selected := target == cur
				bg := side
				fg := muted
				if selected {
					bg = ink.Alpha(0.14)
					fg = s.TextColor(pink)
				}
				lbl := "选择收件人 " + target
				if selected {
					lbl = "当前收件人 " + target
				}
				ui.ButtonBase().KeepFocus().Unselectable().Label(lbl).Tooltip("切换到 "+target+"（保留当前草稿，不自动提交）").OnClick(func() {
					_ = p.selectRecipient(target)
					a.c.Post(a.focus)
				}).Style(
					s.Padding(2, 8), s.Radius(999), s.Background(bg),
					s.Hover(s.Background(s.Palette.SurfaceHover)),
				).Children(func() {
					ui.Text(target).Style(s.FontSize(11), s.FontWeight(s.Semibold), fg, s.NoWrap(true))
				})
			}
		})
	})
}

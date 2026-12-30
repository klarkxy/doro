package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/console"
)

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

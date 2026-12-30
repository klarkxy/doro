package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/window"
)

func (p *sheet) syncParticipantsFromWindow() {
	if p == nil || p.win == nil || p.availableRecipients == nil {
		return
	}
	avail := p.win.AvailableRecipients()
	if len(avail) == 0 && p.win.Doro() == nil {
		return
	}
	if !slices.Equal(p.availableRecipients.Peek(), avail) {
		// Never silently reroute p.recipient when the active recipient leaves or goes offline;
		// validateActiveRecipient will report unavailability while preserving draft.
		p.availableRecipients.Set(avail)
	}
	if p.participantsRev != nil {
		p.participantsRev.Update(func(n int) int { return n + 1 })
	}
}

func (p *sheet) openInviteParticipantPanel() {
	if p == nil || p.participantPanelOpen == nil {
		return
	}
	if p.inviteError != nil {
		p.inviteError.Set("")
	}
	if p.inviteModelInput != nil && strings.TrimSpace(p.inviteModelInput.Peek()) == "" {
		if curModel := strings.TrimSpace(p.model.Peek()); curModel != "" {
			p.inviteModelInput.Set(curModel)
		}
	}
	if p.inviteScopeInput != nil && p.inviteScopeInput.Peek() == "" {
		p.inviteScopeInput.Set(window.HistoryScopeFromJoin)
	}
	p.participantPanelOpen.Set(true)
}

func (p *sheet) closeInviteParticipantPanel() {
	if p == nil || p.participantPanelOpen == nil {
		return
	}
	p.participantPanelOpen.Set(false)
	if p.inviteError != nil {
		p.inviteError.Set("")
	}
}

func (p *sheet) inviteDisclosurePreviewText() string {
	if p == nil {
		return ""
	}
	scope := window.HistoryScopeFromJoin
	if p.inviteScopeInput != nil && p.inviteScopeInput.Peek() != "" {
		scope = p.inviteScopeInput.Peek()
	}
	scopeText := "仅加入后新增的公共历史（from_join）"
	switch scope {
	case window.HistoryScopeRecent:
		scopeText = fmt.Sprintf("最近 %d 轮公共历史及后续新增记录（recent）", window.DefaultRecentHistoryTurns)
	case window.HistoryScopeAll:
		scopeText = "全部公共历史（按预算裁剪）及后续新增记录（all）"
	}
	caps := "pure-js（无额外宿主能力）"
	if norm := p.boundary.normalize(); len(norm.HostCaps) > 0 {
		caps = strings.Join(norm.HostCaps, ", ")
	}
	if p.boundary.TrustMode {
		caps += " [trust-mode]"
	}
	model := strings.TrimSpace(p.model.Peek())
	if p.inviteModelInput != nil && strings.TrimSpace(p.inviteModelInput.Peek()) != "" {
		model = strings.TrimSpace(p.inviteModelInput.Peek())
	}
	if model == "" {
		model = "(未指定模型)"
	}
	provider := "configured-provider"
	if p.inviteProviderInput != nil && strings.TrimSpace(p.inviteProviderInput.Peek()) != "" {
		provider = strings.TrimSpace(p.inviteProviderInput.Peek())
	}
	return fmt.Sprintf(
		"邀请说明：\n"+
			"· 可见历史范围：%s\n"+
			"· 授予能力：%s\n"+
			"· 目标模型与去向：%s @ %s\n"+
			"· 共享 VM 警告：所有参与者共用同一个活 JavaScript VM，全局变量与 _n 结果对所有人可见，共享 VM 不是保密边界。\n"+
			"· 独立上下文：不会自动复制其他参与者的私有模型上下文，也不会克隆 VM。",
		scopeText, caps, model, provider,
	)
}

func (a *workspace) inviteParticipant(p *sheet, opts window.InviteParticipantOptions) (window.OnboardingDisclosure, error) {
	if p == nil || p.win == nil || p.state.Peek() != stateHot || p.ended.Peek() {
		return window.OnboardingDisclosure{}, fmt.Errorf("窗口未就绪，无法邀请参与者")
	}
	_, disc, err := p.win.InviteParticipant(opts)
	if err != nil {
		if p.inviteError != nil {
			p.inviteError.Set(err.Error())
		}
		return window.OnboardingDisclosure{}, err
	}
	p.syncParticipantsFromWindow()
	if p.inviteError != nil {
		p.inviteError.Set("")
	}
	if p.inviteNameInput != nil {
		p.inviteNameInput.Set("")
	}
	// Record explicit onboarding disclosure in the visible transcript without
	// overwriting the user's draft or changing the active recipient.
	p.number++
	p.beforeTail(&row{
		id:       p.number,
		kind:     "note",
		caption:  "邀请参与者",
		text:     disc.Format(),
		detached: true,
	})
	return disc, nil
}

func (a *workspace) leaveParticipant(p *sheet, name string) error {
	if p == nil || p.win == nil || p.state.Peek() != stateHot || p.ended.Peek() {
		return fmt.Errorf("窗口未就绪，无法移除参与者")
	}
	target := strings.TrimSpace(name)
	if err := p.win.LeaveParticipant(target); err != nil {
		if p.promptNotice != nil {
			p.promptNotice.Set(fmt.Sprintf("移除参与者 %s 失败：%v", target, err))
		}
		return err
	}
	p.syncParticipantsFromWindow()

	wasActive := p.activeRecipient() == target
	note := fmt.Sprintf("参与者 %s 已退出会话。", target)
	if wasActive {
		// NEVER silently reroute active recipient; warn clearly and preserve user draft!
		warn := fmt.Sprintf("参与者 %s 已退出会话；当前收件人仍为 %s（已不可用），未自动改投其他收件人，请手动切换收件人或切回 JS，草稿已保留。", target, target)
		if p.promptNotice != nil {
			p.promptNotice.Set(warn)
		}
		note = warn
	}
	p.number++
	p.beforeTail(&row{
		id:       p.number,
		kind:     "note",
		caption:  "参与者退出",
		text:     note,
		detached: true,
	})
	return nil
}

// takeover initiates safe human takeover on sheet p: immediately revokes any
// pending GUI/backend/subagent approvals, stops subsequent Agent dispatches,
// preserves active user drafts, reports already-occurred side effects and any
// still-running background subagents, and waits up to waitTimeout for safe
// floor release without ever forcibly unlocking a still-busy VM on timeout.
func (a *workspace) takeover(p *sheet, waitTimeout time.Duration) window.TakeoverResult {
	if p == nil {
		return window.TakeoverResult{Released: true}
	}
	subRevoked := a.revokePendingSubagentApprovals(p, "revoked by human takeover")
	if e := p.run.Peek(); e != nil && !e.stopping.Peek() {
		e.stopping.Set(true)
		p.clearAllInteractions()
		e.cancel()
	}
	if p.win == nil {
		return window.TakeoverResult{Released: p.run.Peek() == nil, RevokedApprovals: subRevoked}
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if waitTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, waitTimeout)
		defer cancel()
	}
	res := p.win.Takeover(ctx)
	if subRevoked > res.RevokedApprovals {
		res.RevokedApprovals = subRevoked
	}
	running := a.runningSubagentSummariesForSheet(p)
	if res.StillBusy && p.promptNotice != nil {
		holder := strings.Join(res.FloorHolders, " -> ")
		if holder == "" {
			holder = "执行中参与者"
		}
		notice := fmt.Sprintf("正在安全接管，等待 %s 释放发言权（未强制解锁 VM；如需强制重置请再次点击停止）。", holder)
		if len(running) > 0 {
			notice += " 仍在运行的后台子任务：" + strings.Join(running, "、")
		}
		p.promptNotice.Set(notice)
	} else if p.promptNotice != nil && (len(res.SideEffects) > 0 || len(running) > 0 || res.RevokedApprovals > 0) {
		var parts []string
		if res.RevokedApprovals > 0 {
			parts = append(parts, fmt.Sprintf("已撤销 %d 项待审批", res.RevokedApprovals))
		}
		if len(res.SideEffects) > 0 {
			parts = append(parts, "已发生外部影响："+strings.Join(res.SideEffects, "、"))
		}
		if len(running) > 0 {
			parts = append(parts, "仍在运行的后台子任务："+strings.Join(running, "、"))
		}
		p.promptNotice.Set(strings.Join(parts, "；"))
	}
	return res
}

func (a *workspace) renderParticipantBar(p *sheet) {
	if p == nil || p.availableRecipients == nil {
		return
	}
	ui.DynamicOn(func() string {
		if !p.ai.Get() {
			return ""
		}
		if p.model.Get() == "" && len(p.availableRecipients.Get()) == 0 {
			return ""
		}
		avail := p.availableRecipients.Get()
		panelOpen := p.participantPanelOpen != nil && p.participantPanelOpen.Get()
		rev := 0
		if p.participantsRev != nil {
			rev = p.participantsRev.Get()
		}
		return fmt.Sprintf("%s\x00%t\x00%d\x00%s", p.activeRecipientReactive(), panelOpen, rev, strings.Join(avail, "\x00"))
	}, func(key string) {
		if key == "" {
			return
		}
		avail := p.availableRecipients.Peek()
		cur := p.activeRecipient()
		panelOpen := p.participantPanelOpen != nil && p.participantPanelOpen.Peek()

		ui.Column().Unselectable().Style(s.Width(s.Fill), s.Gap(6), s.Padding(0, 0, 6, 0)).Children(func() {
			ui.Row().Unselectable().Label("收件人选择").Style(s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
				if len(avail) > 1 {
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
						ui.ButtonBase().KeepFocus().Unselectable().Label(lbl).Tooltip("切换到 "+target+"（保留当前草稿，不自动提交；单次可用 @"+target+"）").OnClick(func() {
							_ = p.selectRecipient(target)
							a.c.Post(a.focus)
						}).Style(
							s.Padding(2, 8), s.Radius(999), s.Background(bg),
							s.Hover(s.Background(s.Palette.SurfaceHover)),
						).Children(func() {
							ui.Text(target).Style(s.FontSize(11), s.FontWeight(s.Semibold), fg, s.NoWrap(true))
						})
					}
				}
				if p.win != nil && p.model.Peek() != "" {
					toggleLbl := "邀请参与者"
					if len(avail) > 1 {
						toggleLbl = fmt.Sprintf("参与者 (%d)", len(avail))
					}
					ui.ButtonBase().KeepFocus().Unselectable().Label("管理会话参与者").Tooltip("邀请同窗 Agent 参与者或管理已有参与者（共享同一活 JS VM）").OnClick(func() {
						if panelOpen {
							p.closeInviteParticipantPanel()
						} else {
							p.openInviteParticipantPanel()
						}
					}).Style(
						s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(4),
						s.Padding(2, 8), s.Radius(999), s.Background(side),
						s.BorderWidth(1), s.BorderColor(s.Palette.Border),
						s.Hover(s.Background(s.Palette.SurfaceHover)),
					).Children(func() {
						ui.Icon(icon.Must("users")).Style(s.Width(11), s.Height(11), muted)
						ui.Text(toggleLbl).Style(s.FontSize(11), muted, s.NoWrap(true))
					})
				}
			})

			if panelOpen {
				a.renderParticipantPanel(p)
			}
		})
	})
}

func (a *workspace) renderParticipantPanel(p *sheet) {
	if p == nil || p.win == nil {
		return
	}
	participants := p.win.Participants()
	curRec := p.activeRecipient()

	ui.Column().Unselectable().Label("会话参与者管理").Style(
		s.Width(s.Fill), s.Padding(12, 14), s.Gap(10),
		s.Background(side), s.Radius(8),
		s.BorderWidth(1), s.BorderColor(s.Palette.Border),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Icon(icon.Must("users")).Style(s.Width(14), s.Height(14), s.TextColor(pink))
			ui.Text("会话内参与者 · 共享活 VM / 独立模型上下文").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.Spacer()
			action("x", "关闭参与者面板", "", func() {
				p.closeInviteParticipantPanel()
				a.c.Post(a.focus)
			}).KeepFocus().Unselectable()
		})

		// Active participant list with leave actions for invited agents.
		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			for _, st := range participants {
				part := st
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Padding(4, 8), s.Radius(6), s.Background(surface)).Children(func() {
					ui.Text(part.Name).Style(s.Font(mono), s.FontSize(12), s.FontWeight(s.Semibold))
					kindLabel := part.Kind
					if part.Kind == "agent" {
						if part.Primary {
							kindLabel = "主 Agent"
						} else {
							kindLabel = "已邀请"
						}
					} else {
						kindLabel = "人类"
					}
					kit.Chip(kindLabel, ink)
					if part.Kind == "agent" && part.Name == curRec {
						kit.Chip("默认收件人", pink)
					}
					if part.Model != "" {
						info := part.Model
						if part.Provider != "" {
							info += " @ " + part.Provider
						}
						ui.Text(info).Style(muted, s.FontSize(11))
					}
					if part.Kind == "agent" {
						ui.Text(fmt.Sprintf("ctx=%d · #%d", part.ContextMessages, part.LastSeenTurn)).Style(muted, s.Font(mono), s.FontSize(11))
					}
					if !part.Available {
						reason := part.OfflineReason
						if reason == "" {
							reason = "不可用"
						}
						kit.Chip(reason, s.Palette.Warning)
					}
					ui.Spacer()
					if part.Kind == "agent" && !part.Primary {
						ui.Button("退出").KeepFocus().Label("移除参与者 "+part.Name).OnClick(func() {
							_ = a.leaveParticipant(p, part.Name)
						}).Style(s.FontSize(11), s.Padding(2, 8))
					}
				})
			}
		})

		ui.Divider()

		// Invite form + explicit Onboarding Disclosure preview.
		ui.Text("邀请新参与者（支持单次 @名称 提问或切换默认收件人）").Style(s.FontSize(12), s.FontWeight(s.Semibold))
		ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Wrap(true)).Children(func() {
			ui.TextInput(p.inviteNameInput).Placeholder("名称（如 gemini / deepseek）").Label("参与者名称").Style(s.Grow(1), s.MinWidth(140))
			ui.TextInput(p.inviteModelInput).Placeholder("模型（留空沿用当前模型）").Label("目标模型").Style(s.Grow(1), s.MinWidth(140))
			ui.TextInput(p.inviteProviderInput).Placeholder("提供方（可选）").Label("模型提供方").Style(s.Grow(1), s.MinWidth(120))
		})

		ui.DynamicOn(func() window.HistoryScope {
			if p.inviteScopeInput == nil {
				return window.HistoryScopeFromJoin
			}
			return p.inviteScopeInput.Get()
		}, func(curScope window.HistoryScope) {
			ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
				ui.Text("可见历史").Style(muted, s.FontSize(11))
				scopes := []struct {
					val   window.HistoryScope
					label string
				}{
					{window.HistoryScopeFromJoin, "仅加入后"},
					{window.HistoryScopeRecent, "最近 10 轮"},
					{window.HistoryScopeAll, "全部公共历史"},
				}
				for _, sc := range scopes {
					item := sc
					bg := surface
					fg := muted
					if curScope == item.val {
						bg = ink.Alpha(0.14)
						fg = s.TextColor(pink)
					}
					ui.ButtonBase().KeepFocus().Label("历史范围 "+item.label).OnClick(func() {
						if p.inviteScopeInput != nil {
							p.inviteScopeInput.Set(item.val)
						}
					}).Style(s.Padding(2, 8), s.Radius(999), s.Background(bg)).Children(func() {
						ui.Text(item.label).Style(s.FontSize(11), fg)
					})
				}
			})
		})

		ui.Text(func() string {
			if p.inviteModelInput != nil {
				_ = p.inviteModelInput.Get()
			}
			if p.inviteProviderInput != nil {
				_ = p.inviteProviderInput.Get()
			}
			if p.inviteScopeInput != nil {
				_ = p.inviteScopeInput.Get()
			}
			return p.inviteDisclosurePreviewText()
		}).Style(muted, s.FontSize(11), s.LineHeight(1.45), s.Padding(8, 10), s.Background(surface), s.Radius(6))

		ui.DynamicOn(func() string {
			if p.inviteError == nil {
				return ""
			}
			return p.inviteError.Get()
		}, func(errText string) {
			if strings.TrimSpace(errText) == "" {
				return
			}
			ui.Text(errText).Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
		})

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Spacer()
			ui.Button("关闭").KeepFocus().OnClick(func() {
				p.closeInviteParticipantPanel()
				a.c.Post(a.focus)
			})
			ui.PrimaryButton("确认邀请").KeepFocus().OnClick(func() {
				name := ""
				if p.inviteNameInput != nil {
					name = strings.TrimSpace(p.inviteNameInput.Peek())
				}
				model := ""
				if p.inviteModelInput != nil {
					model = strings.TrimSpace(p.inviteModelInput.Peek())
				}
				provider := ""
				if p.inviteProviderInput != nil {
					provider = strings.TrimSpace(p.inviteProviderInput.Peek())
				}
				scope := window.HistoryScopeFromJoin
				if p.inviteScopeInput != nil && p.inviteScopeInput.Peek() != "" {
					scope = p.inviteScopeInput.Peek()
				}
				if _, err := a.inviteParticipant(p, window.InviteParticipantOptions{
					Name:         name,
					Model:        model,
					Provider:     provider,
					HistoryScope: scope,
				}); err == nil {
					p.closeInviteParticipantPanel()
					a.c.Post(a.focus)
				}
			})
		})
	})
}

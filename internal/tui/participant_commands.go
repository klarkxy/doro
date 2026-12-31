package tui

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/klarkxy/doro/internal/console"
)

// ParticipantController defines the in-session multi-participant contract
// automatically satisfied by *window.Window (and mockable in TUI tests without
// introducing a tui -> window import cycle).
type ParticipantController interface {
	InviteParticipantSummary(name, model, provider, scope string, recentTurns int) (string, error)
	LeaveParticipant(name string) error
	ParticipantsSummary() string
	SetDefaultRecipient(name string) error
	AvailableRecipients() []string
	ValidateRecipient(name string) (bool, string)
}

// TakeoverController is optionally implemented by WindowBackend (including
// *window.Window) to execute safe human takeover: stopping subsequent Agent
// actions, revoking pending approvals, and waiting for safe floor release
// without forcibly unlocking a still-busy VM on timeout.
type TakeoverController interface {
	TakeoverStatus(ctx context.Context) (wasBusy, released, stillBusy, preservedVM bool, revoked int, holders, sideEffects []string)
}

// TakeoverOutcome reports the result of (*TUI).Takeover(ctx).
type TakeoverOutcome struct {
	WasBusy          bool
	Released         bool
	StillBusy        bool
	PreservedVM      bool
	RevokedApprovals int
	FloorHolders     []string
	SideEffects      []string
	RunningSubagents []string
}

func (t *TUI) participantController() ParticipantController {
	if t == nil {
		return nil
	}
	if t.cfg.Participants != nil {
		return t.cfg.Participants
	}
	if pc, ok := t.cfg.Backend.(ParticipantController); ok {
		return pc
	}
	return nil
}

func (t *TUI) takeoverController() TakeoverController {
	if t == nil {
		return nil
	}
	if t.cfg.Takeover != nil {
		return t.cfg.Takeover
	}
	if tc, ok := t.cfg.Backend.(TakeoverController); ok {
		return tc
	}
	return nil
}

var ignoredTUIAtMentionTags = map[string]bool{
	"param":                    true,
	"returns":                  true,
	"return":                   true,
	"type":                     true,
	"typedef":                  true,
	"callback":                 true,
	"template":                 true,
	"deprecated":               true,
	"todo":                     true,
	"fixme":                    true,
	"note":                     true,
	"example":                  true,
	"see":                      true,
	"throws":                   true,
	"throw":                    true,
	"author":                   true,
	"link":                     true,
	"description":              true,
	"desc":                     true,
	"version":                  true,
	"license":                  true,
	"since":                    true,
	"class":                    true,
	"constructor":              true,
	"property":                 true,
	"prop":                     true,
	"override":                 true,
	"readonly":                 true,
	"namespace":                true,
	"extends":                  true,
	"augments":                 true,
	"implements":               true,
	"private":                  true,
	"public":                   true,
	"protected":                true,
	"internal":                 true,
	"memberof":                 true,
	"member":                   true,
	"default":                  true,
	"defaultvalue":             true,
	"global":                   true,
	"ignore":                   true,
	"suppress":                 true,
	"file":                     true,
	"fileoverview":             true,
	"module":                   true,
	"exports":                  true,
	"function":                 true,
	"func":                     true,
	"method":                   true,
	"var":                      true,
	"const":                    true,
	"enum":                     true,
	"interface":                true,
	"mixin":                    true,
	"mixes":                    true,
	"borrows":                  true,
	"fires":                    true,
	"emits":                    true,
	"listens":                  true,
	"event":                    true,
	"summary":                  true,
	"async":                    true,
	"generator":                true,
	"yields":                   true,
	"this":                     true,
	"abstract":                 true,
	"virtual":                  true,
	"static":                   true,
	"access":                   true,
	"alias":                    true,
	"lends":                    true,
	"requires":                 true,
	"tutorial":                 true,
	"variation":                true,
	"copyright":                true,
	"preserve":                 true,
	"ts-ignore":                true,
	"ts-expect-error":          true,
	"ts-nocheck":               true,
	"ts-check":                 true,
	"eslint-disable":           true,
	"eslint-enable":            true,
	"eslint-disable-next":      true,
	"eslint-disable-line":      true,
	"eslint-disable-next-line": true,
	"jsx":                      true,
	"jsxfrag":                  true,
	"jsxruntime":               true,
	"jsximportsource":          true,
}

func parseTUIAtMentionRaw(text string) (target, body string, ok bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "@") || len(trimmed) < 2 {
		return "", text, false
	}
	rest := trimmed[1:]
	end := 0
	for i, r := range rest {
		if unicode.IsSpace(r) {
			break
		}
		end = i + len(string(r))
	}
	if end == 0 {
		return "", text, false
	}
	candidate := strings.TrimRight(rest[:end], ":：,，")
	if candidate == "" {
		return "", text, false
	}
	for i, r := range candidate {
		if i == 0 && !unicode.IsLetter(r) {
			return "", text, false
		}
		if i > 0 && !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return "", text, false
		}
	}
	return candidate, strings.TrimSpace(rest[end:]), true
}

func parseTUIAtMention(text string) (target, body string, hasMention bool) {
	candidate, body, ok := parseTUIAtMentionRaw(text)
	if !ok || ignoredTUIAtMentionTags[strings.ToLower(candidate)] {
		return "", text, false
	}
	return candidate, body, true
}

func (t *TUI) hasInvitedSecondParticipantLocked() bool {
	if pc := t.participantController(); pc != nil {
		if len(pc.AvailableRecipients()) > 1 {
			return true
		}
		if summary := pc.ParticipantsSummary(); strings.Contains(summary, "[agent/invited]") {
			return true
		}
		return false
	}
	if t.cfg.AvailableRecipients != nil && len(t.cfg.AvailableRecipients()) > 1 {
		return true
	}
	return false
}

func parseInviteCommandArgs(raw string) (name, model, provider, scope string, recentTurns int, err error) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return "", "", "", "", 0, fmt.Errorf("用法：.invite <name> [model=<m>] [provider=<p>] [scope=from_join|recent|all] [recent=<n>]")
	}
	name = fields[0]
	for _, tok := range fields[1:] {
		if k, v, hasEq := strings.Cut(tok, "="); hasEq {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "model":
				model = strings.TrimSpace(v)
			case "provider":
				provider = strings.TrimSpace(v)
			case "scope", "history", "history_scope":
				scope = strings.TrimSpace(v)
			case "recent", "recent_turns":
				n, convErr := strconv.Atoi(strings.TrimSpace(v))
				if convErr != nil || n <= 0 {
					return "", "", "", "", 0, fmt.Errorf("无效的 recent 参数 %q（需要正整数）", v)
				}
				recentTurns = n
			default:
				return "", "", "", "", 0, fmt.Errorf("不支持的 .invite 选项 %q（支持 model/provider/scope/recent）", k)
			}
			continue
		}
		if model == "" {
			model = tok
		} else {
			return "", "", "", "", 0, fmt.Errorf("无法识别的 .invite 参数 %q", tok)
		}
	}
	return name, model, provider, scope, recentTurns, nil
}

func (t *TUI) handleInviteCommand(depth int, rawArgs string) error {
	pc := t.participantController()
	if pc == nil {
		return t.consumer.Consume(console.WindowEvent{
			Type:       console.EventSystemNotice,
			FloorDepth: depth,
			Notice:     "当前后端不支持会话内邀请参与者。",
		})
	}
	name, model, provider, scope, recentTurns, err := parseInviteCommandArgs(rawArgs)
	if err != nil {
		return t.consumer.Consume(console.WindowEvent{
			Type:       console.EventSystemNotice,
			FloorDepth: depth,
			Notice:     err.Error(),
		})
	}
	disclosure, err := pc.InviteParticipantSummary(name, model, provider, scope, recentTurns)
	if err != nil {
		return t.consumer.Consume(console.WindowEvent{
			Type:       console.EventSystemNotice,
			FloorDepth: depth,
			Notice:     fmt.Sprintf("邀请参与者 %s 失败：%v", name, err),
		})
	}
	return t.consumer.Consume(console.WindowEvent{
		Type:       console.EventSystemNotice,
		FloorDepth: depth,
		Notice:     disclosure,
	})
}

func (t *TUI) handleParticipantsCommand(depth int) error {
	if pc := t.participantController(); pc != nil {
		return t.consumer.Consume(console.WindowEvent{
			Type:       console.EventSystemNotice,
			FloorDepth: depth,
			Notice:     pc.ParticipantsSummary(),
		})
	}
	t.inputMu.Lock()
	cur := console.NormalizeRecipient(t.recipient)
	t.inputMu.Unlock()
	var avail []string
	if t.cfg.AvailableRecipients != nil {
		avail = t.cfg.AvailableRecipients()
	} else if t.cfg.HasModel {
		avail = []string{console.DefaultAgentRecipient}
	}
	var b strings.Builder
	b.WriteString("当前会话参与者：")
	fmt.Fprintf(&b, "\n  %s [human]", t.actor)
	for _, name := range avail {
		marker := "  "
		if name == cur {
			marker = "* "
		}
		fmt.Fprintf(&b, "\n%s%s [agent]", marker, name)
	}
	return t.consumer.Consume(console.WindowEvent{
		Type:       console.EventSystemNotice,
		FloorDepth: depth,
		Notice:     b.String(),
	})
}

func (t *TUI) handleLeaveCommand(depth int, rawTarget string) error {
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return t.consumer.Consume(console.WindowEvent{
			Type:       console.EventSystemNotice,
			FloorDepth: depth,
			Notice:     "用法：.leave <name>",
		})
	}
	pc := t.participantController()
	if pc == nil {
		return t.consumer.Consume(console.WindowEvent{
			Type:       console.EventSystemNotice,
			FloorDepth: depth,
			Notice:     "当前后端不支持移除会话参与者。",
		})
	}
	if err := pc.LeaveParticipant(target); err != nil {
		return t.consumer.Consume(console.WindowEvent{
			Type:       console.EventSystemNotice,
			FloorDepth: depth,
			Notice:     fmt.Sprintf("移除参与者 %s 失败：%v", target, err),
		})
	}
	t.inputMu.Lock()
	activeRec := console.NormalizeRecipient(t.recipient)
	t.inputMu.Unlock()

	notice := fmt.Sprintf("参与者 %s 已退出会话。", target)
	if activeRec == target {
		// NEVER silently reroute to another participant; keep activeRec and any drafts intact.
		notice = fmt.Sprintf(
			"参与者 %s 已退出会话；当前收件人仍为 %s（已不可用），未自动改投其他收件人，请使用 .to <name> 或 .mode js 切换，草稿已保留。",
			target, target,
		)
	}
	return t.consumer.Consume(console.WindowEvent{
		Type:       console.EventSystemNotice,
		FloorDepth: depth,
		Notice:     notice,
	})
}

// Takeover requests safe human takeover: preserves active user drafts, stops
// subsequent Agent actions/dispatches, revokes pending approvals for the
// interrupted run, and waits up to ctx for safe floor release without ever
// forcibly unlocking a still-busy VM on timeout.
func (t *TUI) Takeover(ctx context.Context) TakeoverOutcome {
	if t == nil {
		return TakeoverOutcome{Released: true}
	}
	t.snapshotActiveDraft()
	if tc := t.takeoverController(); tc != nil {
		wasBusy, released, stillBusy, preservedVM, revoked, holders, sideEffects := tc.TakeoverStatus(ctx)
		runningSubagents := t.runningSubagentSummaries()
		out := TakeoverOutcome{
			WasBusy:          wasBusy,
			Released:         released,
			StillBusy:        stillBusy,
			PreservedVM:      preservedVM,
			RevokedApprovals: revoked,
			FloorHolders:     slices.Clone(holders),
			SideEffects:      slices.Clone(sideEffects),
			RunningSubagents: slices.Clone(runningSubagents),
		}
		if stillBusy {
			holderText := strings.Join(holders, " -> ")
			if holderText == "" {
				holderText = "未知参与者"
			}
			msg := fmt.Sprintf("正在安全接管，仍在等待执行环境安全释放发言权（当前持有：%s），未强制解锁 VM；请等待释放或显式硬重置。", holderText)
			if len(runningSubagents) > 0 {
				msg += " 仍在运行的后台子任务：" + strings.Join(runningSubagents, ", ")
			}
			_ = t.consumer.Consume(console.WindowEvent{
				Type:   console.EventSystemNotice,
				Notice: msg,
			})
		} else if wasBusy || revoked > 0 || len(sideEffects) > 0 || len(runningSubagents) > 0 {
			var parts []string
			if preservedVM {
				parts = append(parts, "已安全接管，执行环境与已有变量已保留，草稿未覆写")
			} else {
				parts = append(parts, "已接管，执行环境已关闭")
			}
			if revoked > 0 {
				parts = append(parts, fmt.Sprintf("已撤销 %d 项待审批", revoked))
			}
			if len(sideEffects) > 0 {
				parts = append(parts, "中断前已发生外部影响："+strings.Join(sideEffects, "; "))
			}
			if len(runningSubagents) > 0 {
				parts = append(parts, "仍在运行的后台子任务："+strings.Join(runningSubagents, ", "))
			}
			_ = t.consumer.Consume(console.WindowEvent{
				Type:   console.EventSystemNotice,
				Notice: strings.Join(parts, "；"),
			})
		}
		return out
	}

	// Fallback when backend does not implement TakeoverController: soft interrupt only.
	action := t.interrupts.SoftInterruptNoTimer()
	runningSubagents := t.runningSubagentSummaries()
	return TakeoverOutcome{
		WasBusy:          action == InterruptSoft,
		Released:         action != InterruptSoft,
		RunningSubagents: slices.Clone(runningSubagents),
	}
}

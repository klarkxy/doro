package agent

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/llm"
)

// MinMaxStepsForReminder is the minimum MaxSteps budget required to activate
// near-MaxSteps convergence soft reminders and final-step wrap-up.
const MinMaxStepsForReminder = 4

const (
	maxTimeSoftWindow  = 30 * time.Second
	maxTimeFinalWindow = 10 * time.Second

	tokenSoftRemainingPercent  = 20
	tokenFinalRemainingPercent = 10

	// minAnthropicThinkingMaxTokens keeps clamped MaxTokens strictly above
	// Anthropic's 1024-token minimum thinking budget while leaving headroom
	// for a concise final answer (1024 thinking + 256 text).
	minAnthropicThinkingMaxTokens = 1280
)

// Budget constrains a single RunTurn execution across model steps, tool calls,
// reported token usage, and wall-clock duration. Zero values mean unlimited.
type Budget struct {
	MaxSteps       int
	MaxToolCalls   int
	MaxTotalTokens int64
	MaxDuration    time.Duration
}

func (b Budget) effectiveMaxSteps() int {
	if b.MaxSteps <= 0 {
		return 0
	}
	return b.MaxSteps
}

// limitReminderThreshold returns how many remaining steps (inclusive of the
// current step) trigger near-MaxSteps convergence reminders. Returns 0 when
// MaxSteps is unlimited or below MinMaxStepsForReminder.
func limitReminderThreshold(maxSteps int) int {
	if maxSteps < MinMaxStepsForReminder {
		return 0
	}
	if maxSteps >= 6 {
		return 3
	}
	return 2
}

// buildLimitReminder constructs the step-limit convergence reminder or final-step
// wrap-up event for upcoming 1-indexed stepNum when maxSteps >= MinMaxStepsForReminder
// and remaining steps are within the reminder threshold.
func buildLimitReminder(stepNum, maxSteps int) (LimitReminderEvent, bool) {
	threshold := limitReminderThreshold(maxSteps)
	if threshold == 0 || stepNum <= 0 || stepNum > maxSteps {
		return LimitReminderEvent{}, false
	}
	remaining := maxSteps - stepNum + 1
	if remaining > threshold {
		return LimitReminderEvent{}, false
	}
	if remaining == 1 {
		return LimitReminderEvent{
			Reason:         LimitReminderReasonStepLimit,
			Reasons:        []string{LimitReminderReasonStepLimit},
			Step:           stepNum,
			MaxSteps:       maxSteps,
			RemainingSteps: 1,
			FinalStep:      true,
			ToolsDisabled:  true,
			Message: fmt.Sprintf(
				"[System budget notice] This is the final step (%d of %d) and tools are now disabled. Do not attempt to call any tools. Produce your concise, complete final answer now based on all evidence gathered so far, clearly noting anything that remained unverified.",
				stepNum, maxSteps,
			),
		}, true
	}
	if remaining == 2 {
		return LimitReminderEvent{
			Reason:         LimitReminderReasonStepLimit,
			Reasons:        []string{LimitReminderReasonStepLimit},
			Step:           stepNum,
			MaxSteps:       maxSteps,
			RemainingSteps: remaining,
			FinalStep:      false,
			ToolsDisabled:  false,
			Message: fmt.Sprintf(
				"[System budget notice] You have 2 steps remaining (step %d of %d; this is the last step with tools enabled, and the final step will have tools disabled). Stop further exploration and synthesize your final answer from the evidence already gathered. Only run a tool if one last verification is strictly necessary.",
				stepNum, maxSteps,
			),
		}, true
	}
	return LimitReminderEvent{
		Reason:         LimitReminderReasonStepLimit,
		Reasons:        []string{LimitReminderReasonStepLimit},
		Step:           stepNum,
		MaxSteps:       maxSteps,
		RemainingSteps: remaining,
		FinalStep:      false,
		ToolsDisabled:  false,
		Message: fmt.Sprintf(
			"[System budget notice] You have %d steps remaining (step %d of %d, and the final step will have tools disabled). Stop further exploration and synthesize your final answer from the evidence already gathered. Only run a tool if one last verification is strictly necessary.",
			remaining, stepNum, maxSteps,
		),
	}, true
}

func durationPercent(d time.Duration, pct int64) time.Duration {
	if d <= 0 || pct <= 0 {
		return 0
	}
	return (d/100)*time.Duration(pct) + ((d%100)*time.Duration(pct))/100
}

// timeLimitWindows computes the soft wrap-up window min(30s, MaxDuration*15%)
// and final-answer window min(10s, MaxDuration*5%) for a positive MaxDuration.
func timeLimitWindows(maxDuration time.Duration) (softWindow, finalWindow time.Duration) {
	if maxDuration <= 0 {
		return 0, 0
	}
	softWindow = min(maxTimeSoftWindow, durationPercent(maxDuration, 15))
	finalWindow = min(maxTimeFinalWindow, durationPercent(maxDuration, 5))
	if finalWindow > softWindow {
		finalWindow = softWindow
	}
	return softWindow, finalWindow
}

func formatBudgetDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d >= time.Second {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Millisecond).String()
}

// buildTimeLimitReminder constructs a time_limit reminder when remaining
// duration enters the soft wrap-up window or final-answer window.
func buildTimeLimitReminder(stepNum int, maxDuration, remaining time.Duration) (LimitReminderEvent, bool) {
	if maxDuration <= 0 || remaining <= 0 || stepNum <= 0 {
		return LimitReminderEvent{}, false
	}
	softWindow, finalWindow := timeLimitWindows(maxDuration)
	if softWindow <= 0 || remaining > softWindow {
		return LimitReminderEvent{}, false
	}
	remMs := remaining.Milliseconds()
	if remMs == 0 {
		remMs = 1
	}
	maxMs := maxDuration.Milliseconds()
	if maxMs == 0 {
		maxMs = 1
	}
	if remaining <= finalWindow {
		return LimitReminderEvent{
			Reason:              LimitReminderReasonTimeLimit,
			Reasons:             []string{LimitReminderReasonTimeLimit},
			Step:                stepNum,
			MaxDurationMs:       maxMs,
			RemainingDurationMs: &remMs,
			FinalStep:           true,
			ToolsDisabled:       true,
			Message: fmt.Sprintf(
				"[System budget notice] Time budget is nearly exhausted (%s remaining of %s) and tools are now disabled. Do not attempt to call any tools. Produce your concise, complete final answer now based on all evidence gathered so far, clearly noting anything that remained unverified.",
				formatBudgetDuration(remaining), formatBudgetDuration(maxDuration),
			),
		}, true
	}
	return LimitReminderEvent{
		Reason:              LimitReminderReasonTimeLimit,
		Reasons:             []string{LimitReminderReasonTimeLimit},
		Step:                stepNum,
		MaxDurationMs:       maxMs,
		RemainingDurationMs: &remMs,
		FinalStep:           false,
		ToolsDisabled:       false,
		Message: fmt.Sprintf(
			"[System budget notice] Time budget is running low (%s remaining of %s; tools will be disabled once the final wrap-up window is reached). Stop further exploration and synthesize your final answer from the evidence already gathered.",
			formatBudgetDuration(remaining), formatBudgetDuration(maxDuration),
		),
	}, true
}

func int64Percent(v, pct int64) int64 {
	if v <= 0 || pct <= 0 {
		return 0
	}
	return (v/100)*pct + ((v%100)*pct)/100
}

func isInTokenConvergenceWindow(maxTotalTokens, usedTokens int64) bool {
	if maxTotalTokens <= 0 || usedTokens <= 0 || usedTokens >= maxTotalTokens {
		return false
	}
	remaining := maxTotalTokens - usedTokens
	softThreshold := max(int64(1), int64Percent(maxTotalTokens, tokenSoftRemainingPercent))
	return remaining <= softThreshold
}

// buildTokenLimitReminder constructs a token_limit reminder when cumulative
// reported token usage approaches Budget.MaxTotalTokens.
func buildTokenLimitReminder(stepNum int, maxTotalTokens, usedTokens int64, cov *UsageCoverage) (LimitReminderEvent, bool) {
	if !isInTokenConvergenceWindow(maxTotalTokens, usedTokens) || stepNum <= 0 {
		return LimitReminderEvent{}, false
	}
	remaining := maxTotalTokens - usedTokens
	finalThreshold := max(int64(1), int64Percent(maxTotalTokens, tokenFinalRemainingPercent))

	var covCopy *UsageCoverage
	var covNote string
	if cov != nil {
		c := *cov
		covCopy = &c
		if cov.Status == UsageCoveragePartial {
			covNote = fmt.Sprintf(" (usage reported on %d/%d prior steps)", cov.ReportedSteps, cov.TotalSteps)
		}
	}

	if remaining <= finalThreshold {
		return LimitReminderEvent{
			Reason:          LimitReminderReasonTokenLimit,
			Reasons:         []string{LimitReminderReasonTokenLimit},
			Step:            stepNum,
			MaxTotalTokens:  maxTotalTokens,
			UsedTokens:      usedTokens,
			RemainingTokens: &remaining,
			UsageCoverage:   covCopy,
			FinalStep:       true,
			ToolsDisabled:   true,
			Message: fmt.Sprintf(
				"[System budget notice] Token budget is nearly exhausted (%d remaining of %d total tokens, %d used%s) and tools are now disabled. Do not attempt to call any tools. Produce your concise, complete final answer now based on all evidence gathered so far, clearly noting anything that remained unverified.",
				remaining, maxTotalTokens, usedTokens, covNote,
			),
		}, true
	}
	return LimitReminderEvent{
		Reason:          LimitReminderReasonTokenLimit,
		Reasons:         []string{LimitReminderReasonTokenLimit},
		Step:            stepNum,
		MaxTotalTokens:  maxTotalTokens,
		UsedTokens:      usedTokens,
		RemainingTokens: &remaining,
		UsageCoverage:   covCopy,
		FinalStep:       false,
		ToolsDisabled:   false,
		Message: fmt.Sprintf(
			"[System budget notice] Token budget is running low (%d remaining of %d total tokens, %d used%s; tools will be disabled once the final wrap-up window is reached). Stop further exploration and synthesize your final answer from the evidence already gathered.",
			remaining, maxTotalTokens, usedTokens, covNote,
		),
	}, true
}

// clampStepMaxTokens clamps per-request MaxTokens down to the remaining
// cumulative token budget when feasible, while keeping Budget.MaxTotalTokens
// independent from Config.MaxTokens and Capabilities.ContextWindow, respecting
// protocol thinking-budget floors (e.g. Anthropic's 1024-token minimum) and
// avoiding out-of-range synthesized MaxTokens when MaxOutputTokens is unknown.
func clampStepMaxTokens(
	configuredMaxTokens int,
	remainingTokens int64,
	capMaxOutput int,
	contextWindow int,
	proto llm.Protocol,
	effort llm.ReasoningEffort,
	inTokenConvergence bool,
) int {
	if remainingTokens <= 0 {
		return configuredMaxTokens
	}
	minFloor := 1
	if llm.NormalizeProtocol(proto) == llm.ProtocolAnthropic && effort.Effective().IsActive() {
		minFloor = minAnthropicThinkingMaxTokens
	}
	rem := int(min(remainingTokens, int64(math.MaxInt)))

	if configuredMaxTokens > 0 {
		if rem >= configuredMaxTokens {
			return configuredMaxTokens
		}
		if rem < minFloor {
			if minFloor < configuredMaxTokens {
				return minFloor
			}
			return configuredMaxTokens
		}
		return rem
	}

	if !inTokenConvergence {
		return 0
	}

	upperBound := capMaxOutput
	if upperBound <= 0 {
		upperBound = defaultReservedOutputTokens
		if contextWindow > 0 && contextWindow/4 > 0 && contextWindow/4 < upperBound {
			upperBound = contextWindow / 4
		}
	}
	clamped := rem
	if upperBound > 0 && clamped > upperBound {
		clamped = upperBound
	}
	if clamped < minFloor {
		if upperBound > 0 && minFloor > upperBound {
			return 0
		}
		return minFloor
	}
	return clamped
}

func limitReasonOrder(reason string) int {
	switch reason {
	case LimitReminderReasonStepLimit:
		return 0
	case LimitReminderReasonTimeLimit:
		return 1
	case LimitReminderReasonTokenLimit:
		return 2
	case LimitReminderReasonContextLimit:
		return 3
	default:
		return 4
	}
}

func formatMergedTriggerDetail(ev LimitReminderEvent) string {
	switch ev.Reason {
	case LimitReminderReasonStepLimit:
		if ev.FinalStep {
			return fmt.Sprintf("step_limit: final step (%d of %d)", ev.Step, ev.MaxSteps)
		}
		return fmt.Sprintf("step_limit: %d steps remaining (step %d of %d)", ev.RemainingSteps, ev.Step, ev.MaxSteps)
	case LimitReminderReasonTimeLimit:
		var remMs int64
		if ev.RemainingDurationMs != nil {
			remMs = *ev.RemainingDurationMs
		}
		return fmt.Sprintf("time_limit: %s remaining of %s",
			formatBudgetDuration(time.Duration(remMs)*time.Millisecond),
			formatBudgetDuration(time.Duration(ev.MaxDurationMs)*time.Millisecond),
		)
	case LimitReminderReasonTokenLimit:
		var rem int64
		if ev.RemainingTokens != nil {
			rem = *ev.RemainingTokens
		}
		covSuffix := ""
		if ev.UsageCoverage != nil && ev.UsageCoverage.Status == UsageCoveragePartial {
			covSuffix = fmt.Sprintf(", usage reported on %d/%d prior steps", ev.UsageCoverage.ReportedSteps, ev.UsageCoverage.TotalSteps)
		}
		return fmt.Sprintf("token_limit: %d remaining of %d total tokens (%d used%s)", rem, ev.MaxTotalTokens, ev.UsedTokens, covSuffix)
	case LimitReminderReasonContextLimit:
		if ev.ContextOccupancy != nil {
			pct := int(math.Round(ev.ContextOccupancy.Ratio * 100))
			return fmt.Sprintf("context_limit: ~%d%% context occupancy (%d / %d available tokens, window %d)",
				pct, ev.ContextOccupancy.EstimatedTokens, ev.ContextOccupancy.AvailableWindow, ev.ContextOccupancy.ContextWindow)
		}
		return "context_limit: context window occupancy is high"
	default:
		return ev.Message
	}
}

// mergeLimitReminders combines one or more triggered limits on the same step
// into a single unified LimitReminderEvent using the strictest convergence
// policy (if any trigger enters its final-answer window, FinalStep and
// ToolsDisabled are set to true).
func mergeLimitReminders(stepNum int, triggers []LimitReminderEvent) (LimitReminderEvent, bool) {
	if len(triggers) == 0 {
		return LimitReminderEvent{}, false
	}
	if len(triggers) == 1 {
		ev := triggers[0]
		if ev.Step == 0 {
			ev.Step = stepNum
		}
		if len(ev.Reasons) == 0 && ev.Reason != "" {
			ev.Reasons = []string{ev.Reason}
		}
		return ev, true
	}

	// Sort into canonical order (step_limit, time_limit, token_limit, context_limit)
	// and deduplicate by Reason.
	ordered := make([]LimitReminderEvent, 0, len(triggers))
	for _, t := range triggers {
		ordered = append(ordered, t)
	}
	for i := 1; i < len(ordered); i++ {
		for j := i; j > 0 && limitReasonOrder(ordered[j].Reason) < limitReasonOrder(ordered[j-1].Reason); j-- {
			ordered[j], ordered[j-1] = ordered[j-1], ordered[j]
		}
	}

	merged := LimitReminderEvent{
		Step: stepNum,
	}
	seen := make(map[string]bool, len(ordered))
	var details []string
	var primaryFinalReason string

	for _, t := range ordered {
		if t.Reason != "" {
			if seen[t.Reason] {
				continue
			}
			seen[t.Reason] = true
			merged.Reasons = append(merged.Reasons, t.Reason)
			if merged.Reason == "" {
				merged.Reason = t.Reason
			}
		}
		if t.FinalStep {
			merged.FinalStep = true
			if primaryFinalReason == "" && t.Reason != "" {
				primaryFinalReason = t.Reason
			}
		}
		if t.ToolsDisabled {
			merged.ToolsDisabled = true
			if primaryFinalReason == "" && t.Reason != "" {
				primaryFinalReason = t.Reason
			}
		}
		if t.MaxSteps > 0 {
			merged.MaxSteps = t.MaxSteps
			merged.RemainingSteps = t.RemainingSteps
		}
		if t.MaxDurationMs > 0 {
			merged.MaxDurationMs = t.MaxDurationMs
		}
		if t.RemainingDurationMs != nil {
			v := *t.RemainingDurationMs
			merged.RemainingDurationMs = &v
		}
		if t.MaxTotalTokens > 0 {
			merged.MaxTotalTokens = t.MaxTotalTokens
			merged.UsedTokens = t.UsedTokens
		}
		if t.RemainingTokens != nil {
			v := *t.RemainingTokens
			merged.RemainingTokens = &v
		}
		if t.UsageCoverage != nil {
			cp := *t.UsageCoverage
			merged.UsageCoverage = &cp
		}
		if t.ContextOccupancy != nil {
			cp := *t.ContextOccupancy
			merged.ContextOccupancy = &cp
		}
		details = append(details, "- "+formatMergedTriggerDetail(t))
	}

	// Prefer the strictest trigger (one that entered final-answer / tools-disabled)
	// as the primary Reason so consumers inspecting Reason see the binding constraint.
	if primaryFinalReason != "" {
		merged.Reason = primaryFinalReason
	}

	reasonList := strings.Join(merged.Reasons, ", ")
	if merged.FinalStep || merged.ToolsDisabled {
		merged.Message = fmt.Sprintf(
			"[System budget notice] Multiple limits reached (%s) and tools are now disabled. Do not attempt to call any tools. Produce your concise, complete final answer now based on all evidence gathered so far, clearly noting anything that remained unverified.\n%s",
			reasonList, strings.Join(details, "\n"),
		)
	} else {
		merged.Message = fmt.Sprintf(
			"[System budget notice] Multiple limits approaching (%s). Stop further exploration and synthesize your final answer from the evidence already gathered.\n%s",
			reasonList, strings.Join(details, "\n"),
		)
	}
	return merged, true
}

func finalStepStopOutcome(reminder LimitReminderEvent, maxSteps int, budget Budget, timeLimitFromCtx bool) (StopReason, string) {
	switch reminder.Reason {
	case LimitReminderReasonStepLimit:
		if maxSteps > 0 {
			return StopMaxTurns, fmt.Sprintf("max steps (%d) reached", maxSteps)
		}
		return StopMaxTurns, "max steps reached"
	case LimitReminderReasonTimeLimit:
		if timeLimitFromCtx {
			return StopCanceled, "context deadline wrap-up limit reached"
		}
		if budget.MaxDuration > 0 {
			return StopBudgetExhausted, fmt.Sprintf("duration budget (%s) wrap-up limit reached", formatBudgetDuration(budget.MaxDuration))
		}
		return StopBudgetExhausted, "duration budget wrap-up limit reached"
	case LimitReminderReasonTokenLimit:
		if budget.MaxTotalTokens > 0 {
			return StopBudgetExhausted, fmt.Sprintf("token budget (%d) wrap-up limit reached", budget.MaxTotalTokens)
		}
		return StopBudgetExhausted, "token budget wrap-up limit reached"
	default:
		if maxSteps > 0 && reminder.RemainingSteps == 1 {
			return StopMaxTurns, fmt.Sprintf("max steps (%d) reached", maxSteps)
		}
		return StopBudgetExhausted, "budget wrap-up limit reached"
	}
}

// usageAccumulator separates three distinct token accounting scopes:
//  1. Single-request Usage (tracked via LastRequest)
//  2. Cumulative Usage across steps (tracked via Snapshot, preserving nil for
//     unreported provider metrics, clearing TotalTokens if only a subset of
//     requests reported it, and never double-counting ReasoningTokens or cache)
//  3. Context Occupancy (derived strictly from the latest single request, never
//     from cumulative totals)
type usageAccumulator struct {
	protocol          llm.Protocol
	cumulative        llm.Usage
	lastRequest       llm.Usage
	budgeted          int64
	sawAny            bool
	missedAnyTotal    bool
	totalSteps        int
	reportedSteps     int
	sawPartialAttempt bool
}

func (a *usageAccumulator) Add(u llm.Usage) {
	a.RecordStep(u)
}

// AddAttempt records partial usage from a failed streaming attempt into
// cumulative totals and budget without overwriting LastRequest / ContextOccupancy.
func (a *usageAccumulator) AddAttempt(u llm.Usage) {
	if u.IsEmpty() {
		return
	}
	a.sawAny = true
	if u.TotalTokens == nil {
		a.missedAnyTotal = true
	}
	a.cumulative.Add(u)
	if stepTotal := u.EffectiveTotalTokens(a.protocol); stepTotal != nil && *stepTotal > 0 {
		a.budgeted += *stepTotal
	}
}

// RecordInterruptedStep accounts for a model step that started but terminated
// early (due to cancellation, duration timeout, or stream error) before
// reaching RecordStep. Any optional partial usage u is added via AddAttempt.
func (a *usageAccumulator) RecordInterruptedStep(u llm.Usage) {
	a.totalSteps++
	if !u.IsEmpty() {
		a.AddAttempt(u)
		if u.EffectiveTotalTokens(a.protocol) != nil {
			a.sawPartialAttempt = true
		}
	} else if a.sawAny {
		a.sawPartialAttempt = true
	}
}

// RecordStep records a completed step's single-request usage. When u is empty
// (provider omitted usage for this step), LastRequest is cleared so
// ContextOccupancy never reports stale occupancy from an earlier step.
func (a *usageAccumulator) RecordStep(u llm.Usage) {
	a.totalSteps++
	if u.IsEmpty() {
		a.lastRequest = llm.Usage{}
		if a.sawAny {
			a.sawPartialAttempt = true
		}
		return
	}
	if u.EffectiveTotalTokens(a.protocol) != nil {
		a.reportedSteps++
	} else if a.sawAny {
		a.sawPartialAttempt = true
	}
	a.AddAttempt(u)
	a.lastRequest = u.Clone()
}

// Coverage reports how many attempted/completed steps supplied complete token
// usage. Returns nil when no model steps have been attempted yet.
func (a *usageAccumulator) Coverage() *UsageCoverage {
	if a.totalSteps <= 0 {
		return nil
	}
	status := UsageCoverageNone
	switch {
	case a.reportedSteps >= a.totalSteps:
		status = UsageCoverageComplete
	case a.reportedSteps > 0 || a.sawPartialAttempt:
		status = UsageCoveragePartial
	}
	return &UsageCoverage{
		ReportedSteps: a.reportedSteps,
		TotalSteps:    a.totalSteps,
		Status:        status,
	}
}

// Snapshot returns cumulative token usage across all recorded requests.
// If any recorded request omitted TotalTokens, cumulative TotalTokens is left
// nil rather than returning a misleading partial sum.
func (a *usageAccumulator) Snapshot() llm.Usage {
	out := a.cumulative.Clone()
	if a.missedAnyTotal {
		out.TotalTokens = nil
	}
	return out
}

// LastRequest returns the most recently recorded single-request Usage.
func (a *usageAccumulator) LastRequest() llm.Usage {
	return a.lastRequest.Clone()
}

// ContextOccupancy derives single-request context window occupancy from the
// latest recorded request (never from cumulative turn usage).
func (a *usageAccumulator) ContextOccupancy(proto llm.Protocol, contextWindow int) llm.ContextOccupancy {
	if proto == "" {
		proto = a.protocol
	}
	return llm.ContextOccupancyFromRequestUsage(a.lastRequest, proto, contextWindow)
}

// BudgetedTokens returns cumulative reported tokens for budget enforcement
// using protocol-aware input semantics without double-counting ReasoningTokens
// or OpenAI cache subsets.
func (a *usageAccumulator) BudgetedTokens() int64 {
	return a.budgeted
}

package agent

import (
	"fmt"
	"time"

	"github.com/klarkxy/doro/internal/llm"
)

// MinMaxStepsForReminder is the minimum MaxSteps budget required to activate
// near-MaxSteps convergence soft reminders and final-step wrap-up.
const MinMaxStepsForReminder = 4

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

// buildLimitReminder constructs the convergence reminder or final-step wrap-up
// event for upcoming 1-indexed stepNum when maxSteps >= MinMaxStepsForReminder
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
			Reason:         LimitReminderReasonMaxSteps,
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
	return LimitReminderEvent{
		Reason:         LimitReminderReasonMaxSteps,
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

// usageAccumulator separates three distinct token accounting scopes:
//  1. Single-request Usage (tracked via LastRequest)
//  2. Cumulative Usage across steps (tracked via Snapshot, preserving nil for
//     unreported provider metrics, clearing TotalTokens if only a subset of
//     requests reported it, and never double-counting ReasoningTokens or cache)
//  3. Context Occupancy (derived strictly from the latest single request, never
//     from cumulative totals)
type usageAccumulator struct {
	protocol           llm.Protocol
	cumulative         llm.Usage
	lastRequest        llm.Usage
	budgeted           int64
	sawAny             bool
	missedAnyTotal     bool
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

// RecordStep records a completed step's single-request usage. When u is empty
// (provider omitted usage for this step), LastRequest is cleared so
// ContextOccupancy never reports stale occupancy from an earlier step.
func (a *usageAccumulator) RecordStep(u llm.Usage) {
	if u.IsEmpty() {
		a.lastRequest = llm.Usage{}
		return
	}
	a.AddAttempt(u)
	a.lastRequest = u.Clone()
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

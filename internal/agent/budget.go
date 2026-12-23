package agent

import (
	"fmt"
	"time"

	"github.com/klarkxy/doro/internal/llm"
)

// DefaultMaxSteps is a recommended finite per-turn step budget for callers
// that want to cap model/tool iterations.
const DefaultMaxSteps = 16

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

// usageAccumulator sums provider-reported token counts across steps without
// fabricating zero values for fields the provider never reported.
type usageAccumulator struct {
	input      *int64
	output     *int64
	cacheRead  *int64
	cacheWrite *int64
	total      *int64
}

func (a *usageAccumulator) Add(u llm.Usage) {
	a.input = addOptInt64(a.input, u.InputTokens)
	a.output = addOptInt64(a.output, u.OutputTokens)
	a.cacheRead = addOptInt64(a.cacheRead, u.CacheReadTokens)
	a.cacheWrite = addOptInt64(a.cacheWrite, u.CacheWriteTokens)
	a.total = addOptInt64(a.total, u.TotalTokens)
}

func (a *usageAccumulator) Snapshot() llm.Usage {
	return llm.Usage{
		InputTokens:      cloneInt64Ptr(a.input),
		OutputTokens:     cloneInt64Ptr(a.output),
		CacheReadTokens:  cloneInt64Ptr(a.cacheRead),
		CacheWriteTokens: cloneInt64Ptr(a.cacheWrite),
		TotalTokens:      cloneInt64Ptr(a.total),
	}
}

// BudgetedTokens returns total reported tokens for budget enforcement.
// Uses TotalTokens when reported; otherwise sums reported InputTokens and OutputTokens.
func (a *usageAccumulator) BudgetedTokens() int64 {
	if a.total != nil {
		return *a.total
	}
	var sum int64
	if a.input != nil {
		sum += *a.input
	}
	if a.output != nil {
		sum += *a.output
	}
	return sum
}

func addOptInt64(dst *int64, delta *int64) *int64 {
	if delta == nil {
		return dst
	}
	if dst == nil {
		v := *delta
		return &v
	}
	v := *dst + *delta
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

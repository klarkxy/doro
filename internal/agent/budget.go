package agent

import (
	"time"

	"github.com/klarkxy/doro/internal/llm"
)

// DefaultMaxSteps is applied when Budget.MaxSteps is zero.
const DefaultMaxSteps = 16

// Budget constrains a single RunTurn execution across model steps, tool calls,
// reported token usage, and wall-clock duration. Zero values mean unlimited
// (except MaxSteps, which defaults to DefaultMaxSteps when zero).
type Budget struct {
	MaxSteps       int
	MaxToolCalls   int
	MaxTotalTokens int64
	MaxDuration    time.Duration
}

func (b Budget) effectiveMaxSteps() int {
	if b.MaxSteps <= 0 {
		return DefaultMaxSteps
	}
	return b.MaxSteps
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

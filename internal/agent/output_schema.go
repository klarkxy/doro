package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/llm"
)

// ErrOutputValidationFailed indicates the model's final answer failed local
// JSON Schema validation (either directly when budgets/repair limits disallow
// retry, or after the single tool-disabled repair turn).
var ErrOutputValidationFailed = errors.New("final output failed schema validation")

func buildOutputRepairPrompt(schema *llm.OutputSchema, valErr error) string {
	var sb strings.Builder
	sb.WriteString("[System output schema notice] Your previous final answer failed local JSON Schema validation.\n")
	if valErr != nil {
		sb.WriteString("Validation error: ")
		sb.WriteString(strings.TrimSpace(valErr.Error()))
		sb.WriteString("\n")
	}
	sb.WriteString("Tools are disabled for this single repair turn; do not call any tools or re-run scripts.\n")
	sb.WriteString("Return ONLY a single valid JSON value conforming strictly to this JSON Schema, with no surrounding prose or markdown code fences:\n")
	if schema != nil && len(schema.Raw) > 0 {
		sb.Write(schema.Raw)
	}
	return sb.String()
}

func checkOutputRepairEligibility(
	ctx, turnCtx context.Context,
	repairAttempted bool,
	steps, maxSteps int,
	budget Budget,
	usedTokens int64,
	turnDeadline time.Time,
	now time.Time,
) (bool, string) {
	if repairAttempted {
		return false, "repair_exhausted"
	}
	if ctx.Err() != nil {
		return false, "canceled"
	}
	if turnCtx.Err() != nil {
		return false, "time_budget_exhausted"
	}
	if outerDeadline, ok := ctx.Deadline(); ok && !outerDeadline.After(now) {
		return false, "canceled"
	}
	if budget.MaxDuration > 0 && !turnDeadline.IsZero() && !turnDeadline.After(now) {
		return false, "time_budget_exhausted"
	}
	if maxSteps > 0 && steps >= maxSteps {
		return false, "step_budget_exhausted"
	}
	if budget.MaxTotalTokens > 0 && usedTokens >= budget.MaxTotalTokens {
		return false, "token_budget_exhausted"
	}
	return true, ""
}

// Package attribution separates pass/fail test outcomes from failure root-cause
// attribution across all doro verification layers.
//
// Core invariant: passing a scripted L1 run (ScriptedPassed == true) NEVER by
// itself proves a real-model failure is model_behavior. Attribution to
// model_behavior requires ALL of:
//   - no harness/tester, environment/gateway, budget, or product defect,
//   - actual model-received context and feedback were inspected (ContextInspected == true),
//   - model-received feedback/discoverability was verified clear (FeedbackClear == true),
//   - replaying the reference trajectory from the identical initial state succeeded
//     (ReplayMatchedRef == true).
package attribution

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/klarkxy/doro/verify/evidence"
)

var (
	reTUIKeywords      = regexp.MustCompile(`(?i)\b(?:ime|tui|readline)\b|bracketed paste|alt screen|terminal render`)
	reProtocolKeywords = regexp.MustCompile(`(?i)\b(?:mcp|acp|sse|jsonrpc)\b|json-rpc|text/event-stream|wire protocol|output_schema|tool_use|tool_result`)
)

// ReplayInput carries observed failure facts, actual model-received context,
// public feedback, tool receipts, and optional reference-replay results used
// to classify a failure's root cause independently of pass/fail status.
type ReplayInput struct {
	CaseID              string
	Layer               evidence.Layer
	Expected            string
	Actual              string
	ModelContext        string
	PublicFeedback      []string
	ToolReceipts        []evidence.PublicToolReceipt
	ActualTrajectory    []string
	ReferenceTrajectory []string
	ReplayMatchedRef    *bool
	ScriptedPassed      *bool
	EnvOrGatewayError   string
	BudgetExhausted     bool
	HarnessFault        string
	ProductAreaHint     string // "mechanism" | "protocol" | "tui" | "discoverability"
	ContextInspected    bool
	FeedbackClear       *bool
}

// ReplayResult captures the outcome of replaying a reference trajectory from
// the identical initial state of a failed run.
type ReplayResult struct {
	MatchedReference bool
	ActualOutput     string
	ToolReceipts     []evidence.PublicToolReceipt
	PublicFeedback   []string
	Trajectory       []string
	Err              error
}

// ReplayFn runs a deterministic reference trajectory against a freshly
// initialized state identical to the failed run.
type ReplayFn func(ctx context.Context) ReplayResult

// ReplayAndAnalyze replays a reference trajectory from an identical initial
// state, records the replay match outcome onto a copy of in, and returns the
// sanitized AttributionRecord.
func ReplayAndAnalyze(ctx context.Context, in ReplayInput, replayFn ReplayFn) evidence.AttributionRecord {
	cp := in
	if replayFn != nil {
		res := replayFn(ctx)
		matched := res.MatchedReference && res.Err == nil
		cp.ReplayMatchedRef = evidence.BoolPtr(matched)
		if len(cp.ReferenceTrajectory) == 0 && len(res.Trajectory) > 0 {
			cp.ReferenceTrajectory = append([]string(nil), res.Trajectory...)
		}
		if res.Err != nil {
			cp.PublicFeedback = append(append([]string(nil), cp.PublicFeedback...), "reference_replay_error: "+res.Err.Error())
		}
	}
	return Analyze(cp)
}

// CompareTrajectories compares actual tool/step calls against the reference
// trajectory and returns whether they diverged, the first differing index (-1
// if identical), and a concise human-readable diff summary.
func CompareTrajectories(actual, ref []string) (diverged bool, firstDiffIdx int, summary string) {
	if len(actual) == 0 && len(ref) == 0 {
		return false, -1, "no trajectories recorded"
	}
	minLen := len(actual)
	if len(ref) < minLen {
		minLen = len(ref)
	}
	for i := 0; i < minLen; i++ {
		if strings.TrimSpace(actual[i]) != strings.TrimSpace(ref[i]) {
			return true, i, fmt.Sprintf("diverged at step %d: actual=%q ref=%q", i+1, actual[i], ref[i])
		}
	}
	if len(actual) != len(ref) {
		return true, minLen, fmt.Sprintf("trajectory length mismatch: actual=%d ref=%d", len(actual), len(ref))
	}
	return false, -1, fmt.Sprintf("matched %d trajectory step(s)", len(ref))
}

// Analyze classifies a failure's root cause strictly separated from pass/fail
// outcomes. It returns a sanitized evidence.AttributionRecord.
func Analyze(in ReplayInput) evidence.AttributionRecord {
	rec := evidence.AttributionRecord{
		ReplayMatchedRef:    cloneBoolPtr(in.ReplayMatchedRef),
		ScriptedPassed:      cloneBoolPtr(in.ScriptedPassed),
		ContextInspected:    in.ContextInspected,
		FeedbackClear:       cloneBoolPtr(in.FeedbackClear),
		ReferenceTrajectory: evidence.SanitizeString(formatTrajectory(in.ReferenceTrajectory)),
	}

	var notes []string
	if in.CaseID != "" {
		notes = append(notes, "case="+in.CaseID)
	}
	if in.Layer != "" {
		notes = append(notes, "layer="+string(in.Layer))
	}
	if len(in.ActualTrajectory) > 0 || len(in.ReferenceTrajectory) > 0 {
		_, _, diffSummary := CompareTrajectories(in.ActualTrajectory, in.ReferenceTrajectory)
		notes = append(notes, "trajectory: "+diffSummary)
	}
	if len(in.ToolReceipts) > 0 {
		errCount := 0
		truncCount := 0
		for _, r := range in.ToolReceipts {
			if r.IsError {
				errCount++
			}
			if r.Truncated {
				truncCount++
			}
		}
		notes = append(notes, fmt.Sprintf("receipts=%d errors=%d truncated=%d", len(in.ToolReceipts), errCount, truncCount))
	}
	if len(in.PublicFeedback) > 0 {
		notes = append(notes, fmt.Sprintf("public_feedback_items=%d", len(in.PublicFeedback)))
	}
	if strings.TrimSpace(in.ModelContext) != "" {
		notes = append(notes, fmt.Sprintf("model_context_chars=%d", len([]rune(in.ModelContext))))
	}

	// 1. Explicit test harness / tester defect takes precedence because the run itself is invalid.
	if fault := strings.TrimSpace(in.HarnessFault); fault != "" {
		rec.Category = evidence.AttrHarnessTester
		rec.Summary = evidence.SanitizeString("harness/tester defect: " + fault)
		notes = append(notes, "harness_fault="+fault)
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	// 2. Environment, auth, network, or upstream gateway outage/error.
	if envErr := strings.TrimSpace(in.EnvOrGatewayError); envErr != "" {
		rec.Category = evidence.AttrEnvGateway
		rec.Summary = evidence.SanitizeString("environment/gateway error: " + envErr)
		notes = append(notes, "env_or_gateway_error="+envErr)
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	rawHint := strings.TrimSpace(in.ProductAreaHint)
	hintedArea, hasHint := mapProductAreaHint(rawHint)

	// 3. Reference trajectory replay from identical initial state failed:
	//    doro itself could not satisfy the canonical trajectory, so this is a product defect.
	if in.ReplayMatchedRef != nil && !*in.ReplayMatchedRef {
		cat := hintedArea
		if !hasHint {
			cat = inferProductArea(in)
		}
		rec.Category = cat
		rec.Summary = evidence.SanitizeString(fmt.Sprintf(
			"reference trajectory replay failed from identical initial state; classified as %s", cat))
		notes = append(notes, "replay_matched_ref=false")
		if in.ScriptedPassed != nil && *in.ScriptedPassed {
			notes = append(notes, "scripted_passed=true does not override failing reference replay")
		}
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	// 4. Explicit product area defect hint (mechanism / protocol / tui / discoverability).
	if hasHint {
		rec.Category = hintedArea
		rec.Summary = evidence.SanitizeString(fmt.Sprintf(
			"product defect identified in area %s", hintedArea))
		notes = append(notes, "product_area_hint="+strings.TrimSpace(in.ProductAreaHint))
		if in.ScriptedPassed != nil && *in.ScriptedPassed {
			notes = append(notes, "scripted_passed=true does not override product defect")
		}
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	// 5. Unclear or misleading model-facing feedback / discoverability defect.
	//    Even if L1 scripted pass succeeded, poor error/discoverability feedback is a doro defect,
	//    never model_behavior.
	if in.FeedbackClear != nil && !*in.FeedbackClear {
		rec.Category = evidence.AttrDoroDiscoverability
		rec.Summary = evidence.SanitizeString(
			"model-received feedback or discoverability guidance was unclear/misleading; classified as doro_discoverability")
		notes = append(notes, "feedback_clear=false")
		if in.ScriptedPassed != nil && *in.ScriptedPassed {
			notes = append(notes, "scripted_passed=true does not excuse unclear feedback")
		}
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	// 6. Fixed step/token/time budget exhaustion (with no product/harness/gateway defect).
	if in.BudgetExhausted {
		rec.Category = evidence.AttrBudget
		rec.Summary = evidence.SanitizeString("run exhausted fixed step, token, or duration budget")
		notes = append(notes, "budget_exhausted=true")
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	// 7. Strict evidence gate before ever attributing to model_behavior:
	//    ScriptedPassed=true alone is explicitly insufficient!
	if rawHint != "" && !hasHint {
		rec.Category = evidence.AttrUnknown
		rec.Summary = evidence.SanitizeString(fmt.Sprintf("unrecognized product_area_hint %q; refusing to blame model_behavior", rawHint))
		notes = append(notes, "invalid_product_area_hint="+rawHint)
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	if !in.ContextInspected {
		rec.Category = evidence.AttrUnknown
		rec.Summary = evidence.SanitizeString(
			"insufficient evidence: actual model-received context and feedback were not inspected; refusing to default to model_behavior")
		notes = append(notes, "context_inspected=false")
		if in.ScriptedPassed != nil && *in.ScriptedPassed {
			notes = append(notes, "scripted_passed=true is insufficient without context inspection")
		}
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	if in.FeedbackClear == nil {
		rec.Category = evidence.AttrUnknown
		rec.Summary = evidence.SanitizeString(
			"insufficient evidence: clarity of model-received feedback was not verified; refusing to default to model_behavior")
		notes = append(notes, "feedback_clear=unspecified")
		if in.ScriptedPassed != nil && *in.ScriptedPassed {
			notes = append(notes, "scripted_passed=true is insufficient without feedback clarity verification")
		}
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	if in.ReplayMatchedRef == nil {
		rec.Category = evidence.AttrUnknown
		rec.Summary = evidence.SanitizeString(
			"insufficient evidence: reference trajectory was not replayed from identical initial state; refusing to default to model_behavior")
		notes = append(notes, "replay_matched_ref=unspecified")
		if in.ScriptedPassed != nil && *in.ScriptedPassed {
			notes = append(notes, "scripted_passed=true does not substitute for identical-state reference replay")
		}
		rec.SupportingEvidence = evidence.SanitizeStrings(notes)
		return rec
	}

	// 8. All product/env/harness/budget causes ruled out with positive evidence:
	//    ContextInspected == true, FeedbackClear == true, ReplayMatchedRef == true.
	rec.Category = evidence.AttrModelBehavior
	diverged, idx, diffSummary := CompareTrajectories(in.ActualTrajectory, in.ReferenceTrajectory)
	if diverged {
		rec.Summary = evidence.SanitizeString(fmt.Sprintf(
			"model diverged from verified reference trajectory at step %d despite clear feedback and passing identical-state replay (%s)",
			idx+1, diffSummary))
	} else {
		rec.Summary = evidence.SanitizeString(
			"model produced incorrect outcome despite inspected context, clear feedback, and passing identical-state reference replay")
	}
	notes = append(notes, "context_inspected=true", "feedback_clear=true", "replay_matched_ref=true")
	rec.SupportingEvidence = evidence.SanitizeStrings(notes)
	return rec
}

func mapProductAreaHint(hint string) (evidence.AttributionCategory, bool) {
	switch strings.ToLower(strings.TrimSpace(hint)) {
	case "mechanism", string(evidence.AttrDoroMechanism):
		return evidence.AttrDoroMechanism, true
	case "protocol", string(evidence.AttrDoroProtocol):
		return evidence.AttrDoroProtocol, true
	case "tui", string(evidence.AttrDoroTUI):
		return evidence.AttrDoroTUI, true
	case "discoverability", string(evidence.AttrDoroDiscoverability):
		return evidence.AttrDoroDiscoverability, true
	default:
		return evidence.AttrNone, false
	}
}

func inferProductArea(in ReplayInput) evidence.AttributionCategory {
	if in.FeedbackClear != nil && !*in.FeedbackClear {
		return evidence.AttrDoroDiscoverability
	}
	var corpus strings.Builder
	corpus.WriteString(in.Actual)
	corpus.WriteByte(' ')
	corpus.WriteString(in.Expected)
	for _, fb := range in.PublicFeedback {
		corpus.WriteByte(' ')
		corpus.WriteString(fb)
	}
	for _, r := range in.ToolReceipts {
		corpus.WriteByte(' ')
		corpus.WriteString(r.ErrorKind)
		corpus.WriteByte(' ')
		corpus.WriteString(r.ErrorBrief)
	}
	text := strings.ToLower(corpus.String())

	switch {
	case reTUIKeywords.MatchString(text):
		return evidence.AttrDoroTUI
	case reProtocolKeywords.MatchString(text):
		return evidence.AttrDoroProtocol
	case containsAny(text, "discoverability", "misleading error", "unclear hint", "require.available", "help()"):
		return evidence.AttrDoroDiscoverability
	default:
		return evidence.AttrDoroMechanism
	}
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

func formatTrajectory(steps []string) string {
	if len(steps) == 0 {
		return ""
	}
	cleaned := make([]string, 0, len(steps))
	for _, s := range steps {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	return strings.Join(cleaned, " -> ")
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

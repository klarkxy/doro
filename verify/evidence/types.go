// Package evidence defines the machine-readable, whitelist-sanitized verification
// evidence schema, 68-case ID catalog, deferred specification list, and summary
// metrics for the doro full-function verification suite.
//
// Security & privacy invariant:
//   - Only explicitly whitelisted fields are serialized.
//   - Local absolute paths, synthetic or real secret patterns, raw unredacted logs,
//     and private model reasoning are stripped before persistence.
package evidence

import (
	"encoding/json"
	"time"
)

// Layer identifies the verification layer for a recorded test execution.
type Layer string

const (
	LayerL0 Layer = "L0" // Fixed JS / inputs / host, no model
	LayerL1 Layer = "L1" // Strict receipt-checking scripted model
	LayerL2 Layer = "L2" // Opt-in real model via already-authorized gateway
	LayerL3 Layer = "L3" // Real built binaries, external stdio MCP/ACP, filesystem restart, terminal
)

// Status represents the verification outcome of an individual test case run.
type Status string

const (
	StatusPass       Status = "pass"
	StatusFail       Status = "fail"
	StatusSkip       Status = "skip"
	StatusBlocked    Status = "blocked"
	StatusUnverified Status = "unverified"
)

// AttributionCategory classifies root causes strictly separated from pass/fail results.
type AttributionCategory string

const (
	AttrNone                AttributionCategory = ""
	AttrDoroMechanism       AttributionCategory = "doro_mechanism"
	AttrDoroProtocol        AttributionCategory = "doro_protocol"
	AttrDoroTUI             AttributionCategory = "doro_tui"
	AttrDoroDiscoverability AttributionCategory = "doro_discoverability"
	AttrHarnessTester       AttributionCategory = "harness_tester"
	AttrEnvGateway          AttributionCategory = "env_gateway"
	AttrBudget              AttributionCategory = "budget"
	AttrModelBehavior       AttributionCategory = "model_behavior"
	AttrUnknown             AttributionCategory = "unknown"
)

// EnvSnapshot captures sanitized execution environment metadata (no local paths or secrets).
type EnvSnapshot struct {
	Commit    string `json:"commit,omitempty"`
	GoVersion string `json:"go_version,omitempty"`
	GOOS      string `json:"goos,omitempty"`
	GOARCH    string `json:"goarch,omitempty"`
	Entry     string `json:"entry,omitempty"` // e.g. "mode", "host", "cli-p", "mcp-stdio", "acp-stdio", "tui"
}

// ModelBudget captures fixed model/budget configuration for L1/L2 runs (no API keys or raw endpoints).
type ModelBudget struct {
	Model           string `json:"model,omitempty"`
	Protocol        string `json:"protocol,omitempty"`
	Effort          string `json:"effort,omitempty"`
	MaxTokens       int    `json:"max_tokens,omitempty"`
	MaxSteps        int    `json:"max_steps,omitempty"`
	MaxToolCalls    int    `json:"max_tool_calls,omitempty"`
	MaxDurationMs   int64  `json:"max_duration_ms,omitempty"`
	MaxTokensBudget int64  `json:"max_tokens_budget,omitempty"`
	ContextWindow   int    `json:"context_window,omitempty"`
	Temperature     string `json:"temperature,omitempty"`
}

// PublicToolReceipt records a sanitized public tool invocation & receipt visible to all participants.
type PublicToolReceipt struct {
	CallID       string `json:"call_id,omitempty"`
	ToolName     string `json:"tool_name"`
	CodeSummary  string `json:"code_summary,omitempty"`
	Status       string `json:"status,omitempty"`
	IsError      bool   `json:"is_error,omitempty"`
	HasResult    bool   `json:"has_result,omitempty"`
	ResultBrief  string `json:"result_brief,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	ErrorKind    string `json:"error_kind,omitempty"`
	ErrorBrief   string `json:"error_brief,omitempty"`
	VMGeneration int    `json:"vm_generation,omitempty"`
	TurnIndex    int64  `json:"turn_index,omitempty"`
}

// EventSummary records a whitelisted public event type and compact sanitized detail.
// Private thinking/reasoning content is NEVER stored here.
type EventSummary struct {
	Type   string `json:"type"`
	Step   int    `json:"step,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// AttributionRecord separates failure root-cause analysis from raw test outcomes.
type AttributionRecord struct {
	Category            AttributionCategory `json:"category"`
	Summary             string              `json:"summary"`
	ReplayMatchedRef    *bool               `json:"replay_matched_ref,omitempty"`
	ScriptedPassed      *bool               `json:"scripted_passed,omitempty"`
	ContextInspected    bool                `json:"context_inspected,omitempty"`
	FeedbackClear       *bool               `json:"feedback_clear,omitempty"`
	SupportingEvidence  []string            `json:"supporting_evidence,omitempty"`
	ReferenceTrajectory string              `json:"reference_trajectory,omitempty"`
}

// Record is a single machine-readable, whitelist-sanitized verification evidence entry.
type Record struct {
	ID                 string              `json:"id"`
	Layer              Layer               `json:"layer"`
	RunIndex           int                 `json:"run_index,omitempty"`
	Timestamp          time.Time           `json:"timestamp"`
	Status             Status              `json:"status"`
	Env                EnvSnapshot         `json:"env"`
	ModelBudget        *ModelBudget        `json:"model_budget,omitempty"`
	ModelPromptBrief   string              `json:"model_prompt_brief,omitempty"`
	PublicFeedback     []string            `json:"public_feedback,omitempty"`
	ToolReceipts       []PublicToolReceipt `json:"tool_receipts,omitempty"`
	Events             []EventSummary      `json:"events,omitempty"`
	SessionID          string              `json:"session_id,omitempty"`
	VMGeneration       int                 `json:"vm_generation,omitempty"`
	ExitCode           *int                `json:"exit_code,omitempty"`
	SideEffects        []string            `json:"side_effects,omitempty"`
	Expected           string              `json:"expected"`
	Actual             string              `json:"actual"`
	ReproCommand       string              `json:"repro_command"`
	TaskCompleted      *bool               `json:"task_completed,omitempty"`       // L2 completion metric
	CorrectToolUse     *bool               `json:"correct_tool_use,omitempty"`     // L2 correct tool-use metric
	UnverifiedReason   string              `json:"unverified_reason,omitempty"`    // Non-empty when blocked/unverified
	Attribution        *AttributionRecord  `json:"attribution,omitempty"`          // Separated from Status
}

// CatalogEntry maps one of the 68 canonical verification IDs to existing & new executable tests.
type CatalogEntry struct {
	ID            string   `json:"id"`
	Group         string   `json:"group"`
	Title         string   `json:"title"`
	Layers        []Layer  `json:"layers"`
	ExistingTests []string `json:"existing_tests"`
	VerifyTests   []string `json:"verify_tests"`
	ManualNote    string   `json:"manual_note,omitempty"`
}

// DeferredSpec documents post-v0.1 deferred visions explicitly excluded from the 68-case denominator.
type DeferredSpec struct {
	ID                string `json:"id"`
	Area              string `json:"area"`
	Specification     string `json:"specification"`
	CurrentContract   string `json:"current_contract"`
	ExcludedFromDenom bool   `json:"excluded_from_denominator"`
}

// LayerSummary aggregates denominator and outcomes for one verification layer.
type LayerSummary struct {
	Layer      Layer `json:"layer"`
	Total      int   `json:"total"`
	Pass       int   `json:"pass"`
	Fail       int   `json:"fail"`
	Skip       int   `json:"skip"`
	Blocked    int   `json:"blocked"`
	Unverified int   `json:"unverified"`
}

// LiveMetrics separates real-model task completion rate from correct tool-use rate.
type LiveMetrics struct {
	TotalRuns          int     `json:"total_runs"`
	EvaluatedRuns      int     `json:"evaluated_runs"`
	BlockedRuns        int     `json:"blocked_runs"`
	SkippedRuns        int     `json:"skipped_runs,omitempty"`
	CompletedRuns      int     `json:"completed_runs"`
	CorrectToolUseRuns int     `json:"correct_tool_use_runs"`
	CompletionRate     float64 `json:"completion_rate"`
	CorrectToolUseRate float64 `json:"correct_tool_use_rate"`
}

// Report is the top-level sanitized machine-readable verification artifact.
type Report struct {
	SchemaVersion      string                      `json:"schema_version"`
	GeneratedAt        time.Time                   `json:"generated_at"`
	Commit             string                      `json:"commit,omitempty"`
	Canonical68        int                         `json:"canonical_68_count"`
	CoveredCanonical   int                         `json:"covered_canonical_count,omitempty"`
	MissingCanonical   []string                    `json:"missing_canonical_ids,omitempty"`
	NonCanonicalCount  int                         `json:"non_canonical_record_count,omitempty"`
	DeferredCount      int                         `json:"deferred_count"`
	CatalogLayerTotals map[Layer]int               `json:"catalog_layer_totals,omitempty"`
	LayerStats         map[Layer]LayerSummary      `json:"layer_stats"`
	LiveMetrics        LiveMetrics                 `json:"live_metrics"`
	Attribution        map[AttributionCategory]int `json:"attribution_counts,omitempty"`
	Deferred           []DeferredSpec              `json:"deferred_specs"`
	Records            []Record                    `json:"records"`
}

// MarshalJSONCompact returns indented sanitized JSON for a Report.
func (r Report) MarshalJSONIndented() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

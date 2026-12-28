// Package scripted provides a strict receipt-validating scripted llm.Client
// for L1 verification tests. Unlike blind mocks, every scripted Step can assert
// on the actual incoming llm.Request (system prompt, single run_code tool
// schema, prior tool receipt status/content/error/truncation/notice, message
// pairing, output schema, and absence of private reasoning leakage) before
// emitting the next response or tool call, while recording sanitized request
// summaries and assertion errors.
package scripted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/evidence"
)

// ToolReceipt is the decoded JSON feedback payload received by the model in a
// RoleTool message from agent.Loop.
type ToolReceipt struct {
	CallID                  string           `json:"-"`
	ToolName                string           `json:"-"`
	IsError                 bool             `json:"-"`
	Index                   int64            `json:"index,omitempty"`
	VMGeneration            int              `json:"vm_generation,omitempty"`
	Status                  string           `json:"status,omitempty"`
	HasResult               bool             `json:"has_result,omitempty"`
	Result                  any              `json:"result,omitempty"`
	Preview                 bool             `json:"preview,omitempty"`
	Truncated               bool             `json:"truncated,omitempty"`
	IsNull                  bool             `json:"is_null,omitempty"`
	IsUndefined             bool             `json:"is_undefined,omitempty"`
	Logs                    []mode.LogEntry  `json:"logs,omitempty"`
	LogsTruncated           bool             `json:"logs_truncated,omitempty"`
	LogsDropped             int              `json:"logs_dropped,omitempty"`
	BackgroundLogs          []mode.LogEntry  `json:"background_logs,omitempty"`
	BackgroundLogsTruncated bool             `json:"background_logs_truncated,omitempty"`
	BackgroundLogsDropped   int              `json:"background_logs_dropped,omitempty"`
	Error                   *agent.ToolError `json:"error,omitempty"`
	StatePartial            bool             `json:"state_partial,omitempty"`
	SessionClosed           bool             `json:"session_closed,omitempty"`
	SessionRebuilt          bool             `json:"session_rebuilt,omitempty"`
	Notice                  string           `json:"notice,omitempty"`
	Unconfirmed             bool             `json:"unconfirmed,omitempty"`
	RawContent              string           `json:"-"`
}

// ToEvidenceReceipt converts a ToolReceipt into a sanitized evidence.PublicToolReceipt.
func (r ToolReceipt) ToEvidenceReceipt() evidence.PublicToolReceipt {
	var resBrief string
	if r.HasResult {
		if raw, err := json.Marshal(r.Result); err == nil {
			resBrief = string(raw)
		} else {
			resBrief = fmt.Sprint(r.Result)
		}
	}
	var errKind, errBrief string
	if r.Error != nil {
		errKind = r.Error.Status
		if r.Error.Code != "" && r.Error.Code != errKind {
			if errKind != "" {
				errKind += ":" + r.Error.Code
			} else {
				errKind = r.Error.Code
			}
		}
		errBrief = r.Error.Message
	}
	return evidence.PublicToolReceipt{
		CallID:       evidence.SanitizeString(r.CallID),
		ToolName:     evidence.SanitizeString(r.ToolName),
		Status:       evidence.SanitizeString(r.Status),
		IsError:      r.IsError,
		HasResult:    r.HasResult,
		ResultBrief:  evidence.SanitizeString(resBrief),
		Truncated:    r.Truncated,
		ErrorKind:    evidence.SanitizeString(errKind),
		ErrorBrief:   evidence.SanitizeString(errBrief),
		VMGeneration: r.VMGeneration,
		TurnIndex:    r.Index,
	}
}

// RequestExpectation defines strict pre-response checks against an incoming llm.Request.
type RequestExpectation struct {
	Model                     string
	SystemContains            []string
	SystemNotContains         []string
	StrictlySingleRunCodeTool bool
	ExpectToolsDisabled       bool
	ExpectOutputSchema        bool
	ExpectOutputSchemaName    string
	LastUserContains          []string
	LastUserNotContains       []string
	MustNotContainAny         []string
	RequireValidToolPairs     bool

	ExpectPriorReceipt        bool
	ReceiptStatus             string
	ReceiptIsError            *bool
	ReceiptHasResult          *bool
	ReceiptTruncated          *bool
	ReceiptContentContains    []string
	ReceiptContentNotContains []string
	ReceiptErrorContains      []string
	ReceiptNoticeContains     []string
	ReceiptNoticeNotContains  []string

	// Assert executes arbitrary additional assertions on the incoming Request and prior receipt.
	Assert func(req llm.Request, lastReceipt *ToolReceipt) error
}

// Step defines one strict scripted model turn: validate incoming Request via Expect,
// then emit Response / events.
type Step struct {
	Name        string
	Expect      RequestExpectation
	Model       string
	Thinking    string
	ThinkingSig string
	Text        string
	ToolCalls   []llm.ToolCall
	Usage       *llm.Usage
	StopReason  llm.StopReason
	Err         error
	// Respond optionally overrides static emission once Expect succeeds.
	Respond func(ctx context.Context, req llm.Request, lastReceipt *ToolReceipt, emit func(llm.Event) error) (llm.Response, error)
}

// DriverOptions configures optional protocol and capability metadata advertised by Driver.
type DriverOptions struct {
	Protocol     llm.Protocol
	Capabilities llm.Capabilities
}

// RequestSummary captures a sanitized, privacy-safe summary of one llm.Request seen by Driver.
type RequestSummary struct {
	StepIndex       int                         `json:"step_index"`
	StepName        string                      `json:"step_name,omitempty"`
	Model           string                      `json:"model,omitempty"`
	SystemLen       int                         `json:"system_len"`
	MessageCount    int                         `json:"message_count"`
	ToolNames       []string                    `json:"tool_names,omitempty"`
	HasOutputSchema bool                        `json:"has_output_schema,omitempty"`
	LastUserBrief   string                      `json:"last_user_brief,omitempty"`
	LastReceipt     *evidence.PublicToolReceipt `json:"last_receipt,omitempty"`
	AssertionError  string                      `json:"assertion_error,omitempty"`
}

// Driver is a strict receipt-validating scripted llm.Client.
type Driver struct {
	mu        sync.Mutex
	steps     []Step
	opts      DriverOptions
	index     int
	summaries []RequestSummary
	receipts  []evidence.PublicToolReceipt
	errs      []error
}

var (
	_ llm.Client               = (*Driver)(nil)
	_ llm.ProtocolProvider     = (*Driver)(nil)
	_ llm.CapabilitiesProvider = (*Driver)(nil)
)

// NewDriver constructs a Driver with the provided ordered Steps.
func NewDriver(steps ...Step) *Driver {
	return NewDriverWithOptions(DriverOptions{}, steps...)
}

// NewDriverWithOptions constructs a Driver advertising optional protocol/capabilities metadata.
func NewDriverWithOptions(opts DriverOptions, steps ...Step) *Driver {
	copied := make([]Step, len(steps))
	copy(copied, steps)
	return &Driver{
		steps: copied,
		opts:  opts,
	}
}

// Protocol implements llm.ProtocolProvider.
func (d *Driver) Protocol() llm.Protocol {
	return d.opts.Protocol
}

// Capabilities implements llm.CapabilitiesProvider.
func (d *Driver) Capabilities(_ string) llm.Capabilities {
	return d.opts.Capabilities
}

// RunCodeToolCall builds a validated llm.ToolCall for the single built-in run_code tool.
func RunCodeToolCall(id, code string, inputs map[string]any) llm.ToolCall {
	payload := map[string]any{"code": code}
	if inputs != nil {
		payload["inputs"] = inputs
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(fmt.Sprintf("scripted.RunCodeToolCall marshal: %v", err))
	}
	return llm.ToolCall{
		ID:        id,
		Name:      agent.DefaultToolName,
		Arguments: json.RawMessage(raw),
	}
}

// Stream validates req against the current Step's expectations and emits the scripted response.
func (d *Driver) Stream(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return llm.Response{}, err
		}
	}

	d.mu.Lock()
	stepIdx := d.index
	if stepIdx >= len(d.steps) {
		err := fmt.Errorf("scripted driver exhausted at step %d (only %d step(s) scripted)", stepIdx+1, len(d.steps))
		d.errs = append(d.errs, err)
		d.summaries = append(d.summaries, buildRequestSummary(stepIdx+1, "<exhausted>", req, nil, err))
		d.mu.Unlock()
		return llm.Response{}, err
	}
	step := d.steps[stepIdx]
	d.index++
	d.mu.Unlock()

	lastReceipt, receiptErr := ParseLastToolReceipt(req)
	if receiptErr != nil {
		err := fmt.Errorf("scripted step %d (%s): parse prior tool receipt: %w", stepIdx+1, step.Name, receiptErr)
		d.recordResult(stepIdx+1, step.Name, req, nil, err)
		return llm.Response{}, err
	}

	if err := validateRequest(stepIdx+1, step.Name, req, lastReceipt, step.Expect); err != nil {
		d.recordResult(stepIdx+1, step.Name, req, lastReceipt, err)
		return llm.Response{}, err
	}

	d.recordResult(stepIdx+1, step.Name, req, lastReceipt, nil)

	if step.Respond != nil {
		return step.Respond(ctx, req, lastReceipt, emit)
	}
	if step.Err != nil {
		return llm.Response{}, step.Err
	}

	return emitScriptedStep(step, req, d.opts.Protocol, emit)
}

func (d *Driver) recordResult(stepNum int, stepName string, req llm.Request, lastReceipt *ToolReceipt, assertErr error) {
	summary := buildRequestSummary(stepNum, stepName, req, lastReceipt, assertErr)
	d.mu.Lock()
	d.summaries = append(d.summaries, summary)
	if lastReceipt != nil {
		d.receipts = append(d.receipts, lastReceipt.ToEvidenceReceipt())
	}
	if assertErr != nil {
		d.errs = append(d.errs, assertErr)
	}
	d.mu.Unlock()
}

// Summaries returns a copy of all sanitized request summaries recorded so far.
func (d *Driver) Summaries() []RequestSummary {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]RequestSummary, len(d.summaries))
	copy(out, d.summaries)
	return out
}

// EvidenceReceipts returns a copy of all sanitized PublicToolReceipts seen across steps.
func (d *Driver) EvidenceReceipts() []evidence.PublicToolReceipt {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]evidence.PublicToolReceipt, len(d.receipts))
	copy(out, d.receipts)
	return out
}

// Errors returns a copy of all step assertion or exhaustion errors recorded so far.
func (d *Driver) Errors() []error {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]error, len(d.errs))
	copy(out, d.errs)
	return out
}

// StepsExecuted returns how many scripted steps have been invoked.
func (d *Driver) StepsExecuted() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.index
}

// RemainingSteps returns how many scripted steps remain unconsumed.
func (d *Driver) RemainingSteps() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.index >= len(d.steps) {
		return 0
	}
	return len(d.steps) - d.index
}

// AssertAllConsumed returns an error if any step assertion failed or if scripted
// steps were left unconsumed.
func (d *Driver) AssertAllConsumed() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.errs) > 0 {
		return errors.Join(d.errs...)
	}
	if d.index != len(d.steps) {
		return fmt.Errorf("scripted driver consumed %d/%d step(s); %d unconsumed", d.index, len(d.steps), len(d.steps)-d.index)
	}
	return nil
}

// ValidateSingleRunCodeTools strictly checks that tools contains ONLY the single
// built-in `run_code` tool exposing ONLY `code` and `inputs` (never `session`,
// `timeout_ms`, or subagent tools) with additionalProperties=false.
func ValidateSingleRunCodeTools(tools []llm.ToolDef) error {
	if len(tools) != 1 {
		names := make([]string, 0, len(tools))
		for _, t := range tools {
			names = append(names, t.Name)
		}
		return fmt.Errorf("expected strictly 1 tool (%q), got %d: %v", agent.DefaultToolName, len(tools), names)
	}
	td := tools[0]
	if td.Name != agent.DefaultToolName {
		return fmt.Errorf("expected sole tool %q, got %q", agent.DefaultToolName, td.Name)
	}
	var schema struct {
		Type                 string                     `json:"type"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Required             []string                   `json:"required"`
		AdditionalProperties *bool                      `json:"additionalProperties"`
	}
	if err := json.Unmarshal(td.Parameters, &schema); err != nil {
		return fmt.Errorf("unmarshal run_code parameters schema: %w", err)
	}
	if schema.Type != "object" {
		return fmt.Errorf("run_code schema type = %q, want \"object\"", schema.Type)
	}
	var propNames []string
	for k := range schema.Properties {
		propNames = append(propNames, k)
	}
	slices.Sort(propNames)
	wantProps := []string{"code", "inputs"}
	if !slices.Equal(propNames, wantProps) {
		return fmt.Errorf("run_code parameters properties = %v, want strictly %v (must never expose session or subagent fields)", propNames, wantProps)
	}
	if !slices.Contains(schema.Required, "code") {
		return fmt.Errorf("run_code required fields = %v, must include \"code\"", schema.Required)
	}
	if schema.AdditionalProperties == nil || *schema.AdditionalProperties {
		return fmt.Errorf("run_code schema must set additionalProperties=false")
	}
	return nil
}

// ParseLastToolReceipt decodes the most recent RoleTool message in req.Messages,
// returning (nil, nil) if no RoleTool message exists yet.
func ParseLastToolReceipt(req llm.Request) (*ToolReceipt, error) {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role != llm.RoleTool {
			continue
		}
		tr := m.ToolResult()
		if tr == nil {
			return nil, fmt.Errorf("RoleTool message at index %d missing tool_result block", i)
		}
		r, err := decodeToolResult(*tr)
		if err != nil {
			return nil, err
		}
		return &r, nil
	}
	return nil, nil
}

// ParseAllToolReceipts decodes all RoleTool messages in req.Messages in chronological order.
func ParseAllToolReceipts(req llm.Request) ([]ToolReceipt, error) {
	var out []ToolReceipt
	for i, m := range req.Messages {
		if m.Role != llm.RoleTool {
			continue
		}
		for _, tr := range m.ToolResults() {
			r, err := decodeToolResult(tr)
			if err != nil {
				return nil, fmt.Errorf("message[%d]: %w", i, err)
			}
			out = append(out, r)
		}
	}
	return out, nil
}

func decodeToolResult(tr llm.ToolResult) (ToolReceipt, error) {
	var r ToolReceipt
	if strings.TrimSpace(tr.Content) != "" {
		if err := json.Unmarshal([]byte(tr.Content), &r); err != nil {
			return ToolReceipt{}, fmt.Errorf("decode tool_result JSON for call %q: %w", tr.ToolCallID, err)
		}
	}
	r.CallID = tr.ToolCallID
	r.ToolName = tr.Name
	r.IsError = tr.IsError
	r.RawContent = tr.Content
	return r, nil
}

func validateRequest(stepNum int, stepName string, req llm.Request, lastReceipt *ToolReceipt, exp RequestExpectation) error {
	fail := func(format string, args ...any) error {
		label := stepName
		if label == "" {
			label = fmt.Sprintf("step-%d", stepNum)
		}
		return fmt.Errorf("scripted step %d (%s) assertion failed: %s", stepNum, label, fmt.Sprintf(format, args...))
	}

	if exp.Model != "" && req.Model != exp.Model {
		return fail("req.Model = %q, want %q", req.Model, exp.Model)
	}
	for _, sub := range exp.SystemContains {
		if !strings.Contains(req.System, sub) {
			return fail("req.System missing expected substring %q", sub)
		}
	}
	for _, sub := range exp.SystemNotContains {
		if strings.Contains(req.System, sub) {
			return fail("req.System unexpectedly contained forbidden substring %q", sub)
		}
	}
	if exp.StrictlySingleRunCodeTool {
		if err := ValidateSingleRunCodeTools(req.Tools); err != nil {
			return fail("tool contract: %v", err)
		}
	}
	if exp.ExpectToolsDisabled && len(req.Tools) != 0 {
		return fail("expected tools disabled (len=0), got %d tool(s)", len(req.Tools))
	}
	if exp.ExpectOutputSchema {
		if req.OutputSchema == nil {
			return fail("expected req.OutputSchema to be non-nil")
		}
		if exp.ExpectOutputSchemaName != "" && req.OutputSchema.Name != exp.ExpectOutputSchemaName {
			return fail("req.OutputSchema.Name = %q, want %q", req.OutputSchema.Name, exp.ExpectOutputSchemaName)
		}
	}
	if exp.RequireValidToolPairs {
		if err := agent.ValidateMessagePairs(req.Messages); err != nil {
			return fail("tool_use/tool_result pairing invalid: %v", err)
		}
	}

	lastUser := lastUserText(req.Messages)
	for _, sub := range exp.LastUserContains {
		if !strings.Contains(lastUser, sub) {
			return fail("latest RoleUser message missing %q (got %q)", sub, evidence.SanitizeString(lastUser))
		}
	}
	for _, sub := range exp.LastUserNotContains {
		if strings.Contains(lastUser, sub) {
			return fail("latest RoleUser message unexpectedly contained %q", sub)
		}
	}

	if len(exp.MustNotContainAny) > 0 {
		for _, forbidden := range exp.MustNotContainAny {
			if forbidden == "" {
				continue
			}
			if strings.Contains(req.System, forbidden) {
				return fail("req.System leaked forbidden content %q", forbidden)
			}
			for i, m := range req.Messages {
				if strings.Contains(m.TextContent(), forbidden) {
					return fail("req.Messages[%d] (%s text) leaked forbidden content %q", i, m.Role, forbidden)
				}
				for _, tr := range m.ToolResults() {
					if strings.Contains(tr.Content, forbidden) {
						return fail("req.Messages[%d] (tool_result) leaked forbidden content %q", i, forbidden)
					}
				}
				for _, tc := range m.ToolCalls() {
					if strings.Contains(tc.Name, forbidden) || strings.Contains(string(tc.Arguments), forbidden) {
						return fail("req.Messages[%d] (tool_call) leaked forbidden content %q", i, forbidden)
					}
				}
				for _, blk := range m.Blocks {
					if blk.Type == llm.BlockProvider && blk.Provider != nil && strings.Contains(string(blk.Provider.Data), forbidden) {
						return fail("req.Messages[%d] (provider_block) leaked forbidden content %q", i, forbidden)
					}
				}
			}
		}
	}

	needReceipt := exp.ExpectPriorReceipt ||
		exp.ReceiptStatus != "" ||
		exp.ReceiptIsError != nil ||
		exp.ReceiptHasResult != nil ||
		exp.ReceiptTruncated != nil ||
		len(exp.ReceiptContentContains) > 0 ||
		len(exp.ReceiptContentNotContains) > 0 ||
		len(exp.ReceiptErrorContains) > 0 ||
		len(exp.ReceiptNoticeContains) > 0 ||
		len(exp.ReceiptNoticeNotContains) > 0

	if needReceipt {
		if lastReceipt == nil {
			return fail("expected prior RoleTool receipt in req.Messages, but none was present")
		}
		if exp.ReceiptStatus != "" && lastReceipt.Status != exp.ReceiptStatus {
			return fail("prior tool receipt status = %q, want %q (raw=%q)", lastReceipt.Status, exp.ReceiptStatus, evidence.SanitizeString(lastReceipt.RawContent))
		}
		if exp.ReceiptIsError != nil && lastReceipt.IsError != *exp.ReceiptIsError {
			return fail("prior tool receipt is_error = %v, want %v (raw=%q)", lastReceipt.IsError, *exp.ReceiptIsError, evidence.SanitizeString(lastReceipt.RawContent))
		}
		if exp.ReceiptHasResult != nil && lastReceipt.HasResult != *exp.ReceiptHasResult {
			return fail("prior tool receipt has_result = %v, want %v", lastReceipt.HasResult, *exp.ReceiptHasResult)
		}
		if exp.ReceiptTruncated != nil && lastReceipt.Truncated != *exp.ReceiptTruncated {
			return fail("prior tool receipt truncated = %v, want %v", lastReceipt.Truncated, *exp.ReceiptTruncated)
		}
		for _, sub := range exp.ReceiptContentContains {
			if !strings.Contains(lastReceipt.RawContent, sub) {
				return fail("prior tool receipt missing %q (raw=%q)", sub, evidence.SanitizeString(lastReceipt.RawContent))
			}
		}
		for _, sub := range exp.ReceiptContentNotContains {
			if strings.Contains(lastReceipt.RawContent, sub) {
				return fail("prior tool receipt unexpectedly contained %q (raw=%q)", sub, evidence.SanitizeString(lastReceipt.RawContent))
			}
		}
		errMsg := ""
		if lastReceipt.Error != nil {
			errMsg = lastReceipt.Error.Message
		}
		for _, sub := range exp.ReceiptErrorContains {
			if !strings.Contains(errMsg, sub) {
				return fail("prior tool receipt error message %q missing %q", errMsg, sub)
			}
		}
		for _, sub := range exp.ReceiptNoticeContains {
			if !strings.Contains(lastReceipt.Notice, sub) {
				return fail("prior tool receipt notice %q missing %q", lastReceipt.Notice, sub)
			}
		}
		for _, sub := range exp.ReceiptNoticeNotContains {
			if strings.Contains(lastReceipt.Notice, sub) {
				return fail("prior tool receipt notice %q unexpectedly contained %q", lastReceipt.Notice, sub)
			}
		}
	}

	if exp.Assert != nil {
		if err := exp.Assert(req, lastReceipt); err != nil {
			return fail("%v", err)
		}
	}
	return nil
}

func emitScriptedStep(step Step, req llm.Request, proto llm.Protocol, emit func(llm.Event) error) (llm.Response, error) {
	model := step.Model
	if model == "" {
		model = req.Model
	}
	if model == "" {
		model = "scripted-model"
	}

	var blocks []llm.ContentBlock
	if step.Thinking != "" {
		blocks = append(blocks, llm.ThinkingContentBlock(step.Thinking, step.ThinkingSig, proto))
		if emit != nil {
			if err := emit(llm.Event{
				Type:     llm.EventThinkingDelta,
				Thinking: step.Thinking,
			}); err != nil {
				return llm.Response{}, err
			}
		}
	}
	if step.Text != "" {
		blocks = append(blocks, llm.TextBlock(step.Text))
		if emit != nil {
			if err := emit(llm.Event{
				Type: llm.EventTextDelta,
				Text: step.Text,
			}); err != nil {
				return llm.Response{}, err
			}
		}
	}
	var copiedCalls []llm.ToolCall
	for i, tc := range step.ToolCalls {
		cp := tc.Clone()
		copiedCalls = append(copiedCalls, cp)
		blocks = append(blocks, llm.ToolCallBlock(cp))
		if emit != nil {
			if err := emit(llm.Event{
				Type:          llm.EventToolCallReady,
				ToolCallIndex: i,
				ToolCallID:    cp.ID,
				ToolCallName:  cp.Name,
				ToolCall:      &cp,
			}); err != nil {
				return llm.Response{}, err
			}
		}
	}

	var usage llm.Usage
	if step.Usage != nil && !step.Usage.IsEmpty() {
		usage = step.Usage.Clone()
		if emit != nil {
			uc := usage.Clone()
			if err := emit(llm.Event{
				Type:  llm.EventUsage,
				Model: model,
				Usage: &uc,
			}); err != nil {
				return llm.Response{}, err
			}
		}
	}

	stopReason := step.StopReason
	if stopReason == "" {
		if len(copiedCalls) > 0 {
			stopReason = llm.StopReasonToolUse
		} else {
			stopReason = llm.StopReasonEndTurn
		}
	}
	if emit != nil {
		if err := emit(llm.Event{
			Type:       llm.EventDone,
			Model:      model,
			StopReason: stopReason,
		}); err != nil {
			return llm.Response{}, err
		}
	}

	return llm.Response{
		Model:      model,
		Blocks:     blocks,
		Content:    step.Text,
		Thinking:   step.Thinking,
		ToolCalls:  copiedCalls,
		Usage:      usage,
		StopReason: stopReason,
	}, nil
}

func lastUserText(msgs []llm.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == llm.RoleUser {
			return msgs[i].TextContent()
		}
	}
	return ""
}

func buildRequestSummary(stepNum int, stepName string, req llm.Request, lastReceipt *ToolReceipt, assertErr error) RequestSummary {
	toolNames := make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		toolNames = append(toolNames, evidence.SanitizeString(t.Name))
	}
	s := RequestSummary{
		StepIndex:       stepNum,
		StepName:        evidence.SanitizeString(stepName),
		Model:           evidence.SanitizeString(req.Model),
		SystemLen:       len(req.System),
		MessageCount:    len(req.Messages),
		ToolNames:       toolNames,
		HasOutputSchema: req.OutputSchema != nil,
		LastUserBrief:   evidence.SanitizeString(lastUserText(req.Messages)),
	}
	if lastReceipt != nil {
		er := lastReceipt.ToEvidenceReceipt()
		s.LastReceipt = &er
	}
	if assertErr != nil {
		s.AssertionError = evidence.SanitizeString(assertErr.Error())
	}
	return s
}

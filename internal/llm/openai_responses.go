package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

const (
	openAIResponsesProviderKindReasoning        = "reasoning"
	openAIResponsesProviderKindFunctionCallMeta = "function_call_meta"
)

type openAIResponsesClient struct {
	cfg          Config
	httpClient   *http.Client
	capsResolver func(model string) Capabilities
}

func (c *openAIResponsesClient) Protocol() Protocol {
	return ProtocolOpenAIResponses
}

func (c *openAIResponsesClient) Capabilities(model string) Capabilities {
	caps, _ := c.resolveCapabilities(model)
	return caps
}

func (c *openAIResponsesClient) resolveCapabilities(model string) (Capabilities, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.cfg.Model)
	}
	var baseCaps Capabilities
	if short := openAIBaseModelName(m); short != "" && short != strings.ToLower(m) {
		baseCaps = DefaultCapabilities(ProtocolOpenAIResponses, short)
	}
	if baseCaps.IsEmpty() {
		baseCaps = DefaultCapabilities(ProtocolOpenAIResponses, m)
	}
	base := MergeCapabilities(baseCaps, c.cfg.Capabilities)
	if c.capsResolver != nil {
		ov := c.capsResolver(m)
		if err := ov.Validate(); err != nil {
			return base, err
		}
		return base.Merge(ov), nil
	}
	return base, nil
}

type openAIResponsesRequest struct {
	Model           string                    `json:"model"`
	Instructions    string                    `json:"instructions,omitempty"`
	Input           []any                     `json:"input"`
	Tools           []openAIResponsesTool     `json:"tools,omitempty"`
	Stream          bool                      `json:"stream"`
	Store           *bool                     `json:"store,omitempty"`
	Include         []string                  `json:"include,omitempty"`
	MaxOutputTokens int                       `json:"max_output_tokens,omitempty"`
	Reasoning       *openAIResponsesReasoning `json:"reasoning,omitempty"`
	Text            *openAIResponsesText      `json:"text,omitempty"`
	Temperature     *float64                  `json:"temperature,omitempty"`
	Metadata        map[string]string         `json:"metadata,omitempty"`
}

type openAIResponsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// openAIResponsesText configures Responses API output text formatting.
// Format is the clean extension point reserved for structured outputs (HRN-12 / #126).
type openAIResponsesText struct {
	Format *openAIResponsesTextFormat `json:"format,omitempty"`
}

// openAIResponsesTextFormat encodes Responses API text.format options
// (such as {"type":"text"} or {"type":"json_schema",...}).
type openAIResponsesTextFormat struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type openAIResponsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type openAIResponsesMessageItem struct {
	Type    string                       `json:"type"`
	Role    string                       `json:"role"`
	Content []openAIResponsesContentPart `json:"content"`
}

type openAIResponsesContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type openAIResponsesFunctionCallItem struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIResponsesFunctionCallOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

type openAIResponsesFunctionCallMeta struct {
	ItemID string `json:"item_id"`
	CallID string `json:"call_id"`
}

func (c *openAIResponsesClient) Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
	secret := c.cfg.APIKey.Value()
	if err := ctx.Err(); err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolOpenAIResponses, err, secret)
	}

	endpoint, err := resolveEndpointURL(
		c.cfg.BaseURL,
		[]string{"/v1/responses", "/responses"},
		"/responses",
		"/v1/responses",
	)
	if err != nil {
		return Response{}, &ConfigError{
			Field:   "base_url",
			Message: "failed to resolve OpenAI Responses endpoint",
			Cause:   err,
		}
	}

	payload, err := c.buildPayload(req)
	if err != nil {
		return Response{}, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return Response{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolOpenAIResponses,
			Message:  "failed to encode OpenAI Responses request payload",
			Err:      err,
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolOpenAIResponses, err, secret)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Authorization", "Bearer "+secret)

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolOpenAIResponses, err, secret)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return Response{}, classifyHTTPError(ProtocolOpenAIResponses, httpResp, secret)
	}

	if ct := strings.ToLower(httpResp.Header.Get("Content-Type")); strings.HasPrefix(ct, "application/json") {
		return Response{}, classifyHTTPError(ProtocolOpenAIResponses, httpResp, secret)
	}

	requestID := firstNonEmpty(
		httpResp.Header.Get("request-id"),
		httpResp.Header.Get("x-request-id"),
	)
	return c.consumeStream(ctx, httpResp.Body, requestID, emit, secret)
}

func (c *openAIResponsesClient) buildPayload(req Request) (openAIResponsesRequest, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(c.cfg.Model)
	}
	eff := req.Effort
	if eff == "" {
		eff = c.cfg.Effort
	}
	caps, err := c.resolveCapabilities(model)
	if err != nil {
		return openAIResponsesRequest{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolOpenAIResponses,
			Err:      err,
		}
	}
	if err := ValidateEffort(eff, caps); err != nil {
		return openAIResponsesRequest{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolOpenAIResponses,
			Err:      err,
		}
	}
	if len(req.StopSequences) > 0 {
		return openAIResponsesRequest{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolOpenAIResponses,
			Message:  "stop_sequences is not supported by openai-responses protocol",
		}
	}

	maxOutputTokens := req.MaxTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = c.cfg.MaxTokens
	}

	var instructionParts []string
	if s := strings.TrimSpace(req.System); s != "" {
		instructionParts = append(instructionParts, s)
	}

	input := make([]any, 0, len(req.Messages))

	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if s := strings.TrimSpace(m.TextContent()); s != "" {
				instructionParts = append(instructionParts, s)
			}

		case RoleUser:
			var parts []openAIResponsesContentPart
			for _, b := range m.Blocks {
				if b.Type == BlockText && b.Text != "" {
					parts = append(parts, openAIResponsesContentPart{
						Type: "input_text",
						Text: b.Text,
					})
				}
			}
			if len(parts) == 0 {
				continue
			}
			input = append(input, openAIResponsesMessageItem{
				Type:    "message",
				Role:    "user",
				Content: parts,
			})

		case RoleAssistant:
			fcMeta := extractResponsesFunctionCallMeta(m.Blocks)
			for _, b := range m.Blocks {
				switch b.Type {
				case BlockProvider:
					if b.Provider == nil || NormalizeProtocol(b.Provider.Protocol) != ProtocolOpenAIResponses {
						continue
					}
					if strings.TrimSpace(b.Provider.Kind) == openAIResponsesProviderKindFunctionCallMeta {
						continue
					}
					if raw, ok := validOpenAIResponsesProviderItem(b.Provider); ok {
						input = append(input, raw)
					}
				case BlockThinking:
					// Readable thinking text is kept for UI/history and cross-protocol
					// views; Responses API wire reasoning items are replayed verbatim
					// via same-protocol BlockProvider("reasoning") only.
				case BlockText:
					if b.Text != "" {
						input = append(input, openAIResponsesMessageItem{
							Type: "message",
							Role: "assistant",
							Content: []openAIResponsesContentPart{
								{Type: "output_text", Text: b.Text},
							},
						})
					}
				case BlockToolCall:
					if b.ToolCall == nil {
						continue
					}
					callID := strings.TrimSpace(b.ToolCall.ID)
					if callID == "" {
						return openAIResponsesRequest{}, &APIError{
							Kind:     ErrKindBadRequest,
							Protocol: ProtocolOpenAIResponses,
							Message:  fmt.Sprintf("assistant tool_call %q missing call_id for openai-responses", b.ToolCall.Name),
						}
					}
					args := string(bytes.TrimSpace(b.ToolCall.Arguments))
					if args == "" {
						args = "{}"
					}
					input = append(input, openAIResponsesFunctionCallItem{
						Type:      "function_call",
						ID:        fcMeta[callID],
						CallID:    callID,
						Name:      b.ToolCall.Name,
						Arguments: args,
					})
				}
			}

		case RoleTool:
			results := m.ToolResults()
			if len(results) == 0 {
				return openAIResponsesRequest{}, &APIError{
					Kind:     ErrKindBadRequest,
					Protocol: ProtocolOpenAIResponses,
					Message:  "tool message missing tool_result",
				}
			}
			for _, tr := range results {
				callID := strings.TrimSpace(tr.ToolCallID)
				if callID == "" {
					return openAIResponsesRequest{}, &APIError{
						Kind:     ErrKindBadRequest,
						Protocol: ProtocolOpenAIResponses,
						Message:  fmt.Sprintf("tool_result %q missing call_id for openai-responses", tr.Name),
					}
				}
				input = append(input, openAIResponsesFunctionCallOutputItem{
					Type:   "function_call_output",
					CallID: callID,
					Output: tr.Content,
				})
			}

		default:
			return openAIResponsesRequest{}, &APIError{
				Kind:     ErrKindBadRequest,
				Protocol: ProtocolOpenAIResponses,
				Message:  fmt.Sprintf("unsupported message role %q", m.Role),
			}
		}
	}

	var tools []openAIResponsesTool
	for _, t := range req.Tools {
		params := t.Parameters
		if len(bytes.TrimSpace(params)) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		// OpenAI /v1/responses FunctionTool.strict defaults to true server-side,
		// which rejects optional tool properties (such as run_code's optional
		// "inputs") unless every property is listed in "required". Explicitly set
		// strict: false because ToolDef schemas are standard JSON Schema.
		strictFalse := false
		tools = append(tools, openAIResponsesTool{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  params,
			Strict:      &strictFalse,
		})
	}

	effNorm := eff.Effective()
	var reasoning *openAIResponsesReasoning
	switch {
	case effNorm.IsActive():
		reasoning = &openAIResponsesReasoning{Effort: string(effNorm)}
	case effNorm.IsOff():
		if !caps.Reasoning.IsUnsupported() {
			reasoning = &openAIResponsesReasoning{Effort: "none"}
		}
	}

	// Request encrypted_content on any model not known to lack reasoning (including
	// CapabilityUnknown gateway/aliased deployments) unless reasoning is explicitly
	// turned off, so store:false multi-turn replay receives encrypted reasoning
	// items from the very first turn.
	var include []string
	if !effNorm.IsOff() && !caps.Reasoning.IsUnsupported() {
		include = []string{"reasoning.encrypted_content"}
	}

	textCfg, err := c.buildResponsesTextConfig(req, caps)
	if err != nil {
		return openAIResponsesRequest{}, err
	}
	if req.OutputSchema != nil && textCfg == nil {
		if instr := OutputSchemaPromptInstruction(req.OutputSchema); instr != "" {
			instructionParts = append(instructionParts, instr)
		}
	}

	var metadata map[string]string
	if len(req.Metadata) > 0 {
		metadata = make(map[string]string, len(req.Metadata))
		for k, v := range req.Metadata {
			metadata[k] = v
		}
	}

	// doro owns full conversation history locally; explicitly disable server-side
	// state persistence so encrypted_content round-trip works in stateless mode.
	storeFalse := false

	return openAIResponsesRequest{
		Model:           model,
		Instructions:    strings.Join(instructionParts, "\n\n"),
		Input:           input,
		Tools:           tools,
		Stream:          true,
		Store:           &storeFalse,
		Include:         include,
		MaxOutputTokens: maxOutputTokens,
		Reasoning:       reasoning,
		Text:            textCfg,
		Temperature:     req.Temperature,
		Metadata:        metadata,
	}, nil
}

// buildResponsesTextConfig encodes Responses API text.format when the request
// carries an OutputSchema and the resolved model supports native structured outputs.
func (c *openAIResponsesClient) buildResponsesTextConfig(req Request, caps Capabilities) (*openAIResponsesText, error) {
	if req.OutputSchema == nil {
		return nil, nil
	}
	if err := req.OutputSchema.ValidateCompiled(); err != nil {
		return nil, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolOpenAIResponses,
			Err:      err,
		}
	}
	if !caps.StructuredOutput.IsSupported() || !req.OutputSchema.IsNativeObjectSchema() {
		return nil, nil
	}
	strict := req.OutputSchema.IsStrictNativeCompatible()
	return &openAIResponsesText{
		Format: &openAIResponsesTextFormat{
			Type:        "json_schema",
			Name:        req.OutputSchema.WireName(),
			Description: req.OutputSchema.Description,
			Schema:      req.OutputSchema.SchemaBytes(),
			Strict:      &strict,
		},
	}, nil
}

type openAIResponsesUsage struct {
	InputTokens        *int64 `json:"input_tokens"`
	OutputTokens       *int64 `json:"output_tokens"`
	TotalTokens        *int64 `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u *openAIResponsesUsage) toUsage() Usage {
	if u == nil {
		return Usage{}
	}
	var cacheRead *int64
	if u.InputTokensDetails != nil {
		cacheRead = cloneInt64Ptr(u.InputTokensDetails.CachedTokens)
	}
	var reasoning *int64
	if u.OutputTokensDetails != nil {
		reasoning = cloneInt64Ptr(u.OutputTokensDetails.ReasoningTokens)
	}
	return Usage{
		InputTokens:     cloneInt64Ptr(u.InputTokens),
		OutputTokens:    cloneInt64Ptr(u.OutputTokens),
		CacheReadTokens: cacheRead,
		ReasoningTokens: reasoning,
		TotalTokens:     cloneInt64Ptr(u.TotalTokens),
	}
}

type openAIResponsesResponseObj struct {
	ID                string                `json:"id"`
	Model             string                `json:"model"`
	Status            string                `json:"status"`
	Output            []json.RawMessage     `json:"output"`
	Usage             *openAIResponsesUsage `json:"usage"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Error *struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type openAIResponsesOutputItem struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	Status           string `json:"status"`
	Role             string `json:"role"`
	CallID           string `json:"call_id"`
	Name             string `json:"name"`
	Arguments        string `json:"arguments"`
	EncryptedContent string `json:"encrypted_content"`
	Content          []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
	Summary []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"summary"`
}

type responsesItemState struct {
	outputIndex       int
	hasOutputIndex    bool
	seq               int
	itemID            string
	itemType          string
	status            string
	callID            string
	name              string
	textBuf           strings.Builder
	thinkingBuf       strings.Builder
	argsBuf           strings.Builder
	sawArgsDelta      bool
	doneArgs          string
	sawArgsDone       bool
	addedArgs         string
	doneItemArgs      string
	hasDoneItemArgs   bool
	itemDone          bool
	emittedAddedDelta bool
	pendingArgDeltas  []string
	rawItem           json.RawMessage
	hasEncrypted      bool
	sawTextDelta      map[int]bool
	sawRefusalDelta   map[int]bool
	sawSummaryDelta   map[int]bool
	sawReasoningDelta map[int]bool
	toolCall          *ToolCall
}

func (st *responsesItemState) effectiveToolIndex() int {
	if st.hasOutputIndex {
		return st.outputIndex
	}
	return st.seq
}

func (c *openAIResponsesClient) consumeStream(ctx context.Context, body io.Reader, requestID string, emit func(Event) error, secret string) (Response, error) {
	reader := newSSEReader(body)

	var (
		resp             Response
		textBuf          strings.Builder
		thinkingBuf      strings.Builder
		byIndex          = make(map[int]*responsesItemState)
		byItemID         = make(map[string]*responsesItemState)
		byCallID         = make(map[string]*responsesItemState)
		items            []*responsesItemState
		terminalStatus   string
		incompleteReason string
	)

	bindOutputIndex := func(st *responsesItemState, idx int) {
		if st.hasOutputIndex && st.outputIndex == idx {
			byIndex[idx] = st
			return
		}
		if st.hasOutputIndex && byIndex[st.outputIndex] == st {
			delete(byIndex, st.outputIndex)
		}
		st.outputIndex = idx
		st.hasOutputIndex = true
		byIndex[idx] = st
	}

	registerItem := func(st *responsesItemState) {
		if st.hasOutputIndex {
			byIndex[st.outputIndex] = st
		}
		if st.itemID != "" {
			byItemID[st.itemID] = st
		}
		if st.callID != "" {
			byCallID[st.callID] = st
		}
	}

	flushPendingFunctionCallDeltas := func(st *responsesItemState) error {
		if st.itemType != "function_call" || st.callID == "" {
			return nil
		}
		if !st.emittedAddedDelta {
			st.emittedAddedDelta = true
			if err := emitEvent(emit, Event{
				Type:          EventToolCallDelta,
				ToolCallIndex: st.effectiveToolIndex(),
				ToolCallID:    st.callID,
				ToolCallName:  st.name,
			}); err != nil {
				return err
			}
		}
		if len(st.pendingArgDeltas) > 0 {
			pending := st.pendingArgDeltas
			st.pendingArgDeltas = nil
			for _, d := range pending {
				if err := emitEvent(emit, Event{
					Type:           EventToolCallDelta,
					ToolCallIndex:  st.effectiveToolIndex(),
					ToolCallID:     st.callID,
					ToolCallName:   st.name,
					ArgumentsDelta: d,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}

	// findItem looks up an existing item without ever merging a mismatched itemID
	// into another item occupying the same output_index.
	findItem := func(itemID string, outputIndex *int) *responsesItemState {
		if itemID != "" {
			if st, ok := byItemID[itemID]; ok {
				if outputIndex != nil && !st.hasOutputIndex {
					bindOutputIndex(st, *outputIndex)
				}
				return st
			}
		}
		if outputIndex != nil {
			if st, ok := byIndex[*outputIndex]; ok {
				if itemID != "" {
					if st.itemID != "" && st.itemID != itemID {
						return nil
					}
					st.itemID = itemID
					byItemID[itemID] = st
				}
				return st
			}
		}
		return nil
	}

	getOrCreateItem := func(itemID, callID, itemType string, outputIndex *int) *responsesItemState {
		if itemID != "" {
			if st, ok := byItemID[itemID]; ok {
				if callID != "" && st.callID == "" {
					st.callID = callID
					byCallID[callID] = st
				}
				if itemType != "" && st.itemType == "" {
					st.itemType = itemType
				}
				if outputIndex != nil && !st.hasOutputIndex {
					bindOutputIndex(st, *outputIndex)
				}
				return st
			}
		}
		if callID != "" {
			if st, ok := byCallID[callID]; ok {
				if itemID != "" && st.itemID == "" {
					st.itemID = itemID
					byItemID[itemID] = st
				}
				if itemType != "" && st.itemType == "" {
					st.itemType = itemType
				}
				if outputIndex != nil && !st.hasOutputIndex {
					bindOutputIndex(st, *outputIndex)
				}
				return st
			}
		}
		if outputIndex != nil {
			idx := *outputIndex
			if existing, ok := byIndex[idx]; ok {
				if (itemID != "" && existing.itemID != "" && existing.itemID != itemID) ||
					(callID != "" && existing.callID != "" && existing.callID != callID) {
					// Distinct item reusing an index: allocate separate state.
					st := &responsesItemState{
						outputIndex:    idx,
						hasOutputIndex: true,
						seq:            len(items),
						itemID:         itemID,
						callID:         callID,
						itemType:       itemType,
					}
					items = append(items, st)
					registerItem(st)
					return st
				}
				if itemID != "" && existing.itemID == "" {
					existing.itemID = itemID
				}
				if callID != "" && existing.callID == "" {
					existing.callID = callID
				}
				if itemType != "" && existing.itemType == "" {
					existing.itemType = itemType
				}
				registerItem(existing)
				return existing
			}
			st := &responsesItemState{
				outputIndex:    idx,
				hasOutputIndex: true,
				seq:            len(items),
				itemID:         itemID,
				callID:         callID,
				itemType:       itemType,
			}
			items = append(items, st)
			registerItem(st)
			return st
		}

		// No authoritative output_index yet: track by seq/itemID/callID only and
		// do NOT publish a guessed index into byIndex.
		st := &responsesItemState{
			seq:      len(items),
			itemID:   itemID,
			callID:   callID,
			itemType: itemType,
		}
		items = append(items, st)
		registerItem(st)
		return st
	}

	emitUsageIfPresent := func(u *openAIResponsesUsage) error {
		if u == nil {
			return nil
		}
		converted := u.toUsage()
		if converted.IsEmpty() {
			return nil
		}
		resp.Usage.Merge(converted)
		evUsage := resp.Usage.Clone()
		return emitEvent(emit, Event{
			Type:  EventUsage,
			Model: resp.Model,
			Usage: &evUsage,
		})
	}

	reconcileOutputItem := func(outputIndex *int, raw json.RawMessage, isDone, fromTerminal, terminalCompleted bool) error {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return nil
		}
		var item openAIResponsesOutputItem
		if err := json.Unmarshal(trimmed, &item); err != nil {
			return &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolOpenAIResponses,
				RequestID: RedactSecrets(requestID, secret),
				Message:   "failed to decode OpenAI Responses output item",
				Err:       err,
			}
		}
		itemType := strings.TrimSpace(item.Type)
		st := getOrCreateItem(item.ID, item.CallID, itemType, outputIndex)
		if item.Status != "" {
			st.status = item.Status
		} else if isDone && (!fromTerminal || terminalCompleted) && strings.EqualFold(strings.TrimSpace(st.status), "in_progress") {
			st.status = "completed"
		}
		if item.Name != "" {
			st.name = item.Name
		}
		if item.CallID != "" {
			st.callID = item.CallID
			byCallID[item.CallID] = st
		}
		if item.ID != "" {
			st.itemID = item.ID
			byItemID[item.ID] = st
		}
		if isDone {
			statusLower := strings.ToLower(strings.TrimSpace(item.Status))
			if !fromTerminal {
				st.itemDone = true
			} else if statusLower == "completed" || (terminalCompleted && statusLower != "incomplete" && statusLower != "in_progress") {
				st.itemDone = true
			}
		}

		switch itemType {
		case "message":
			if isDone {
				for idx, part := range item.Content {
					switch part.Type {
					case "output_text", "text":
						if part.Text == "" {
							continue
						}
						if st.sawTextDelta == nil {
							st.sawTextDelta = make(map[int]bool)
						}
						if !st.sawTextDelta[idx] {
							st.sawTextDelta[idx] = true
							st.textBuf.WriteString(part.Text)
							textBuf.WriteString(part.Text)
							if err := emitEvent(emit, Event{
								Type: EventTextDelta,
								Text: part.Text,
							}); err != nil {
								return err
							}
						}
					case "refusal":
						s := firstNonEmpty(part.Refusal, part.Text)
						if s == "" {
							continue
						}
						if st.sawRefusalDelta == nil {
							st.sawRefusalDelta = make(map[int]bool)
						}
						if !st.sawRefusalDelta[idx] {
							st.sawRefusalDelta[idx] = true
							st.textBuf.WriteString(s)
							textBuf.WriteString(s)
							if err := emitEvent(emit, Event{
								Type: EventTextDelta,
								Text: s,
							}); err != nil {
								return err
							}
						}
					}
				}
			}

		case "reasoning":
			if isValidJSONObject(trimmed) {
				hasEnc := strings.TrimSpace(item.EncryptedContent) != ""
				// Keep the richest reasoning payload (never clobber encrypted_content
				// with a terminal summary object that omits it).
				if len(st.rawItem) == 0 || !fromTerminal || hasEnc || !st.hasEncrypted {
					st.rawItem = cloneRawMessage(trimmed)
					if hasEnc {
						st.hasEncrypted = true
					}
				}
			}
			if isDone {
				for idx, sp := range item.Summary {
					if sp.Text == "" {
						continue
					}
					if st.sawSummaryDelta == nil {
						st.sawSummaryDelta = make(map[int]bool)
					}
					if !st.sawSummaryDelta[idx] {
						st.sawSummaryDelta[idx] = true
						st.thinkingBuf.WriteString(sp.Text)
						thinkingBuf.WriteString(sp.Text)
						if err := emitEvent(emit, Event{
							Type:     EventThinkingDelta,
							Thinking: sp.Text,
						}); err != nil {
							return err
						}
					}
				}
				for idx, cp := range item.Content {
					if cp.Text == "" {
						continue
					}
					if st.sawReasoningDelta == nil {
						st.sawReasoningDelta = make(map[int]bool)
					}
					if !st.sawReasoningDelta[idx] {
						st.sawReasoningDelta[idx] = true
						st.thinkingBuf.WriteString(cp.Text)
						thinkingBuf.WriteString(cp.Text)
						if err := emitEvent(emit, Event{
							Type:     EventThinkingDelta,
							Thinking: cp.Text,
						}); err != nil {
							return err
						}
					}
				}
			}

		case "function_call":
			if item.Arguments != "" {
				if isDone {
					st.doneItemArgs = item.Arguments
					st.hasDoneItemArgs = true
				} else {
					st.addedArgs = item.Arguments
				}
			}
			if !fromTerminal {
				if err := flushPendingFunctionCallDeltas(st); err != nil {
					return err
				}
			}

		default:
			if itemType != "" && isValidJSONObject(trimmed) {
				if len(st.rawItem) == 0 || !fromTerminal {
					st.rawItem = cloneRawMessage(trimmed)
				}
			}
		}
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return Response{}, classifyStreamReadError(ctx, ProtocolOpenAIResponses, err, secret)
		}

		frame, err := reader.Next()
		if errors.Is(err, io.EOF) {
			if terminalStatus == "" {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "unexpected EOF before terminal response event",
					Transient: true,
				}
			}
			break
		}
		if err != nil {
			return Response{}, classifyStreamReadError(ctx, ProtocolOpenAIResponses, err, secret)
		}

		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			if terminalStatus == "" {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "unexpected [DONE] before terminal response event",
					Transient: true,
				}
			}
			break
		}

		var envelope struct {
			Type    string          `json:"type"`
			Code    any             `json:"code"`
			Message json.RawMessage `json:"message"`
			Error   json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			if strings.EqualFold(strings.TrimSpace(frame.Event), "error") {
				redacted := truncateDiagnosticText(RedactSecrets(data, secret), 512)
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   redacted,
					Transient: isTransientTransportMessage(redacted),
				}
			}
			return Response{}, &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolOpenAIResponses,
				RequestID: RedactSecrets(requestID, secret),
				Message:   fmt.Sprintf("invalid OpenAI Responses SSE JSON: %s", RedactSecrets(err.Error(), secret)),
			}
		}

		evType := firstNonEmpty(envelope.Type, frame.Event)
		if strings.EqualFold(strings.TrimSpace(frame.Event), "error") {
			evType = "error"
		} else if !strings.HasPrefix(evType, "response.") {
			if hasJSONValue(envelope.Error) ||
				classifyOpenAIResponsesEventError(stringifyAny(envelope.Code), envelope.Type) != ErrKindStream ||
				isTransientTransportMessage(decodeJSONString(envelope.Message)) {
				evType = "error"
			}
		}
		switch evType {
		case "error":
			var errEv struct {
				Type    string `json:"type"`
				Code    any    `json:"code"`
				Message string `json:"message"`
				Error   *struct {
					Type    string `json:"type"`
					Code    any    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(data), &errEv)
			var errType, errCode, errMsg string
			if errEv.Error != nil {
				errType = errEv.Error.Type
				errCode = stringifyAny(errEv.Error.Code)
				errMsg = errEv.Error.Message
			}
			if errType == "" {
				topType := strings.TrimSpace(errEv.Type)
				if !strings.EqualFold(topType, "error") {
					errType = topType
				}
			}
			if errCode == "" {
				errCode = stringifyAny(errEv.Code)
			}
			if errMsg == "" {
				errMsg = errEv.Message
			}
			code := firstNonEmpty(errCode, errType)
			msg := firstNonEmpty(errMsg, "stream error event")
			kind := classifyOpenAIResponsesEventError(errCode, errType)
			return Response{}, &APIError{
				Kind:      kind,
				Protocol:  ProtocolOpenAIResponses,
				Code:      RedactSecrets(code, secret),
				Message:   RedactSecrets(msg, secret),
				RequestID: RedactSecrets(requestID, secret),
				Transient: kind == ErrKindStream && isTransientTransportMessage(msg),
			}

		case "response.created", "response.in_progress", "response.queued":
			var ev struct {
				Response *openAIResponsesResponseObj `json:"response"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   fmt.Sprintf("failed to decode %s", evType),
					Err:       err,
				}
			}
			if ev.Response != nil && ev.Response.Model != "" {
				resp.Model = ev.Response.Model
			}

		case "response.output_item.added":
			var ev struct {
				OutputIndex *int            `json:"output_index"`
				Item        json.RawMessage `json:"item"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.output_item.added",
					Err:       err,
				}
			}
			if err := reconcileOutputItem(ev.OutputIndex, ev.Item, false, false, false); err != nil {
				return Response{}, err
			}

		case "response.output_item.done":
			var ev struct {
				OutputIndex *int            `json:"output_index"`
				Item        json.RawMessage `json:"item"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.output_item.done",
					Err:       err,
				}
			}
			if err := reconcileOutputItem(ev.OutputIndex, ev.Item, true, false, false); err != nil {
				return Response{}, err
			}

		case "response.output_text.delta":
			var ev struct {
				ItemID       string `json:"item_id"`
				OutputIndex  *int   `json:"output_index"`
				ContentIndex int    `json:"content_index"`
				Delta        string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.output_text.delta",
					Err:       err,
				}
			}
			if ev.Delta != "" {
				st := getOrCreateItem(ev.ItemID, "", "message", ev.OutputIndex)
				if st.sawTextDelta == nil {
					st.sawTextDelta = make(map[int]bool)
				}
				st.sawTextDelta[ev.ContentIndex] = true
				st.textBuf.WriteString(ev.Delta)
				textBuf.WriteString(ev.Delta)
				if err := emitEvent(emit, Event{
					Type: EventTextDelta,
					Text: ev.Delta,
				}); err != nil {
					return Response{}, err
				}
			}

		case "response.output_text.done":
			var ev struct {
				ItemID       string `json:"item_id"`
				OutputIndex  *int   `json:"output_index"`
				ContentIndex int    `json:"content_index"`
				Text         string `json:"text"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.output_text.done",
					Err:       err,
				}
			}
			if ev.Text != "" {
				st := getOrCreateItem(ev.ItemID, "", "message", ev.OutputIndex)
				if st.sawTextDelta == nil {
					st.sawTextDelta = make(map[int]bool)
				}
				if !st.sawTextDelta[ev.ContentIndex] {
					st.sawTextDelta[ev.ContentIndex] = true
					st.textBuf.WriteString(ev.Text)
					textBuf.WriteString(ev.Text)
					if err := emitEvent(emit, Event{
						Type: EventTextDelta,
						Text: ev.Text,
					}); err != nil {
						return Response{}, err
					}
				}
			}

		case "response.refusal.delta":
			var ev struct {
				ItemID       string `json:"item_id"`
				OutputIndex  *int   `json:"output_index"`
				ContentIndex int    `json:"content_index"`
				Delta        string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.refusal.delta",
					Err:       err,
				}
			}
			if ev.Delta != "" {
				st := getOrCreateItem(ev.ItemID, "", "message", ev.OutputIndex)
				if st.sawRefusalDelta == nil {
					st.sawRefusalDelta = make(map[int]bool)
				}
				st.sawRefusalDelta[ev.ContentIndex] = true
				st.textBuf.WriteString(ev.Delta)
				textBuf.WriteString(ev.Delta)
				if err := emitEvent(emit, Event{
					Type: EventTextDelta,
					Text: ev.Delta,
				}); err != nil {
					return Response{}, err
				}
			}

		case "response.refusal.done":
			var ev struct {
				ItemID       string `json:"item_id"`
				OutputIndex  *int   `json:"output_index"`
				ContentIndex int    `json:"content_index"`
				Refusal      string `json:"refusal"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.refusal.done",
					Err:       err,
				}
			}
			if ev.Refusal != "" {
				st := getOrCreateItem(ev.ItemID, "", "message", ev.OutputIndex)
				if st.sawRefusalDelta == nil {
					st.sawRefusalDelta = make(map[int]bool)
				}
				if !st.sawRefusalDelta[ev.ContentIndex] {
					st.sawRefusalDelta[ev.ContentIndex] = true
					st.textBuf.WriteString(ev.Refusal)
					textBuf.WriteString(ev.Refusal)
					if err := emitEvent(emit, Event{
						Type: EventTextDelta,
						Text: ev.Refusal,
					}); err != nil {
						return Response{}, err
					}
				}
			}

		case "response.reasoning_summary_text.delta":
			var ev struct {
				ItemID       string `json:"item_id"`
				OutputIndex  *int   `json:"output_index"`
				SummaryIndex int    `json:"summary_index"`
				Delta        string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.reasoning_summary_text.delta",
					Err:       err,
				}
			}
			if ev.Delta != "" {
				st := getOrCreateItem(ev.ItemID, "", "reasoning", ev.OutputIndex)
				if st.sawSummaryDelta == nil {
					st.sawSummaryDelta = make(map[int]bool)
				}
				st.sawSummaryDelta[ev.SummaryIndex] = true
				st.thinkingBuf.WriteString(ev.Delta)
				thinkingBuf.WriteString(ev.Delta)
				if err := emitEvent(emit, Event{
					Type:     EventThinkingDelta,
					Thinking: ev.Delta,
				}); err != nil {
					return Response{}, err
				}
			}

		case "response.reasoning_summary_text.done":
			var ev struct {
				ItemID       string `json:"item_id"`
				OutputIndex  *int   `json:"output_index"`
				SummaryIndex int    `json:"summary_index"`
				Text         string `json:"text"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.reasoning_summary_text.done",
					Err:       err,
				}
			}
			if ev.Text != "" {
				st := getOrCreateItem(ev.ItemID, "", "reasoning", ev.OutputIndex)
				if st.sawSummaryDelta == nil {
					st.sawSummaryDelta = make(map[int]bool)
				}
				if !st.sawSummaryDelta[ev.SummaryIndex] {
					st.sawSummaryDelta[ev.SummaryIndex] = true
					st.thinkingBuf.WriteString(ev.Text)
					thinkingBuf.WriteString(ev.Text)
					if err := emitEvent(emit, Event{
						Type:     EventThinkingDelta,
						Thinking: ev.Text,
					}); err != nil {
						return Response{}, err
					}
				}
			}

		case "response.reasoning_text.delta":
			var ev struct {
				ItemID       string `json:"item_id"`
				OutputIndex  *int   `json:"output_index"`
				ContentIndex int    `json:"content_index"`
				Delta        string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.reasoning_text.delta",
					Err:       err,
				}
			}
			if ev.Delta != "" {
				st := getOrCreateItem(ev.ItemID, "", "reasoning", ev.OutputIndex)
				if st.sawReasoningDelta == nil {
					st.sawReasoningDelta = make(map[int]bool)
				}
				st.sawReasoningDelta[ev.ContentIndex] = true
				st.thinkingBuf.WriteString(ev.Delta)
				thinkingBuf.WriteString(ev.Delta)
				if err := emitEvent(emit, Event{
					Type:     EventThinkingDelta,
					Thinking: ev.Delta,
				}); err != nil {
					return Response{}, err
				}
			}

		case "response.reasoning_text.done":
			var ev struct {
				ItemID       string `json:"item_id"`
				OutputIndex  *int   `json:"output_index"`
				ContentIndex int    `json:"content_index"`
				Text         string `json:"text"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.reasoning_text.done",
					Err:       err,
				}
			}
			if ev.Text != "" {
				st := getOrCreateItem(ev.ItemID, "", "reasoning", ev.OutputIndex)
				if st.sawReasoningDelta == nil {
					st.sawReasoningDelta = make(map[int]bool)
				}
				if !st.sawReasoningDelta[ev.ContentIndex] {
					st.sawReasoningDelta[ev.ContentIndex] = true
					st.thinkingBuf.WriteString(ev.Text)
					thinkingBuf.WriteString(ev.Text)
					if err := emitEvent(emit, Event{
						Type:     EventThinkingDelta,
						Thinking: ev.Text,
					}); err != nil {
						return Response{}, err
					}
				}
			}

		case "response.function_call_arguments.delta":
			var ev struct {
				ItemID      string `json:"item_id"`
				OutputIndex *int   `json:"output_index"`
				Delta       string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.function_call_arguments.delta",
					Err:       err,
				}
			}
			st := findItem(ev.ItemID, ev.OutputIndex)
			if st == nil || st.itemType != "function_call" || st.itemDone {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   fmt.Sprintf("received function_call_arguments.delta for unknown, closed, or non-function item (item_id=%q)", ev.ItemID),
				}
			}
			st.sawArgsDelta = true
			st.argsBuf.WriteString(ev.Delta)
			// Observe fragment only; NEVER emit EventToolCallReady before atomic stream-end validation,
			// and hold delta emission until call_id is known so ToolCallID is always consistent.
			if st.callID == "" {
				st.pendingArgDeltas = append(st.pendingArgDeltas, ev.Delta)
			} else {
				if err := flushPendingFunctionCallDeltas(st); err != nil {
					return Response{}, err
				}
				if err := emitEvent(emit, Event{
					Type:           EventToolCallDelta,
					ToolCallIndex:  st.effectiveToolIndex(),
					ToolCallID:     st.callID,
					ToolCallName:   st.name,
					ArgumentsDelta: ev.Delta,
				}); err != nil {
					return Response{}, err
				}
			}

		case "response.function_call_arguments.done":
			var ev struct {
				ItemID      string `json:"item_id"`
				OutputIndex *int   `json:"output_index"`
				Name        string `json:"name"`
				Arguments   string `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.function_call_arguments.done",
					Err:       err,
				}
			}
			st := findItem(ev.ItemID, ev.OutputIndex)
			if st == nil || st.itemType != "function_call" {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   fmt.Sprintf("received function_call_arguments.done for unknown or non-function item (item_id=%q)", ev.ItemID),
				}
			}
			if ev.Name != "" && st.name == "" {
				st.name = ev.Name
			}
			st.doneArgs = ev.Arguments
			st.sawArgsDone = true

		case "response.completed", "response.incomplete":
			var ev struct {
				Response *openAIResponsesResponseObj `json:"response"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   fmt.Sprintf("failed to decode %s", evType),
					Err:       err,
				}
			}
			if ev.Response == nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   fmt.Sprintf("%s missing response object", evType),
				}
			}
			if evType == "response.completed" {
				terminalStatus = "completed"
			} else {
				terminalStatus = "incomplete"
			}
			if ev.Response.Model != "" {
				resp.Model = ev.Response.Model
			}
			if ev.Response.Status != "" {
				switch strings.ToLower(strings.TrimSpace(ev.Response.Status)) {
				case "incomplete":
					terminalStatus = "incomplete"
				case "failed":
					if err := emitUsageIfPresent(ev.Response.Usage); err != nil {
						return Response{}, err
					}
					return Response{}, responsesFailedError(ev.Response, requestID, secret)
				case "cancelled", "canceled":
					if err := emitUsageIfPresent(ev.Response.Usage); err != nil {
						return Response{}, err
					}
					return Response{}, responsesCanceledError(ctx, requestID, secret)
				}
			}
			if ev.Response.IncompleteDetails != nil {
				incompleteReason = strings.ToLower(strings.TrimSpace(ev.Response.IncompleteDetails.Reason))
			}
			terminalCompleted := terminalStatus == "completed"
			for i, rawItem := range ev.Response.Output {
				idx := i
				if err := reconcileOutputItem(&idx, rawItem, true, true, terminalCompleted); err != nil {
					return Response{}, err
				}
			}
			if err := emitUsageIfPresent(ev.Response.Usage); err != nil {
				return Response{}, err
			}
			// Terminal event reached; finish stream cleanly without requiring trailing [DONE].
			goto finalize

		case "response.failed":
			var ev struct {
				Response *openAIResponsesResponseObj `json:"response"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(requestID, secret),
					Message:   "failed to decode response.failed",
					Err:       err,
				}
			}
			if ev.Response != nil {
				if ev.Response.Model != "" {
					resp.Model = ev.Response.Model
				}
				if err := emitUsageIfPresent(ev.Response.Usage); err != nil {
					return Response{}, err
				}
			}
			return Response{}, responsesFailedError(ev.Response, requestID, secret)

		case "response.cancelled", "response.canceled":
			var ev struct {
				Response *openAIResponsesResponseObj `json:"response"`
			}
			_ = json.Unmarshal([]byte(data), &ev)
			if ev.Response != nil {
				if ev.Response.Model != "" {
					resp.Model = ev.Response.Model
				}
				if err := emitUsageIfPresent(ev.Response.Usage); err != nil {
					return Response{}, err
				}
			}
			return Response{}, responsesCanceledError(ctx, requestID, secret)

		default:
			// Ignore informational lifecycle/annotation events such as
			// response.content_part.added/done, response.reasoning_summary_part.added/done,
			// response.output_text.annotation.added, etc.
		}
	}

finalize:
	sort.Slice(items, func(i, j int) bool {
		if items[i].hasOutputIndex != items[j].hasOutputIndex {
			return items[i].hasOutputIndex
		}
		if items[i].hasOutputIndex && items[i].outputIndex != items[j].outputIndex {
			return items[i].outputIndex < items[j].outputIndex
		}
		return items[i].seq < items[j].seq
	})

	// Validate all function_call items atomically BEFORE emitting any EventToolCallReady.
	type validatedCall struct {
		item *responsesItemState
		call ToolCall
	}
	var validated []validatedCall

	for _, st := range items {
		if st.itemType != "function_call" {
			continue
		}
		statusLower := strings.ToLower(strings.TrimSpace(st.status))
		if statusLower == "incomplete" ||
			(statusLower == "in_progress" && !st.itemDone && !st.sawArgsDone) ||
			(terminalStatus == "incomplete" && !st.itemDone && !st.sawArgsDone) {
			return Response{}, &APIError{
				Kind:      ErrKindInvalidToolArgs,
				Protocol:  ProtocolOpenAIResponses,
				RequestID: RedactSecrets(requestID, secret),
				Message:   fmt.Sprintf("incomplete function_call %q (output_index=%d, call_id=%q)", st.name, st.effectiveToolIndex(), st.callID),
			}
		}
		if strings.TrimSpace(st.name) == "" {
			return Response{}, &APIError{
				Kind:      ErrKindInvalidToolArgs,
				Protocol:  ProtocolOpenAIResponses,
				RequestID: RedactSecrets(requestID, secret),
				Message:   fmt.Sprintf("function_call at output_index %d (call_id=%q) missing function name", st.effectiveToolIndex(), st.callID),
			}
		}
		callID := strings.TrimSpace(st.callID)
		if callID == "" {
			return Response{}, &APIError{
				Kind:      ErrKindInvalidToolArgs,
				Protocol:  ProtocolOpenAIResponses,
				RequestID: RedactSecrets(requestID, secret),
				Message:   fmt.Sprintf("function_call %q (output_index=%d) missing call_id", st.name, st.effectiveToolIndex()),
			}
		}

		// Prefer authoritative completed arguments (output_item.done / response.completed.output,
		// then function_call_arguments.done) over raw streamed fragments so throttled/partial
		// deltas never override the final snapshot, while still validating raw deltas when no
		// completion snapshot was sent.
		var rawArgs string
		switch {
		case st.hasDoneItemArgs:
			rawArgs = st.doneItemArgs
		case st.sawArgsDone:
			rawArgs = st.doneArgs
		case st.sawArgsDelta:
			rawArgs = st.argsBuf.String()
		default:
			rawArgs = st.addedArgs
		}
		validArgs, err := validateToolArguments(rawArgs)
		if err != nil {
			return Response{}, &APIError{
				Kind:      ErrKindInvalidToolArgs,
				Protocol:  ProtocolOpenAIResponses,
				RequestID: RedactSecrets(requestID, secret),
				Message:   fmt.Sprintf("function_call %q (output_index=%d, call_id=%q): %v", st.name, st.effectiveToolIndex(), callID, err),
			}
		}

		tc := ToolCall{
			ID:        callID,
			Name:      st.name,
			Arguments: validArgs,
		}
		validated = append(validated, validatedCall{item: st, call: tc})
	}

	// Flush any held function_call deltas whose call_id arrived only in terminal output.
	for _, vc := range validated {
		if err := flushPendingFunctionCallDeltas(vc.item); err != nil {
			return Response{}, err
		}
	}

	for _, vc := range validated {
		tcStored := vc.call.Clone()
		vc.item.toolCall = &tcStored
		resp.ToolCalls = append(resp.ToolCalls, vc.call)
		tcCopy := vc.call.Clone()
		if err := emitEvent(emit, Event{
			Type:          EventToolCallReady,
			ToolCallIndex: vc.item.effectiveToolIndex(),
			ToolCallID:    tcCopy.ID,
			ToolCallName:  tcCopy.Name,
			ToolCall:      &tcCopy,
		}); err != nil {
			return Response{}, err
		}
	}

	resp.Content = textBuf.String()
	resp.Thinking = thinkingBuf.String()
	resp.Blocks = assembleOpenAIResponsesBlocks(items, resp.Content, resp.Thinking)

	switch terminalStatus {
	case "incomplete":
		if incompleteReason == "max_output_tokens" {
			resp.StopReason = StopReasonMaxTokens
		} else {
			resp.StopReason = StopReasonOther
		}
	default:
		if len(resp.ToolCalls) > 0 {
			resp.StopReason = StopReasonToolUse
		} else {
			resp.StopReason = StopReasonEndTurn
		}
	}

	var doneUsage *Usage
	if !resp.Usage.IsEmpty() {
		u := resp.Usage.Clone()
		doneUsage = &u
	}
	if err := emitEvent(emit, Event{
		Type:       EventDone,
		Model:      resp.Model,
		StopReason: resp.StopReason,
		Usage:      doneUsage,
	}); err != nil {
		return Response{}, err
	}

	return resp, nil
}

func assembleOpenAIResponsesBlocks(items []*responsesItemState, fallbackText, fallbackThinking string) []ContentBlock {
	if len(items) == 0 {
		var out []ContentBlock
		if fallbackThinking != "" {
			out = append(out, ThinkingContentBlock(fallbackThinking, "", ProtocolOpenAIResponses))
		}
		if fallbackText != "" {
			out = append(out, TextBlock(fallbackText))
		}
		return out
	}

	out := make([]ContentBlock, 0, len(items))
	for _, st := range items {
		switch st.itemType {
		case "reasoning":
			if st.thinkingBuf.Len() > 0 {
				out = append(out, ThinkingContentBlock(st.thinkingBuf.String(), "", ProtocolOpenAIResponses))
			}
			if raw := buildReasoningProviderPayload(st); len(raw) > 0 {
				out = append(out, ProviderBlock(ProtocolOpenAIResponses, openAIResponsesProviderKindReasoning, raw))
			}
		case "message":
			if st.textBuf.Len() > 0 {
				out = append(out, TextBlock(st.textBuf.String()))
			}
		case "function_call":
			if st.toolCall != nil {
				out = append(out, ToolCallBlock(*st.toolCall))
				if st.itemID != "" {
					if metaBytes, err := json.Marshal(openAIResponsesFunctionCallMeta{
						ItemID: st.itemID,
						CallID: st.toolCall.ID,
					}); err == nil {
						out = append(out, ProviderBlock(ProtocolOpenAIResponses, openAIResponsesProviderKindFunctionCallMeta, metaBytes))
					}
				}
			}
		default:
			kind := strings.TrimSpace(st.itemType)
			if kind == "" {
				continue
			}
			candidate := &ProviderPayload{
				Protocol: ProtocolOpenAIResponses,
				Kind:     kind,
				Data:     st.rawItem,
			}
			if raw, ok := validOpenAIResponsesProviderItem(candidate); ok {
				out = append(out, ProviderBlock(ProtocolOpenAIResponses, kind, raw))
			}
		}
	}
	return out
}

func buildReasoningProviderPayload(st *responsesItemState) json.RawMessage {
	// Under stateless store:false mode, only reasoning items carrying non-empty
	// encrypted_content can be replayed safely without referencing unstored rs_* IDs.
	raw := bytes.TrimSpace(st.rawItem)
	if !st.hasEncrypted || len(raw) == 0 || !isValidJSONObject(raw) {
		return nil
	}
	return cloneRawMessage(raw)
}

func extractResponsesFunctionCallMeta(blocks []ContentBlock) map[string]string {
	var out map[string]string
	for _, b := range blocks {
		if b.Type != BlockProvider || b.Provider == nil {
			continue
		}
		if NormalizeProtocol(b.Provider.Protocol) != ProtocolOpenAIResponses {
			continue
		}
		if strings.TrimSpace(b.Provider.Kind) != openAIResponsesProviderKindFunctionCallMeta {
			continue
		}
		var meta openAIResponsesFunctionCallMeta
		if err := json.Unmarshal(b.Provider.Data, &meta); err != nil {
			continue
		}
		if strings.TrimSpace(meta.CallID) != "" && strings.TrimSpace(meta.ItemID) != "" {
			if out == nil {
				out = make(map[string]string)
			}
			out[meta.CallID] = meta.ItemID
		}
	}
	return out
}

func validOpenAIResponsesProviderItem(p *ProviderPayload) (json.RawMessage, bool) {
	if p == nil || NormalizeProtocol(p.Protocol) != ProtocolOpenAIResponses {
		return nil, false
	}
	kind := strings.TrimSpace(p.Kind)
	if kind == "" || kind == openAIResponsesProviderKindFunctionCallMeta {
		return nil, false
	}
	raw := bytes.TrimSpace(p.Data)
	if !isValidJSONObject(raw) {
		return nil, false
	}
	var hdr struct {
		Type             string `json:"type"`
		EncryptedContent string `json:"encrypted_content"`
	}
	if err := json.Unmarshal(raw, &hdr); err != nil || strings.TrimSpace(hdr.Type) != kind {
		return nil, false
	}
	if kind == openAIResponsesProviderKindReasoning && strings.TrimSpace(hdr.EncryptedContent) == "" {
		return nil, false
	}
	return cloneRawMessage(raw), true
}

func responsesCanceledError(ctx context.Context, requestID, secret string) error {
	cause := ctx.Err()
	if cause == nil {
		cause = context.Canceled
	}
	return &APIError{
		Kind:      ErrKindCanceled,
		Protocol:  ProtocolOpenAIResponses,
		RequestID: RedactSecrets(requestID, secret),
		Message:   "response canceled",
		Err:       cause,
	}
}

func responsesFailedError(r *openAIResponsesResponseObj, requestID, secret string) error {
	var errType, errCode, errMsg string
	if r != nil && r.Error != nil {
		errType = r.Error.Type
		errCode = stringifyAny(r.Error.Code)
		errMsg = r.Error.Message
	}
	code := firstNonEmpty(errCode, errType)
	kind := classifyOpenAIResponsesEventError(errCode, errType)
	return &APIError{
		Kind:      kind,
		Protocol:  ProtocolOpenAIResponses,
		Code:      RedactSecrets(code, secret),
		Message:   RedactSecrets(firstNonEmpty(errMsg, "response failed"), secret),
		RequestID: RedactSecrets(requestID, secret),
		// Unrecognized/absent response.failed codes default to transient upstream
		// stream failures so callers can retry safely, while explicit auth/bad_request
		// codes remain non-retryable.
		Transient: kind == ErrKindStream,
	}
}

func classifyOpenAIResponsesEventError(codes ...string) ErrorKind {
	return classifyProviderEventError(codes...)
}

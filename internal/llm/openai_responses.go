package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"charm.land/fantasy"
	fantasyopenai "charm.land/fantasy/providers/openai"
)

const (
	openAIResponsesProviderKindReasoning        = "reasoning"
	openAIResponsesProviderKindFunctionCallMeta = "function_call_meta"
	openAIResponsesProviderKindMessageMeta      = "message_meta"

	// Non-empty placeholder text passed to Fantasy's toResponsesPrompt for inline
	// raw input items; BodyMutator replaces items strictly by positional slot
	// index rather than matching text content so literal text can never collide.
	openAIResponsesRawItemPlaceholder = "__doro_responses_raw_item__"
)

type openAIResponsesClient struct {
	cfg          Config
	httpClient   *http.Client
	capsResolver func(model string) Capabilities
}

func (c *openAIResponsesClient) Protocol() Protocol { return ProtocolOpenAIResponses }

func (c *openAIResponsesClient) Capabilities(model string) Capabilities {
	caps, _ := c.resolveCapabilities(model)
	return caps
}

func (c *openAIResponsesClient) resolveCapabilities(model string) (Capabilities, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.cfg.Model)
	}
	baseCaps := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolOpenAIResponses,
		Provider: c.cfg.CatalogProvider,
		BaseURL:  strings.TrimSpace(c.cfg.BaseURL),
		Model:    m,
	})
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

// openAIResponsesText configures Responses API output text formatting.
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

type openAIResponsesFunctionCallMeta struct {
	ItemID string `json:"item_id"`
	CallID string `json:"call_id"`
}

type openAIResponsesMessageMeta struct {
	ItemID    string `json:"item_id,omitempty"`
	Phase     string `json:"phase"`
	TextIndex *int   `json:"text_index,omitempty"`
}

func (c *openAIResponsesClient) Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
	secret := c.cfg.APIKey.Value()
	if err := ctx.Err(); err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolOpenAIResponses, err, secret)
	}

	endpoint, providerBaseURL, err := resolveFantasyEndpoint(
		c.cfg.BaseURL,
		[]string{"/v1/responses", "/responses"},
		"/responses",
		"/v1/responses",
		"/responses",
	)
	if err != nil {
		return Response{}, &ConfigError{Field: "base_url", Message: "failed to resolve OpenAI Responses endpoint", Cause: err}
	}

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
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAIResponses, Err: err}
	}
	if err := ValidateEffort(eff, caps); err != nil {
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAIResponses, Err: err}
	}
	if len(req.StopSequences) > 0 {
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAIResponses, Message: "stop_sequences is not supported by openai-responses protocol"}
	}

	textCfg, err := c.buildResponsesTextConfig(req, caps)
	if err != nil {
		return Response{}, err
	}
	prompt, joinedInstructions, patchPlan, err := buildOpenAIResponsesPrompt(req, caps, req.OutputSchema != nil && textCfg == nil)
	if err != nil {
		return Response{}, err
	}

	maxOutputTokens := req.MaxTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = c.cfg.MaxTokens
	}

	effNorm := eff.Effective()
	var desiredEffort string
	switch {
	case effNorm.IsActive():
		desiredEffort = string(effNorm)
	case effNorm.IsOff():
		if !caps.Reasoning.IsUnsupported() {
			desiredEffort = "none"
		}
	}
	// Request encrypted_content on any model not known to lack reasoning (including
	// CapabilityUnknown gateway/aliased deployments) unless reasoning is explicitly
	// turned off, so store:false multi-turn replay receives encrypted reasoning
	// items from the very first turn.
	wantIncludeEncrypted := !effNorm.IsOff() && !caps.Reasoning.IsUnsupported()

	patchPlan.desiredEffort = desiredEffort
	patchPlan.wantIncludeEncrypted = wantIncludeEncrypted
	patchPlan.textCfg = textCfg
	patchPlan.temperature = req.Temperature

	// doro owns full conversation history locally; explicitly disable server-side
	// state persistence and strict tool schema rewriting.
	storeFalse, strictFalse := false, false
	respOpts := &fantasyopenai.ResponsesProviderOptions{
		Store:            &storeFalse,
		StrictJSONSchema: &strictFalse,
	}
	if joinedInstructions != "" {
		respOpts.Instructions = &joinedInstructions
	}
	if wantIncludeEncrypted {
		respOpts.Include = []fantasyopenai.IncludeType{fantasyopenai.IncludeReasoningEncryptedContent}
	}
	if desiredEffort != "" {
		re := fantasyopenai.ReasoningEffort(desiredEffort)
		respOpts.ReasoningEffort = &re
	}
	if len(req.Metadata) > 0 {
		meta := make(map[string]any, len(req.Metadata))
		for k, v := range req.Metadata {
			meta[k] = v
		}
		respOpts.Metadata = meta
	}

	inspector := newOpenAIResponsesSSEInspector(ctx, secret)
	callHTTPClient, callState := newFantasyCallHTTPClient(ctx, c.httpClient, fantasyCallOptions{
		Protocol:     ProtocolOpenAIResponses,
		Endpoint:     endpoint,
		Secret:       secret,
		BodyMutator:  makeOpenAIResponsesBodyMutator(patchPlan),
		SSEInspector: inspector,
	})
	inspector.state = callState
	defer callState.closeBody()

	prov, err := fantasyopenai.New(
		fantasyopenai.WithBaseURL(providerBaseURL),
		fantasyopenai.WithAPIKey(secret),
		fantasyopenai.WithHTTPClient(callHTTPClient),
		fantasyopenai.WithUseResponsesAPI(),
		fantasyopenai.WithResponsesAPIFunc(func(string) bool { return true }),
	)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolOpenAIResponses, err, callState, secret)
	}
	lm, err := prov.LanguageModel(ctx, model)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolOpenAIResponses, err, callState, secret)
	}

	call := fantasy.Call{
		Prompt:          prompt,
		Temperature:     req.Temperature,
		Tools:           toolDefsToFantasyTools(req.Tools, nil),
		ProviderOptions: fantasyopenai.NewResponsesProviderOptions(respOpts),
	}
	if maxOutputTokens > 0 {
		call.MaxOutputTokens = Int64Ptr(int64(maxOutputTokens))
	}

	stream, err := lm.Stream(ctx, call)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolOpenAIResponses, err, callState, secret)
	}

	var (
		resp          Response
		textBuf       strings.Builder
		thinkingBuf   strings.Builder
		textByKey     = make(map[string]*strings.Builder)
		thinkingByKey = make(map[string]*strings.Builder)
		toolBuf       = newFantasyToolCallBuffer()
		sawFinish     bool
		finishReason  fantasy.FinishReason
	)
	appendKeyed := func(m map[string]*strings.Builder, key, delta string) {
		if key == "" || delta == "" {
			return
		}
		sb := m[key]
		if sb == nil {
			sb = &strings.Builder{}
			m[key] = sb
		}
		sb.WriteString(delta)
	}

	streamErr := consumeFantasyStream(stream, func(part fantasy.StreamPart) error {
		if err := ctx.Err(); err != nil {
			return classifyStreamReadError(ctx, ProtocolOpenAIResponses, err, secret)
		}
		if part.Type == fantasy.StreamPartTypeWarnings || part.Type == fantasy.StreamPartTypeKeepalive {
			return nil
		}
		if err := emitPendingCallUsage(callState, emit, &resp); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return classifyStreamReadError(ctx, ProtocolOpenAIResponses, err, secret)
		}

		switch part.Type {
		case fantasy.StreamPartTypeTextDelta:
			if part.Delta != "" {
				textBuf.WriteString(part.Delta)
				appendKeyed(textByKey, part.ID, part.Delta)
				if err := emitEvent(emit, Event{Type: EventTextDelta, Text: part.Delta}); err != nil {
					return err
				}
			}

		case fantasy.StreamPartTypeReasoningDelta:
			if part.Delta != "" {
				thinkingBuf.WriteString(part.Delta)
				appendKeyed(thinkingByKey, part.ID, part.Delta)
				if err := emitEvent(emit, Event{Type: EventThinkingDelta, Thinking: part.Delta}); err != nil {
					return err
				}
			}

		case fantasy.StreamPartTypeToolInputStart:
			if part.ProviderExecuted {
				return nil
			}
			slot, err := toolBuf.startChecked(ProtocolOpenAIResponses, part.ID, part.ToolCallName, inspector.toolOutputIndex(part.ID))
			if err != nil {
				return err
			}
			if err := emitEvent(emit, Event{
				Type:          EventToolCallDelta,
				ToolCallIndex: slot.index,
				ToolCallID:    slot.id,
				ToolCallName:  slot.name,
			}); err != nil {
				return err
			}

		case fantasy.StreamPartTypeToolInputDelta:
			if part.ProviderExecuted {
				return nil
			}
			delta := part.Delta
			if delta == "" {
				delta = part.ToolCallInput
			}
			slot, ok := toolBuf.delta(part.ID, delta)
			if !ok {
				if _, err := toolBuf.startChecked(ProtocolOpenAIResponses, part.ID, part.ToolCallName, inspector.toolOutputIndex(part.ID)); err != nil {
					return err
				}
				slot, ok = toolBuf.delta(part.ID, delta)
				if !ok || slot == nil {
					return &APIError{Kind: ErrKindInvalidToolArgs, Protocol: ProtocolOpenAIResponses, Message: fmt.Sprintf("unable to track tool call delta for id %q", part.ID)}
				}
			}
			if idx := inspector.toolOutputIndex(part.ID); idx >= 0 {
				slot.index = idx
			}
			if err := emitEvent(emit, Event{
				Type:           EventToolCallDelta,
				ToolCallIndex:  slot.index,
				ToolCallID:     slot.id,
				ToolCallName:   slot.name,
				ArgumentsDelta: delta,
			}); err != nil {
				return err
			}

		case fantasy.StreamPartTypeToolInputEnd:
			if !part.ProviderExecuted {
				toolBuf.endInput(part.ID)
			}

		case fantasy.StreamPartTypeToolCall:
			if part.ProviderExecuted {
				return nil
			}
			slot, err := toolBuf.complete(ProtocolOpenAIResponses, part.ID, part.ToolCallName, part.ToolCallInput)
			if err != nil {
				return err
			}
			if idx := inspector.toolOutputIndex(part.ID); idx >= 0 {
				slot.index = idx
			}

		case fantasy.StreamPartTypeError:
			if err := emitPendingCallUsage(callState, emit, &resp); err != nil {
				return err
			}
			return classifyFantasyError(ctx, ProtocolOpenAIResponses, part.Error, callState, secret)

		case fantasy.StreamPartTypeFinish:
			sawFinish = true
			finishReason = part.FinishReason
			if _, seen := callState.currentUsage(); !seen {
				if u := fantasyUsageToDoroUsage(ProtocolOpenAIResponses, part.Usage); !u.IsEmpty() {
					callState.mergeUsage(u)
				}
			}
		}
		return nil
	})
	if streamErr != nil {
		return Response{}, streamErr
	}

	// Align tool slot indices strictly with orderedItems() (indexed items
	// ascending by output_index, followed by unindexed items in arrival order)
	// so EventToolCallReady, Response.ToolCalls, and assistant Blocks always
	// share the exact same deterministic order.
	ordered := inspector.orderedItems()
	canonicalToolIdx := canonicalResponsesToolIndices(ordered)
	for _, slot := range toolBuf.order {
		if idx, ok := canonicalToolIdx[slot.id]; ok {
			slot.index = idx
		} else if idx := inspector.toolOutputIndex(slot.id); idx >= 0 {
			slot.index = idx
		}
	}

	// Never dispatch tool calls on an incomplete Responses turn even if
	// incomplete_details.reason was empty/unrecognized by Fantasy v0.48.6.
	incomplete, incompleteReason := inspector.incompleteState()
	effectiveFinish := finishReason
	if incomplete && !isAbnormalFantasyFinishReason(effectiveFinish) {
		effectiveFinish = fantasy.FinishReasonLength
	}

	validatedCalls, err := finalizeFantasyStream(ctx, ProtocolOpenAIResponses, callState, toolBuf, effectiveFinish, sawFinish, secret, emit, &resp)
	if err != nil {
		return Response{}, err
	}

	callByID := make(map[string]ToolCall, len(validatedCalls))
	for _, vc := range validatedCalls {
		callByID[vc.call.ID] = vc.call
	}

	resp.Content = textBuf.String()
	resp.Thinking = thinkingBuf.String()
	resp.Blocks = assembleOpenAIResponsesBlocks(ordered, textByKey, thinkingByKey, callByID, resp.Content, resp.Thinking)

	switch {
	case incomplete && (incompleteReason == "max_output_tokens" || incompleteReason == "max_tokens"):
		resp.StopReason = StopReasonMaxTokens
	case incomplete:
		resp.StopReason = StopReasonOther
	case len(resp.ToolCalls) > 0:
		resp.StopReason = StopReasonToolUse
	default:
		resp.StopReason = StopReasonEndTurn
	}

	if err := ctx.Err(); err != nil {
		return Response{}, classifyStreamReadError(ctx, ProtocolOpenAIResponses, err, secret)
	}
	if err := emitFantasyStreamDone(emit, &resp); err != nil {
		return Response{}, err
	}
	return resp, nil
}

// buildResponsesTextConfig encodes Responses API text.format when the request
// carries an OutputSchema and the resolved model supports native structured outputs.
func (c *openAIResponsesClient) buildResponsesTextConfig(req Request, caps Capabilities) (*openAIResponsesText, error) {
	if req.OutputSchema == nil {
		return nil, nil
	}
	if err := req.OutputSchema.ValidateCompiled(); err != nil {
		return nil, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAIResponses, Err: err}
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

type responsesAssistantSlot struct {
	rawItem json.RawMessage
	phase   string
}

type responsesBodyPatchPlan struct {
	desiredEffort        string
	wantIncludeEncrypted bool
	textCfg              *openAIResponsesText
	temperature          *float64
	assistantSlots       []responsesAssistantSlot
	functionCallItemIDs  []string
}

// buildOpenAIResponsesPrompt translates Doro messages into a Fantasy Prompt
// plus a lightweight protocol-boundary patch plan for items Fantasy v0.48.6's
// toResponsesPrompt cannot represent natively.
func buildOpenAIResponsesPrompt(req Request, caps Capabilities, fallbackSchemaInInstructions bool) (fantasy.Prompt, string, responsesBodyPatchPlan, error) {
	var (
		instructionParts []string
		prompt           fantasy.Prompt
		plan             responsesBodyPatchPlan
	)
	if s := strings.TrimSpace(req.System); s != "" {
		instructionParts = append(instructionParts, s)
	}
	allowReasoningState := !caps.Reasoning.IsUnsupported()

	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if s := strings.TrimSpace(m.TextContent()); s != "" {
				instructionParts = append(instructionParts, s)
			}

		case RoleUser:
			var parts []fantasy.MessagePart
			for _, b := range m.Blocks {
				if b.Type == BlockText && b.Text != "" {
					parts = append(parts, fantasy.TextPart{Text: b.Text})
				}
			}
			if len(parts) > 0 {
				prompt = append(prompt, fantasy.Message{Role: fantasy.MessageRoleUser, Content: parts})
			}

		case RoleAssistant:
			fcMeta := extractResponsesFunctionCallMeta(m.Blocks)
			msgPhaseByTextIdx := extractResponsesMessagePhaseByIndex(m.Blocks)
			var parts []fantasy.MessagePart
			textIdx := 0
			for i := 0; i < len(m.Blocks); i++ {
				b := m.Blocks[i]
				switch b.Type {
				case BlockProvider:
					if b.Provider == nil || NormalizeProtocol(b.Provider.Protocol) != ProtocolOpenAIResponses {
						continue
					}
					kind := strings.TrimSpace(b.Provider.Kind)
					if kind == openAIResponsesProviderKindFunctionCallMeta || kind == openAIResponsesProviderKindMessageMeta {
						continue
					}
					if kind == openAIResponsesProviderKindReasoning && !allowReasoningState {
						// Drop incompatible reasoning items when switching to a model
						// known not to support reasoning (e.g. gpt-4o).
						continue
					}
					if raw, ok := validOpenAIResponsesProviderItem(b.Provider); ok {
						if kind == openAIResponsesProviderKindReasoning {
							raw = ensureReasoningReplaySummary(raw)
						}
						parts = append(parts, fantasy.TextPart{Text: openAIResponsesRawItemPlaceholder})
						plan.assistantSlots = append(plan.assistantSlots, responsesAssistantSlot{rawItem: raw})
					}

				case BlockThinking:
					// Readable thinking text is kept for UI/history and cross-protocol
					// views; Responses API wire reasoning items are replayed verbatim
					// via same-protocol encrypted BlockProvider("reasoning") only.

				case BlockText:
					if b.Text == "" {
						continue
					}
					parts = append(parts, fantasy.TextPart{Text: b.Text})
					phase := ""
					if allowReasoningState {
						if i+1 < len(m.Blocks) {
							phase = extractResponsesAdjacentMessagePhase(m.Blocks[i+1], textIdx)
						}
						if phase == "" {
							phase = msgPhaseByTextIdx[textIdx]
						}
					}
					textIdx++
					plan.assistantSlots = append(plan.assistantSlots, responsesAssistantSlot{phase: phase})

				case BlockToolCall:
					if b.ToolCall == nil {
						continue
					}
					callID := strings.TrimSpace(b.ToolCall.ID)
					if callID == "" {
						return nil, "", responsesBodyPatchPlan{}, &APIError{
							Kind:     ErrKindBadRequest,
							Protocol: ProtocolOpenAIResponses,
							Message:  fmt.Sprintf("assistant tool_call %q missing call_id for openai-responses", b.ToolCall.Name),
						}
					}
					args := string(bytes.TrimSpace(b.ToolCall.Arguments))
					if args == "" {
						args = "{}"
					}
					parts = append(parts, fantasy.ToolCallPart{ToolCallID: callID, ToolName: b.ToolCall.Name, Input: args})
					plan.functionCallItemIDs = append(plan.functionCallItemIDs, fcMeta[callID])
				}
			}
			if len(parts) > 0 {
				prompt = append(prompt, fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: parts})
			}

		case RoleTool:
			results := m.ToolResults()
			if len(results) == 0 {
				return nil, "", responsesBodyPatchPlan{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAIResponses, Message: "tool message missing tool_result"}
			}
			parts := make([]fantasy.MessagePart, 0, len(results))
			for _, tr := range results {
				callID := strings.TrimSpace(tr.ToolCallID)
				if callID == "" {
					return nil, "", responsesBodyPatchPlan{}, &APIError{
						Kind:     ErrKindBadRequest,
						Protocol: ProtocolOpenAIResponses,
						Message:  fmt.Sprintf("tool_result %q missing call_id for openai-responses", tr.Name),
					}
				}
				parts = append(parts, fantasy.ToolResultPart{
					ToolCallID: callID,
					Output:     fantasy.ToolResultOutputContentText{Text: tr.Content},
				})
			}
			prompt = append(prompt, fantasy.Message{Role: fantasy.MessageRoleTool, Content: parts})

		default:
			return nil, "", responsesBodyPatchPlan{}, &APIError{
				Kind:     ErrKindBadRequest,
				Protocol: ProtocolOpenAIResponses,
				Message:  fmt.Sprintf("unsupported message role %q", m.Role),
			}
		}
	}

	if fallbackSchemaInInstructions && req.OutputSchema != nil {
		if instr := OutputSchemaPromptInstruction(req.OutputSchema); instr != "" {
			instructionParts = append(instructionParts, instr)
		}
	}
	return prompt, strings.Join(instructionParts, "\n\n"), plan, nil
}

// makeOpenAIResponsesBodyMutator bridges specific OpenAI Responses request-body
// gaps in charm.land/fantasy v0.48.6 at the HTTP transport boundary:
//
//  1. Stateless store=false guard: guarantees `"store": false` on every request.
//     Removal condition: keep only if Fantasy changes default store semantics.
//  2. Reasoning effort, include, and temperature on custom/aliased models:
//     Fantasy v0.48.6's isResponsesReasoningModel uses a regex that misclassifies
//     custom model IDs (e.g. names containing "-chat" or "gpt-4" with overridden
//     capabilities), silently dropping `reasoning.effort` or stripping explicit
//     `temperature`.
//     Removal condition: remove once Fantasy honors explicit ResponsesProviderOptions
//     reasoning/temperature settings without overriding them via model-ID regexes.
//  3. Native `text.format` structured output injection (`--output-schema`):
//     Fantasy v0.48.6's responsesLanguageModel.Stream ignores ResponseTextConfigParam
//     (only StreamObject sets params.Text, which cannot coexist with function tools
//     or non-strict schemas).
//     Removal condition: remove once Fantasy ResponsesProviderOptions exposes TextFormat
//     on LanguageModel.Stream alongside tools.
//  4. Inline stateless replay in `input[]` (encrypted reasoning items, assistant
//     message `phase`, function_call `id`, and explicit `"type":"message"`):
//     Fantasy v0.48.6's toResponsesPrompt skips ContentTypeReasoning completely,
//     omits `phase` and `type` on EasyInputMessageParam, and omits `id` on
//     function_call items.
//     Removal condition: remove once Fantasy's toResponsesPrompt replays encrypted
//     reasoning items inline under store=false and preserves message phase + fc_* IDs.
func makeOpenAIResponsesBodyMutator(plan responsesBodyPatchPlan) func([]byte) ([]byte, error) {
	return func(body []byte) ([]byte, error) {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var root map[string]any
		if err := dec.Decode(&root); err != nil || root == nil {
			return body, nil
		}

		root["store"] = false

		if plan.desiredEffort != "" {
			rm, _ := root["reasoning"].(map[string]any)
			if rm == nil {
				rm = make(map[string]any)
			}
			rm["effort"] = plan.desiredEffort
			root["reasoning"] = rm
		} else {
			delete(root, "reasoning")
		}
		if plan.wantIncludeEncrypted {
			ensureStringSliceContains(root, "include", string(fantasyopenai.IncludeReasoningEncryptedContent))
		} else {
			delete(root, "include")
		}
		if plan.temperature != nil {
			root["temperature"] = *plan.temperature
		}
		if plan.textCfg != nil {
			root["text"] = plan.textCfg
		}

		rawInput, ok := root["input"].([]any)
		if !ok {
			root["input"] = []any{}
		} else {
			assistantIdx, fcIdx := 0, 0
			for i, elem := range rawInput {
				obj, ok := elem.(map[string]any)
				if !ok {
					continue
				}
				role, _ := obj["role"].(string)
				typ, _ := obj["type"].(string)
				switch {
				case role == "assistant" && (typ == "" || typ == "message"):
					if assistantIdx < len(plan.assistantSlots) {
						slot := plan.assistantSlots[assistantIdx]
						assistantIdx++
						if len(slot.rawItem) > 0 {
							rawInput[i] = slot.rawItem
							continue
						}
						if typ == "" {
							obj["type"] = "message"
						}
						if slot.phase != "" {
							obj["phase"] = slot.phase
						}
					} else if typ == "" {
						obj["type"] = "message"
					}
				case role == "user" && (typ == "" || typ == "message"):
					if typ == "" {
						obj["type"] = "message"
					}
				case typ == "function_call":
					if fcIdx < len(plan.functionCallItemIDs) {
						if itemID := plan.functionCallItemIDs[fcIdx]; itemID != "" {
							obj["id"] = itemID
						}
						fcIdx++
					}
				}
			}
			root["input"] = rawInput
		}

		return json.Marshal(root)
	}
}

func ensureStringSliceContains(root map[string]any, key, want string) {
	if existing, ok := root[key].([]any); ok {
		for _, v := range existing {
			if s, ok := v.(string); ok && s == want {
				return
			}
		}
		root[key] = append(existing, want)
		return
	}
	root[key] = []string{want}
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
	var cacheRead, reasoning *int64
	if u.InputTokensDetails != nil {
		cacheRead = cloneInt64Ptr(u.InputTokensDetails.CachedTokens)
	}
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
	ID               string  `json:"id"`
	Type             string  `json:"type"`
	Status           string  `json:"status"`
	Role             string  `json:"role"`
	Phase            string  `json:"phase"`
	CallID           string  `json:"call_id"`
	Name             string  `json:"name"`
	Arguments        *string `json:"arguments"`
	EncryptedContent string  `json:"encrypted_content"`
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

type responsesPartKey struct {
	kind string
	idx  int
}

type responsesItemState struct {
	outputIndex            int
	hasOutputIndex         bool
	seq                    int
	streamKey              string
	itemID                 string
	itemType               string
	status                 string
	phase                  string
	callID                 string
	name                   string
	argsBuf                strings.Builder
	sawArgsDelta           bool
	doneArgs               string
	hasDoneArgs            bool
	sawArgsDone            bool
	addedArgs              string
	doneItemArgs           string
	hasDoneItemArgs        bool
	itemDone               bool
	fantasyIdx             int64
	sentToFantasyAdded     bool
	sentToFantasyDone      bool
	fantasyReasoningActive bool
	pendingArgDeltas       []string
	rawItem                json.RawMessage
	hasEncrypted           bool
	seenParts              map[responsesPartKey]bool
}

func (st *responsesItemState) markPartSeen(kind string, idx int) (alreadySeen bool) {
	if st.seenParts == nil {
		st.seenParts = make(map[responsesPartKey]bool)
	}
	k := responsesPartKey{kind: kind, idx: idx}
	if st.seenParts[k] {
		return true
	}
	st.seenParts[k] = true
	return false
}

func (st *responsesItemState) effectiveToolIndex() int {
	if st.hasOutputIndex {
		return st.outputIndex
	}
	return st.seq
}

func (st *responsesItemState) authoritativeArgs() string {
	switch {
	case st.hasDoneItemArgs:
		return st.doneItemArgs
	case st.hasDoneArgs:
		return st.doneArgs
	case st.sawArgsDelta:
		return st.argsBuf.String()
	default:
		return st.addedArgs
	}
}

// openAIResponsesSSEInspector observes and normalizes Responses API SSE frames
// flowing into Fantasy v0.48.6's responsesLanguageModel.Stream.
//
// Fantasy v0.48.6 gaps bridged here (and their removal conditions):
//  1. Missing encrypted_content / output backfill / message phase:
//     Fantasy v0.48.6 ignores done.Item.EncryptedContent on output_item.done,
//     ignores completed.Response.Output and incomplete.Response.Output, ignores
//     message.phase, and drops reasoning_summary_text.done / output_text.done /
//     refusal events.
//     Removal condition: remove once Fantasy Stream() preserves encrypted_content
//     and phase across output_item.done and terminal response.output snapshots,
//     and emits unstreamed .done / refusal parts without duplication.
//  2. Spurious leading newline on response.reasoning_summary_part.added:
//     Fantasy v0.48.6 emits Delta:"\n" on every reasoning_summary_part.added
//     including summary index 0.
//     Removal condition: remove once Fantasy avoids emitting a leading "\n" on
//     the first summary part.
//  3. Interleaved function_call routing by item_id, delayed call_id, and
//     authoritative arguments.done / completed.output reconciliation:
//     Fantasy v0.48.6 routes function_call_arguments.delta solely by numeric
//     output_index (defaulting to 0 when omitted), does not reject mismatched
//     item_id collisions, ignores function_call_arguments.done, and emits empty
//     IDs when call_id arrives late.
//     Removal condition: remove once Fantasy correlates function_call events by
//     item_id + output_index + call_id and validates terminal completeness.
//  4. Nullable usage / actual model / error & cancel classification / duplicate
//     terminal suppression / `"error": null` guard:
//     Fantasy v0.48.6 flattens usage to non-nullable int64, omits response.model,
//     ignores response.cancelled, does not stop on the first terminal event, and
//     openai-go's ssestream aborts when top-level `"error": null` is present.
//     Removal condition: remove once Fantasy/openai-go exposes nullable usage,
//     model name, response.cancelled, terminal cutoff, and ignores `"error": null`.
type openAIResponsesSSEInspector struct {
	ctx              context.Context
	state            *fantasyCallState
	secret           string
	mu               sync.Mutex
	byIndex          map[int]*responsesItemState
	byItemID         map[string]*responsesItemState
	byCallID         map[string]*responsesItemState
	items            []*responsesItemState
	nextFantasyIdx   int64
	sawTerminal      bool
	terminalStatus   string
	incompleteReason string
}

func newOpenAIResponsesSSEInspector(ctx context.Context, secret string) *openAIResponsesSSEInspector {
	return &openAIResponsesSSEInspector{
		ctx:      ctx,
		secret:   secret,
		byIndex:  make(map[int]*responsesItemState),
		byItemID: make(map[string]*responsesItemState),
		byCallID: make(map[string]*responsesItemState),
	}
}

func (r *openAIResponsesSSEInspector) streamErr(reqID, msg string, err error) *APIError {
	return &APIError{
		Kind:      ErrKindStream,
		Protocol:  ProtocolOpenAIResponses,
		RequestID: RedactSecrets(reqID, r.secret),
		Message:   msg,
		Err:       err,
	}
}

func (r *openAIResponsesSSEInspector) toolOutputIndex(callID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.byCallID[callID]; ok {
		return st.effectiveToolIndex()
	}
	return -1
}

func (r *openAIResponsesSSEInspector) incompleteState() (bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.terminalStatus == "incomplete", r.incompleteReason
}

func (r *openAIResponsesSSEInspector) orderedItems() []*responsesItemState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.orderedItemsLocked()
}

func (r *openAIResponsesSSEInspector) orderedItemsLocked() []*responsesItemState {
	out := make([]*responsesItemState, len(r.items))
	copy(out, r.items)
	slices.SortFunc(out, func(a, b *responsesItemState) int {
		if a.hasOutputIndex != b.hasOutputIndex {
			if a.hasOutputIndex {
				return -1
			}
			return 1
		}
		if a.hasOutputIndex {
			if c := cmp.Compare(a.outputIndex, b.outputIndex); c != 0 {
				return c
			}
		}
		return cmp.Compare(a.seq, b.seq)
	})
	return out
}

func canonicalResponsesToolIndices(ordered []*responsesItemState) map[string]int {
	maxIndexed := -1
	for _, st := range ordered {
		if st.hasOutputIndex && st.outputIndex > maxIndexed {
			maxIndexed = st.outputIndex
		}
	}
	useOrdinal := maxIndexed >= math.MaxInt-len(ordered)
	nextUnindexed := 0
	if !useOrdinal && maxIndexed >= 0 {
		nextUnindexed = maxIndexed + 1
	}
	out := make(map[string]int, len(ordered))
	for i, st := range ordered {
		if st.itemType != "function_call" || st.callID == "" {
			continue
		}
		if useOrdinal {
			out[st.callID] = i
			continue
		}
		if st.hasOutputIndex {
			out[st.callID] = st.outputIndex
		} else {
			out[st.callID] = nextUnindexed
			nextUnindexed++
		}
	}
	return out
}

func (r *openAIResponsesSSEInspector) ensureFantasyIdx(st *responsesItemState) int64 {
	if st.fantasyIdx == 0 {
		r.nextFantasyIdx++
		st.fantasyIdx = r.nextFantasyIdx
	}
	return st.fantasyIdx
}

func (r *openAIResponsesSSEInspector) bindOutputIndex(st *responsesItemState, idx int, reqID string) error {
	if existing, ok := r.byIndex[idx]; ok && existing != st {
		return r.streamErr(reqID, fmt.Sprintf("output_index %d already bound to another item (%q vs %q)", idx, existing.itemID, st.itemID), nil)
	}
	if st.hasOutputIndex && st.outputIndex == idx {
		r.byIndex[idx] = st
		return nil
	}
	if st.hasOutputIndex && r.byIndex[st.outputIndex] == st {
		delete(r.byIndex, st.outputIndex)
	}
	st.outputIndex = idx
	st.hasOutputIndex = true
	r.byIndex[idx] = st
	return nil
}

func (r *openAIResponsesSSEInspector) registerItem(st *responsesItemState) {
	if st.streamKey == "" {
		st.streamKey = "item:" + strconv.Itoa(st.seq)
	}
	if st.itemID != "" {
		r.byItemID[st.itemID] = st
	}
	if st.callID != "" {
		r.byCallID[st.callID] = st
	}
}

func (r *openAIResponsesSSEInspector) mergeItemFields(st *responsesItemState, itemID, callID, itemType string, outputIndex *int, reqID string) (*responsesItemState, error) {
	if itemID != "" {
		if st.itemID != "" && st.itemID != itemID {
			return nil, r.streamErr(reqID, fmt.Sprintf("conflicting item_id %q for item %q", itemID, st.itemID), nil)
		}
		if existing, ok := r.byItemID[itemID]; ok && existing != st {
			return nil, r.streamErr(reqID, fmt.Sprintf("duplicate item_id %q across distinct items", itemID), nil)
		}
	}
	if callID != "" {
		if st.callID != "" && st.callID != callID {
			return nil, r.streamErr(reqID, fmt.Sprintf("conflicting call_id %q for item %q (already bound to %q)", callID, st.itemID, st.callID), nil)
		}
		if existing, ok := r.byCallID[callID]; ok && existing != st {
			return nil, r.streamErr(reqID, fmt.Sprintf("duplicate call_id %q across distinct items (%q vs %q)", callID, existing.itemID, firstNonEmpty(itemID, st.itemID)), nil)
		}
	}
	if itemType != "" && st.itemType != "" && st.itemType != itemType {
		return nil, r.streamErr(reqID, fmt.Sprintf("conflicting item type %q for item %q (already %q)", itemType, firstNonEmpty(itemID, st.itemID), st.itemType), nil)
	}
	if outputIndex != nil {
		if st.hasOutputIndex && st.outputIndex != *outputIndex {
			return nil, r.streamErr(reqID, fmt.Sprintf("conflicting output_index %d for item %q (already bound to %d)", *outputIndex, firstNonEmpty(itemID, st.itemID), st.outputIndex), nil)
		}
		if !st.hasOutputIndex {
			if err := r.bindOutputIndex(st, *outputIndex, reqID); err != nil {
				return nil, err
			}
		}
	}
	if itemID != "" && st.itemID == "" {
		st.itemID = itemID
	}
	if callID != "" && st.callID == "" {
		st.callID = callID
	}
	if itemType != "" && st.itemType == "" {
		st.itemType = itemType
	}
	r.registerItem(st)
	return st, nil
}

func (r *openAIResponsesSSEInspector) findItem(itemID string, outputIndex *int, reqID string) (*responsesItemState, error) {
	if itemID != "" {
		if st, ok := r.byItemID[itemID]; ok {
			if outputIndex != nil {
				if st.hasOutputIndex && st.outputIndex != *outputIndex {
					return nil, r.streamErr(reqID, fmt.Sprintf("conflicting output_index %d for item %q (already bound to %d)", *outputIndex, itemID, st.outputIndex), nil)
				}
				if !st.hasOutputIndex {
					if err := r.bindOutputIndex(st, *outputIndex, reqID); err != nil {
						return nil, err
					}
				}
			}
			return st, nil
		}
	}
	if outputIndex != nil {
		if st, ok := r.byIndex[*outputIndex]; ok {
			if itemID != "" {
				if st.itemID != "" && st.itemID != itemID {
					return nil, r.streamErr(reqID, fmt.Sprintf("conflicting item_id %q at output_index %d (already bound to %q)", itemID, *outputIndex, st.itemID), nil)
				}
				st.itemID = itemID
				r.byItemID[itemID] = st
			}
			return st, nil
		}
	}
	return nil, nil
}

func (r *openAIResponsesSSEInspector) getOrCreateItem(itemID, callID, itemType string, outputIndex *int, reqID string) (*responsesItemState, error) {
	if itemID != "" {
		if st, ok := r.byItemID[itemID]; ok {
			return r.mergeItemFields(st, itemID, callID, itemType, outputIndex, reqID)
		}
	}
	if callID != "" {
		if st, ok := r.byCallID[callID]; ok {
			return r.mergeItemFields(st, itemID, callID, itemType, outputIndex, reqID)
		}
	}
	if outputIndex != nil {
		if existing, ok := r.byIndex[*outputIndex]; ok {
			return r.mergeItemFields(existing, itemID, callID, itemType, outputIndex, reqID)
		}
	}
	st := &responsesItemState{
		seq:       len(r.items),
		streamKey: "item:" + strconv.Itoa(len(r.items)),
		itemID:    itemID,
		callID:    callID,
		itemType:  itemType,
	}
	if outputIndex != nil {
		if err := r.bindOutputIndex(st, *outputIndex, reqID); err != nil {
			return nil, err
		}
	}
	r.items = append(r.items, st)
	r.registerItem(st)
	return st, nil
}

func (r *openAIResponsesSSEInspector) InspectFrame(frame *fantasySSEFrame) ([]fantasySSEFrame, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.sawTerminal {
		return nil, true, nil
	}

	data := strings.TrimSpace(frame.Data)
	if data == "" {
		return nil, true, nil
	}
	reqID := r.state.requestIDValue()
	if data == "[DONE]" {
		apiErr := r.streamErr(reqID, "unexpected [DONE] before terminal response event", nil)
		apiErr.Transient = true
		return nil, true, apiErr
	}

	var envelope struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &envelope); err != nil {
		if strings.EqualFold(strings.TrimSpace(frame.Event), "error") {
			redacted := truncateDiagnosticText(RedactSecrets(data, r.secret), 512)
			apiErr := r.streamErr(reqID, redacted, nil)
			apiErr.Transient = isTransientTransportMessage(redacted)
			return nil, true, apiErr
		}
		return nil, true, r.streamErr(reqID, fmt.Sprintf("invalid OpenAI Responses SSE JSON: %s", RedactSecrets(err.Error(), r.secret)), nil)
	}

	evType := firstNonEmpty(envelope.Type, frame.Event)
	// Dispatch Responses terminal failure/cancellation events BEFORE the generic
	// top-level `"error"` check so response.cancelled preserves ErrKindCanceled +
	// usage and response.failed merges terminal model/usage even when a gateway
	// attaches a top-level `"error"` field alongside `"response"`.
	switch evType {
	case "response.failed", "response.cancelled", "response.canceled":
		var ev struct {
			Response *openAIResponsesResponseObj `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil && evType == "response.failed" {
			return nil, true, r.streamErr(reqID, "failed to decode response.failed", err)
		}
		if ev.Response != nil {
			if ev.Response.Model != "" {
				r.state.setModel(ev.Response.Model)
			}
			r.state.mergeUsage(ev.Response.Usage.toUsage())
		}
		if evType == "response.cancelled" || evType == "response.canceled" {
			return nil, true, responsesCanceledError(r.ctx, reqID, r.secret)
		}
		if !hasResponsesObjError(ev.Response) && hasJSONValue(envelope.Error) {
			apiErr, _ := parseProviderSSEError(ProtocolOpenAIResponses, data, frame.Event, reqID, r.secret, true)
			return nil, true, apiErr
		}
		return nil, true, responsesFailedError(ev.Response, reqID, r.secret)
	}

	if hasJSONValue(envelope.Error) || strings.EqualFold(strings.TrimSpace(frame.Event), "error") || strings.EqualFold(evType, "error") {
		apiErr, _ := parseProviderSSEError(ProtocolOpenAIResponses, data, frame.Event, reqID, r.secret, true)
		return nil, true, apiErr
	}
	if !strings.HasPrefix(evType, "response.") {
		if apiErr, ok := parseProviderSSEError(ProtocolOpenAIResponses, data, frame.Event, reqID, r.secret, false); ok {
			return nil, true, apiErr
		}
	}

	// Strip top-level `"error": null` (which triggers openai-go ssestream's
	// gjson.Exists() abort) and populate `"type"` when only `event:` carried it.
	needStripNullError := len(bytes.TrimSpace(envelope.Error)) > 0
	needInjectType := strings.TrimSpace(envelope.Type) == "" && strings.HasPrefix(evType, "response.")
	if needStripNullError || needInjectType {
		dec := json.NewDecoder(strings.NewReader(data))
		dec.UseNumber()
		var rawObj map[string]any
		if dec.Decode(&rawObj) == nil && rawObj != nil {
			if needStripNullError {
				delete(rawObj, "error")
			}
			if needInjectType {
				rawObj["type"] = evType
			}
			if cleaned, err := json.Marshal(rawObj); err == nil {
				data = string(cleaned)
				frame.Data = data
			}
		}
	}

	var (
		pre         []fantasySSEFrame
		dropCurrent bool
		terminalEOF bool
	)

	switch evType {
	case "response.created", "response.in_progress", "response.queued":
		var ev struct {
			Response *openAIResponsesResponseObj `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil, true, r.streamErr(reqID, fmt.Sprintf("failed to decode %s", evType), err)
		}
		if ev.Response != nil && ev.Response.Model != "" {
			r.state.setModel(ev.Response.Model)
		}

	case "response.output_item.added", "response.output_item.done":
		var ev struct {
			OutputIndex *int            `json:"output_index"`
			Item        json.RawMessage `json:"item"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil, true, r.streamErr(reqID, fmt.Sprintf("failed to decode %s", evType), err)
		}
		if ev.OutputIndex != nil && *ev.OutputIndex < 0 {
			return nil, true, r.streamErr(reqID, fmt.Sprintf("invalid negative output_index %d in %s", *ev.OutputIndex, evType), nil)
		}
		frames, drop, err := r.reconcileOutputItem(ev.OutputIndex, ev.Item, evType == "response.output_item.done", false, false, reqID)
		if err != nil {
			return nil, true, err
		}
		pre = append(pre, frames...)
		dropCurrent = drop

	case "response.output_text.delta", "response.output_text.done",
		"response.refusal.delta", "response.refusal.done",
		"response.reasoning_summary_text.delta", "response.reasoning_summary_text.done",
		"response.reasoning_text.delta", "response.reasoning_text.done":
		frames, drop, err := r.handlePartEvent(evType, data, reqID)
		if err != nil {
			return nil, true, err
		}
		pre = append(pre, frames...)
		dropCurrent = drop

	case "response.reasoning_summary_part.added":
		// Fantasy v0.48.6 emits a spurious "\n" delta on every
		// reasoning_summary_part.added (including index 0).
		dropCurrent = true

	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		var ev struct {
			ItemID      string  `json:"item_id"`
			OutputIndex *int    `json:"output_index"`
			Name        string  `json:"name"`
			Delta       string  `json:"delta"`
			Arguments   *string `json:"arguments"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil, true, r.streamErr(reqID, fmt.Sprintf("failed to decode %s", evType), err)
		}
		if ev.OutputIndex != nil && *ev.OutputIndex < 0 {
			return nil, true, r.streamErr(reqID, fmt.Sprintf("invalid negative output_index %d in %s", *ev.OutputIndex, evType), nil)
		}
		st, err := r.findItem(ev.ItemID, ev.OutputIndex, reqID)
		if err != nil {
			return nil, true, err
		}
		isDelta := evType == "response.function_call_arguments.delta"
		if st == nil || st.itemType != "function_call" || (isDelta && st.itemDone) {
			return nil, true, r.streamErr(reqID, fmt.Sprintf("received %s for unknown, closed, or non-function item (item_id=%q)", strings.TrimPrefix(evType, "response."), ev.ItemID), nil)
		}
		dropCurrent = true
		if isDelta {
			st.sawArgsDelta = true
			st.argsBuf.WriteString(ev.Delta)
			if st.callID == "" || !st.sentToFantasyAdded {
				st.pendingArgDeltas = append(st.pendingArgDeltas, ev.Delta)
			} else {
				pre = append(pre, makeSyntheticFunctionCallArgDeltaFrame(r.ensureFantasyIdx(st), st.itemID, ev.Delta))
			}
		} else {
			if ev.Name != "" && st.name == "" {
				st.name = ev.Name
			}
			if ev.Arguments != nil {
				st.doneArgs = *ev.Arguments
				st.hasDoneArgs = true
			}
			st.sawArgsDone = true
		}

	case "response.completed", "response.incomplete":
		var ev struct {
			Response *openAIResponsesResponseObj `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil, true, r.streamErr(reqID, fmt.Sprintf("failed to decode %s", evType), err)
		}
		if ev.Response == nil {
			return nil, true, r.streamErr(reqID, fmt.Sprintf("%s missing response object", evType), nil)
		}
		if ev.Response.Model != "" {
			r.state.setModel(ev.Response.Model)
		}
		r.state.mergeUsage(ev.Response.Usage.toUsage())

		status := "completed"
		if evType == "response.incomplete" {
			status = "incomplete"
		}
		switch strings.ToLower(strings.TrimSpace(ev.Response.Status)) {
		case "", "completed":
			// keep status derived from event type
		case "failed":
			return nil, true, responsesFailedError(ev.Response, reqID, r.secret)
		case "cancelled", "canceled":
			return nil, true, responsesCanceledError(r.ctx, reqID, r.secret)
		default:
			// Allowlist explicit "completed" only; treat "incomplete", "queued",
			// "in_progress", or any unrecognized status as incomplete so tools
			// are never dispatched on non-completed turns.
			status = "incomplete"
		}
		if hasResponsesObjError(ev.Response) {
			return nil, true, responsesFailedError(ev.Response, reqID, r.secret)
		}
		if ev.Response.IncompleteDetails != nil {
			r.incompleteReason = strings.ToLower(strings.TrimSpace(ev.Response.IncompleteDetails.Reason))
			if r.incompleteReason != "" {
				status = "incomplete"
			}
		}
		r.terminalStatus = status

		terminalCompleted := status == "completed"
		for i, rawItem := range ev.Response.Output {
			idx := i
			frames, _, err := r.reconcileOutputItem(&idx, rawItem, true, true, terminalCompleted, reqID)
			if err != nil {
				return nil, true, err
			}
			pre = append(pre, frames...)
		}

		// Atomically validate EVERY function_call across all reconciled output
		// snapshots BEFORE flushing any synthetic output_item.done to Fantasy.
		ordered := r.orderedItemsLocked()
		for _, st := range ordered {
			if st.itemType != "function_call" {
				continue
			}
			statusLower := strings.ToLower(strings.TrimSpace(st.status))
			if r.terminalStatus != "completed" ||
				(statusLower != "" && statusLower != "completed") ||
				(!st.itemDone && !st.sawArgsDone) {
				return nil, true, &APIError{
					Kind:      ErrKindInvalidToolArgs,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(reqID, r.secret),
					Message:   fmt.Sprintf("incomplete function_call %q (output_index=%d, call_id=%q)", st.name, st.effectiveToolIndex(), st.callID),
				}
			}
			if strings.TrimSpace(st.name) == "" {
				return nil, true, &APIError{
					Kind:      ErrKindInvalidToolArgs,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(reqID, r.secret),
					Message:   fmt.Sprintf("function_call at output_index %d (call_id=%q) missing function name", st.effectiveToolIndex(), st.callID),
				}
			}
			if strings.TrimSpace(st.callID) == "" {
				return nil, true, &APIError{
					Kind:      ErrKindInvalidToolArgs,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(reqID, r.secret),
					Message:   fmt.Sprintf("function_call %q (output_index=%d) missing call_id", st.name, st.effectiveToolIndex()),
				}
			}
			if _, err := validateToolArguments(st.authoritativeArgs()); err != nil {
				return nil, true, &APIError{
					Kind:      ErrKindInvalidToolArgs,
					Protocol:  ProtocolOpenAIResponses,
					RequestID: RedactSecrets(reqID, r.secret),
					Message:   fmt.Sprintf("tool call %q (output_index=%d, call_id=%q): %v", st.name, st.effectiveToolIndex(), st.callID, err),
				}
			}
		}
		for _, st := range ordered {
			if st.itemType == "reasoning" && st.fantasyReasoningActive {
				pre = append(pre, makeSyntheticReasoningItemFrame("response.output_item.done", st.streamKey))
				st.fantasyReasoningActive = false
			}
			if st.itemType == "function_call" && !st.sentToFantasyDone {
				pre = append(pre, r.flushFunctionCallToFantasy(st, true)...)
			}
		}

		r.sawTerminal = true
		// Return io.EOF via fantasySSEBodyGuard after flushing pre + terminal
		// frames so keep-alive proxies, post-completed disconnects, or duplicate
		// terminal frames can never hang, fail, or double-count a completed turn.
		terminalEOF = true
	}

	extra, drop := emitInspectorFrames(frame, pre, dropCurrent)
	if terminalEOF {
		return extra, drop, io.EOF
	}
	return extra, drop, nil
}

func (r *openAIResponsesSSEInspector) handlePartEvent(evType, data, reqID string) ([]fantasySSEFrame, bool, error) {
	var ev struct {
		ItemID       string `json:"item_id"`
		OutputIndex  *int   `json:"output_index"`
		ContentIndex int    `json:"content_index"`
		SummaryIndex int    `json:"summary_index"`
		Delta        string `json:"delta"`
		Text         string `json:"text"`
		Refusal      string `json:"refusal"`
	}
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		return nil, true, r.streamErr(reqID, fmt.Sprintf("failed to decode %s", evType), err)
	}
	if ev.OutputIndex != nil && *ev.OutputIndex < 0 {
		return nil, true, r.streamErr(reqID, fmt.Sprintf("invalid negative output_index %d in %s", *ev.OutputIndex, evType), nil)
	}
	if ev.ContentIndex < 0 || ev.SummaryIndex < 0 {
		return nil, true, r.streamErr(reqID, fmt.Sprintf("invalid negative part index in %s", evType), nil)
	}

	isDone := strings.HasSuffix(evType, ".done")
	var (
		itemType string
		partKind string
		partIdx  int
		payload  string
		synthEv  string
	)
	switch evType {
	case "response.output_text.delta", "response.output_text.done":
		itemType, partKind, partIdx, synthEv = "message", "text", ev.ContentIndex, "response.output_text.delta"
		payload = ev.Delta
		if isDone {
			payload = ev.Text
		}
	case "response.refusal.delta", "response.refusal.done":
		itemType, partKind, partIdx, synthEv = "message", "refusal", ev.ContentIndex, "response.output_text.delta"
		payload = ev.Delta
		if isDone {
			payload = ev.Refusal
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done":
		itemType, partKind, partIdx, synthEv = "reasoning", "summary", ev.SummaryIndex, "response.reasoning_summary_text.delta"
		payload = ev.Delta
		if isDone {
			payload = ev.Text
		}
	case "response.reasoning_text.delta", "response.reasoning_text.done":
		itemType, partKind, partIdx, synthEv = "reasoning", "reasoning", ev.ContentIndex, "response.reasoning_text.delta"
		payload = ev.Delta
		if isDone {
			payload = ev.Text
		}
	}

	if payload == "" {
		return nil, true, nil
	}
	st, err := r.getOrCreateItem(ev.ItemID, "", itemType, ev.OutputIndex, reqID)
	if err != nil {
		return nil, true, err
	}
	alreadySeen := st.markPartSeen(partKind, partIdx)
	if isDone && alreadySeen {
		return nil, true, nil
	}
	if itemType == "reasoning" {
		return r.ensureReasoningActiveAndEmitDelta(st, synthEv, partIdx, payload), true, nil
	}
	return []fantasySSEFrame{makeSyntheticTextDeltaFrame(st.streamKey, payload)}, true, nil
}

func (r *openAIResponsesSSEInspector) OnEOF() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.sawTerminal {
		apiErr := r.streamErr(r.state.requestIDValue(), "unexpected EOF before terminal response event", nil)
		apiErr.Transient = true
		return apiErr
	}
	return nil
}

func (r *openAIResponsesSSEInspector) reconcileOutputItem(
	outputIndex *int,
	raw json.RawMessage,
	isDone, fromTerminal, terminalCompleted bool,
	reqID string,
) ([]fantasySSEFrame, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, !fromTerminal, nil
	}
	var item openAIResponsesOutputItem
	if err := json.Unmarshal(trimmed, &item); err != nil {
		return nil, true, r.streamErr(reqID, "failed to decode OpenAI Responses output item", err)
	}
	itemType := strings.TrimSpace(item.Type)
	st, err := r.getOrCreateItem(item.ID, item.CallID, itemType, outputIndex, reqID)
	if err != nil {
		return nil, true, err
	}
	if item.Status != "" {
		st.status = item.Status
	} else if isDone && (!fromTerminal || terminalCompleted) && strings.EqualFold(strings.TrimSpace(st.status), "in_progress") {
		st.status = "completed"
	}
	if item.Name != "" {
		st.name = item.Name
	}
	if phase := strings.TrimSpace(item.Phase); phase != "" {
		st.phase = phase
	}

	if isDone {
		statusLower := strings.ToLower(strings.TrimSpace(st.status))
		if statusLower != "" && statusLower != "completed" {
			st.itemDone = false
		} else if !fromTerminal || statusLower == "completed" || terminalCompleted {
			st.itemDone = true
		}
	}

	var out []fantasySSEFrame
	switch itemType {
	case "message":
		if isDone {
			for idx, part := range item.Content {
				switch part.Type {
				case "output_text", "text":
					if part.Text != "" && !st.markPartSeen("text", idx) {
						out = append(out, makeSyntheticTextDeltaFrame(st.streamKey, part.Text))
					}
				case "refusal":
					if s := firstNonEmpty(part.Refusal, part.Text); s != "" && !st.markPartSeen("refusal", idx) {
						out = append(out, makeSyntheticTextDeltaFrame(st.streamKey, s))
					}
				}
			}
		}
		return out, false, nil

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
		if !isDone && !fromTerminal {
			if !st.fantasyReasoningActive {
				out = append(out, makeSyntheticReasoningItemFrame("response.output_item.added", st.streamKey))
				st.fantasyReasoningActive = true
			}
			return out, true, nil
		}
		if isDone {
			for idx, sp := range item.Summary {
				if sp.Text != "" && !st.markPartSeen("summary", idx) {
					out = append(out, r.ensureReasoningActiveAndEmitDelta(st, "response.reasoning_summary_text.delta", idx, sp.Text)...)
				}
			}
			for idx, cp := range item.Content {
				if cp.Text != "" && !st.markPartSeen("reasoning", idx) {
					out = append(out, r.ensureReasoningActiveAndEmitDelta(st, "response.reasoning_text.delta", idx, cp.Text)...)
				}
			}
			if !fromTerminal && st.fantasyReasoningActive {
				out = append(out, makeSyntheticReasoningItemFrame("response.output_item.done", st.streamKey))
				st.fantasyReasoningActive = false
			}
		}
		return out, true, nil

	case "function_call":
		if item.Arguments != nil {
			if isDone {
				st.doneItemArgs = *item.Arguments
				st.hasDoneItemArgs = true
			} else {
				st.addedArgs = *item.Arguments
			}
		}
		if fromTerminal || st.callID == "" {
			return nil, true, nil
		}
		if isDone {
			// Defer emitting synthetic response.output_item.done until normal
			// terminal response.completed merges all response.output snapshots
			// and validates the whole tool batch atomically. Still flush
			// synthetic added + pending deltas once call_id arrives on a normal
			// output_item.done so delayed-call_id deltas stream live.
			statusLower := strings.ToLower(strings.TrimSpace(st.status))
			if statusLower != "" && statusLower != "completed" {
				return nil, true, nil
			}
			if !st.sentToFantasyAdded {
				return r.flushFunctionCallToFantasy(st, false), true, nil
			}
			return nil, true, nil
		}
		return r.flushFunctionCallToFantasy(st, false), true, nil

	default:
		if itemType != "" && isValidJSONObject(trimmed) && (len(st.rawItem) == 0 || !fromTerminal) {
			st.rawItem = cloneRawMessage(trimmed)
		}
		return nil, false, nil
	}
}

func (r *openAIResponsesSSEInspector) ensureReasoningActiveAndEmitDelta(st *responsesItemState, evType string, idx int, delta string) []fantasySSEFrame {
	var frames []fantasySSEFrame
	if !st.fantasyReasoningActive {
		frames = append(frames, makeSyntheticReasoningItemFrame("response.output_item.added", st.streamKey))
		st.fantasyReasoningActive = true
	}
	// Always pass index 0 to Fantasy v0.48.6's reasoning delta handler so
	// negative or large provider content_index/summary_index values can never
	// panic or allocate huge slices in responsesLanguageModel.Stream; real
	// per-part deduplication is already tracked in st.seenParts.
	payload := map[string]any{"type": evType, "item_id": st.streamKey, "delta": delta}
	if evType == "response.reasoning_summary_text.delta" {
		payload["summary_index"] = 0
	} else {
		payload["content_index"] = 0
	}
	if raw, err := json.Marshal(payload); err == nil {
		frames = append(frames, fantasySSEFrame{Event: evType, Data: string(raw)})
	}
	return frames
}

func (r *openAIResponsesSSEInspector) flushFunctionCallToFantasy(st *responsesItemState, emitDone bool) []fantasySSEFrame {
	fIdx := r.ensureFantasyIdx(st)
	var frames []fantasySSEFrame
	if !st.sentToFantasyAdded {
		st.sentToFantasyAdded = true
		if raw, err := json.Marshal(map[string]any{
			"type":         "response.output_item.added",
			"output_index": fIdx,
			"item": map[string]any{
				"id": st.itemID, "type": "function_call", "status": "in_progress",
				"call_id": st.callID, "name": st.name, "arguments": "",
			},
		}); err == nil {
			frames = append(frames, fantasySSEFrame{Event: "response.output_item.added", Data: string(raw)})
		}
		if len(st.pendingArgDeltas) > 0 {
			pending := st.pendingArgDeltas
			st.pendingArgDeltas = nil
			for _, d := range pending {
				frames = append(frames, makeSyntheticFunctionCallArgDeltaFrame(fIdx, st.itemID, d))
			}
		}
	}
	if emitDone && !st.sentToFantasyDone {
		st.sentToFantasyDone = true
		if raw, err := json.Marshal(map[string]any{
			"type":         "response.output_item.done",
			"output_index": fIdx,
			"item": map[string]any{
				"id": st.itemID, "type": "function_call", "status": "completed",
				"call_id": st.callID, "name": st.name, "arguments": st.authoritativeArgs(),
			},
		}); err == nil {
			frames = append(frames, fantasySSEFrame{Event: "response.output_item.done", Data: string(raw)})
		}
	}
	return frames
}

func emitInspectorFrames(frame *fantasySSEFrame, pre []fantasySSEFrame, dropCurrent bool) ([]fantasySSEFrame, bool) {
	if !dropCurrent && len(pre) == 0 {
		return nil, false
	}
	total := len(pre)
	if !dropCurrent {
		total++
	}
	if total == 0 {
		return nil, true
	}
	all := make([]fantasySSEFrame, 0, total)
	all = append(all, pre...)
	if !dropCurrent {
		all = append(all, *frame)
	}
	*frame = all[0]
	return all[1:], false
}

func makeSyntheticTextDeltaFrame(itemID, delta string) fantasySSEFrame {
	raw, _ := json.Marshal(map[string]any{"type": "response.output_text.delta", "item_id": itemID, "delta": delta})
	return fantasySSEFrame{Event: "response.output_text.delta", Data: string(raw)}
}

func makeSyntheticReasoningItemFrame(evType, itemID string) fantasySSEFrame {
	status := "in_progress"
	if evType == "response.output_item.done" {
		status = "completed"
	}
	raw, _ := json.Marshal(map[string]any{
		"type": evType,
		"item": map[string]any{"id": itemID, "type": "reasoning", "status": status, "summary": []any{}},
	})
	return fantasySSEFrame{Event: evType, Data: string(raw)}
}

func makeSyntheticFunctionCallArgDeltaFrame(fantasyIdx int64, itemID, delta string) fantasySSEFrame {
	raw, _ := json.Marshal(map[string]any{
		"type": "response.function_call_arguments.delta", "output_index": fantasyIdx, "item_id": itemID, "delta": delta,
	})
	return fantasySSEFrame{Event: "response.function_call_arguments.delta", Data: string(raw)}
}

func assembleOpenAIResponsesBlocks(
	items []*responsesItemState,
	textByKey map[string]*strings.Builder,
	thinkingByKey map[string]*strings.Builder,
	callByID map[string]ToolCall,
	fallbackText, fallbackThinking string,
) []ContentBlock {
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
	textIdx := 0
	for _, st := range items {
		switch st.itemType {
		case "reasoning":
			if sb := thinkingByKey[st.streamKey]; sb != nil && sb.Len() > 0 {
				out = append(out, ThinkingContentBlock(sb.String(), "", ProtocolOpenAIResponses))
			}
			if raw := buildReasoningProviderPayload(st); len(raw) > 0 {
				out = append(out, ProviderBlock(ProtocolOpenAIResponses, openAIResponsesProviderKindReasoning, raw))
			}
		case "message":
			if sb := textByKey[st.streamKey]; sb != nil && sb.Len() > 0 {
				out = append(out, TextBlock(sb.String()))
				if st.phase != "" {
					idx := textIdx
					if metaBytes, err := json.Marshal(openAIResponsesMessageMeta{ItemID: st.itemID, Phase: st.phase, TextIndex: &idx}); err == nil {
						out = append(out, ProviderBlock(ProtocolOpenAIResponses, openAIResponsesProviderKindMessageMeta, metaBytes))
					}
				}
				textIdx++
			}
		case "function_call":
			if tc, ok := callByID[st.callID]; ok {
				out = append(out, ToolCallBlock(tc))
				if st.itemID != "" {
					if metaBytes, err := json.Marshal(openAIResponsesFunctionCallMeta{ItemID: st.itemID, CallID: tc.ID}); err == nil {
						out = append(out, ProviderBlock(ProtocolOpenAIResponses, openAIResponsesProviderKindFunctionCallMeta, metaBytes))
					}
				}
			}
		default:
			kind := strings.TrimSpace(st.itemType)
			if kind == "" {
				continue
			}
			if raw, ok := validOpenAIResponsesProviderItem(&ProviderPayload{Protocol: ProtocolOpenAIResponses, Kind: kind, Data: st.rawItem}); ok {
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
		if b.Type != BlockProvider || b.Provider == nil ||
			NormalizeProtocol(b.Provider.Protocol) != ProtocolOpenAIResponses ||
			strings.TrimSpace(b.Provider.Kind) != openAIResponsesProviderKindFunctionCallMeta {
			continue
		}
		var meta openAIResponsesFunctionCallMeta
		if json.Unmarshal(b.Provider.Data, &meta) == nil &&
			strings.TrimSpace(meta.CallID) != "" && strings.TrimSpace(meta.ItemID) != "" {
			if out == nil {
				out = make(map[string]string)
			}
			out[meta.CallID] = meta.ItemID
		}
	}
	return out
}

func extractResponsesAdjacentMessagePhase(b ContentBlock, textIdx int) string {
	if b.Type != BlockProvider || b.Provider == nil ||
		NormalizeProtocol(b.Provider.Protocol) != ProtocolOpenAIResponses ||
		strings.TrimSpace(b.Provider.Kind) != openAIResponsesProviderKindMessageMeta {
		return ""
	}
	var meta openAIResponsesMessageMeta
	if json.Unmarshal(b.Provider.Data, &meta) != nil {
		return ""
	}
	if meta.TextIndex != nil && *meta.TextIndex != textIdx {
		return ""
	}
	return strings.TrimSpace(meta.Phase)
}

func extractResponsesMessagePhaseByIndex(blocks []ContentBlock) map[int]string {
	var out map[int]string
	for _, b := range blocks {
		if b.Type != BlockProvider || b.Provider == nil ||
			NormalizeProtocol(b.Provider.Protocol) != ProtocolOpenAIResponses ||
			strings.TrimSpace(b.Provider.Kind) != openAIResponsesProviderKindMessageMeta {
			continue
		}
		var meta openAIResponsesMessageMeta
		if json.Unmarshal(b.Provider.Data, &meta) != nil || meta.TextIndex == nil || *meta.TextIndex < 0 {
			continue
		}
		if phase := strings.TrimSpace(meta.Phase); phase != "" {
			if out == nil {
				out = make(map[int]string)
			}
			out[*meta.TextIndex] = phase
		}
	}
	return out
}

func ensureReasoningReplaySummary(raw json.RawMessage) json.RawMessage {
	// Strict OpenAI /v1/responses requires `"summary"` (array, may be empty) on
	// replayed reasoning input items; normalize missing/null `"summary"` to `[]`.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return cloneRawMessage(raw)
	}
	if existing, ok := obj["summary"]; ok && hasJSONValue(existing) {
		return cloneRawMessage(raw)
	}
	obj["summary"] = json.RawMessage(`[]`)
	normalized, err := json.Marshal(obj)
	if err != nil {
		return cloneRawMessage(raw)
	}
	return normalized
}

func validOpenAIResponsesProviderItem(p *ProviderPayload) (json.RawMessage, bool) {
	if p == nil || NormalizeProtocol(p.Protocol) != ProtocolOpenAIResponses {
		return nil, false
	}
	kind := strings.TrimSpace(p.Kind)
	if kind == "" || kind == openAIResponsesProviderKindFunctionCallMeta || kind == openAIResponsesProviderKindMessageMeta {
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

func hasResponsesObjError(r *openAIResponsesResponseObj) bool {
	return r != nil && r.Error != nil &&
		(strings.TrimSpace(r.Error.Message) != "" || stringifyAny(r.Error.Code) != "" || strings.TrimSpace(r.Error.Type) != "")
}

func responsesFailedError(r *openAIResponsesResponseObj, requestID, secret string) error {
	var errType, errCode, errMsg string
	if r != nil && r.Error != nil {
		errType = r.Error.Type
		errCode = stringifyAny(r.Error.Code)
		errMsg = r.Error.Message
	}
	code := firstNonEmpty(errCode, errType)
	kind := classifyProviderEventError(errCode, errType)
	return &APIError{
		Kind:      kind,
		Protocol:  ProtocolOpenAIResponses,
		Code:      RedactSecrets(code, secret),
		Message:   RedactSecrets(firstNonEmpty(errMsg, "response failed"), secret),
		RequestID: RedactSecrets(requestID, secret),
		Transient: kind == ErrKindStream,
	}
}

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
	"sync"

	"charm.land/fantasy"
	fantasyanthropic "charm.land/fantasy/providers/anthropic"
)

const (
	anthropicVersion                = "2023-06-01"
	anthropicDefaultMaxTokens       = 16384
	anthropicLegacyClaude3Max       = 4096
	anthropicLegacyClaude35Max      = 8192
	anthropicMinThinkingBudget      = 1024
	anthropicThinkingOutputReserve  = 4096
	anthropicMaxCacheBreakpoints    = 4
	anthropicThinkingOnlySentinel   = "\x00__doro_thinking_only_turn__\x00"
	anthropicRawBlockSentinelPrefix = "\x00__doro_raw_provider_block__:"
)

type anthropicClient struct {
	cfg          Config
	httpClient   *http.Client
	capsResolver func(model string) Capabilities
}

func (c *anthropicClient) Protocol() Protocol { return ProtocolAnthropic }

func (c *anthropicClient) Capabilities(model string) Capabilities {
	caps, _ := c.resolveCapabilities(model)
	return caps
}

func (c *anthropicClient) resolveCapabilities(model string) (Capabilities, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.cfg.Model)
	}
	defaults := DefaultCapabilities(ProtocolAnthropic, m)
	if !defaults.Reasoning.IsKnown() || !defaults.StructuredOutput.IsKnown() {
		if major, minor, ok := parseClaudeModelVersion(m); ok {
			if !defaults.Reasoning.IsKnown() {
				if major < 3 || (major == 3 && minor <= 5) {
					defaults.Reasoning = CapabilityUnsupported
				} else if major >= 4 || (major == 3 && minor >= 7) {
					defaults.Reasoning = CapabilitySupported
				}
			}
			if !defaults.StructuredOutput.IsKnown() {
				if major < 3 || (major == 3 && minor <= 5) {
					defaults.StructuredOutput = CapabilityUnsupported
				} else if major >= 4 {
					defaults.StructuredOutput = CapabilitySupported
				}
			}
		}
	}
	base := MergeCapabilities(defaults, c.cfg.Capabilities)
	if c.capsResolver != nil {
		ov := c.capsResolver(m)
		if err := ov.Validate(); err != nil {
			return base, err
		}
		return base.Merge(ov), nil
	}
	return base, nil
}

type anthropicThinkingPlan struct {
	maxTokens      int
	thinkingType   string // "", "disabled", "enabled", "adaptive"
	budgetTokens   int
	adaptiveEffort string
}

func (c *anthropicClient) Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
	secret := c.cfg.APIKey.Value()
	if err := ctx.Err(); err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolAnthropic, err, secret)
	}

	endpoint, providerBaseURL, err := resolveFantasyEndpoint(
		c.cfg.BaseURL,
		[]string{"/v1/messages", "/messages"},
		"/messages",
		"/v1/messages",
		"/v1/messages",
	)
	if err != nil {
		return Response{}, &ConfigError{Field: "base_url", Message: "failed to resolve Anthropic messages endpoint", Cause: err}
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
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolAnthropic, Err: err}
	}
	if err := ValidateEffort(eff, caps); err != nil {
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolAnthropic, Err: err}
	}
	if req.OutputSchema != nil {
		if err := req.OutputSchema.ValidateCompiled(); err != nil {
			return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolAnthropic, Err: err}
		}
	}

	useNativeSchema := req.OutputSchema != nil && caps.StructuredOutput.IsSupported() && req.OutputSchema.IsStrictNativeCompatible()
	prompt, joinedSystem, emptyToolResultIDs, hasThinkingOnlyTurn, rawProviderBlocks, err := buildAnthropicFantasyPrompt(req, caps, useNativeSchema)
	if err != nil {
		return Response{}, err
	}

	effectiveEffort := eff
	if effectiveEffort.IsActive() && !anthropicPromptSupportsThinking(prompt) {
		effectiveEffort = EffortDefault
	}
	plan, err := resolveAnthropicThinkingAndMaxTokens(model, effectiveEffort, caps, req.MaxTokens, c.cfg.MaxTokens)
	if err != nil {
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolAnthropic, Err: err}
	}

	var lastToolOpts fantasy.ProviderOptions
	if caps.PromptCaching.IsSupported() {
		lastToolOpts = applyAnthropicPromptCacheBreakpoints(&prompt, joinedSystem, len(req.Tools) > 0)
	} else if joinedSystem != "" {
		prompt = stripSystemMessagesFromPrompt(prompt)
	}

	extraBody := make(map[string]any)
	if !caps.PromptCaching.IsSupported() && joinedSystem != "" {
		extraBody["system"] = joinedSystem
	}
	if len(req.StopSequences) > 0 {
		extraBody["stop_sequences"] = req.StopSequences
	}

	sendReasoning := !caps.Reasoning.IsUnsupported()
	anthOpts := &fantasyanthropic.ProviderOptions{SendReasoning: &sendReasoning}
	switch plan.thinkingType {
	case "disabled":
		extraBody["thinking"] = map[string]any{"type": "disabled"}
	case "enabled":
		anthOpts.Thinking = &fantasyanthropic.ThinkingProviderOption{BudgetTokens: int64(plan.budgetTokens)}
	case "adaptive":
		effVal := fantasyanthropic.Effort(plan.adaptiveEffort)
		anthOpts.Effort = &effVal
	}
	if useNativeSchema && req.OutputSchema != nil {
		var schemaObj any
		if err := json.Unmarshal(req.OutputSchema.SchemaBytes(), &schemaObj); err != nil {
			return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolAnthropic, Err: err}
		}
		formatObj := map[string]any{"type": "json_schema", "schema": schemaObj}
		if plan.adaptiveEffort != "" {
			extraBody["output_config.format"] = formatObj
		} else {
			extraBody["output_config"] = map[string]any{"format": formatObj}
		}
	}
	if len(extraBody) > 0 {
		anthOpts.ExtraBody = extraBody
	}

	stripAutoThinking := plan.thinkingType == "" && isAnthropicFantasyAutoAdaptiveModel(model)
	var bodyMutator func([]byte) ([]byte, error)
	if len(emptyToolResultIDs) > 0 || hasThinkingOnlyTurn || len(rawProviderBlocks) > 0 || stripAutoThinking {
		bodyMutator = makeAnthropicBodyMutator(emptyToolResultIDs, hasThinkingOnlyTurn, rawProviderBlocks, stripAutoThinking)
	}

	inspector := &anthropicSSEInspector{
		secret:           secret,
		blocks:           make(map[int]*anthropicWireBlockInfo),
		toolIdxByID:      make(map[string]int),
		seenToolIDs:      make(map[string]int),
		toolInitialInput: make(map[string]bool),
	}
	callHTTPClient, callState := newFantasyCallHTTPClient(ctx, c.httpClient, fantasyCallOptions{
		Protocol:     ProtocolAnthropic,
		Endpoint:     endpoint,
		Secret:       secret,
		BodyMutator:  bodyMutator,
		SSEInspector: inspector,
	})
	inspector.state = callState
	defer callState.closeBody()

	prov, err := fantasyanthropic.New(
		fantasyanthropic.WithBaseURL(providerBaseURL),
		fantasyanthropic.WithAPIKey(secret),
		fantasyanthropic.WithHeaders(map[string]string{"Authorization": "Bearer " + secret}),
		fantasyanthropic.WithHTTPClient(callHTTPClient),
	)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolAnthropic, err, callState, secret)
	}
	lm, err := prov.LanguageModel(ctx, model)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolAnthropic, err, callState, secret)
	}

	// Anthropic rejects temperature != 1 when thinking is active.
	temp := req.Temperature
	if plan.thinkingType == "enabled" || plan.thinkingType == "adaptive" {
		temp = nil
	}
	call := fantasy.Call{
		Prompt:          prompt,
		MaxOutputTokens: Int64Ptr(int64(plan.maxTokens)),
		Temperature:     temp,
		Tools:           toolDefsToFantasyTools(req.Tools, lastToolOpts),
		ProviderOptions: fantasyanthropic.NewProviderOptions(anthOpts),
	}

	stream, err := lm.Stream(ctx, call)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolAnthropic, err, callState, secret)
	}

	type streamBlock struct {
		index        int
		kind         string
		textBuf      strings.Builder
		thinkingBuf  strings.Builder
		signatureBuf strings.Builder
		redactedData string
		toolID       string
	}
	var (
		resp                    Response
		blocks                  = make(map[int]*streamBlock)
		toolBuf                 = newFantasyToolCallBuffer()
		providerExecutedToolIDs = make(map[string]bool)
		sawFinish               bool
		finishReason            fantasy.FinishReason
		nextFallback            = 0
	)
	toolBuf.requireWireArgs = true
	getOrCreateBlock := func(idx int, kind string) *streamBlock {
		if idx < 0 {
			idx = nextFallback
		}
		if idx >= nextFallback {
			nextFallback = idx + 1
		}
		if existing, ok := blocks[idx]; ok {
			if existing.kind == "" {
				existing.kind = kind
			}
			return existing
		}
		blk := &streamBlock{index: idx, kind: kind}
		blocks[idx] = blk
		return blk
	}

	streamErr := consumeFantasyStream(stream, func(part fantasy.StreamPart) error {
		if err := ctx.Err(); err != nil {
			return classifyStreamReadError(ctx, ProtocolAnthropic, err, secret)
		}
		if part.Type == fantasy.StreamPartTypeWarnings || part.Type == fantasy.StreamPartTypeKeepalive {
			return nil
		}
		if err := emitPendingCallUsage(callState, emit, &resp); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return classifyStreamReadError(ctx, ProtocolAnthropic, err, secret)
		}
		switch part.Type {
		case fantasy.StreamPartTypeTextStart:
			getOrCreateBlock(parseNonNegIndex(part.ID), "text")
		case fantasy.StreamPartTypeTextDelta:
			if part.Delta != "" {
				blk := getOrCreateBlock(parseNonNegIndex(part.ID), "text")
				blk.textBuf.WriteString(part.Delta)
				if err := emitEvent(emit, Event{Type: EventTextDelta, Text: part.Delta}); err != nil {
					return err
				}
			}
		case fantasy.StreamPartTypeReasoningStart:
			idx := parseNonNegIndex(part.ID)
			if meta := extractAnthropicReasoningMeta(part.ProviderMetadata); meta != nil && meta.RedactedData != "" {
				getOrCreateBlock(idx, "redacted_thinking").redactedData = meta.RedactedData
			} else {
				blk := getOrCreateBlock(idx, "thinking")
				if meta != nil && meta.Signature != "" {
					blk.signatureBuf.WriteString(meta.Signature)
				}
			}
		case fantasy.StreamPartTypeReasoningDelta:
			blk := getOrCreateBlock(parseNonNegIndex(part.ID), "thinking")
			if part.Delta != "" {
				blk.thinkingBuf.WriteString(part.Delta)
				if err := emitEvent(emit, Event{Type: EventThinkingDelta, Thinking: part.Delta}); err != nil {
					return err
				}
			}
			if meta := extractAnthropicReasoningMeta(part.ProviderMetadata); meta != nil && meta.Signature != "" {
				blk.signatureBuf.WriteString(meta.Signature)
			}
		case fantasy.StreamPartTypeReasoningEnd:
			idx := parseNonNegIndex(part.ID)
			if meta := extractAnthropicReasoningMeta(part.ProviderMetadata); meta != nil {
				if meta.RedactedData != "" {
					getOrCreateBlock(idx, "redacted_thinking").redactedData = meta.RedactedData
				} else if meta.Signature != "" {
					if blk := getOrCreateBlock(idx, "thinking"); blk.signatureBuf.Len() == 0 {
						blk.signatureBuf.WriteString(meta.Signature)
					}
				}
			}
		case fantasy.StreamPartTypeToolInputStart:
			if part.ProviderExecuted {
				if part.ID != "" {
					providerExecutedToolIDs[part.ID] = true
				}
				return nil
			}
			blk := getOrCreateBlock(inspector.toolBlockIndex(part.ID), "tool_use")
			blk.toolID = part.ID
			slot, err := toolBuf.startChecked(ProtocolAnthropic, part.ID, part.ToolCallName, blk.index)
			if err != nil {
				return err
			}
			if inspector.toolHasInitialInput(part.ID) {
				toolBuf.markHasWireArgs(part.ID)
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
			if part.ProviderExecuted || providerExecutedToolIDs[part.ID] {
				return nil
			}
			delta := part.ToolCallInput
			if delta == "" {
				delta = part.Delta
			}
			slot, ok := toolBuf.delta(part.ID, delta)
			if !ok || slot == nil {
				return &APIError{
					Kind:     ErrKindInvalidToolArgs,
					Protocol: ProtocolAnthropic,
					Message:  fmt.Sprintf("received tool input delta for unknown or empty tool call id %q", part.ID),
				}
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
			if part.ProviderExecuted || providerExecutedToolIDs[part.ID] {
				return nil
			}
			toolBuf.endInput(part.ID)
		case fantasy.StreamPartTypeToolCall:
			if part.ProviderExecuted || providerExecutedToolIDs[part.ID] {
				return nil
			}
			if _, err := toolBuf.complete(ProtocolAnthropic, part.ID, part.ToolCallName, part.ToolCallInput); err != nil {
				return err
			}
		case fantasy.StreamPartTypeError:
			return classifyFantasyError(ctx, ProtocolAnthropic, part.Error, callState, secret)
		case fantasy.StreamPartTypeFinish:
			sawFinish = true
			finishReason = part.FinishReason
			if _, seen := callState.currentUsage(); !seen {
				if u := fantasyUsageToDoroUsage(ProtocolAnthropic, part.Usage); !u.IsEmpty() {
					callState.mergeUsage(u)
				}
			}
		}
		return nil
	})
	if streamErr != nil {
		return Response{}, streamErr
	}

	validatedCalls, err := finalizeFantasyStream(ctx, ProtocolAnthropic, callState, toolBuf, finishReason, sawFinish, secret, emit, &resp)
	if err != nil {
		return Response{}, err
	}

	callByIndex := make(map[int]ToolCall, len(validatedCalls))
	for _, vc := range validatedCalls {
		callByIndex[vc.index] = vc.call
	}

	indices := make([]int, 0, len(blocks))
	for idx := range blocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	var textSB, thinkingSB strings.Builder
	for _, idx := range indices {
		blk := blocks[idx]
		switch blk.kind {
		case "text":
			if blk.textBuf.Len() > 0 {
				t := blk.textBuf.String()
				textSB.WriteString(t)
				resp.Blocks = append(resp.Blocks, TextBlock(t))
			}
		case "thinking":
			if blk.thinkingBuf.Len() > 0 || blk.signatureBuf.Len() > 0 {
				th := blk.thinkingBuf.String()
				thinkingSB.WriteString(th)
				resp.Blocks = append(resp.Blocks, ThinkingContentBlock(th, blk.signatureBuf.String(), ProtocolAnthropic))
			}
		case "redacted_thinking":
			if blk.redactedData != "" {
				if raw, err := json.Marshal(struct {
					Type string `json:"type"`
					Data string `json:"data"`
				}{Type: "redacted_thinking", Data: blk.redactedData}); err == nil {
					resp.Blocks = append(resp.Blocks, ProviderBlock(ProtocolAnthropic, "redacted_thinking", raw))
				}
			}
		case "tool_use":
			if tc, ok := callByIndex[blk.index]; ok && tc.ID == blk.toolID {
				resp.Blocks = append(resp.Blocks, ToolCallBlock(tc))
			}
		}
	}

	resp.Content = textSB.String()
	resp.Thinking = thinkingSB.String()
	if inspector.rawStopReasonValue() == "stop_sequence" {
		resp.StopReason = StopReasonStopSequence
	} else {
		resp.StopReason = mapFantasyFinishReason(finishReason)
	}
	if err := ctx.Err(); err != nil {
		return Response{}, classifyStreamReadError(ctx, ProtocolAnthropic, err, secret)
	}
	if err := emitFantasyStreamDone(emit, &resp); err != nil {
		return Response{}, err
	}
	return resp, nil
}

func extractAnthropicReasoningMeta(meta fantasy.ProviderMetadata) *fantasyanthropic.ReasoningOptionMetadata {
	if meta == nil {
		return nil
	}
	typed, _ := meta[fantasyanthropic.Name].(*fantasyanthropic.ReasoningOptionMetadata)
	return typed
}

func buildAnthropicFantasyPrompt(req Request, caps Capabilities, useNativeSchema bool) (
	prompt fantasy.Prompt,
	joinedSystem string,
	emptyToolResultIDs map[string]bool,
	hasThinkingOnlyTurn bool,
	rawProviderBlocks map[string]json.RawMessage,
	err error,
) {
	var systemParts []string
	if s := strings.TrimSpace(req.System); s != "" {
		systemParts = append(systemParts, s)
	}

	var msgList []fantasy.Message
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if s := strings.TrimSpace(m.TextContent()); s != "" {
				systemParts = append(systemParts, s)
			}
		case RoleUser:
			var parts []fantasy.MessagePart
			for _, b := range m.Blocks {
				if b.Type == BlockText && b.Text != "" {
					parts = append(parts, fantasy.TextPart{Text: b.Text})
				}
			}
			if len(parts) == 0 {
				parts = append(parts, fantasy.TextPart{Text: ""})
			}
			msgList = append(msgList, fantasy.Message{Role: fantasy.MessageRoleUser, Content: parts})
		case RoleAssistant:
			var parts []fantasy.MessagePart
			var hasVisible bool
			for _, b := range m.Blocks {
				switch b.Type {
				case BlockText:
					if b.Text != "" {
						parts = append(parts, fantasy.TextPart{Text: b.Text})
						hasVisible = true
					}
				case BlockThinking:
					if !caps.Reasoning.IsUnsupported() && b.Thinking != nil && NormalizeProtocol(b.Thinking.Protocol) == ProtocolAnthropic && b.Thinking.Signature != "" {
						parts = append(parts, fantasy.ReasoningPart{
							Text: b.Thinking.Text,
							ProviderOptions: fantasy.ProviderOptions{
								fantasyanthropic.Name: &fantasyanthropic.ReasoningOptionMetadata{Signature: b.Thinking.Signature},
							},
						})
					}
				case BlockToolCall:
					if b.ToolCall == nil {
						continue
					}
					args := string(bytes.TrimSpace(b.ToolCall.Arguments))
					if args == "" {
						args = "{}"
					}
					parts = append(parts, fantasy.ToolCallPart{ToolCallID: b.ToolCall.ID, ToolName: b.ToolCall.Name, Input: args})
					hasVisible = true
				case BlockProvider:
					if raw, ok := validAnthropicProviderBlock(b.Provider); ok {
						if b.Provider.Kind == "redacted_thinking" {
							if caps.Reasoning.IsUnsupported() {
								continue
							}
							var red struct {
								Data string `json:"data"`
							}
							if json.Unmarshal(raw, &red) == nil && red.Data != "" {
								parts = append(parts, fantasy.ReasoningPart{
									ProviderOptions: fantasy.ProviderOptions{
										fantasyanthropic.Name: &fantasyanthropic.ReasoningOptionMetadata{RedactedData: red.Data},
									},
								})
							}
							continue
						}
						if rawProviderBlocks == nil {
							rawProviderBlocks = make(map[string]json.RawMessage)
						}
						sentinel := fmt.Sprintf("%s%d\x00", anthropicRawBlockSentinelPrefix, len(rawProviderBlocks))
						rawProviderBlocks[sentinel] = raw
						parts = append(parts, fantasy.TextPart{Text: sentinel})
						hasVisible = true
					}
				}
			}
			if len(parts) == 0 {
				continue
			}
			if !hasVisible {
				parts = append(parts, fantasy.TextPart{Text: anthropicThinkingOnlySentinel})
				hasThinkingOnlyTurn = true
			}
			msgList = append(msgList, fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: parts})
		case RoleTool:
			results := m.ToolResults()
			if len(results) == 0 {
				return nil, "", nil, false, nil, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolAnthropic, Message: "tool message missing tool_result"}
			}
			parts := make([]fantasy.MessagePart, 0, len(results))
			for _, tr := range results {
				var out fantasy.ToolResultOutputContent
				if tr.IsError {
					out = fantasy.ToolResultOutputContentError{Error: errors.New(tr.Content)}
				} else {
					out = fantasy.ToolResultOutputContentText{Text: tr.Content}
					if tr.Content == "" {
						if emptyToolResultIDs == nil {
							emptyToolResultIDs = make(map[string]bool)
						}
						emptyToolResultIDs[tr.ToolCallID] = true
					}
				}
				parts = append(parts, fantasy.ToolResultPart{ToolCallID: tr.ToolCallID, Output: out})
			}
			msgList = append(msgList, fantasy.Message{Role: fantasy.MessageRoleTool, Content: parts})
		default:
			return nil, "", nil, false, nil, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolAnthropic, Message: fmt.Sprintf("unsupported message role %q", m.Role)}
		}
	}

	if req.OutputSchema != nil && !useNativeSchema {
		if instr := OutputSchemaPromptInstruction(req.OutputSchema); instr != "" {
			systemParts = append(systemParts, instr)
		}
	}
	joinedSystem = strings.Join(systemParts, "\n\n")
	if joinedSystem != "" {
		prompt = append(prompt, fantasy.NewSystemMessage(joinedSystem))
	}
	prompt = append(prompt, msgList...)
	return prompt, joinedSystem, emptyToolResultIDs, hasThinkingOnlyTurn, rawProviderBlocks, nil
}

func stripSystemMessagesFromPrompt(prompt fantasy.Prompt) fantasy.Prompt {
	out := make(fantasy.Prompt, 0, len(prompt))
	for _, m := range prompt {
		if m.Role != fantasy.MessageRoleSystem {
			out = append(out, m)
		}
	}
	return out
}

func anthropicEphemeralCacheOpts() fantasy.ProviderOptions {
	return fantasyanthropic.NewProviderCacheControlOptions(&fantasyanthropic.ProviderCacheControlOptions{
		CacheControl: fantasyanthropic.CacheControl{Type: "ephemeral"},
	})
}

func isAnthropicPartCacheable(p fantasy.MessagePart) bool {
	switch p.GetType() {
	case fantasy.ContentTypeText:
		tp, ok := fantasy.AsMessagePart[fantasy.TextPart](p)
		return ok && tp.Text != "" && tp.Text != anthropicThinkingOnlySentinel && !strings.HasPrefix(tp.Text, anthropicRawBlockSentinelPrefix)
	case fantasy.ContentTypeToolCall:
		return true
	case fantasy.ContentTypeToolResult:
		tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p)
		if !ok || tr.Output == nil {
			return false
		}
		if txt, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](tr.Output); ok {
			return txt.Text != ""
		}
		if errOut, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](tr.Output); ok {
			return errOut.Error != nil && errOut.Error.Error() != ""
		}
		return false
	default:
		return false
	}
}

func attachAnthropicCacheControl(part fantasy.MessagePart) fantasy.MessagePart {
	opts := anthropicEphemeralCacheOpts()
	switch p := part.(type) {
	case fantasy.TextPart:
		p.ProviderOptions = opts
		return p
	case fantasy.ToolCallPart:
		p.ProviderOptions = opts
		return p
	case fantasy.ToolResultPart:
		p.ProviderOptions = opts
		return p
	default:
		return part
	}
}

// applyAnthropicPromptCacheBreakpoints places up to 4 ephemeral cache_control
// breakpoints in Anthropic's prefix order: tools -> system -> 2 rolling
// history breakpoints (never on thinking, redacted_thinking, or empty blocks).
func applyAnthropicPromptCacheBreakpoints(prompt *fantasy.Prompt, joinedSystem string, hasTools bool) (lastToolOpts fantasy.ProviderOptions) {
	remaining := anthropicMaxCacheBreakpoints
	if remaining > 0 && hasTools {
		lastToolOpts = anthropicEphemeralCacheOpts()
		remaining--
	}
	if remaining > 0 && joinedSystem != "" {
		for i := range *prompt {
			if (*prompt)[i].Role == fantasy.MessageRoleSystem && len((*prompt)[i].Content) > 0 {
				last := len((*prompt)[i].Content) - 1
				(*prompt)[i].Content[last] = attachAnthropicCacheControl((*prompt)[i].Content[last])
				remaining--
				break
			}
		}
	}
	msgBudget := min(remaining, 2)
	if msgBudget <= 0 {
		return lastToolOpts
	}

	type turnTarget struct {
		turnRole        string
		msgIdx, partIdx int
	}
	var targets []turnTarget
	var curRole string
	var cur *turnTarget
	for i, m := range *prompt {
		if m.Role == fantasy.MessageRoleSystem {
			continue
		}
		role := "user"
		if m.Role == fantasy.MessageRoleAssistant {
			role = "assistant"
		}
		if role != curRole {
			if cur != nil {
				targets = append(targets, *cur)
				cur = nil
			}
			curRole = role
		}
		for j := len(m.Content) - 1; j >= 0; j-- {
			if isAnthropicPartCacheable(m.Content[j]) {
				cur = &turnTarget{turnRole: role, msgIdx: i, partIdx: j}
				break
			}
		}
	}
	if cur != nil {
		targets = append(targets, *cur)
	}
	if len(targets) == 0 {
		return lastToolOpts
	}

	tail := targets[len(targets)-1]
	(*prompt)[tail.msgIdx].Content[tail.partIdx] = attachAnthropicCacheControl((*prompt)[tail.msgIdx].Content[tail.partIdx])
	if msgBudget < 2 || len(targets) < 2 {
		return lastToolOpts
	}
	prev := targets[len(targets)-2]
	for i := len(targets) - 2; i >= 0; i-- {
		if targets[i].turnRole == tail.turnRole {
			prev = targets[i]
			break
		}
	}
	(*prompt)[prev.msgIdx].Content[prev.partIdx] = attachAnthropicCacheControl((*prompt)[prev.msgIdx].Content[prev.partIdx])
	return lastToolOpts
}

func anthropicPromptSupportsThinking(prompt fantasy.Prompt) bool {
	type turn struct {
		role          string
		hasToolResult bool
		firstPartType fantasy.ContentType
	}
	var turns []turn
	for _, m := range prompt {
		if m.Role == fantasy.MessageRoleSystem {
			continue
		}
		role := "user"
		if m.Role == fantasy.MessageRoleAssistant {
			role = "assistant"
		}
		if len(turns) == 0 || turns[len(turns)-1].role != role {
			t := turn{role: role}
			if len(m.Content) > 0 {
				t.firstPartType = m.Content[0].GetType()
			}
			turns = append(turns, t)
		}
		if m.Role == fantasy.MessageRoleTool {
			turns[len(turns)-1].hasToolResult = true
		}
	}
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].role != "user" || !turns[i].hasToolResult {
			break
		}
		if i == 0 || turns[i-1].role != "assistant" || turns[i-1].firstPartType != fantasy.ContentTypeReasoning {
			return false
		}
		i--
	}
	return true
}

func makeAnthropicBodyMutator(emptyToolResultIDs map[string]bool, hasThinkingOnlyTurn bool, rawProviderBlocks map[string]json.RawMessage, stripAutoThinking bool) func([]byte) ([]byte, error) {
	return func(body []byte) ([]byte, error) {
		var root map[string]any
		if json.Unmarshal(body, &root) != nil {
			return body, nil
		}
		changed := false
		if stripAutoThinking {
			if _, hasThinking := root["thinking"]; hasThinking {
				delete(root, "thinking")
				changed = true
			}
		}
		rawMsgs, ok := root["messages"].([]any)
		if !ok {
			if !changed {
				return body, nil
			}
			return json.Marshal(root)
		}
		for _, rm := range rawMsgs {
			msg, ok := rm.(map[string]any)
			if !ok {
				continue
			}
			rawContent, ok := msg["content"].([]any)
			if !ok {
				continue
			}
			filtered := make([]any, 0, len(rawContent))
			for _, rc := range rawContent {
				blk, ok := rc.(map[string]any)
				if !ok {
					filtered = append(filtered, rc)
					continue
				}
				if blk["type"] == "text" {
					if text, _ := blk["text"].(string); text != "" {
						if hasThinkingOnlyTurn && text == anthropicThinkingOnlySentinel {
							changed = true
							continue
						}
						if raw, ok := rawProviderBlocks[text]; ok {
							filtered = append(filtered, raw)
							changed = true
							continue
						}
					}
				}
				if len(emptyToolResultIDs) > 0 && blk["type"] == "tool_result" {
					if id, _ := blk["tool_use_id"].(string); emptyToolResultIDs[id] {
						delete(blk, "content")
						changed = true
					}
				}
				filtered = append(filtered, blk)
			}
			msg["content"] = filtered
		}
		if !changed {
			return body, nil
		}
		return json.Marshal(root)
	}
}

type anthropicWireBlockInfo struct {
	blockType, id, name string
	closed              bool
}

type anthropicWireUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

func (u *anthropicWireUsage) toUsage() Usage {
	if u == nil {
		return Usage{}
	}
	return Usage{
		InputTokens:      cloneInt64Ptr(u.InputTokens),
		OutputTokens:     cloneInt64Ptr(u.OutputTokens),
		CacheReadTokens:  cloneInt64Ptr(u.CacheReadInputTokens),
		CacheWriteTokens: cloneInt64Ptr(u.CacheCreationInputTokens),
	}
}

type anthropicSSEInspector struct {
	state            *fantasyCallState
	secret           string
	blocks           map[int]*anthropicWireBlockInfo
	mu               sync.Mutex
	toolIdxByID      map[string]int
	seenToolIDs      map[string]int
	toolInitialInput map[string]bool
	sawStop          bool
	rawStop          string
}

func (a *anthropicSSEInspector) toolBlockIndex(id string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if idx, ok := a.toolIdxByID[id]; ok {
		return idx
	}
	return -1
}

func (a *anthropicSSEInspector) toolHasInitialInput(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.toolInitialInput[id]
}

func (a *anthropicSSEInspector) rawStopReasonValue() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rawStop
}

func (a *anthropicSSEInspector) InspectFrame(frame *fantasySSEFrame) ([]fantasySSEFrame, bool, error) {
	if a.sawStop {
		return nil, true, nil
	}
	data := strings.TrimSpace(frame.Data)
	reqID := a.state.requestIDValue()
	if data == "" {
		if strings.EqualFold(strings.TrimSpace(frame.Event), "error") {
			return nil, true, &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolAnthropic,
				RequestID: RedactSecrets(reqID, a.secret),
				Message:   "empty Anthropic SSE error event",
			}
		}
		return nil, true, nil
	}

	var env struct {
		Type         string          `json:"type"`
		Index        int             `json:"index"`
		Message      json.RawMessage `json:"message"`
		ContentBlock struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content_block"`
		Delta struct {
			Type       string `json:"type"`
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage *anthropicWireUsage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		if strings.EqualFold(strings.TrimSpace(frame.Event), "error") {
			redacted := truncateDiagnosticText(RedactSecrets(data, a.secret), 512)
			return nil, true, &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolAnthropic,
				RequestID: RedactSecrets(reqID, a.secret),
				Message:   redacted,
				Transient: isTransientTransportMessage(redacted),
			}
		}
		return nil, true, &APIError{
			Kind:      ErrKindStream,
			Protocol:  ProtocolAnthropic,
			RequestID: RedactSecrets(reqID, a.secret),
			Message:   fmt.Sprintf("invalid Anthropic SSE JSON: %s", RedactSecrets(err.Error(), a.secret)),
		}
	}

	evType := firstNonEmpty(env.Type, frame.Event)
	if strings.EqualFold(strings.TrimSpace(frame.Event), "error") || strings.EqualFold(evType, "error") {
		apiErr, _ := parseProviderSSEError(ProtocolAnthropic, data, frame.Event, reqID, a.secret, true)
		return nil, true, apiErr
	}
	if !isAnthropicLifecycleEvent(evType) {
		if apiErr, ok := parseProviderSSEError(ProtocolAnthropic, data, frame.Event, reqID, a.secret, false); ok {
			return nil, true, apiErr
		}
	}
	if strings.TrimSpace(frame.Event) == "" && evType != "" {
		frame.Event = evType
	}

	var extra []fantasySSEFrame
	switch evType {
	case "message_start":
		var msg struct {
			Model string              `json:"model"`
			Usage *anthropicWireUsage `json:"usage"`
		}
		if err := json.Unmarshal(env.Message, &msg); err != nil {
			return nil, true, &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolAnthropic,
				RequestID: RedactSecrets(reqID, a.secret),
				Message:   "failed to decode Anthropic message_start",
				Err:       err,
			}
		}
		a.state.setModel(msg.Model)
		a.state.mergeUsage(msg.Usage.toUsage())

	case "content_block_start":
		if env.Index < 0 {
			return nil, true, &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolAnthropic,
				RequestID: RedactSecrets(reqID, a.secret),
				Message:   fmt.Sprintf("invalid negative Anthropic content_block_start index %d", env.Index),
			}
		}
		if prev, exists := a.blocks[env.Index]; exists && prev.blockType == "tool_use" && !prev.closed {
			return nil, true, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: ProtocolAnthropic,
				Message:  fmt.Sprintf("tool_use block %d (%q) overwritten before content_block_stop", env.Index, prev.name),
			}
		}
		cb := env.ContentBlock
		if cb.Type == "tool_use" {
			if strings.TrimSpace(cb.ID) == "" {
				return nil, true, &APIError{
					Kind:     ErrKindInvalidToolArgs,
					Protocol: ProtocolAnthropic,
					Message:  fmt.Sprintf("tool_use block %d missing call id", env.Index),
				}
			}
			a.mu.Lock()
			if prevIdx, dup := a.seenToolIDs[cb.ID]; dup {
				a.mu.Unlock()
				return nil, true, &APIError{
					Kind:     ErrKindInvalidToolArgs,
					Protocol: ProtocolAnthropic,
					Message:  fmt.Sprintf("duplicate tool_use id %q at block indices %d and %d", cb.ID, prevIdx, env.Index),
				}
			}
			a.seenToolIDs[cb.ID] = env.Index
			a.toolIdxByID[cb.ID] = env.Index
			a.toolInitialInput[cb.ID] = hasJSONValue(cb.Input)
			a.mu.Unlock()
		}
		a.blocks[env.Index] = &anthropicWireBlockInfo{blockType: cb.Type, id: cb.ID, name: cb.Name}
		// Fantasy's Anthropic Stream emits text/thinking deltas only on content_block_delta.
		if cb.Type == "text" && cb.Text != "" {
			if raw, err := json.Marshal(map[string]any{"type": "content_block_delta", "index": env.Index, "delta": map[string]any{"type": "text_delta", "text": cb.Text}}); err == nil {
				extra = append(extra, fantasySSEFrame{Event: "content_block_delta", Data: string(raw)})
			}
		}
		if cb.Type == "thinking" && cb.Thinking != "" {
			if raw, err := json.Marshal(map[string]any{"type": "content_block_delta", "index": env.Index, "delta": map[string]any{"type": "thinking_delta", "thinking": cb.Thinking}}); err == nil {
				extra = append(extra, fantasySSEFrame{Event: "content_block_delta", Data: string(raw)})
			}
		}

	case "content_block_delta":
		if env.Index < 0 {
			return nil, true, &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolAnthropic,
				RequestID: RedactSecrets(reqID, a.secret),
				Message:   fmt.Sprintf("invalid negative Anthropic content_block_delta index %d", env.Index),
			}
		}
		blk, ok := a.blocks[env.Index]
		switch env.Delta.Type {
		case "text_delta":
			if !ok || blk.closed || blk.blockType != "text" {
				return nil, true, nil
			}
		case "thinking_delta", "signature_delta":
			if !ok || blk.closed || blk.blockType != "thinking" {
				return nil, true, nil
			}
		case "input_json_delta":
			if ok && !blk.closed && blk.blockType == "server_tool_use" {
				return nil, false, nil
			}
			if !ok || blk.closed || blk.blockType != "tool_use" {
				return nil, true, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolAnthropic,
					RequestID: RedactSecrets(reqID, a.secret),
					Message:   fmt.Sprintf("received input_json_delta for unknown, closed, or non-tool block index %d", env.Index),
				}
			}
		}

	case "content_block_stop":
		if env.Index < 0 {
			return nil, true, &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolAnthropic,
				RequestID: RedactSecrets(reqID, a.secret),
				Message:   fmt.Sprintf("invalid negative Anthropic content_block_stop index %d", env.Index),
			}
		}
		blk, ok := a.blocks[env.Index]
		if !ok || blk.closed {
			return nil, true, nil
		}
		blk.closed = true

	case "message_delta":
		if env.Delta.StopReason != "" {
			a.mu.Lock()
			a.rawStop = env.Delta.StopReason
			a.mu.Unlock()
		}
		a.state.mergeUsage(env.Usage.toUsage())

	case "message_stop":
		for idx, blk := range a.blocks {
			if blk.blockType == "tool_use" && !blk.closed {
				return nil, true, &APIError{
					Kind:     ErrKindInvalidToolArgs,
					Protocol: ProtocolAnthropic,
					Message:  fmt.Sprintf("unclosed tool_use block %d (%q) at message_stop", idx, blk.name),
				}
			}
		}
		a.sawStop = true
		return extra, false, io.EOF
	}

	return extra, false, nil
}

func (a *anthropicSSEInspector) OnEOF() error {
	if !a.sawStop {
		return &APIError{
			Kind:      ErrKindStream,
			Protocol:  ProtocolAnthropic,
			RequestID: RedactSecrets(a.state.requestIDValue(), a.secret),
			Message:   "unexpected EOF before message_stop",
			Transient: true,
		}
	}
	return nil
}

func resolveAnthropicThinkingAndMaxTokens(
	model string,
	eff ReasoningEffort,
	caps Capabilities,
	reqMaxTokens, cfgMaxTokens int,
) (anthropicThinkingPlan, error) {
	if reqMaxTokens < 0 {
		return anthropicThinkingPlan{}, &ConfigError{
			Field:   "max_tokens",
			Message: fmt.Sprintf("max_tokens must be >= 0, got %d", reqMaxTokens),
		}
	}
	explicitMax := reqMaxTokens
	if explicitMax <= 0 {
		explicitMax = cfgMaxTokens
	}
	hasExplicit := explicitMax > 0
	defaultCap := anthropicDefaultMaxTokensForModel(model)
	isLegacyCap := defaultCap < anthropicDefaultMaxTokens

	maxTokens := defaultCap
	if hasExplicit {
		maxTokens = explicitMax
	}
	if caps.MaxOutputTokens > 0 && maxTokens > caps.MaxOutputTokens {
		maxTokens = caps.MaxOutputTokens
	}

	effectiveEffort := eff.Effective()
	switch {
	case effectiveEffort == EffortDefault:
		return anthropicThinkingPlan{maxTokens: maxTokens}, nil
	case effectiveEffort == EffortOff:
		if caps.Reasoning.IsSupported() || (!caps.Reasoning.IsUnsupported() && isAnthropicAdaptiveThinkingModel(model)) {
			return anthropicThinkingPlan{maxTokens: maxTokens, thinkingType: "disabled"}, nil
		}
		return anthropicThinkingPlan{maxTokens: maxTokens}, nil
	case effectiveEffort.IsActive():
		if isAnthropicAdaptiveThinkingModel(model) {
			return anthropicThinkingPlan{
				maxTokens:      maxTokens,
				thinkingType:   "adaptive",
				adaptiveEffort: mapAnthropicAdaptiveEffort(effectiveEffort),
			}, nil
		}
		desiredBudget := anthropicThinkingBudgetForEffort(effectiveEffort)
		if !hasExplicit && !isLegacyCap {
			target := desiredBudget + anthropicThinkingOutputReserve
			if caps.MaxOutputTokens > 0 && target > caps.MaxOutputTokens {
				target = caps.MaxOutputTokens
			}
			if target > maxTokens {
				maxTokens = target
			}
		}
		budget, err := clampAnthropicThinkingBudget(desiredBudget, maxTokens)
		if err != nil {
			return anthropicThinkingPlan{}, err
		}
		return anthropicThinkingPlan{maxTokens: maxTokens, thinkingType: "enabled", budgetTokens: budget}, nil
	}
	return anthropicThinkingPlan{maxTokens: maxTokens}, nil
}

func parseClaudeModelVersion(model string) (major, minor int, ok bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndex(m, "/"); slash >= 0 {
		m = m[slash+1:]
	}
	if strings.HasPrefix(m, "anthropic.") {
		m = strings.TrimPrefix(m, "anthropic.")
	} else if idx := strings.Index(m, ".anthropic."); idx > 0 {
		region := m[:idx]
		if !strings.ContainsAny(region, " /") {
			m = m[idx+len(".anthropic."):]
		}
	}
	if !strings.HasPrefix(m, "claude-") {
		return 0, 0, false
	}
	tokens := strings.FieldsFunc(strings.TrimPrefix(m, "claude-"), func(r rune) bool {
		return r == '-' || r == '.' || r == '_' || r == ':' || r == '/'
	})
	if len(tokens) == 0 {
		return 0, 0, false
	}
	parseSmallInt := func(s string) (int, bool) {
		if len(s) == 0 || len(s) > 2 {
			return 0, false
		}
		n := 0
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return 0, false
			}
			n = n*10 + int(s[i]-'0')
		}
		return n, true
	}
	if maj, ok := parseSmallInt(tokens[0]); ok {
		min := 0
		if len(tokens) > 1 {
			if mVal, ok := parseSmallInt(tokens[1]); ok {
				min = mVal
			}
		}
		return maj, min, true
	}
	switch tokens[0] {
	case "opus", "sonnet", "haiku", "instant":
		if len(tokens) > 1 {
			if maj, ok := parseSmallInt(tokens[1]); ok {
				min := 0
				if len(tokens) > 2 {
					if mVal, ok := parseSmallInt(tokens[2]); ok {
						min = mVal
					}
				}
				return maj, min, true
			}
		}
	}
	return 0, 0, false
}

func isAnthropicFantasyAutoAdaptiveModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "claude-mythos-preview")
}

func isAnthropicAdaptiveThinkingModel(model string) bool {
	if isAnthropicFantasyAutoAdaptiveModel(model) {
		return true
	}
	major, minor, ok := parseClaudeModelVersion(model)
	return ok && (major >= 5 || (major == 4 && minor >= 6))
}

func anthropicDefaultMaxTokensForModel(model string) int {
	major, minor, ok := parseClaudeModelVersion(model)
	if !ok {
		return anthropicDefaultMaxTokens
	}
	switch {
	case major < 3 || (major == 3 && minor == 0):
		return anthropicLegacyClaude3Max
	case major == 3 && minor <= 5:
		return anthropicLegacyClaude35Max
	default:
		return anthropicDefaultMaxTokens
	}
}

func mapAnthropicAdaptiveEffort(eff ReasoningEffort) string {
	switch eff.Effective() {
	case EffortMinimal, EffortLow:
		return "low"
	case EffortMedium:
		return "medium"
	case EffortHigh:
		return "high"
	case EffortXHigh:
		return "max"
	default:
		return ""
	}
}

func anthropicThinkingBudgetForEffort(eff ReasoningEffort) int {
	switch eff.Effective() {
	case EffortMinimal:
		return 1024
	case EffortLow:
		return 2048
	case EffortMedium:
		return 4096
	case EffortHigh:
		return 8192
	case EffortXHigh:
		return 16384
	default:
		return anthropicMinThinkingBudget
	}
}

func clampAnthropicThinkingBudget(desired, maxTokens int) (int, error) {
	if maxTokens <= anthropicMinThinkingBudget {
		return 0, &ConfigError{
			Field:   "max_tokens",
			Message: fmt.Sprintf("max_tokens (%d) must be greater than minimum Anthropic thinking budget (%d)", maxTokens, anthropicMinThinkingBudget),
		}
	}
	if desired < anthropicMinThinkingBudget {
		desired = anthropicMinThinkingBudget
	}
	reserve := min(max(maxTokens/4, 1), anthropicThinkingOutputReserve)
	maxBudget := max(maxTokens-reserve, anthropicMinThinkingBudget)
	return min(desired, maxBudget), nil
}

func validAnthropicProviderBlock(p *ProviderPayload) (json.RawMessage, bool) {
	if p == nil || NormalizeProtocol(p.Protocol) != ProtocolAnthropic {
		return nil, false
	}
	kind := strings.TrimSpace(p.Kind)
	if kind == "" || !isValidJSONObject(p.Data) {
		return nil, false
	}
	trimmed := bytes.TrimSpace(p.Data)
	var hdr struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(trimmed, &hdr) != nil || strings.TrimSpace(hdr.Type) == "" || hdr.Type != kind {
		return nil, false
	}
	return cloneRawMessage(trimmed), true
}

func isAnthropicLifecycleEvent(evType string) bool {
	switch evType {
	case "ping", "message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop":
		return true
	default:
		return false
	}
}

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"charm.land/fantasy"
	fantasyopenai "charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	openaisdk "github.com/charmbracelet/openai-go"
	openaisdkopt "github.com/charmbracelet/openai-go/option"
	"github.com/charmbracelet/openai-go/packages/param"
	"github.com/charmbracelet/openai-go/shared"
)

// CompatResolverSetter is implemented by OpenAI-compatible clients so multi-model
// hosts (e.g. interactive windows using ToBaseLLMConfig) can supply per-model
// CompatConfig overlays for runtime model switches without mutating shared Config.
type CompatResolverSetter interface {
	SetCompatResolver(fn func(model string) CompatConfig)
}

type openAIClient struct {
	cfg            Config
	httpClient     *http.Client
	capsResolver   func(model string) Capabilities
	compatMu       sync.RWMutex
	compatResolver func(model string) CompatConfig
}

func (c *openAIClient) SetCompatResolver(fn func(model string) CompatConfig) {
	c.compatMu.Lock()
	c.compatResolver = fn
	c.compatMu.Unlock()
}

func (c *openAIClient) Protocol() Protocol { return ProtocolOpenAI }

func (c *openAIClient) Capabilities(model string) Capabilities {
	caps, _ := c.resolveCapabilities(model)
	return caps
}

func (c *openAIClient) resolveCapabilities(model string) (Capabilities, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.cfg.Model)
	}
	var baseCaps Capabilities
	if short := openAIBaseModelName(m); short != "" && short != strings.ToLower(m) {
		baseCaps = DefaultCapabilities(ProtocolOpenAI, short)
	}
	if baseCaps.IsEmpty() {
		baseCaps = DefaultCapabilities(ProtocolOpenAI, m)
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

func (c *openAIClient) resolveCompat(model string) (CompatConfig, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.cfg.Model)
	}
	if err := c.cfg.Compat.Validate(); err != nil {
		return CompatConfig{}, err
	}
	eff := defaultOpenAICompat(m).Merge(c.cfg.Compat)
	c.compatMu.RLock()
	resolver := c.compatResolver
	c.compatMu.RUnlock()
	if resolver != nil {
		ov := resolver(m)
		if err := ov.Validate(); err != nil {
			return CompatConfig{}, err
		}
		eff = eff.Merge(ov)
	}
	return eff, nil
}

func openAIBaseModelName(model string) string {
	base := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	return base
}

func defaultOpenAICompat(model string) CompatConfig {
	base := openAIBaseModelName(model)

	maxTokensField := "max_tokens"
	if isOpenAIReasoningModelName(base) {
		maxTokensField = "max_completion_tokens"
	}

	reasoningEffortField := "reasoning_effort"
	legacyO1NoDevOrEffort := isOpenAILegacyO1MiniOrPreview(base)
	if legacyO1NoDevOrEffort {
		reasoningEffortField = "none"
	}

	// OpenAI o1/o3/o4/gpt-5 models expect the "developer" role (o1/o3-mini reject "system"),
	// except legacy o1-mini/o1-preview. Explicit compat.supports_developer_role always overrides.
	devRole := isOpenAIReasoningModelName(base) && !legacyO1NoDevOrEffort
	streamUsage := true
	preserveTurnReasoning := strings.HasPrefix(base, "deepseek-reasoner") || strings.HasPrefix(base, "deepseek-r1")

	return CompatConfig{
		MaxTokensField:        maxTokensField,
		ReasoningEffortField:  reasoningEffortField,
		ReasoningContentField: "reasoning_content",
		SupportsDeveloperRole: &devRole,
		SupportsStreamUsage:   &streamUsage,
		PreserveTurnReasoning: &preserveTurnReasoning,
	}
}

func hasModelTokenPrefix(base, prefix string) bool {
	return base == prefix || strings.HasPrefix(base, prefix+"-") || strings.HasPrefix(base, prefix+"_") || strings.HasPrefix(base, prefix+".")
}

func isOpenAIReasoningModelName(base string) bool {
	for _, prefix := range []string{"o1", "o3", "o4", "gpt-5"} {
		if hasModelTokenPrefix(base, prefix) {
			return true
		}
	}
	return false
}

func isOpenAILegacyO1MiniOrPreview(base string) bool {
	return hasModelTokenPrefix(base, "o1-mini") || hasModelTokenPrefix(base, "o1-preview")
}

func isOpenAILegacyOSeriesModel(base string) bool {
	for _, prefix := range []string{"o1", "o3", "o4"} {
		if hasModelTokenPrefix(base, prefix) {
			return true
		}
	}
	return false
}

func (c *openAIClient) Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
	secret := c.cfg.APIKey.Value()
	if err := ctx.Err(); err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolOpenAI, err, secret)
	}

	endpoint, providerBaseURL, err := resolveFantasyEndpoint(
		c.cfg.BaseURL,
		[]string{"/chat/completions"},
		"/chat/completions",
		"/v1/chat/completions",
		"/chat/completions",
	)
	if err != nil {
		return Response{}, &ConfigError{Field: "base_url", Message: "failed to resolve OpenAI chat completions endpoint", Cause: err}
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
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAI, Err: err}
	}
	if err := ValidateEffort(eff, caps); err != nil {
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAI, Err: err}
	}
	compat, err := c.resolveCompat(model)
	if err != nil {
		return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAI, Err: err}
	}
	if req.OutputSchema != nil {
		if err := req.OutputSchema.ValidateCompiled(); err != nil {
			return Response{}, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAI, Err: err}
		}
	}

	useNativeSchema := req.OutputSchema != nil && caps.StructuredOutput.IsSupported() && req.OutputSchema.IsNativeObjectSchema()
	prompt, err := buildOpenAIChatPrompt(req, compat, useNativeSchema)
	if err != nil {
		return Response{}, err
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.cfg.MaxTokens
	}

	inspector := &openAISSEInspector{secret: secret}
	callHTTPClient, callState := newFantasyCallHTTPClient(ctx, c.httpClient, fantasyCallOptions{
		Protocol:     ProtocolOpenAI,
		Endpoint:     endpoint,
		Secret:       secret,
		SSEInspector: inspector,
	})
	inspector.state = callState
	defer callState.closeBody()

	toolIndexByID := make(map[string]int)
	var toolIndexMu sync.Mutex

	provOpts := []openaicompat.Option{
		openaicompat.WithBaseURL(providerBaseURL),
		openaicompat.WithAPIKey(secret),
		openaicompat.WithHTTPClient(callHTTPClient),
		openaicompat.WithLanguageModelOptions(
			fantasyopenai.WithLanguageModelToPromptFunc(makeOpenAIChatToPromptFunc(compat)),
			fantasyopenai.WithLanguageModelPrepareCallFunc(makeOpenAIChatPrepareCallFunc(model, maxTokens, eff, caps, compat, req, useNativeSchema)),
			fantasyopenai.WithLanguageModelStreamUsageFunc(makeOpenAIChatStreamUsageFunc(callState)),
			fantasyopenai.WithLanguageModelStreamExtraFunc(makeOpenAIChatStreamExtraFunc(compat, &toolIndexMu, toolIndexByID)),
		),
	}
	if compat.SupportsStreamUsage != nil && !*compat.SupportsStreamUsage {
		provOpts = append(provOpts, openaicompat.WithSDKOptions(openaisdkopt.WithJSONDel("stream_options")))
	}

	prov, err := openaicompat.New(provOpts...)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolOpenAI, err, callState, secret)
	}
	lm, err := prov.LanguageModel(ctx, model)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolOpenAI, err, callState, secret)
	}

	call := fantasy.Call{
		Prompt:      prompt,
		Temperature: req.Temperature,
		Tools:       toolDefsToFantasyTools(req.Tools, nil),
	}
	if maxTokens > 0 {
		call.MaxOutputTokens = Int64Ptr(int64(maxTokens))
	}

	stream, err := lm.Stream(ctx, call)
	if err != nil {
		return Response{}, classifyFantasyError(ctx, ProtocolOpenAI, err, callState, secret)
	}

	var (
		resp         Response
		textBuf      strings.Builder
		thinkingBuf  strings.Builder
		toolBuf      = newFantasyToolCallBuffer()
		sawFinish    bool
		finishReason fantasy.FinishReason
	)

	for part := range stream {
		if err := emitPendingCallUsage(callState, emit, &resp); err != nil {
			return Response{}, err
		}
		switch part.Type {
		case fantasy.StreamPartTypeReasoningDelta:
			if part.Delta != "" {
				thinkingBuf.WriteString(part.Delta)
				if err := emitEvent(emit, Event{Type: EventThinkingDelta, Thinking: part.Delta}); err != nil {
					return Response{}, err
				}
			}
		case fantasy.StreamPartTypeTextDelta:
			if part.Delta != "" {
				textBuf.WriteString(part.Delta)
				if err := emitEvent(emit, Event{Type: EventTextDelta, Text: part.Delta}); err != nil {
					return Response{}, err
				}
			}
		case fantasy.StreamPartTypeToolInputStart:
			idx := -1
			toolIndexMu.Lock()
			if mapped, ok := toolIndexByID[part.ID]; ok {
				idx = mapped
			}
			toolIndexMu.Unlock()
			toolBuf.start(part.ID, part.ToolCallName, idx)
		case fantasy.StreamPartTypeToolInputDelta:
			delta := part.Delta
			if delta == "" {
				delta = part.ToolCallInput
			}
			slot, ok := toolBuf.delta(part.ID, delta)
			if !ok {
				slot = toolBuf.start(part.ID, part.ToolCallName, -1)
				slot, _ = toolBuf.delta(part.ID, delta)
			}
			if err := emitEvent(emit, Event{
				Type:           EventToolCallDelta,
				ToolCallIndex:  slot.index,
				ToolCallID:     slot.id,
				ToolCallName:   slot.name,
				ArgumentsDelta: delta,
			}); err != nil {
				return Response{}, err
			}
		case fantasy.StreamPartTypeToolInputEnd:
			toolBuf.endInput(part.ID)
		case fantasy.StreamPartTypeToolCall:
			if _, err := toolBuf.complete(ProtocolOpenAI, part.ID, part.ToolCallName, part.ToolCallInput); err != nil {
				return Response{}, err
			}
		case fantasy.StreamPartTypeError:
			return Response{}, classifyFantasyError(ctx, ProtocolOpenAI, part.Error, callState, secret)
		case fantasy.StreamPartTypeFinish:
			sawFinish = true
			finishReason = part.FinishReason
			if _, seen := callState.currentUsage(); !seen {
				if u := fantasyUsageToDoroUsage(ProtocolOpenAI, part.Usage); !u.IsEmpty() {
					callState.mergeUsage(u)
				}
			}
		}
	}

	if _, err := finalizeFantasyStream(ctx, ProtocolOpenAI, callState, toolBuf, finishReason, sawFinish, secret, emit, &resp); err != nil {
		return Response{}, err
	}

	resp.Content = textBuf.String()
	resp.Thinking = thinkingBuf.String()
	resp.StopReason = mapFantasyFinishReason(finishReason)
	if resp.Thinking != "" {
		resp.Blocks = append(resp.Blocks, ThinkingContentBlock(resp.Thinking, "", ProtocolOpenAI))
	}
	if resp.Content != "" {
		resp.Blocks = append(resp.Blocks, TextBlock(resp.Content))
	}
	for _, tc := range resp.ToolCalls {
		resp.Blocks = append(resp.Blocks, ToolCallBlock(tc))
	}
	if err := emitFantasyStreamDone(emit, &resp); err != nil {
		return Response{}, err
	}
	return resp, nil
}

func buildOpenAIChatPrompt(req Request, compat CompatConfig, useNativeSchema bool) (fantasy.Prompt, error) {
	preserveReasoning := compat.PreserveTurnReasoning != nil && *compat.PreserveTurnReasoning && compat.ReasoningContentField != "none"
	lastUserIdx := -1
	if preserveReasoning {
		lastUserIdx = activeTurnUserIndex(req.Messages)
	}

	var prompt fantasy.Prompt
	if s := strings.TrimSpace(req.System); s != "" {
		prompt = append(prompt, fantasy.NewSystemMessage(s))
	}

	for i, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			prompt = append(prompt, fantasy.Message{
				Role:    fantasy.MessageRoleSystem,
				Content: []fantasy.MessagePart{fantasy.TextPart{Text: m.TextContent()}},
			})
		case RoleUser:
			prompt = append(prompt, fantasy.NewUserMessage(m.TextContent()))
		case RoleAssistant:
			var parts []fantasy.MessagePart
			if preserveReasoning && lastUserIdx >= 0 && i > lastUserIdx {
				if reasoning := openAIThinkingContent(m); reasoning != "" {
					parts = append(parts, fantasy.ReasoningPart{Text: reasoning})
				}
			}
			text := m.TextContent()
			calls := m.ToolCalls()
			if text != "" || len(calls) == 0 {
				parts = append(parts, fantasy.TextPart{Text: text})
			}
			for _, tc := range calls {
				args := string(bytes.TrimSpace(tc.Arguments))
				if args == "" {
					args = "{}"
				}
				parts = append(parts, fantasy.ToolCallPart{ToolCallID: tc.ID, ToolName: tc.Name, Input: args})
			}
			prompt = append(prompt, fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: parts})
		case RoleTool:
			results := m.ToolResults()
			if len(results) == 0 {
				return nil, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAI, Message: "tool message missing tool_result"}
			}
			parts := make([]fantasy.MessagePart, 0, len(results))
			for _, tr := range results {
				parts = append(parts, fantasy.ToolResultPart{
					ToolCallID: tr.ToolCallID,
					Output:     fantasy.ToolResultOutputContentText{Text: tr.Content},
				})
			}
			prompt = append(prompt, fantasy.Message{Role: fantasy.MessageRoleTool, Content: parts})
		default:
			return nil, &APIError{Kind: ErrKindBadRequest, Protocol: ProtocolOpenAI, Message: fmt.Sprintf("unsupported message role %q", m.Role)}
		}
	}

	if req.OutputSchema != nil && !useNativeSchema {
		if instr := OutputSchemaPromptInstruction(req.OutputSchema); instr != "" {
			if len(prompt) > 0 && prompt[0].Role == fantasy.MessageRoleSystem {
				if len(prompt[0].Content) > 0 {
					if tp, ok := fantasy.AsMessagePart[fantasy.TextPart](prompt[0].Content[0]); ok && strings.TrimSpace(tp.Text) != "" {
						prompt[0].Content[0] = fantasy.TextPart{Text: tp.Text + "\n\n" + instr}
					} else {
						prompt[0].Content = []fantasy.MessagePart{fantasy.TextPart{Text: instr}}
					}
				} else {
					prompt[0].Content = []fantasy.MessagePart{fantasy.TextPart{Text: instr}}
				}
			} else {
				prompt = append(fantasy.Prompt{fantasy.NewSystemMessage(instr)}, prompt...)
			}
		}
	}
	return prompt, nil
}

// makeOpenAIChatToPromptFunc delegates prompt encoding to Fantasy's
// openaicompat.ToPromptFunc and overlays CompatConfig's SupportsDeveloperRole
// and ReasoningContentField switches.
func makeOpenAIChatToPromptFunc(compat CompatConfig) fantasyopenai.LanguageModelToPromptFunc {
	useDevRole := compat.SupportsDeveloperRole != nil && *compat.SupportsDeveloperRole
	return func(prompt fantasy.Prompt, provider, model string) ([]openaisdk.ChatCompletionMessageParamUnion, []fantasy.CallWarning) {
		msgs, warnings := openaicompat.ToPromptFunc(prompt, provider, model)
		if !useDevRole && compat.ReasoningContentField != "reasoning" {
			return msgs, warnings
		}
		if useDevRole {
			for i := range msgs {
				if msgs[i].OfSystem != nil && !param.IsOmitted(msgs[i].OfSystem.Content.OfString) {
					msgs[i] = openaisdk.DeveloperMessage(msgs[i].OfSystem.Content.OfString.Value)
				}
			}
		}
		if compat.ReasoningContentField == "reasoning" {
			for i := range msgs {
				if msgs[i].OfAssistant != nil {
					if rc, ok := msgs[i].OfAssistant.ExtraFields()["reasoning_content"]; ok {
						msgs[i].OfAssistant.SetExtraFields(map[string]any{"reasoning": rc})
					}
				}
			}
		}
		return msgs, warnings
	}
}

func makeOpenAIChatPrepareCallFunc(
	model string,
	maxTokens int,
	eff ReasoningEffort,
	caps Capabilities,
	compat CompatConfig,
	req Request,
	useNativeSchema bool,
) fantasyopenai.LanguageModelPrepareCallFunc {
	return func(_ fantasy.LanguageModel, params *openaisdk.ChatCompletionNewParams, _ fantasy.Call) ([]fantasy.CallWarning, error) {
		params.MaxTokens = param.Opt[int64]{}
		params.MaxCompletionTokens = param.Opt[int64]{}
		if maxTokens > 0 {
			if compat.MaxTokensField == "max_completion_tokens" {
				params.MaxCompletionTokens = param.NewOpt(int64(maxTokens))
			} else {
				params.MaxTokens = param.NewOpt(int64(maxTokens))
			}
		}
		if req.Temperature != nil {
			params.Temperature = param.NewOpt(*req.Temperature)
		} else {
			params.Temperature = param.Opt[float64]{}
		}
		if len(req.StopSequences) > 0 {
			params.Stop = openaisdk.ChatCompletionNewParamsStopUnion{OfStringArray: req.StopSequences}
		}
		if compat.ReasoningEffortField != "none" {
			if wireEff := mapOpenAIWireEffort(model, eff, caps); wireEff != "" {
				params.ReasoningEffort = shared.ReasoningEffort(wireEff)
			}
		}
		if useNativeSchema && req.OutputSchema != nil {
			var schemaObj any
			if err := json.Unmarshal(req.OutputSchema.SchemaBytes(), &schemaObj); err != nil {
				return nil, err
			}
			js := shared.ResponseFormatJSONSchemaJSONSchemaParam{
				Name:   req.OutputSchema.WireName(),
				Schema: schemaObj,
				Strict: param.NewOpt(req.OutputSchema.IsStrictNativeCompatible()),
			}
			if req.OutputSchema.Description != "" {
				js.Description = param.NewOpt(req.OutputSchema.Description)
			}
			params.ResponseFormat = openaisdk.ChatCompletionNewParamsResponseFormatUnion{
				OfJSONSchema: &shared.ResponseFormatJSONSchemaParam{JSONSchema: js},
			}
		}
		return nil, nil
	}
}

func makeOpenAIChatStreamUsageFunc(state *fantasyCallState) fantasyopenai.LanguageModelStreamUsageFunc {
	return func(chunk openaisdk.ChatCompletionChunk, _ map[string]any, metadata fantasy.ProviderMetadata) (fantasy.Usage, fantasy.ProviderMetadata) {
		if chunk.Model != "" {
			state.setModel(chunk.Model)
		}
		u := extractOpenAINullableUsage(chunk.Usage)
		if u.IsEmpty() {
			return fantasy.Usage{}, metadata
		}
		state.mergeUsage(u)

		var fu fantasy.Usage
		var promptTok, cacheRead int64
		if u.InputTokens != nil {
			promptTok = *u.InputTokens
		}
		if u.CacheReadTokens != nil {
			cacheRead = *u.CacheReadTokens
			fu.CacheReadTokens = cacheRead
		}
		fu.InputTokens = max(promptTok-cacheRead, 0)
		if u.OutputTokens != nil {
			fu.OutputTokens = *u.OutputTokens
		}
		if u.ReasoningTokens != nil {
			fu.ReasoningTokens = *u.ReasoningTokens
		}
		if u.TotalTokens != nil {
			fu.TotalTokens = *u.TotalTokens
		}
		return fu, metadata
	}
}

func extractOpenAINullableUsage(raw openaisdk.CompletionUsage) Usage {
	var out Usage
	if raw.JSON.PromptTokens.Valid() {
		out.InputTokens = Int64Ptr(raw.PromptTokens)
	}
	if raw.JSON.CompletionTokens.Valid() {
		out.OutputTokens = Int64Ptr(raw.CompletionTokens)
	}
	if raw.JSON.TotalTokens.Valid() {
		out.TotalTokens = Int64Ptr(raw.TotalTokens)
	}
	if raw.PromptTokensDetails.JSON.CachedTokens.Valid() {
		out.CacheReadTokens = Int64Ptr(raw.PromptTokensDetails.CachedTokens)
	} else if f, ok := raw.JSON.ExtraFields["prompt_cache_hit_tokens"]; ok {
		if rawVal := strings.TrimSpace(f.Raw()); rawVal != "" && rawVal != "null" {
			var hit int64
			if json.Unmarshal([]byte(rawVal), &hit) == nil {
				out.CacheReadTokens = Int64Ptr(hit)
			}
		}
	}
	if raw.CompletionTokensDetails.JSON.ReasoningTokens.Valid() {
		out.ReasoningTokens = Int64Ptr(raw.CompletionTokensDetails.ReasoningTokens)
	}
	return out
}

func makeOpenAIChatStreamExtraFunc(
	compat CompatConfig,
	toolIndexMu *sync.Mutex,
	toolIndexByID map[string]int,
) fantasyopenai.LanguageModelStreamExtraFunc {
	return func(chunk openaisdk.ChatCompletionChunk, yield func(fantasy.StreamPart) bool, extraCtx map[string]any) (map[string]any, bool) {
		filtered := make([]openaisdk.ChatCompletionChunkChoice, 0, len(chunk.Choices))
		for _, ch := range chunk.Choices {
			if ch.Index != 0 {
				continue
			}
			if len(ch.Delta.ToolCalls) > 0 {
				toolIndexMu.Lock()
				for _, tc := range ch.Delta.ToolCalls {
					if tc.ID != "" {
						toolIndexByID[tc.ID] = int(tc.Index)
					}
				}
				toolIndexMu.Unlock()
			}
			// Guard against upstream openaicompat.StreamExtraFunc unmarshalling
			// empty delta JSON on finish-only chunks (e.g. {"index":0,"finish_reason":"stop"}).
			rawDelta := strings.TrimSpace(ch.Delta.RawJSON())
			if rawDelta != "" && rawDelta != "null" {
				filtered = append(filtered, ch)
			}
		}
		if compat.ReasoningContentField == "none" || len(filtered) == 0 {
			return extraCtx, true
		}
		if compat.ReasoningContentField != "reasoning" {
			chunkCopy := chunk
			chunkCopy.Choices = filtered
			return openaicompat.StreamExtraFunc(chunkCopy, yield, extraCtx)
		}
		for _, ch := range filtered {
			var rd struct {
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
			}
			if json.Unmarshal([]byte(ch.Delta.RawJSON()), &rd) == nil {
				thinking := firstNonEmpty(rd.Reasoning, rd.ReasoningContent)
				if thinking != "" && !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningDelta, ID: "0", Delta: thinking}) {
					return extraCtx, false
				}
			}
		}
		return extraCtx, true
	}
}

type openAISSEInspector struct {
	state   *fantasyCallState
	secret  string
	sawDone bool
}

func (o *openAISSEInspector) InspectFrame(frame *fantasySSEFrame) ([]fantasySSEFrame, bool, error) {
	data := strings.TrimSpace(frame.Data)
	if data == "" {
		return nil, false, nil
	}
	if data == "[DONE]" {
		o.sawDone = true
		return nil, false, io.EOF
	}
	reqID := o.state.requestIDValue()

	var env struct {
		Choices json.RawMessage `json:"choices"`
		Usage   json.RawMessage `json:"usage"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		if strings.EqualFold(strings.TrimSpace(frame.Event), "error") {
			redacted := truncateDiagnosticText(RedactSecrets(data, o.secret), 512)
			return nil, true, &APIError{
				Kind:      ErrKindStream,
				Protocol:  ProtocolOpenAI,
				RequestID: RedactSecrets(reqID, o.secret),
				Message:   redacted,
				Transient: isTransientTransportMessage(redacted),
			}
		}
		return nil, true, &APIError{
			Kind:      ErrKindStream,
			Protocol:  ProtocolOpenAI,
			RequestID: RedactSecrets(reqID, o.secret),
			Message:   fmt.Sprintf("invalid OpenAI SSE JSON: %s", RedactSecrets(err.Error(), o.secret)),
		}
	}
	if hasJSONValue(env.Error) || strings.EqualFold(strings.TrimSpace(frame.Event), "error") {
		apiErr, _ := parseProviderSSEError(ProtocolOpenAI, data, frame.Event, reqID, o.secret, true)
		return nil, true, apiErr
	}
	if !hasNonEmptyJSONArray(env.Choices) && !hasJSONValue(env.Usage) {
		if apiErr, ok := parseProviderSSEError(ProtocolOpenAI, data, frame.Event, reqID, o.secret, false); ok {
			return nil, true, apiErr
		}
	}
	// openai-go's ssestream.Stream.Next treats any present top-level "error"
	// field (including `"error": null`) as a fatal stream error via gjson.Exists.
	// Strip null "error" keys before forwarding valid chunks to the SDK.
	if len(env.Error) > 0 {
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(data), &obj) == nil {
			if rawErr, exists := obj["error"]; exists && !hasJSONValue(rawErr) {
				delete(obj, "error")
				if cleaned, err := json.Marshal(obj); err == nil {
					frame.Data = string(cleaned)
				}
			}
		}
	}
	return nil, false, nil
}

func (o *openAISSEInspector) OnEOF() error {
	if !o.sawDone {
		return &APIError{
			Kind:      ErrKindStream,
			Protocol:  ProtocolOpenAI,
			RequestID: RedactSecrets(o.state.requestIDValue(), o.secret),
			Message:   "unexpected EOF before [DONE]",
			Transient: true,
		}
	}
	return nil
}

func hasNonEmptyJSONArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '[' {
		return false
	}
	var items []json.RawMessage
	return json.Unmarshal(trimmed, &items) == nil && len(items) > 0
}

func activeTurnUserIndex(msgs []Message) int {
	lastRealUser := -1
	for i, m := range msgs {
		if m.Role == RoleUser && !isSyntheticLoopReminder(m) {
			lastRealUser = i
		}
	}
	return lastRealUser
}

func isSyntheticLoopReminder(m Message) bool {
	if m.Role != RoleUser || len(m.Blocks) != 1 || m.Blocks[0].Type != BlockText {
		return false
	}
	text := strings.TrimSpace(m.Blocks[0].Text)
	return strings.HasPrefix(text, "[System budget notice]") ||
		strings.HasPrefix(text, "[System context limit notice]") ||
		strings.HasPrefix(text, "[System context notice]") ||
		strings.HasPrefix(text, "[System output schema notice]")
}

func openAIThinkingContent(m Message) string {
	var first string
	var sb strings.Builder
	count := 0
	for _, b := range m.Blocks {
		if b.Type != BlockThinking || b.Thinking == nil || b.Thinking.Text == "" {
			continue
		}
		if p := NormalizeProtocol(b.Thinking.Protocol); p != "" && p != ProtocolOpenAI {
			continue
		}
		if count == 0 {
			first = b.Thinking.Text
		} else {
			if count == 1 {
				sb.WriteString(first)
			}
			sb.WriteString(b.Thinking.Text)
		}
		count++
	}
	if count <= 1 {
		return first
	}
	return sb.String()
}

func mapOpenAIWireEffort(model string, eff ReasoningEffort, caps Capabilities) string {
	legacyO := isOpenAILegacyOSeriesModel(openAIBaseModelName(model))
	switch eff.Effective() {
	case EffortDefault:
		return ""
	case EffortOff:
		if caps.Reasoning.IsUnsupported() || legacyO {
			return ""
		}
		return "none"
	case EffortMinimal:
		if legacyO {
			return "low"
		}
		return "minimal"
	case EffortLow:
		return "low"
	case EffortMedium:
		return "medium"
	case EffortHigh:
		return "high"
	case EffortXHigh:
		if legacyO {
			return "high"
		}
		return "xhigh"
	default:
		return ""
	}
}

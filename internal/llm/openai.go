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

type openAIClient struct {
	cfg          Config
	httpClient   *http.Client
	capsResolver func(model string) Capabilities
}

func (c *openAIClient) Protocol() Protocol {
	return ProtocolOpenAI
}

func (c *openAIClient) Capabilities(model string) Capabilities {
	caps, _ := c.resolveCapabilities(model)
	return caps
}

func (c *openAIClient) resolveCapabilities(model string) (Capabilities, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.cfg.Model)
	}
	base := MergeCapabilities(DefaultCapabilities(ProtocolOpenAI, m), c.cfg.Capabilities)
	if c.capsResolver != nil {
		ov := c.capsResolver(m)
		if err := ov.Validate(); err != nil {
			return base, err
		}
		return base.Merge(ov), nil
	}
	return base, nil
}

type openAIRequest struct {
	Model         string               `json:"model"`
	Messages      []openAIMessage      `json:"messages"`
	Tools         []openAITool         `json:"tools,omitempty"`
	Stream        bool                 `json:"stream"`
	StreamOptions *openAIStreamOptions `json:"stream_options,omitempty"`
	MaxTokens     int                  `json:"max_tokens,omitempty"`
	Temperature   *float64             `json:"temperature,omitempty"`
	Stop          []string             `json:"stop,omitempty"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAITool struct {
	Type     string            `json:"type"`
	Function openAIToolDefFunc `json:"function"`
}

type openAIToolDefFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

func (c *openAIClient) Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
	secret := c.cfg.APIKey.Value()
	if err := ctx.Err(); err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolOpenAI, err, secret)
	}

	endpoint, err := resolveEndpointURL(
		c.cfg.BaseURL,
		[]string{"/chat/completions"},
		"/chat/completions",
		"/v1/chat/completions",
	)
	if err != nil {
		return Response{}, &ConfigError{
			Field:   "base_url",
			Message: "failed to resolve OpenAI chat completions endpoint",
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
			Protocol: ProtocolOpenAI,
			Message:  "failed to encode OpenAI request payload",
			Err:      err,
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolOpenAI, err, secret)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Authorization", "Bearer "+secret)

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolOpenAI, err, secret)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return Response{}, classifyHTTPError(ProtocolOpenAI, httpResp, secret)
	}

	if ct := strings.ToLower(httpResp.Header.Get("Content-Type")); strings.HasPrefix(ct, "application/json") {
		return Response{}, classifyHTTPError(ProtocolOpenAI, httpResp, secret)
	}

	return c.consumeStream(ctx, httpResp.Body, emit, secret)
}

func (c *openAIClient) buildPayload(req Request) (openAIRequest, error) {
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
		return openAIRequest{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolOpenAI,
			Err:      err,
		}
	}
	if err := ValidateEffort(eff, caps); err != nil {
		return openAIRequest{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolOpenAI,
			Err:      err,
		}
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.cfg.MaxTokens
	}

	var msgs []openAIMessage
	if s := strings.TrimSpace(req.System); s != "" {
		msgs = append(msgs, openAIMessage{
			Role:    "system",
			Content: s,
		})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			msgs = append(msgs, openAIMessage{
				Role:    "system",
				Content: m.TextContent(),
			})
		case RoleUser:
			msgs = append(msgs, openAIMessage{
				Role:    "user",
				Content: m.TextContent(),
			})
		case RoleAssistant:
			om := openAIMessage{
				Role: "assistant",
			}
			text := m.TextContent()
			calls := m.ToolCalls()
			if text != "" || len(calls) == 0 {
				om.Content = text
			}
			for _, tc := range calls {
				args := string(bytes.TrimSpace(tc.Arguments))
				if args == "" {
					args = "{}"
				}
				om.ToolCalls = append(om.ToolCalls, openAIToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: openAIFunctionCall{
						Name:      tc.Name,
						Arguments: args,
					},
				})
			}
			msgs = append(msgs, om)
		case RoleTool:
			results := m.ToolResults()
			if len(results) == 0 {
				return openAIRequest{}, &APIError{
					Kind:     ErrKindBadRequest,
					Protocol: ProtocolOpenAI,
					Message:  "tool message missing tool_result",
				}
			}
			for _, tr := range results {
				msgs = append(msgs, openAIMessage{
					Role:       "tool",
					ToolCallID: tr.ToolCallID,
					Name:       tr.Name,
					Content:    tr.Content,
				})
			}
		default:
			return openAIRequest{}, &APIError{
				Kind:     ErrKindBadRequest,
				Protocol: ProtocolOpenAI,
				Message:  fmt.Sprintf("unsupported message role %q", m.Role),
			}
		}
	}

	var tools []openAITool
	for _, t := range req.Tools {
		params := t.Parameters
		if len(bytes.TrimSpace(params)) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, openAITool{
			Type: "function",
			Function: openAIToolDefFunc{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			},
		})
	}

	return openAIRequest{
		Model:         model,
		Messages:      msgs,
		Tools:         tools,
		Stream:        true,
		StreamOptions: &openAIStreamOptions{IncludeUsage: true},
		MaxTokens:     maxTokens,
		Temperature:   req.Temperature,
		Stop:          req.StopSequences,
	}, nil
}

type openAIStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type openAIUsage struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	TotalTokens         *int64 `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *openAIUsage) toUsage() Usage {
	if u == nil {
		return Usage{}
	}
	var cacheRead *int64
	if u.PromptTokensDetails != nil {
		cacheRead = cloneInt64Ptr(u.PromptTokensDetails.CachedTokens)
	}
	var reasoning *int64
	if u.CompletionTokensDetails != nil {
		reasoning = cloneInt64Ptr(u.CompletionTokensDetails.ReasoningTokens)
	}
	return Usage{
		InputTokens:     cloneInt64Ptr(u.PromptTokens),
		OutputTokens:    cloneInt64Ptr(u.CompletionTokens),
		CacheReadTokens: cacheRead,
		ReasoningTokens: reasoning,
		TotalTokens:     cloneInt64Ptr(u.TotalTokens),
	}
}

type openAIToolAcc struct {
	index   int
	seq     int
	id      string
	name    string
	argsBuf strings.Builder
}

func (c *openAIClient) consumeStream(ctx context.Context, body io.Reader, emit func(Event) error, secret string) (Response, error) {
	reader := newSSEReader(body)

	var (
		resp        Response
		textBuf     strings.Builder
		thinkingBuf strings.Builder
		sawDone     bool
		byIndex     = make(map[int]*openAIToolAcc)
		byID        = make(map[string]*openAIToolAcc)
		order       []*openAIToolAcc
	)

	getOrCreateAcc := func(idxPtr *int, id string) *openAIToolAcc {
		if id != "" {
			if existing, ok := byID[id]; ok {
				return existing
			}
		}
		if idxPtr != nil {
			idx := *idxPtr
			if existing, ok := byIndex[idx]; ok {
				if id != "" && existing.id != "" && existing.id != id {
					acc := &openAIToolAcc{index: idx, seq: len(order), id: id}
					byIndex[idx] = acc
					byID[id] = acc
					order = append(order, acc)
					return acc
				}
				if id != "" && existing.id == "" {
					existing.id = id
					byID[id] = existing
				}
				return existing
			}
			acc := &openAIToolAcc{index: idx, seq: len(order), id: id}
			byIndex[idx] = acc
			if id != "" {
				byID[id] = acc
			}
			order = append(order, acc)
			return acc
		}
		if id != "" {
			acc := &openAIToolAcc{index: len(order), seq: len(order), id: id}
			byID[id] = acc
			order = append(order, acc)
			return acc
		}
		if len(order) > 0 {
			return order[len(order)-1]
		}
		acc := &openAIToolAcc{index: 0, seq: 0}
		byIndex[0] = acc
		order = append(order, acc)
		return acc
	}

	for {
		if err := ctx.Err(); err != nil {
			return Response{}, classifyStreamReadError(ctx, ProtocolOpenAI, err, secret)
		}

		frame, err := reader.Next()
		if errors.Is(err, io.EOF) {
			if !sawDone {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolOpenAI,
					Message:   "unexpected EOF before [DONE]",
					Transient: true,
				}
			}
			break
		}
		if err != nil {
			return Response{}, classifyStreamReadError(ctx, ProtocolOpenAI, err, secret)
		}

		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			sawDone = true
			break
		}

		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return Response{}, &APIError{
				Kind:     ErrKindStream,
				Protocol: ProtocolOpenAI,
				Message:  fmt.Sprintf("invalid OpenAI SSE JSON: %s", RedactSecrets(err.Error(), secret)),
			}
		}

		if chunk.Error != nil {
			errCode := stringifyAny(chunk.Error.Code)
			code := firstNonEmpty(chunk.Error.Type, errCode)
			return Response{}, &APIError{
				Kind:     classifyOpenAIEventError(chunk.Error.Type, errCode),
				Protocol: ProtocolOpenAI,
				Code:     RedactSecrets(code, secret),
				Message:  RedactSecrets(firstNonEmpty(chunk.Error.Message, "stream error chunk"), secret),
			}
		}

		if chunk.Model != "" {
			resp.Model = chunk.Model
		}

		for _, ch := range chunk.Choices {
			if ch.Index != 0 {
				continue
			}
			thinking := ch.Delta.ReasoningContent
			if thinking == "" {
				thinking = ch.Delta.Reasoning
			}
			if thinking != "" {
				thinkingBuf.WriteString(thinking)
				if err := emitEvent(emit, Event{
					Type:     EventThinkingDelta,
					Thinking: thinking,
				}); err != nil {
					return Response{}, err
				}
			}
			if ch.Delta.Content != "" {
				textBuf.WriteString(ch.Delta.Content)
				if err := emitEvent(emit, Event{
					Type: EventTextDelta,
					Text: ch.Delta.Content,
				}); err != nil {
					return Response{}, err
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				acc := getOrCreateAcc(tc.Index, tc.ID)
				if tc.Function.Name != "" {
					if acc.name == "" {
						acc.name = tc.Function.Name
					} else if tc.Function.Name != acc.name {
						acc.name += tc.Function.Name
					}
				}
				if tc.Function.Arguments != "" {
					acc.argsBuf.WriteString(tc.Function.Arguments)
				}
				// Observe fragment only; NEVER emit EventToolCallReady before stream completion and JSON validation.
				if err := emitEvent(emit, Event{
					Type:           EventToolCallDelta,
					ToolCallIndex:  acc.index,
					ToolCallID:     acc.id,
					ToolCallName:   acc.name,
					ArgumentsDelta: tc.Function.Arguments,
				}); err != nil {
					return Response{}, err
				}
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				resp.StopReason = mapOpenAIFinishReason(*ch.FinishReason)
			}
		}

		if chunk.Usage != nil {
			u := chunk.Usage.toUsage()
			if !u.IsEmpty() {
				resp.Usage.Merge(u)
				evUsage := resp.Usage.Clone()
				if err := emitEvent(emit, Event{
					Type:  EventUsage,
					Model: resp.Model,
					Usage: &evUsage,
				}); err != nil {
					return Response{}, err
				}
			}
		}
	}

	// Stream reached [DONE] cleanly. Validate all accumulated tool calls atomically
	// in deterministic index order before emitting any executable EventToolCallReady.
	sort.Slice(order, func(i, j int) bool {
		if order[i].index != order[j].index {
			return order[i].index < order[j].index
		}
		return order[i].seq < order[j].seq
	})

	validatedCalls := make([]struct {
		index int
		call  ToolCall
	}, 0, len(order))

	for _, acc := range order {
		if strings.TrimSpace(acc.name) == "" {
			return Response{}, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: ProtocolOpenAI,
				Message:  fmt.Sprintf("tool call at index %d (id=%q) missing function name", acc.index, acc.id),
			}
		}
		validArgs, err := validateToolArguments(acc.argsBuf.String())
		if err != nil {
			return Response{}, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: ProtocolOpenAI,
				Message:  fmt.Sprintf("tool call %q (index %d, id=%q): %v", acc.name, acc.index, acc.id, err),
			}
		}
		validatedCalls = append(validatedCalls, struct {
			index int
			call  ToolCall
		}{
			index: acc.index,
			call: ToolCall{
				ID:        acc.id,
				Name:      acc.name,
				Arguments: validArgs,
			},
		})
	}

	for _, vc := range validatedCalls {
		resp.ToolCalls = append(resp.ToolCalls, vc.call)
		tcCopy := ToolCall{
			ID:        vc.call.ID,
			Name:      vc.call.Name,
			Arguments: append(json.RawMessage(nil), vc.call.Arguments...),
		}
		if err := emitEvent(emit, Event{
			Type:          EventToolCallReady,
			ToolCallIndex: vc.index,
			ToolCallID:    tcCopy.ID,
			ToolCallName:  tcCopy.Name,
			ToolCall:      &tcCopy,
		}); err != nil {
			return Response{}, err
		}
	}

	resp.Content = textBuf.String()
	resp.Thinking = thinkingBuf.String()
	if resp.Thinking != "" {
		resp.Blocks = append(resp.Blocks, ThinkingContentBlock(resp.Thinking, "", ProtocolOpenAI))
	}
	if resp.Content != "" {
		resp.Blocks = append(resp.Blocks, TextBlock(resp.Content))
	}
	for _, tc := range resp.ToolCalls {
		resp.Blocks = append(resp.Blocks, ToolCallBlock(tc))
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

func mapOpenAIFinishReason(r string) StopReason {
	switch r {
	case "stop":
		return StopReasonEndTurn
	case "tool_calls", "function_call":
		return StopReasonToolUse
	case "length":
		return StopReasonMaxTokens
	default:
		if r == "" {
			return StopReasonUnknown
		}
		return StopReasonOther
	}
}

func classifyOpenAIEventError(codes ...string) ErrorKind {
	for _, raw := range codes {
		c := strings.ToLower(strings.TrimSpace(raw))
		if c == "" {
			continue
		}
		if k, ok := classifyNumericStatusCode(c); ok {
			return k
		}
		switch c {
		case "authentication_error", "invalid_api_key", "permission_error", "unauthorized", "forbidden":
			return ErrKindAuth
		case "rate_limit_exceeded", "rate_limit_error", "insufficient_quota":
			return ErrKindRateLimit
		case "invalid_request_error", "bad_request", "context_length_exceeded", "model_not_found", "invalid_model":
			return ErrKindBadRequest
		case "server_error", "overloaded", "overloaded_error", "service_unavailable", "internal_error":
			return ErrKindServer
		}
	}
	return ErrKindStream
}

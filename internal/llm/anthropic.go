package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	anthropicVersion          = "2023-06-01"
	anthropicDefaultMaxTokens = 4096
)

type anthropicClient struct {
	cfg        Config
	httpClient *http.Client
}

type anthropicRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	Stream        bool               `json:"stream"`
	System        string             `json:"system,omitempty"`
	Messages      []anthropicMessage `json:"messages"`
	Tools         []anthropicTool    `json:"tools,omitempty"`
	Temperature   *float64           `json:"temperature,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func (c *anthropicClient) Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
	secret := c.cfg.APIKey.Value()
	if err := ctx.Err(); err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolAnthropic, err, secret)
	}

	endpoint, err := resolveEndpointURL(
		c.cfg.BaseURL,
		[]string{"/v1/messages", "/messages"},
		"/messages",
		"/v1/messages",
	)
	if err != nil {
		return Response{}, &ConfigError{
			Field:   "base_url",
			Message: "failed to resolve Anthropic messages endpoint",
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
			Protocol: ProtocolAnthropic,
			Message:  "failed to encode Anthropic request payload",
			Err:      err,
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolAnthropic, err, secret)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", anthropicVersion)
	httpReq.Header.Set("x-api-key", secret)
	httpReq.Header.Set("Authorization", "Bearer "+secret)

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return Response{}, classifyTransportError(ctx, ProtocolAnthropic, err, secret)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return Response{}, classifyHTTPError(ProtocolAnthropic, httpResp, secret)
	}

	// Some gateways return HTTP 200 with a JSON error envelope instead of SSE.
	if ct := strings.ToLower(httpResp.Header.Get("Content-Type")); strings.HasPrefix(ct, "application/json") {
		return Response{}, classifyHTTPError(ProtocolAnthropic, httpResp, secret)
	}

	return c.consumeStream(ctx, httpResp.Body, emit, secret)
}

func (c *anthropicClient) buildPayload(req Request) (anthropicRequest, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(c.cfg.Model)
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.cfg.MaxTokens
	}
	if maxTokens <= 0 {
		maxTokens = anthropicDefaultMaxTokens
	}

	var systemParts []string
	if s := strings.TrimSpace(req.System); s != "" {
		systemParts = append(systemParts, s)
	}

	var msgs []anthropicMessage
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if s := strings.TrimSpace(m.Content); s != "" {
				systemParts = append(systemParts, s)
			}
		case RoleUser:
			block := anthropicContentBlock{Type: "text", Text: m.Content}
			if len(msgs) > 0 && msgs[len(msgs)-1].Role == "user" {
				msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, block)
			} else {
				msgs = append(msgs, anthropicMessage{
					Role:    "user",
					Content: []anthropicContentBlock{block},
				})
			}
		case RoleAssistant:
			var blocks []anthropicContentBlock
			if m.Content != "" {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := tc.Arguments
				if len(bytes.TrimSpace(input)) == 0 {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, anthropicContentBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Name,
					Input: input,
				})
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: ""})
			}
			msgs = append(msgs, anthropicMessage{
				Role:    "assistant",
				Content: blocks,
			})
		case RoleTool:
			if m.ToolResult == nil {
				return anthropicRequest{}, &APIError{
					Kind:     ErrKindBadRequest,
					Protocol: ProtocolAnthropic,
					Message:  "tool message missing tool_result",
				}
			}
			block := anthropicContentBlock{
				Type:      "tool_result",
				ToolUseID: m.ToolResult.ToolCallID,
				Content:   m.ToolResult.Content,
				IsError:   m.ToolResult.IsError,
			}
			// Coalesce consecutive tool_result blocks into a single user turn as required by Anthropic.
			if len(msgs) > 0 && msgs[len(msgs)-1].Role == "user" {
				msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, block)
			} else {
				msgs = append(msgs, anthropicMessage{
					Role:    "user",
					Content: []anthropicContentBlock{block},
				})
			}
		default:
			return anthropicRequest{}, &APIError{
				Kind:     ErrKindBadRequest,
				Protocol: ProtocolAnthropic,
				Message:  fmt.Sprintf("unsupported message role %q", m.Role),
			}
		}
	}

	var tools []anthropicTool
	for _, t := range req.Tools {
		schema := t.Parameters
		if len(bytes.TrimSpace(schema)) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, anthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		})
	}

	return anthropicRequest{
		Model:         model,
		MaxTokens:     maxTokens,
		Stream:        true,
		System:        strings.Join(systemParts, "\n\n"),
		Messages:      msgs,
		Tools:         tools,
		Temperature:   req.Temperature,
		StopSequences: req.StopSequences,
	}, nil
}

type anthropicUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

func (u *anthropicUsage) toUsage() Usage {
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

type anthropicBlockState struct {
	index        int
	blockType    string
	id           string
	name         string
	initialInput string
	argsBuf      strings.Builder
	sawDelta     bool
	closed       bool
}

func (c *anthropicClient) consumeStream(ctx context.Context, body io.Reader, emit func(Event) error, secret string) (Response, error) {
	reader := newSSEReader(body)

	var (
		resp        Response
		textBuf     strings.Builder
		thinkingBuf strings.Builder
		blocks      = make(map[int]*anthropicBlockState)
		sawStop     bool
	)

	for {
		if err := ctx.Err(); err != nil {
			return Response{}, classifyStreamReadError(ctx, ProtocolAnthropic, err, secret)
		}

		frame, err := reader.Next()
		if errors.Is(err, io.EOF) {
			if !sawStop {
				return Response{}, &APIError{
					Kind:      ErrKindStream,
					Protocol:  ProtocolAnthropic,
					Message:   "unexpected EOF before message_stop",
					Transient: true,
				}
			}
			break
		}
		if err != nil {
			return Response{}, classifyStreamReadError(ctx, ProtocolAnthropic, err, secret)
		}

		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}

		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			return Response{}, &APIError{
				Kind:     ErrKindStream,
				Protocol: ProtocolAnthropic,
				Message:  fmt.Sprintf("invalid Anthropic SSE JSON: %s", RedactSecrets(err.Error(), secret)),
			}
		}

		evType := firstNonEmpty(envelope.Type, frame.Event)
		switch evType {
		case "ping":
			continue

		case "error":
			var errEv struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(data), &errEv)
			return Response{}, &APIError{
				Kind:     classifyAnthropicEventError(errEv.Error.Type),
				Protocol: ProtocolAnthropic,
				Code:     RedactSecrets(errEv.Error.Type, secret),
				Message:  RedactSecrets(firstNonEmpty(errEv.Error.Message, "stream error event"), secret),
			}

		case "message_start":
			var ms struct {
				Message struct {
					Model string          `json:"model"`
					Usage *anthropicUsage `json:"usage"`
				} `json:"message"`
			}
			if err := json.Unmarshal([]byte(data), &ms); err != nil {
				return Response{}, &APIError{
					Kind:     ErrKindStream,
					Protocol: ProtocolAnthropic,
					Message:  "failed to decode Anthropic message_start",
					Err:      err,
				}
			}
			if ms.Message.Model != "" {
				resp.Model = ms.Message.Model
			}
			u := ms.Message.Usage.toUsage()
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

		case "content_block_start":
			var cbs struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type     string          `json:"type"`
					Text     string          `json:"text"`
					Thinking string          `json:"thinking"`
					ID       string          `json:"id"`
					Name     string          `json:"name"`
					Input    json.RawMessage `json:"input"`
				} `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(data), &cbs); err != nil {
				return Response{}, &APIError{
					Kind:     ErrKindStream,
					Protocol: ProtocolAnthropic,
					Message:  "failed to decode Anthropic content_block_start",
					Err:      err,
				}
			}
			blk := &anthropicBlockState{
				index:     cbs.Index,
				blockType: cbs.ContentBlock.Type,
				id:        cbs.ContentBlock.ID,
				name:      cbs.ContentBlock.Name,
			}
			if len(bytes.TrimSpace(cbs.ContentBlock.Input)) > 0 && string(bytes.TrimSpace(cbs.ContentBlock.Input)) != "null" {
				blk.initialInput = string(bytes.TrimSpace(cbs.ContentBlock.Input))
			}
			blocks[cbs.Index] = blk

			switch cbs.ContentBlock.Type {
			case "text":
				if cbs.ContentBlock.Text != "" {
					textBuf.WriteString(cbs.ContentBlock.Text)
					if err := emitEvent(emit, Event{
						Type: EventTextDelta,
						Text: cbs.ContentBlock.Text,
					}); err != nil {
						return Response{}, err
					}
				}
			case "thinking":
				if cbs.ContentBlock.Thinking != "" {
					thinkingBuf.WriteString(cbs.ContentBlock.Thinking)
					if err := emitEvent(emit, Event{
						Type:     EventThinkingDelta,
						Thinking: cbs.ContentBlock.Thinking,
					}); err != nil {
						return Response{}, err
					}
				}
			case "tool_use":
				// Observe tool call metadata without emitting EventToolCallReady yet.
				if err := emitEvent(emit, Event{
					Type:          EventToolCallDelta,
					ToolCallIndex: cbs.Index,
					ToolCallID:    blk.id,
					ToolCallName:  blk.name,
				}); err != nil {
					return Response{}, err
				}
			}

		case "content_block_delta":
			var cbd struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &cbd); err != nil {
				return Response{}, &APIError{
					Kind:     ErrKindStream,
					Protocol: ProtocolAnthropic,
					Message:  "failed to decode Anthropic content_block_delta",
					Err:      err,
				}
			}
			switch cbd.Delta.Type {
			case "text_delta":
				if cbd.Delta.Text != "" {
					textBuf.WriteString(cbd.Delta.Text)
					if err := emitEvent(emit, Event{
						Type: EventTextDelta,
						Text: cbd.Delta.Text,
					}); err != nil {
						return Response{}, err
					}
				}
			case "thinking_delta":
				if cbd.Delta.Thinking != "" {
					thinkingBuf.WriteString(cbd.Delta.Thinking)
					if err := emitEvent(emit, Event{
						Type:     EventThinkingDelta,
						Thinking: cbd.Delta.Thinking,
					}); err != nil {
						return Response{}, err
					}
				}
			case "input_json_delta":
				blk, ok := blocks[cbd.Index]
				if !ok || blk.blockType != "tool_use" || blk.closed {
					return Response{}, &APIError{
						Kind:     ErrKindStream,
						Protocol: ProtocolAnthropic,
						Message:  fmt.Sprintf("received input_json_delta for unknown, closed, or non-tool block index %d", cbd.Index),
					}
				}
				blk.sawDelta = true
				blk.argsBuf.WriteString(cbd.Delta.PartialJSON)
				if err := emitEvent(emit, Event{
					Type:           EventToolCallDelta,
					ToolCallIndex:  cbd.Index,
					ToolCallID:     blk.id,
					ToolCallName:   blk.name,
					ArgumentsDelta: cbd.Delta.PartialJSON,
				}); err != nil {
					return Response{}, err
				}
			}

		case "content_block_stop":
			var stopEv struct {
				Index int `json:"index"`
			}
			if err := json.Unmarshal([]byte(data), &stopEv); err != nil {
				return Response{}, &APIError{
					Kind:     ErrKindStream,
					Protocol: ProtocolAnthropic,
					Message:  "failed to decode Anthropic content_block_stop",
					Err:      err,
				}
			}
			blk, ok := blocks[stopEv.Index]
			if !ok || blk.closed {
				continue
			}
			blk.closed = true
			if blk.blockType == "tool_use" {
				if strings.TrimSpace(blk.name) == "" {
					return Response{}, &APIError{
						Kind:     ErrKindInvalidToolArgs,
						Protocol: ProtocolAnthropic,
						Message:  fmt.Sprintf("tool_use block %d missing tool name", blk.index),
					}
				}
				rawArgs := blk.argsBuf.String()
				if strings.TrimSpace(rawArgs) == "" && blk.initialInput != "" {
					rawArgs = blk.initialInput
				}
				validArgs, err := validateToolArguments(rawArgs)
				if err != nil {
					return Response{}, &APIError{
						Kind:     ErrKindInvalidToolArgs,
						Protocol: ProtocolAnthropic,
						Message:  fmt.Sprintf("tool_use %q (index %d): %v", blk.name, blk.index, err),
					}
				}
				tc := ToolCall{
					ID:        blk.id,
					Name:      blk.name,
					Arguments: validArgs,
				}
				resp.ToolCalls = append(resp.ToolCalls, tc)
				tcCopy := ToolCall{
					ID:        tc.ID,
					Name:      tc.Name,
					Arguments: append(json.RawMessage(nil), tc.Arguments...),
				}
				if err := emitEvent(emit, Event{
					Type:          EventToolCallReady,
					ToolCallIndex: blk.index,
					ToolCallID:    tcCopy.ID,
					ToolCallName:  tcCopy.Name,
					ToolCall:      &tcCopy,
				}); err != nil {
					return Response{}, err
				}
			}

		case "message_delta":
			var md struct {
				Delta struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
				Usage *anthropicUsage `json:"usage"`
			}
			if err := json.Unmarshal([]byte(data), &md); err != nil {
				return Response{}, &APIError{
					Kind:     ErrKindStream,
					Protocol: ProtocolAnthropic,
					Message:  "failed to decode Anthropic message_delta",
					Err:      err,
				}
			}
			if md.Delta.StopReason != "" {
				resp.StopReason = mapAnthropicStopReason(md.Delta.StopReason)
			}
			u := md.Usage.toUsage()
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

		case "message_stop":
			for _, blk := range blocks {
				if blk.blockType == "tool_use" && !blk.closed {
					return Response{}, &APIError{
						Kind:     ErrKindInvalidToolArgs,
						Protocol: ProtocolAnthropic,
						Message:  fmt.Sprintf("unclosed tool_use block %d (%q) at message_stop", blk.index, blk.name),
					}
				}
			}
			sawStop = true
			resp.Content = textBuf.String()
			resp.Thinking = thinkingBuf.String()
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
		}
	}

	resp.Content = textBuf.String()
	resp.Thinking = thinkingBuf.String()
	return resp, nil
}

func mapAnthropicStopReason(r string) StopReason {
	switch r {
	case "end_turn":
		return StopReasonEndTurn
	case "tool_use":
		return StopReasonToolUse
	case "max_tokens":
		return StopReasonMaxTokens
	case "stop_sequence":
		return StopReasonStopSequence
	default:
		if r == "" {
			return StopReasonUnknown
		}
		return StopReasonOther
	}
}

func classifyAnthropicEventError(codes ...string) ErrorKind {
	for _, raw := range codes {
		c := strings.ToLower(strings.TrimSpace(raw))
		if c == "" {
			continue
		}
		if k, ok := classifyNumericStatusCode(c); ok {
			return k
		}
		switch c {
		case "authentication_error", "permission_error", "invalid_api_key":
			return ErrKindAuth
		case "rate_limit_error", "rate_limit_exceeded":
			return ErrKindRateLimit
		case "invalid_request_error", "not_found_error", "request_too_large", "context_length_exceeded":
			return ErrKindBadRequest
		case "api_error", "overloaded_error", "server_error":
			return ErrKindServer
		}
	}
	return ErrKindStream
}

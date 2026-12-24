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
	anthropicVersion          = "2023-06-01"
	anthropicDefaultMaxTokens = 4096
)

type anthropicClient struct {
	cfg          Config
	httpClient   *http.Client
	capsResolver func(model string) Capabilities
}

func (c *anthropicClient) Protocol() Protocol {
	return ProtocolAnthropic
}

func (c *anthropicClient) Capabilities(model string) Capabilities {
	caps, _ := c.resolveCapabilities(model)
	return caps
}

func (c *anthropicClient) resolveCapabilities(model string) (Capabilities, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.cfg.Model)
	}
	base := MergeCapabilities(DefaultCapabilities(ProtocolAnthropic, m), c.cfg.Capabilities)
	if c.capsResolver != nil {
		ov := c.capsResolver(m)
		if err := ov.Validate(); err != nil {
			return base, err
		}
		return base.Merge(ov), nil
	}
	return base, nil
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
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Raw       json.RawMessage `json:"-"`
}

func (b anthropicContentBlock) MarshalJSON() ([]byte, error) {
	if len(b.Raw) > 0 {
		return b.Raw, nil
	}
	type wire anthropicContentBlock
	return json.Marshal(wire(b))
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
	eff := req.Effort
	if eff == "" {
		eff = c.cfg.Effort
	}
	caps, err := c.resolveCapabilities(model)
	if err != nil {
		return anthropicRequest{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolAnthropic,
			Err:      err,
		}
	}
	if err := ValidateEffort(eff, caps); err != nil {
		return anthropicRequest{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolAnthropic,
			Err:      err,
		}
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
			if s := strings.TrimSpace(m.TextContent()); s != "" {
				systemParts = append(systemParts, s)
			}
		case RoleUser:
			var blocks []anthropicContentBlock
			for _, b := range m.Blocks {
				if b.Type == BlockText {
					blocks = append(blocks, anthropicContentBlock{Type: "text", Text: b.Text})
				}
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: ""})
			}
			if len(msgs) > 0 && msgs[len(msgs)-1].Role == "user" {
				msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, blocks...)
			} else {
				msgs = append(msgs, anthropicMessage{
					Role:    "user",
					Content: blocks,
				})
			}
		case RoleAssistant:
			var blocks []anthropicContentBlock
			for _, b := range m.Blocks {
				switch b.Type {
				case BlockText:
					if b.Text != "" {
						blocks = append(blocks, anthropicContentBlock{Type: "text", Text: b.Text})
					}
				case BlockThinking:
					// Anthropic Messages API accepts signed thinking blocks in assistant history
					// (required when extended thinking is active, ignored otherwise); never
					// forward unsigned or cross-protocol thinking blocks.
					if b.Thinking != nil && NormalizeProtocol(b.Thinking.Protocol) == ProtocolAnthropic && b.Thinking.Signature != "" {
						blocks = append(blocks, anthropicContentBlock{
							Type:      "thinking",
							Thinking:  b.Thinking.Text,
							Signature: b.Thinking.Signature,
						})
					}
				case BlockToolCall:
					if b.ToolCall == nil {
						continue
					}
					input := b.ToolCall.Arguments
					if len(bytes.TrimSpace(input)) == 0 {
						input = json.RawMessage(`{}`)
					}
					blocks = append(blocks, anthropicContentBlock{
						Type:  "tool_use",
						ID:    b.ToolCall.ID,
						Name:  b.ToolCall.Name,
						Input: cloneRawMessage(input),
					})
				case BlockProvider:
					// Strictly enforce protocol isolation and valid Anthropic block shape:
					// only replay Anthropic-owned payloads whose JSON object carries a "type"
					// matching Kind (e.g. redacted_thinking).
					if raw, ok := validAnthropicProviderBlock(b.Provider); ok {
						blocks = append(blocks, anthropicContentBlock{
							Type: b.Provider.Kind,
							Raw:  raw,
						})
					}
				}
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: ""})
			}
			msgs = append(msgs, anthropicMessage{
				Role:    "assistant",
				Content: blocks,
			})
		case RoleTool:
			results := m.ToolResults()
			if len(results) == 0 {
				return anthropicRequest{}, &APIError{
					Kind:     ErrKindBadRequest,
					Protocol: ProtocolAnthropic,
					Message:  "tool message missing tool_result",
				}
			}
			blocks := make([]anthropicContentBlock, 0, len(results))
			for _, tr := range results {
				blocks = append(blocks, anthropicContentBlock{
					Type:      "tool_result",
					ToolUseID: tr.ToolCallID,
					Content:   tr.Content,
					IsError:   tr.IsError,
				})
			}
			// Coalesce consecutive tool_result blocks into a single user turn as required by Anthropic.
			if len(msgs) > 0 && msgs[len(msgs)-1].Role == "user" {
				msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, blocks...)
			} else {
				msgs = append(msgs, anthropicMessage{
					Role:    "user",
					Content: blocks,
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
	textBuf      strings.Builder
	thinkingBuf  strings.Builder
	signatureBuf strings.Builder
	initialInput string
	argsBuf      strings.Builder
	rawBlock     json.RawMessage
	toolCall     *ToolCall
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
				Index        int             `json:"index"`
				ContentBlock json.RawMessage `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(data), &cbs); err != nil {
				return Response{}, &APIError{
					Kind:     ErrKindStream,
					Protocol: ProtocolAnthropic,
					Message:  "failed to decode Anthropic content_block_start",
					Err:      err,
				}
			}
			var cb struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				Thinking  string          `json:"thinking"`
				Signature string          `json:"signature"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Input     json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(cbs.ContentBlock, &cb); err != nil {
				return Response{}, &APIError{
					Kind:     ErrKindStream,
					Protocol: ProtocolAnthropic,
					Message:  "failed to decode Anthropic content_block_start content_block",
					Err:      err,
				}
			}
			blk := &anthropicBlockState{
				index:     cbs.Index,
				blockType: cb.Type,
				id:        cb.ID,
				name:      cb.Name,
			}
			if len(bytes.TrimSpace(cb.Input)) > 0 && string(bytes.TrimSpace(cb.Input)) != "null" {
				blk.initialInput = string(bytes.TrimSpace(cb.Input))
			}
			blocks[cbs.Index] = blk

			switch cb.Type {
			case "text":
				if cb.Text != "" {
					blk.textBuf.WriteString(cb.Text)
					textBuf.WriteString(cb.Text)
					if err := emitEvent(emit, Event{
						Type: EventTextDelta,
						Text: cb.Text,
					}); err != nil {
						return Response{}, err
					}
				}
			case "thinking":
				if cb.Signature != "" {
					blk.signatureBuf.WriteString(cb.Signature)
				}
				if cb.Thinking != "" {
					blk.thinkingBuf.WriteString(cb.Thinking)
					thinkingBuf.WriteString(cb.Thinking)
					if err := emitEvent(emit, Event{
						Type:     EventThinkingDelta,
						Thinking: cb.Thinking,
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
			default:
				// Preserve protocol-private content blocks (such as redacted_thinking)
				// verbatim without emitting them on the public event stream.
				if isValidJSONObject(cbs.ContentBlock) {
					blk.rawBlock = cloneRawMessage(bytes.TrimSpace(cbs.ContentBlock))
				}
			}

		case "content_block_delta":
			var cbd struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					Signature   string `json:"signature"`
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
					if blk, ok := blocks[cbd.Index]; ok {
						blk.textBuf.WriteString(cbd.Delta.Text)
					}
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
					if blk, ok := blocks[cbd.Index]; ok {
						blk.thinkingBuf.WriteString(cbd.Delta.Thinking)
					}
					thinkingBuf.WriteString(cbd.Delta.Thinking)
					if err := emitEvent(emit, Event{
						Type:     EventThinkingDelta,
						Thinking: cbd.Delta.Thinking,
					}); err != nil {
						return Response{}, err
					}
				}
			case "signature_delta":
				// Keep protocol signature private inside the thinking block; never emit publicly.
				if cbd.Delta.Signature != "" {
					if blk, ok := blocks[cbd.Index]; ok {
						blk.signatureBuf.WriteString(cbd.Delta.Signature)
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
				tcStored := tc.Clone()
				blk.toolCall = &tcStored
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
			resp.Blocks = assembleAnthropicBlocks(blocks, resp.Content, resp.Thinking)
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
	resp.Blocks = assembleAnthropicBlocks(blocks, resp.Content, resp.Thinking)
	return resp, nil
}

func assembleAnthropicBlocks(blocks map[int]*anthropicBlockState, fallbackText, fallbackThinking string) []ContentBlock {
	if len(blocks) == 0 {
		var out []ContentBlock
		if fallbackThinking != "" {
			out = append(out, ThinkingContentBlock(fallbackThinking, "", ProtocolAnthropic))
		}
		if fallbackText != "" {
			out = append(out, TextBlock(fallbackText))
		}
		return out
	}
	indices := make([]int, 0, len(blocks))
	for idx := range blocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	out := make([]ContentBlock, 0, len(indices))
	for _, idx := range indices {
		blk := blocks[idx]
		switch blk.blockType {
		case "text":
			if blk.textBuf.Len() > 0 {
				out = append(out, TextBlock(blk.textBuf.String()))
			}
		case "thinking":
			if blk.thinkingBuf.Len() > 0 || blk.signatureBuf.Len() > 0 {
				out = append(out, ThinkingContentBlock(blk.thinkingBuf.String(), blk.signatureBuf.String(), ProtocolAnthropic))
			}
		case "tool_use":
			if blk.toolCall != nil {
				out = append(out, ToolCallBlock(*blk.toolCall))
			}
		default:
			if len(bytes.TrimSpace(blk.rawBlock)) > 0 {
				out = append(out, ProviderBlock(ProtocolAnthropic, blk.blockType, blk.rawBlock))
			}
		}
	}
	return out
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
	if err := json.Unmarshal(trimmed, &hdr); err != nil {
		return nil, false
	}
	if strings.TrimSpace(hdr.Type) == "" || hdr.Type != kind {
		return nil, false
	}
	return cloneRawMessage(trimmed), true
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

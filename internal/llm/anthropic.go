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
	anthropicVersion               = "2023-06-01"
	anthropicDefaultMaxTokens      = 16384
	anthropicLegacyClaude3Max      = 4096
	anthropicLegacyClaude35Max     = 8192
	anthropicMinThinkingBudget     = 1024
	anthropicThinkingOutputReserve = 4096
	anthropicMaxCacheBreakpoints   = 4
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

type anthropicCacheControl struct {
	Type string `json:"type"`
}

func ephemeralCacheControl() *anthropicCacheControl {
	return &anthropicCacheControl{Type: "ephemeral"}
}

type anthropicSystemBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

// anthropicSystem encodes as a plain JSON string when prompt caching is
// disabled (for legacy/compatible gateway compatibility) and as an array of
// text blocks with cache_control when prompt caching is enabled. It unmarshals
// both wire representations transparently.
type anthropicSystem struct {
	Text   string
	Blocks []anthropicSystemBlock
}

func (s anthropicSystem) IsEmpty() bool {
	return s.Text == "" && len(s.Blocks) == 0
}

func (s anthropicSystem) MarshalJSON() ([]byte, error) {
	if len(s.Blocks) > 0 {
		return json.Marshal(s.Blocks)
	}
	return json.Marshal(s.Text)
}

func (s *anthropicSystem) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = anthropicSystem{}
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		*s = anthropicSystem{Text: str}
		return nil
	}
	var blocks []anthropicSystemBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return err
	}
	var sb strings.Builder
	for i, b := range blocks {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(b.Text)
	}
	*s = anthropicSystem{
		Text:   sb.String(),
		Blocks: blocks,
	}
	return nil
}

type anthropicThinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type anthropicOutputConfig struct {
	Effort string                 `json:"effort,omitempty"`
	Format *anthropicOutputFormat `json:"format,omitempty"`
}

type anthropicOutputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

type anthropicRequest struct {
	Model         string                   `json:"model"`
	MaxTokens     int                      `json:"max_tokens"`
	Stream        bool                     `json:"stream"`
	System        *anthropicSystem         `json:"system,omitempty"`
	Messages      []anthropicMessage       `json:"messages"`
	Tools         []anthropicTool          `json:"tools,omitempty"`
	Thinking      *anthropicThinkingConfig `json:"thinking,omitempty"`
	OutputConfig  *anthropicOutputConfig   `json:"output_config,omitempty"`
	Temperature   *float64                 `json:"temperature,omitempty"`
	StopSequences []string                 `json:"stop_sequences,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicContentBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text,omitempty"`
	Thinking     string                 `json:"thinking,omitempty"`
	Signature    string                 `json:"signature,omitempty"`
	ID           string                 `json:"id,omitempty"`
	Name         string                 `json:"name,omitempty"`
	Input        json.RawMessage        `json:"input,omitempty"`
	ToolUseID    string                 `json:"tool_use_id,omitempty"`
	Content      string                 `json:"content,omitempty"`
	IsError      bool                   `json:"is_error,omitempty"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
	Raw          json.RawMessage        `json:"-"`
}

func (b anthropicContentBlock) isCacheable() bool {
	if len(b.Raw) > 0 {
		return false
	}
	switch b.Type {
	case "text":
		return b.Text != ""
	case "tool_use":
		return true
	case "tool_result":
		return b.Content != ""
	default:
		return false
	}
}

func (b anthropicContentBlock) MarshalJSON() ([]byte, error) {
	if len(b.Raw) > 0 {
		return b.Raw, nil
	}
	switch b.Type {
	case "text":
		return json.Marshal(struct {
			Type         string                 `json:"type"`
			Text         string                 `json:"text"`
			CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
		}{
			Type:         "text",
			Text:         b.Text,
			CacheControl: b.CacheControl,
		})
	case "thinking":
		// Anthropic requires "thinking" to always be serialized (even when empty)
		// and does not permit cache_control on thinking blocks.
		return json.Marshal(struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
		}{
			Type:      "thinking",
			Thinking:  b.Thinking,
			Signature: b.Signature,
		})
	case "tool_use":
		input := b.Input
		if len(bytes.TrimSpace(input)) == 0 {
			input = json.RawMessage(`{}`)
		}
		return json.Marshal(struct {
			Type         string                 `json:"type"`
			ID           string                 `json:"id"`
			Name         string                 `json:"name"`
			Input        json.RawMessage        `json:"input"`
			CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
		}{
			Type:         "tool_use",
			ID:           b.ID,
			Name:         b.Name,
			Input:        input,
			CacheControl: b.CacheControl,
		})
	case "tool_result":
		return json.Marshal(struct {
			Type         string                 `json:"type"`
			ToolUseID    string                 `json:"tool_use_id"`
			Content      string                 `json:"content,omitempty"`
			IsError      bool                   `json:"is_error,omitempty"`
			CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
		}{
			Type:         "tool_result",
			ToolUseID:    b.ToolUseID,
			Content:      b.Content,
			IsError:      b.IsError,
			CacheControl: b.CacheControl,
		})
	default:
		type wire anthropicContentBlock
		return json.Marshal(wire(b))
	}
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  json.RawMessage        `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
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
				if b.Type == BlockText && b.Text != "" {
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
					// on reasoning-capable/unknown models; never forward unsigned, cross-protocol,
					// or reasoning-unsupported thinking blocks.
					if !caps.Reasoning.IsUnsupported() && b.Thinking != nil && NormalizeProtocol(b.Thinking.Protocol) == ProtocolAnthropic && b.Thinking.Signature != "" {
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
					// matching Kind (e.g. redacted_thinking). Skip redacted_thinking when
					// targeting a model explicitly known not to support reasoning.
					if raw, ok := validAnthropicProviderBlock(b.Provider); ok {
						if b.Provider.Kind == "redacted_thinking" && caps.Reasoning.IsUnsupported() {
							continue
						}
						blocks = append(blocks, anthropicContentBlock{
							Type: b.Provider.Kind,
							Raw:  raw,
						})
					}
				}
			}
			// Omit empty assistant messages (e.g. a thinking-only turn stripped when
			// switching to a non-reasoning model) rather than emitting an invalid
			// empty text block (`{"type":"text","text":""}`). Adjacent user turns
			// will coalesce cleanly to preserve Anthropic's role alternation.
			if len(blocks) == 0 {
				continue
			}
			if len(msgs) > 0 && msgs[len(msgs)-1].Role == "assistant" {
				msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, blocks...)
			} else {
				msgs = append(msgs, anthropicMessage{
					Role:    "assistant",
					Content: blocks,
				})
			}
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

	effectiveEffort := eff
	if effectiveEffort.IsActive() && !anthropicHistorySupportsThinking(msgs) {
		// Anthropic rejects enabling thinking while continuing an active tool-use
		// chain whose assistant turn(s) lack signed thinking/redacted_thinking
		// blocks (e.g. resumed from EffortDefault/EffortOff or cross-protocol history).
		// Downgrade this step to EffortDefault so the model can safely finish the turn.
		effectiveEffort = EffortDefault
	}

	maxTokens, thinkingCfg, outputCfg, err := resolveAnthropicThinkingAndMaxTokens(model, effectiveEffort, caps, req.MaxTokens, c.cfg.MaxTokens)
	if err != nil {
		return anthropicRequest{}, &APIError{
			Kind:     ErrKindBadRequest,
			Protocol: ProtocolAnthropic,
			Err:      err,
		}
	}

	if req.OutputSchema != nil {
		if err := req.OutputSchema.ValidateCompiled(); err != nil {
			return anthropicRequest{}, &APIError{
				Kind:     ErrKindBadRequest,
				Protocol: ProtocolAnthropic,
				Err:      err,
			}
		}
		if caps.StructuredOutput.IsSupported() && req.OutputSchema.IsStrictNativeCompatible() {
			if outputCfg == nil {
				outputCfg = &anthropicOutputConfig{}
			}
			outputCfg.Format = &anthropicOutputFormat{
				Type:   "json_schema",
				Schema: req.OutputSchema.SchemaBytes(),
			}
		} else if instr := OutputSchemaPromptInstruction(req.OutputSchema); instr != "" {
			systemParts = append(systemParts, instr)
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

	var sys *anthropicSystem
	if joined := strings.Join(systemParts, "\n\n"); joined != "" {
		sys = &anthropicSystem{Text: joined}
	}

	// Anthropic rejects temperature != 1 when thinking is active; omit temperature
	// whenever thinking is enabled so requests stay valid even if a caller sets one.
	temp := req.Temperature
	if thinkingCfg != nil && thinkingCfg.Type != "disabled" {
		temp = nil
	}

	payload := anthropicRequest{
		Model:         model,
		MaxTokens:     maxTokens,
		Stream:        true,
		System:        sys,
		Messages:      msgs,
		Tools:         tools,
		Thinking:      thinkingCfg,
		OutputConfig:  outputCfg,
		Temperature:   temp,
		StopSequences: req.StopSequences,
	}

	if caps.PromptCaching.IsSupported() {
		applyAnthropicCacheControl(&payload)
	}

	return payload, nil
}

// anthropicHistorySupportsThinking checks whether the encoded message sequence
// satisfies Anthropic's requirement that active tool-use continuations (the
// assistant turn(s) preceding trailing tool_result blocks) begin with a signed
// thinking or redacted_thinking block when thinking is enabled.
func anthropicHistorySupportsThinking(msgs []anthropicMessage) bool {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "user" {
			break
		}
		hasToolResult := false
		for _, b := range m.Content {
			if b.Type == "tool_result" {
				hasToolResult = true
				break
			}
		}
		if !hasToolResult {
			break
		}
		if i == 0 || msgs[i-1].Role != "assistant" {
			return false
		}
		prev := msgs[i-1]
		if len(prev.Content) == 0 || (prev.Content[0].Type != "thinking" && prev.Content[0].Type != "redacted_thinking") {
			return false
		}
		i--
	}
	return true
}

func applyAnthropicCacheControl(req *anthropicRequest) {
	if req == nil {
		return
	}
	remaining := anthropicMaxCacheBreakpoints

	// 1. Tools prefix breakpoint (Anthropic evaluates cache prefix in order: tools -> system -> messages).
	if remaining > 0 && len(req.Tools) > 0 {
		req.Tools[len(req.Tools)-1].CacheControl = ephemeralCacheControl()
		remaining--
	}

	// 2. System prompt breakpoint.
	if remaining > 0 && req.System != nil && !req.System.IsEmpty() {
		if len(req.System.Blocks) == 0 {
			req.System.Blocks = []anthropicSystemBlock{{
				Type: "text",
				Text: req.System.Text,
			}}
		}
		req.System.Blocks[len(req.System.Blocks)-1].CacheControl = ephemeralCacheControl()
		remaining--
	}

	// 3. Rolling history breakpoints in messages (up to 2, bounded by remaining budget).
	msgBudget := remaining
	if msgBudget > 2 {
		msgBudget = 2
	}
	if msgBudget <= 0 || len(req.Messages) == 0 {
		return
	}

	type cacheTarget struct {
		msgIdx   int
		blockIdx int
		role     string
	}
	var targets []cacheTarget
	for i := range req.Messages {
		for j := len(req.Messages[i].Content) - 1; j >= 0; j-- {
			if req.Messages[i].Content[j].isCacheable() {
				targets = append(targets, cacheTarget{
					msgIdx:   i,
					blockIdx: j,
					role:     req.Messages[i].Role,
				})
				break
			}
		}
	}
	if len(targets) == 0 {
		return
	}

	// Always mark the latest cacheable message tail to warm the cache for the next turn.
	tail := targets[len(targets)-1]
	req.Messages[tail.msgIdx].Content[tail.blockIdx].CacheControl = ephemeralCacheControl()
	msgBudget--
	if msgBudget == 0 || len(targets) < 2 {
		return
	}

	// Also mark the previous cacheable message of the same role (typically the prior
	// user/tool_result turn) so multi-turn agent loops hit the exact tail cache written
	// on the previous step; fall back to the immediately preceding cacheable message.
	prev := targets[len(targets)-2]
	for i := len(targets) - 2; i >= 0; i-- {
		if targets[i].role == tail.role {
			prev = targets[i]
			break
		}
	}
	req.Messages[prev.msgIdx].Content[prev.blockIdx].CacheControl = ephemeralCacheControl()
}

func resolveAnthropicThinkingAndMaxTokens(
	model string,
	eff ReasoningEffort,
	caps Capabilities,
	reqMaxTokens, cfgMaxTokens int,
) (maxTokens int, thinking *anthropicThinkingConfig, outputCfg *anthropicOutputConfig, err error) {
	if reqMaxTokens < 0 {
		return 0, nil, nil, &ConfigError{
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

	if hasExplicit {
		maxTokens = explicitMax
	} else {
		maxTokens = defaultCap
	}
	if caps.MaxOutputTokens > 0 && maxTokens > caps.MaxOutputTokens {
		maxTokens = caps.MaxOutputTokens
	}

	effectiveEffort := eff.Effective()
	switch {
	case effectiveEffort == EffortDefault:
		return maxTokens, nil, nil, nil

	case effectiveEffort == EffortOff:
		if caps.Reasoning.IsSupported() || (!caps.Reasoning.IsUnsupported() && isAnthropicAdaptiveThinkingModel(model)) {
			return maxTokens, &anthropicThinkingConfig{Type: "disabled"}, nil, nil
		}
		return maxTokens, nil, nil, nil

	case effectiveEffort.IsActive():
		if isAnthropicAdaptiveThinkingModel(model) {
			return maxTokens,
				&anthropicThinkingConfig{Type: "adaptive"},
				&anthropicOutputConfig{Effort: mapAnthropicAdaptiveEffort(effectiveEffort)},
				nil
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
			return 0, nil, nil, err
		}
		return maxTokens, &anthropicThinkingConfig{
			Type:         "enabled",
			BudgetTokens: budget,
		}, nil, nil
	}

	return maxTokens, nil, nil, nil
}

func parseClaudeModelVersion(model string) (major, minor int, ok bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	// Strip known provider path prefix (e.g. "anthropic/claude-opus-4-6") or
	// Bedrock prefix (e.g. "anthropic.claude-3-5-sonnet-..." / "us.anthropic.claude-...").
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
	rest := strings.TrimPrefix(m, "claude-")
	tokens := strings.FieldsFunc(rest, func(r rune) bool {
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

	// Pattern 1: claude-<major>[-<minor>]-... (e.g. claude-3-5-sonnet, claude-3-haiku, claude-2.1)
	if maj, ok := parseSmallInt(tokens[0]); ok {
		min := 0
		if len(tokens) > 1 {
			if mVal, ok := parseSmallInt(tokens[1]); ok {
				min = mVal
			}
		}
		return maj, min, true
	}

	// Pattern 2: claude-<family>-<major>[-<minor>]-... (e.g. claude-sonnet-4-5, claude-opus-4-6, claude-instant-1.2)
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

func isAnthropicAdaptiveThinkingModel(model string) bool {
	major, minor, ok := parseClaudeModelVersion(model)
	if !ok {
		return false
	}
	return major >= 5 || (major == 4 && minor >= 6)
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
	reserve := maxTokens / 4
	if reserve > anthropicThinkingOutputReserve {
		reserve = anthropicThinkingOutputReserve
	}
	if reserve < 1 {
		reserve = 1
	}
	maxBudget := maxTokens - reserve
	if maxBudget < anthropicMinThinkingBudget {
		maxBudget = anthropicMinThinkingBudget
	}
	if desired > maxBudget {
		return maxBudget, nil
	}
	return desired, nil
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
		resp    Response
		blocks  = make(map[int]*anthropicBlockState)
		sawStop bool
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
					Protocol:  ProtocolAnthropic,
					Message:   redacted,
					Transient: isTransientTransportMessage(redacted),
				}
			}
			return Response{}, &APIError{
				Kind:     ErrKindStream,
				Protocol: ProtocolAnthropic,
				Message:  fmt.Sprintf("invalid Anthropic SSE JSON: %s", RedactSecrets(err.Error(), secret)),
			}
		}

		evType := firstNonEmpty(envelope.Type, frame.Event)
		if strings.EqualFold(strings.TrimSpace(frame.Event), "error") {
			evType = "error"
		} else if !isAnthropicLifecycleEvent(evType) {
			if hasJSONValue(envelope.Error) ||
				classifyAnthropicEventError(stringifyAny(envelope.Code), envelope.Type) != ErrKindStream ||
				isTransientTransportMessage(decodeJSONString(envelope.Message)) {
				evType = "error"
			}
		}
		switch evType {
		case "ping":
			continue

		case "error":
			var errEv struct {
				Type    string `json:"type"`
				Code    any    `json:"code"`
				Message string `json:"message"`
				Error   struct {
					Type    string `json:"type"`
					Code    any    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(data), &errEv)
			topType := strings.TrimSpace(errEv.Type)
			if strings.EqualFold(topType, "error") {
				topType = ""
			}
			errType := firstNonEmpty(errEv.Error.Type, topType)
			errCode := firstNonEmpty(stringifyAny(errEv.Error.Code), stringifyAny(errEv.Code))
			code := firstNonEmpty(errType, errCode)
			msg := firstNonEmpty(errEv.Error.Message, errEv.Message, "stream error event")
			kind := classifyAnthropicEventError(errCode, errType)
			return Response{}, &APIError{
				Kind:      kind,
				Protocol:  ProtocolAnthropic,
				Code:      RedactSecrets(code, secret),
				Message:   RedactSecrets(msg, secret),
				Transient: kind == ErrKindStream && isTransientTransportMessage(msg),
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
				if strings.TrimSpace(cb.Type) != "" && isValidJSONObject(cbs.ContentBlock) {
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
					blk, ok := blocks[cbd.Index]
					if !ok || blk.closed || blk.blockType != "text" {
						continue
					}
					blk.textBuf.WriteString(cbd.Delta.Text)
					if err := emitEvent(emit, Event{
						Type: EventTextDelta,
						Text: cbd.Delta.Text,
					}); err != nil {
						return Response{}, err
					}
				}
			case "thinking_delta":
				if cbd.Delta.Thinking != "" {
					blk, ok := blocks[cbd.Index]
					if !ok || blk.closed || blk.blockType != "thinking" {
						continue
					}
					blk.thinkingBuf.WriteString(cbd.Delta.Thinking)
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
					if blk, ok := blocks[cbd.Index]; ok && !blk.closed && blk.blockType == "thinking" {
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
			resp.Blocks, resp.Content, resp.Thinking = assembleAnthropicBlocks(blocks)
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
	}

	resp.Blocks, resp.Content, resp.Thinking = assembleAnthropicBlocks(blocks)
	return resp, nil
}

func assembleAnthropicBlocks(blocks map[int]*anthropicBlockState) (assembled []ContentBlock, textSummary, thinkingSummary string) {
	if len(blocks) == 0 {
		return nil, "", ""
	}
	indices := make([]int, 0, len(blocks))
	for idx := range blocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	var (
		textSB     strings.Builder
		thinkingSB strings.Builder
	)
	assembled = make([]ContentBlock, 0, len(indices))
	for _, idx := range indices {
		blk := blocks[idx]
		switch blk.blockType {
		case "text":
			if blk.textBuf.Len() > 0 {
				t := blk.textBuf.String()
				textSB.WriteString(t)
				assembled = append(assembled, TextBlock(t))
			}
		case "thinking":
			if blk.thinkingBuf.Len() > 0 || blk.signatureBuf.Len() > 0 {
				th := blk.thinkingBuf.String()
				thinkingSB.WriteString(th)
				assembled = append(assembled, ThinkingContentBlock(th, blk.signatureBuf.String(), ProtocolAnthropic))
			}
		case "tool_use":
			if blk.toolCall != nil {
				assembled = append(assembled, ToolCallBlock(*blk.toolCall))
			}
		default:
			if len(bytes.TrimSpace(blk.rawBlock)) > 0 {
				assembled = append(assembled, ProviderBlock(ProtocolAnthropic, blk.blockType, blk.rawBlock))
			}
		}
	}
	return assembled, textSB.String(), thinkingSB.String()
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

func isAnthropicLifecycleEvent(evType string) bool {
	switch evType {
	case "ping", "message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop":
		return true
	default:
		return false
	}
}

func classifyAnthropicEventError(codes ...string) ErrorKind {
	return classifyProviderEventError(codes...)
}

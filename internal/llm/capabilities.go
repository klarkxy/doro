package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// ReasoningEffort selects the unified reasoning intensity level for a request.
// Empty string (unset) inherits from lower config layers and defaults to
// EffortDefault, which defers to the provider/model default behavior.
// EffortOff explicitly requests disabling reasoning where supported.
type ReasoningEffort string

const (
	EffortDefault ReasoningEffort = "default"
	EffortOff     ReasoningEffort = "off"
	EffortMinimal ReasoningEffort = "minimal"
	EffortLow     ReasoningEffort = "low"
	EffortMedium  ReasoningEffort = "medium"
	EffortHigh    ReasoningEffort = "high"
	EffortXHigh   ReasoningEffort = "xhigh"
)

// NormalizeEffort lowercases and trims raw into a ReasoningEffort.
func NormalizeEffort(raw string) ReasoningEffort {
	return ReasoningEffort(strings.ToLower(strings.TrimSpace(raw)))
}

// ParseReasoningEffort validates and normalizes a raw reasoning effort string.
// Empty string is accepted as unset (inherits or defaults to EffortDefault).
func ParseReasoningEffort(raw string) (ReasoningEffort, error) {
	e := NormalizeEffort(raw)
	if err := e.Validate(); err != nil {
		return "", err
	}
	return e, nil
}

// Validate checks that e is either empty (unset) or one of the unified effort levels.
func (e ReasoningEffort) Validate() error {
	switch NormalizeEffort(string(e)) {
	case "", EffortDefault, EffortOff, EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh:
		return nil
	default:
		return &ConfigError{
			Field: "effort",
			Message: fmt.Sprintf("unsupported reasoning effort %q (expected one of: %s, %s, %s, %s, %s, %s, %s)",
				e, EffortDefault, EffortOff, EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh),
		}
	}
}

// Effective returns the normalized effort level, mapping empty string to EffortDefault.
func (e ReasoningEffort) Effective() ReasoningEffort {
	n := NormalizeEffort(string(e))
	if n == "" {
		return EffortDefault
	}
	return n
}

// IsDefault reports whether e defers to provider/model default reasoning behavior.
func (e ReasoningEffort) IsDefault() bool {
	return e.Effective() == EffortDefault
}

// IsOff reports whether e explicitly requests disabling reasoning.
func (e ReasoningEffort) IsOff() bool {
	return e.Effective() == EffortOff
}

// IsActive reports whether e explicitly requests an active reasoning level
// (minimal, low, medium, high, or xhigh).
func (e ReasoningEffort) IsActive() bool {
	switch e.Effective() {
	case EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh:
		return true
	default:
		return false
	}
}

// CapabilityState expresses explicit tri-state capability knowledge:
// unknown/undeclared, known supported, or known unsupported.
type CapabilityState string

const (
	// CapabilityUnknown means the capability is undeclared or cannot be determined.
	CapabilityUnknown CapabilityState = ""
	// CapabilitySupported means the model/endpoint is known to support the capability.
	CapabilitySupported CapabilityState = "supported"
	// CapabilityUnsupported means the model/endpoint is known not to support the capability.
	CapabilityUnsupported CapabilityState = "unsupported"
)

// CapabilityBool converts a boolean into CapabilitySupported or CapabilityUnsupported.
func CapabilityBool(v bool) CapabilityState {
	if v {
		return CapabilitySupported
	}
	return CapabilityUnsupported
}

// NormalizeCapabilityState converts raw string variants into canonical
// CapabilityState values (unknown/empty, supported, or unsupported).
func NormalizeCapabilityState(raw string) CapabilityState {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "unknown":
		return CapabilityUnknown
	case "supported", "true":
		return CapabilitySupported
	case "unsupported", "false":
		return CapabilityUnsupported
	default:
		return CapabilityState(strings.ToLower(strings.TrimSpace(raw)))
	}
}

// IsKnown reports whether s is explicitly supported or unsupported.
func (s CapabilityState) IsKnown() bool {
	n := NormalizeCapabilityState(string(s))
	return n == CapabilitySupported || n == CapabilityUnsupported
}

// IsSupported reports whether s is explicitly CapabilitySupported.
func (s CapabilityState) IsSupported() bool {
	return NormalizeCapabilityState(string(s)) == CapabilitySupported
}

// IsUnsupported reports whether s is explicitly CapabilityUnsupported.
func (s CapabilityState) IsUnsupported() bool {
	return NormalizeCapabilityState(string(s)) == CapabilityUnsupported
}

// Validate checks that s is unknown ("" or "unknown"), supported, or unsupported.
func (s CapabilityState) Validate(field string) error {
	switch strings.ToLower(strings.TrimSpace(string(s))) {
	case "", "unknown", string(CapabilitySupported), string(CapabilityUnsupported):
		return nil
	default:
		return &ConfigError{
			Field:   field,
			Message: fmt.Sprintf("invalid capability state %q (expected \"supported\", \"unsupported\", \"unknown\", or boolean)", s),
		}
	}
}

// UnmarshalJSON accepts either a JSON boolean (true -> supported, false -> unsupported),
// null (-> unknown), or a string ("supported" / "unsupported" / "unknown" / "").
func (s *CapabilityState) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = CapabilityUnknown
		return nil
	}
	var b bool
	if err := json.Unmarshal(trimmed, &b); err == nil {
		*s = CapabilityBool(b)
		return nil
	}
	var str string
	if err := json.Unmarshal(trimmed, &str); err != nil {
		return fmt.Errorf("capability state must be a boolean or string")
	}
	switch strings.ToLower(strings.TrimSpace(str)) {
	case "", "unknown":
		*s = CapabilityUnknown
		return nil
	case "supported", "true":
		*s = CapabilitySupported
		return nil
	case "unsupported", "false":
		*s = CapabilityUnsupported
		return nil
	default:
		return fmt.Errorf("invalid capability state %q (expected \"supported\", \"unsupported\", \"unknown\", or boolean)", str)
	}
}

// Capabilities declares lightweight model/endpoint capabilities separately from
// wire protocol selection. All fields support explicit tri-state semantics
// (or 0 = unknown for token limits).
type Capabilities struct {
	Reasoning        CapabilityState `json:"reasoning,omitempty"`
	PromptCaching    CapabilityState `json:"prompt_caching,omitempty"`
	StructuredOutput CapabilityState `json:"structured_output,omitempty"`
	// ContextWindow is the model's declared context window in tokens (0 = unknown).
	ContextWindow int `json:"context_window,omitempty"`
	// MaxOutputTokens is the model's declared maximum output token cap (0 = unknown).
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
}

// CapabilitiesProvider may be implemented by a Client to expose effective
// capabilities for a given model name.
type CapabilitiesProvider interface {
	Capabilities(model string) Capabilities
}

// IsEmpty reports whether all capability fields are unknown/unset.
func (c Capabilities) IsEmpty() bool {
	return c.Reasoning == CapabilityUnknown &&
		c.PromptCaching == CapabilityUnknown &&
		c.StructuredOutput == CapabilityUnknown &&
		c.ContextWindow == 0 &&
		c.MaxOutputTokens == 0
}

// Validate checks that all tri-state capability values and token limits are valid.
func (c Capabilities) Validate() error {
	if err := c.Reasoning.Validate("capabilities.reasoning"); err != nil {
		return err
	}
	if err := c.PromptCaching.Validate("capabilities.prompt_caching"); err != nil {
		return err
	}
	if err := c.StructuredOutput.Validate("capabilities.structured_output"); err != nil {
		return err
	}
	if c.ContextWindow < 0 {
		return &ConfigError{
			Field:   "context_window",
			Message: fmt.Sprintf("context_window must be >= 0, got %d", c.ContextWindow),
		}
	}
	if c.MaxOutputTokens < 0 {
		return &ConfigError{
			Field:   "max_output_tokens",
			Message: fmt.Sprintf("max_output_tokens must be >= 0, got %d", c.MaxOutputTokens),
		}
	}
	return nil
}

// Normalize returns a copy of c with tri-state fields converted to canonical forms.
func (c Capabilities) Normalize() Capabilities {
	out := c
	if out.Reasoning.IsKnown() {
		out.Reasoning = NormalizeCapabilityState(string(out.Reasoning))
	} else if strings.EqualFold(strings.TrimSpace(string(out.Reasoning)), "unknown") {
		out.Reasoning = CapabilityUnknown
	}
	if out.PromptCaching.IsKnown() {
		out.PromptCaching = NormalizeCapabilityState(string(out.PromptCaching))
	} else if strings.EqualFold(strings.TrimSpace(string(out.PromptCaching)), "unknown") {
		out.PromptCaching = CapabilityUnknown
	}
	if out.StructuredOutput.IsKnown() {
		out.StructuredOutput = NormalizeCapabilityState(string(out.StructuredOutput))
	} else if strings.EqualFold(strings.TrimSpace(string(out.StructuredOutput)), "unknown") {
		out.StructuredOutput = CapabilityUnknown
	}
	return out
}

// Merge overlays non-unknown fields from override on top of c and returns the result.
func (c Capabilities) Merge(override Capabilities) Capabilities {
	out := c.Normalize()
	ov := override.Normalize()
	if ov.Reasoning.IsKnown() {
		out.Reasoning = ov.Reasoning
	}
	if ov.PromptCaching.IsKnown() {
		out.PromptCaching = ov.PromptCaching
	}
	if ov.StructuredOutput.IsKnown() {
		out.StructuredOutput = ov.StructuredOutput
	}
	if ov.ContextWindow > 0 {
		out.ContextWindow = ov.ContextWindow
	}
	if ov.MaxOutputTokens > 0 {
		out.MaxOutputTokens = ov.MaxOutputTokens
	}
	return out
}

// MergeCapabilities merges capability layers in ascending precedence order
// (e.g., adapter default -> user global config -> per-model config -> CLI override).
func MergeCapabilities(layers ...Capabilities) Capabilities {
	var out Capabilities
	for _, layer := range layers {
		out = out.Merge(layer)
	}
	return out
}

// DefaultCapabilities returns conservative adapter/model baseline capabilities
// without relying on a giant static model registry. Uncertain properties stay
// CapabilityUnknown / 0 so user config or CLI flags can declare them explicitly.
func DefaultCapabilities(proto Protocol, model string) Capabilities {
	p := NormalizeProtocol(proto)
	raw := strings.ToLower(strings.TrimSpace(model))
	m := raw
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}

	var caps Capabilities
	switch p {
	case ProtocolAnthropic:
		caps.PromptCaching = CapabilitySupported
		// Handle Bedrock/namespaced prefixes such as "us.anthropic.claude-sonnet-4-...".
		if idx := strings.Index(m, "claude-"); idx > 0 {
			m = m[idx:]
		}
		switch {
		case strings.HasPrefix(m, "claude-sonnet-4"),
			strings.HasPrefix(m, "claude-opus-4"),
			strings.HasPrefix(m, "claude-haiku-4"):
			caps.Reasoning = CapabilitySupported
			caps.StructuredOutput = CapabilitySupported
			caps.ContextWindow = 200000
		case strings.HasPrefix(m, "claude-3-7-"):
			caps.Reasoning = CapabilitySupported
			caps.ContextWindow = 200000
		case strings.HasPrefix(m, "claude-3-5-"),
			strings.HasPrefix(m, "claude-3-opus"),
			strings.HasPrefix(m, "claude-3-sonnet"),
			strings.HasPrefix(m, "claude-3-haiku"):
			caps.Reasoning = CapabilityUnsupported
			caps.StructuredOutput = CapabilityUnsupported
			caps.ContextWindow = 200000
		default:
			if major, minor, ok := parseClaudeModelVersion(raw); ok {
				if major < 3 || (major == 3 && minor <= 5) {
					caps.Reasoning = CapabilityUnsupported
					caps.StructuredOutput = CapabilityUnsupported
				} else if major >= 4 {
					caps.Reasoning = CapabilitySupported
					caps.StructuredOutput = CapabilitySupported
				} else if major == 3 && minor >= 7 {
					caps.Reasoning = CapabilitySupported
				}
			}
		}
	case ProtocolOpenAI:
		switch {
		case strings.HasPrefix(m, "o1"),
			strings.HasPrefix(m, "o3"),
			strings.HasPrefix(m, "o4"),
			strings.HasPrefix(m, "gpt-5"):
			caps.Reasoning = CapabilitySupported
			caps.StructuredOutput = CapabilitySupported
		case strings.HasPrefix(m, "gpt-4.1"):
			caps.Reasoning = CapabilityUnsupported
			caps.StructuredOutput = CapabilitySupported
			caps.ContextWindow = 1047576
		case strings.HasPrefix(m, "gpt-4o"):
			caps.Reasoning = CapabilityUnsupported
			caps.StructuredOutput = CapabilitySupported
			caps.ContextWindow = 128000
		case strings.HasPrefix(m, "deepseek-reasoner"),
			strings.HasPrefix(m, "deepseek-r1"):
			caps.Reasoning = CapabilitySupported
		case strings.HasPrefix(m, "deepseek-chat"):
			caps.Reasoning = CapabilityUnsupported
		}
	case ProtocolOpenAIResponses:
		switch {
		case strings.HasPrefix(m, "o1"),
			strings.HasPrefix(m, "o3"),
			strings.HasPrefix(m, "o4"),
			strings.HasPrefix(m, "gpt-5"),
			strings.HasPrefix(m, "codex-"):
			caps.Reasoning = CapabilitySupported
			caps.StructuredOutput = CapabilitySupported
		case strings.HasPrefix(m, "gpt-4.1"):
			caps.Reasoning = CapabilityUnsupported
			caps.StructuredOutput = CapabilitySupported
			caps.ContextWindow = 1047576
		case strings.HasPrefix(m, "gpt-4o"):
			caps.Reasoning = CapabilityUnsupported
			caps.StructuredOutput = CapabilitySupported
			caps.ContextWindow = 128000
		}
	}
	return caps
}

// ValidateEffort checks whether effort is valid and compatible with caps.
// Explicitly requesting an active reasoning effort (minimal..xhigh) on a model
// whose Reasoning capability is known CapabilityUnsupported returns a ConfigError.
// EffortDefault and EffortOff are always accepted, and CapabilityUnknown allows
// user-requested effort to pass through for custom/gateway models.
func ValidateEffort(effort ReasoningEffort, caps Capabilities) error {
	if err := effort.Validate(); err != nil {
		return err
	}
	if effort.IsActive() && caps.Reasoning.IsUnsupported() {
		return &ConfigError{
			Field:   "effort",
			Message: fmt.Sprintf("effort %q requires reasoning capability, which is unsupported for this model", effort.Effective()),
		}
	}
	return nil
}

// CompatConfig holds explicit, enum-validated compatibility switches for
// OpenAI-compatible and gateway endpoints (wired in full in HRN-04 / #118).
type CompatConfig struct {
	MaxTokensField        string `json:"max_tokens_field,omitempty"`
	ReasoningEffortField  string `json:"reasoning_effort_field,omitempty"`
	ReasoningContentField string `json:"reasoning_content_field,omitempty"`
	SupportsDeveloperRole *bool  `json:"supports_developer_role,omitempty"`
	SupportsStreamUsage   *bool  `json:"supports_stream_usage,omitempty"`
	PreserveTurnReasoning *bool  `json:"preserve_turn_reasoning,omitempty"`
}

// IsEmpty reports whether all compatibility switches are unset.
func (c CompatConfig) IsEmpty() bool {
	return strings.TrimSpace(c.MaxTokensField) == "" &&
		strings.TrimSpace(c.ReasoningEffortField) == "" &&
		strings.TrimSpace(c.ReasoningContentField) == "" &&
		c.SupportsDeveloperRole == nil &&
		c.SupportsStreamUsage == nil &&
		c.PreserveTurnReasoning == nil
}

// Clone returns a deep copy of CompatConfig with enum strings normalized so
// pointer fields are never shared and formatting is consistent across loaders.
func (c CompatConfig) Clone() CompatConfig {
	return CompatConfig{
		MaxTokensField:        strings.ToLower(strings.TrimSpace(c.MaxTokensField)),
		ReasoningEffortField:  strings.ToLower(strings.TrimSpace(c.ReasoningEffortField)),
		ReasoningContentField: strings.ToLower(strings.TrimSpace(c.ReasoningContentField)),
		SupportsDeveloperRole: cloneBoolPtr(c.SupportsDeveloperRole),
		SupportsStreamUsage:   cloneBoolPtr(c.SupportsStreamUsage),
		PreserveTurnReasoning: cloneBoolPtr(c.PreserveTurnReasoning),
	}
}

// Merge overlays non-empty/non-nil fields from override onto c.
func (c CompatConfig) Merge(override CompatConfig) CompatConfig {
	out := c.Clone()
	if v := strings.ToLower(strings.TrimSpace(override.MaxTokensField)); v != "" {
		out.MaxTokensField = v
	}
	if v := strings.ToLower(strings.TrimSpace(override.ReasoningEffortField)); v != "" {
		out.ReasoningEffortField = v
	}
	if v := strings.ToLower(strings.TrimSpace(override.ReasoningContentField)); v != "" {
		out.ReasoningContentField = v
	}
	if override.SupportsDeveloperRole != nil {
		out.SupportsDeveloperRole = cloneBoolPtr(override.SupportsDeveloperRole)
	}
	if override.SupportsStreamUsage != nil {
		out.SupportsStreamUsage = cloneBoolPtr(override.SupportsStreamUsage)
	}
	if override.PreserveTurnReasoning != nil {
		out.PreserveTurnReasoning = cloneBoolPtr(override.PreserveTurnReasoning)
	}
	return out
}

// Validate checks that all configured CompatConfig enum fields use supported values.
func (c CompatConfig) Validate() error {
	switch strings.ToLower(strings.TrimSpace(c.MaxTokensField)) {
	case "", "max_tokens", "max_completion_tokens":
	default:
		return &ConfigError{
			Field:   "compat.max_tokens_field",
			Message: fmt.Sprintf("unsupported max_tokens_field %q (expected \"max_tokens\" or \"max_completion_tokens\")", c.MaxTokensField),
		}
	}
	switch strings.ToLower(strings.TrimSpace(c.ReasoningEffortField)) {
	case "", "reasoning_effort", "none":
	default:
		return &ConfigError{
			Field:   "compat.reasoning_effort_field",
			Message: fmt.Sprintf("unsupported reasoning_effort_field %q (expected \"reasoning_effort\" or \"none\")", c.ReasoningEffortField),
		}
	}
	switch strings.ToLower(strings.TrimSpace(c.ReasoningContentField)) {
	case "", "reasoning_content", "reasoning", "none":
	default:
		return &ConfigError{
			Field:   "compat.reasoning_content_field",
			Message: fmt.Sprintf("unsupported reasoning_content_field %q (expected \"reasoning_content\", \"reasoning\", or \"none\")", c.ReasoningContentField),
		}
	}
	return nil
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ContextOccupancy represents the latest single-request context window footprint,
// kept strictly separate from cumulative turn/session Usage totals.
type ContextOccupancy struct {
	// InputTokens is the single-request total prompt/context token count
	// (accounting for Anthropic's separate cache partitions without double-counting
	// OpenAI's cached_tokens subset). Nil if unavailable.
	InputTokens *int64 `json:"input_tokens,omitempty"`
	// OutputTokens is the single-request output token count (already including
	// reasoning tokens where applicable). Nil if unavailable.
	OutputTokens *int64 `json:"output_tokens,omitempty"`
	// ContextWindow is the active model's declared context limit (0 = unknown).
	ContextWindow int `json:"context_window,omitempty"`
}

// ContextOccupancyFromRequestUsage derives single-request context occupancy from
// one model request's Usage and the active protocol/context window.
func ContextOccupancyFromRequestUsage(u Usage, proto Protocol, contextWindow int) ContextOccupancy {
	return ContextOccupancy{
		InputTokens:   u.ContextInputTokens(proto),
		OutputTokens:  cloneInt64Ptr(u.OutputTokens),
		ContextWindow: contextWindow,
	}
}

// Ratio returns InputTokens / ContextWindow when both are known and positive.
func (c ContextOccupancy) Ratio() (float64, bool) {
	if c.ContextWindow <= 0 || c.InputTokens == nil || *c.InputTokens < 0 {
		return 0, false
	}
	return float64(*c.InputTokens) / float64(c.ContextWindow), true
}

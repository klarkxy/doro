//go:generate go run ./cmd/genmodels -out models_snapshot.json

package llm

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed models_snapshot.json
var embeddedModelsSnapshotJSON []byte

const modelCatalogSchemaVersion = 1

// ModelCatalogSnapshot is the offline embedded subset of models.dev metadata.
// It stores ONLY non-billing, non-routing model limit and capability fields.
type ModelCatalogSnapshot struct {
	SchemaVersion int                    `json:"schema_version"`
	Source        string                 `json:"source"`
	InputSHA256   string                 `json:"input_sha256,omitempty"`
	Providers     []ModelCatalogProvider `json:"providers"`
}

// ModelCatalogProvider groups deterministically sorted models under one
// official models.dev provider ID.
type ModelCatalogProvider struct {
	ID     string              `json:"id"`
	Models []ModelCatalogEntry `json:"models"`
}

// ModelCatalogEntry holds only the consumed models.dev fields for one model:
// limit.context, limit.output, reasoning, tool_call, and structured_output.
// Missing boolean fields stay nil (-> CapabilityUnknown); missing or zero token
// limits stay 0 (unknown).
type ModelCatalogEntry struct {
	ID               string `json:"id"`
	Context          int    `json:"context,omitempty"`
	Output           int    `json:"output,omitempty"`
	Reasoning        *bool  `json:"reasoning,omitempty"`
	ToolCall         *bool  `json:"tool_call,omitempty"`
	StructuredOutput *bool  `json:"structured_output,omitempty"`
}

// Capabilities converts a catalog entry into tri-state Capabilities.
// Missing fields stay CapabilityUnknown / 0; Reasoning never derives an effort
// level; Output populates MaxOutputTokens and is never used as default request
// max_tokens.
func (e ModelCatalogEntry) Capabilities() Capabilities {
	var c Capabilities
	if e.Context > 0 {
		c.ContextWindow = e.Context
	}
	if e.Output > 0 {
		c.MaxOutputTokens = e.Output
	}
	if e.Reasoning != nil {
		c.Reasoning = CapabilityBool(*e.Reasoning)
	}
	if e.ToolCall != nil {
		c.ToolCall = CapabilityBool(*e.ToolCall)
	}
	if e.StructuredOutput != nil {
		c.StructuredOutput = CapabilityBool(*e.StructuredOutput)
	}
	return c
}

// ModelLookup provides non-routing context hints used to locate an official
// (provider, model) entry in the offline snapshot without cross-provider
// collisions. Catalog lookup NEVER alters protocol, base URL, API key, model
// availability, or billing.
type ModelLookup struct {
	Protocol Protocol
	// Provider optionally names an explicit official provider ID (e.g. "openai",
	// "anthropic", "deepseek", "google", "xai", "mistral", "moonshotai",
	// "zhipuai", "alibaba", "minimax", "cohere").
	Provider string
	// BaseURL optionally provides the endpoint URL used only to recognize
	// official provider hosts when Provider is unset.
	BaseURL string
	// Model is the requested model identifier (bare or "<official-provider>/<model>").
	Model string
}

type providerModelIndex struct {
	exact map[string]ModelCatalogEntry
	lower map[string]ModelCatalogEntry
}

// ModelCatalog is an immutable, concurrency-safe offline index built from a
// ModelCatalogSnapshot.
type ModelCatalog struct {
	snapshot      ModelCatalogSnapshot
	byProvider    map[string]providerModelIndex
	providerOrder []string
}

var (
	defaultCatalogOnce sync.Once
	defaultCatalogInst *ModelCatalog
	defaultCatalogErr  error
)

// DefaultModelCatalog returns the embedded offline models.dev snapshot index.
func DefaultModelCatalog() *ModelCatalog {
	defaultCatalogOnce.Do(func() {
		defaultCatalogInst, defaultCatalogErr = ParseModelCatalog(embeddedModelsSnapshotJSON)
	})
	if defaultCatalogErr != nil {
		panic(fmt.Sprintf("llm: embedded models_snapshot.json is invalid: %v", defaultCatalogErr))
	}
	return defaultCatalogInst
}

// ParseModelCatalog parses, validates, and indexes a snapshot JSON document
// without performing any network I/O.
func ParseModelCatalog(data []byte) (*ModelCatalog, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("model catalog snapshot is not valid UTF-8")
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF")))
	if len(trimmed) == 0 {
		return nil, errors.New("model catalog snapshot is empty")
	}

	var snap ModelCatalogSnapshot
	if err := json.Unmarshal(trimmed, &snap); err != nil {
		return nil, fmt.Errorf("parse model catalog snapshot: %w", err)
	}
	if snap.SchemaVersion != modelCatalogSchemaVersion {
		return nil, fmt.Errorf("unsupported model catalog schema_version %d", snap.SchemaVersion)
	}
	if len(snap.Providers) == 0 {
		return nil, errors.New("model catalog snapshot contains no providers")
	}

	byProvider := make(map[string]providerModelIndex, len(snap.Providers))
	providerOrder := make([]string, 0, len(snap.Providers))
	totalModels := 0

	for _, prov := range snap.Providers {
		pid := strings.ToLower(strings.TrimSpace(prov.ID))
		if pid == "" {
			return nil, errors.New("model catalog snapshot contains empty provider id")
		}
		if _, dup := byProvider[pid]; dup {
			return nil, fmt.Errorf("model catalog snapshot contains duplicate provider %q", pid)
		}
		if len(prov.Models) == 0 {
			continue
		}
		idx := providerModelIndex{
			exact: make(map[string]ModelCatalogEntry, len(prov.Models)),
			lower: make(map[string]ModelCatalogEntry, len(prov.Models)),
		}
		for _, m := range prov.Models {
			mid := strings.TrimSpace(m.ID)
			if mid == "" {
				return nil, fmt.Errorf("model catalog provider %q contains empty model id", pid)
			}
			if m.Context < 0 {
				return nil, fmt.Errorf("model catalog %s/%s has negative context %d", pid, mid, m.Context)
			}
			if m.Output < 0 {
				return nil, fmt.Errorf("model catalog %s/%s has negative output %d", pid, mid, m.Output)
			}
			lmid := strings.ToLower(mid)
			if _, dup := idx.lower[lmid]; dup {
				return nil, fmt.Errorf("model catalog provider %q contains duplicate model %q", pid, mid)
			}
			norm := cloneCatalogEntry(m)
			norm.ID = mid
			idx.exact[mid] = norm
			idx.lower[lmid] = norm
			totalModels++
		}
		byProvider[pid] = idx
		providerOrder = append(providerOrder, pid)
	}
	if totalModels == 0 {
		return nil, errors.New("model catalog snapshot contains no models")
	}
	slices.Sort(providerOrder)

	return &ModelCatalog{
		snapshot:      snap,
		byProvider:    byProvider,
		providerOrder: providerOrder,
	}, nil
}

// Snapshot returns snapshot metadata and a shallow summary of loaded providers.
func (c *ModelCatalog) Snapshot() ModelCatalogSnapshot {
	if c == nil {
		return ModelCatalogSnapshot{}
	}
	out := ModelCatalogSnapshot{
		SchemaVersion: c.snapshot.SchemaVersion,
		Source:        c.snapshot.Source,
		InputSHA256:   c.snapshot.InputSHA256,
		Providers:     make([]ModelCatalogProvider, len(c.snapshot.Providers)),
	}
	for i, p := range c.snapshot.Providers {
		models := make([]ModelCatalogEntry, len(p.Models))
		for j, m := range p.Models {
			models[j] = cloneCatalogEntry(m)
		}
		out.Providers[i] = ModelCatalogProvider{
			ID:     p.ID,
			Models: models,
		}
	}
	return out
}

// Lookup resolves a single unambiguous (provider, model) entry from the catalog.
//
// Matching rules (strictly avoiding cross-provider collisions):
//  1. Explicit Provider hint locks lookup strictly to that provider.
//  2. Official BaseURL host locks lookup strictly to that provider.
//  3. Model prefix "<official-provider>/<model>" locks lookup strictly to that provider
//     (arbitrary non-official relay prefixes are never stripped or guessed). If the
//     unsplit model ID also matches a full model ID under a different provider
//     (e.g. alibaba's "ZHIPU/GLM-5.2" vs alias "zhipu" -> zhipuai), the ambiguity
//     returns ok=false unless Provider or BaseURL disambiguates.
//  4. Bare lookup without Provider/BaseURL/prefix locks strictly to the protocol's
//     official provider: ProtocolAnthropic -> "anthropic", ProtocolOpenAI and
//     ProtocolOpenAIResponses -> "openai". Non-OpenAI official providers require
//     an explicit Provider, official BaseURL host, or "<provider>/<model>" prefix
//     so custom gateways and unknown/custom models never borrow unrelated vendor
//     capabilities.
func (c *ModelCatalog) Lookup(lookup ModelLookup) (ModelCatalogEntry, string, bool) {
	entry, prov, ok, _ := c.lookupDetailed(lookup)
	return entry, prov, ok
}

func (c *ModelCatalog) lookupDetailed(lookup ModelLookup) (entry ModelCatalogEntry, providerID string, ok bool, ambiguous bool) {
	if c == nil {
		return ModelCatalogEntry{}, "", false, false
	}
	model := strings.TrimSpace(lookup.Model)
	if model == "" {
		return ModelCatalogEntry{}, "", false, false
	}

	if explicitProv := normalizeExplicitProviderHint(lookup.Provider); explicitProv != "" {
		if e, ok := c.lookupInScopedProvider(explicitProv, model); ok {
			return e, explicitProv, true, false
		}
		return ModelCatalogEntry{}, "", false, false
	}

	if urlProv := CatalogProviderFromBaseURL(lookup.BaseURL); urlProv != "" {
		if e, ok := c.lookupInScopedProvider(urlProv, model); ok {
			return e, urlProv, true, false
		}
		return ModelCatalogEntry{}, "", false, false
	}

	if prefix, rest, hasSlash := strings.Cut(model, "/"); hasSlash {
		exactEntry, exactProv, exactCount := c.lookupExactFullModelAcrossProviders(model)
		prefixProv := c.resolveKnownPrefixProvider(prefix)
		if prefixProv != "" {
			if e, ok := c.lookupInProvider(prefixProv, rest); ok {
				// If the unsplit model ID also exists verbatim under a different
				// catalog provider (e.g. alibaba "ZHIPU/GLM-5.2" vs alias "zhipu"),
				// refuse to guess across providers without explicit scoping.
				if exactCount > 0 && (exactCount > 1 || exactProv != prefixProv) {
					return ModelCatalogEntry{}, "", false, true
				}
				return e, prefixProv, true, false
			}
			// Allow exact full-ID match ONLY when uniquely owned by prefixProv itself;
			// never fall through to a different provider or guess across multiple matches.
			if exactCount == 1 && exactProv == prefixProv {
				return exactEntry, prefixProv, true, false
			}
			return ModelCatalogEntry{}, "", false, exactCount > 1
		}
		// Non-official prefix: do NOT strip relay prefixes.
		return ModelCatalogEntry{}, "", false, false
	}

	proto := NormalizeProtocol(lookup.Protocol)
	switch proto {
	case ProtocolAnthropic:
		if e, ok := c.lookupInProvider("anthropic", model); ok {
			return e, "anthropic", true, false
		}
		return ModelCatalogEntry{}, "", false, false
	case ProtocolOpenAIResponses:
		if e, ok := c.lookupInProvider("openai", model); ok {
			return e, "openai", true, false
		}
		return ModelCatalogEntry{}, "", false, false
	case ProtocolOpenAI:
		if e, ok := c.lookupInProvider("openai", model); ok {
			// On an unscoped OpenAI-compatible custom endpoint, refuse to guess if
			// another catalog provider also defines the exact same bare model ID.
			if _, _, count := c.lookupExactFullModelAcrossProviders(model); count > 1 {
				return ModelCatalogEntry{}, "", false, true
			}
			return e, "openai", true, false
		}
		if _, _, count := c.lookupExactFullModelAcrossProviders(model); count > 1 {
			return ModelCatalogEntry{}, "", false, true
		}
		return ModelCatalogEntry{}, "", false, false
	default:
		return ModelCatalogEntry{}, "", false, false
	}
}

func (c *ModelCatalog) lookupExactFullModelAcrossProviders(model string) (ModelCatalogEntry, string, int) {
	var (
		matchedEntry ModelCatalogEntry
		matchedProv  string
		matchCount   int
	)
	for _, provID := range c.providerOrder {
		if e, ok := c.lookupInProvider(provID, model); ok {
			matchedEntry = e
			matchedProv = provID
			matchCount++
		}
	}
	return matchedEntry, matchedProv, matchCount
}

func (c *ModelCatalog) lookupInScopedProvider(provID, model string) (ModelCatalogEntry, bool) {
	if e, ok := c.lookupInProvider(provID, model); ok {
		return e, true
	}
	if prefix, rest, hasSlash := strings.Cut(model, "/"); hasSlash {
		if canonicalCatalogProvider(prefix) == provID {
			if e, ok := c.lookupInProvider(provID, rest); ok {
				return e, true
			}
		}
	}
	return ModelCatalogEntry{}, false
}

func (c *ModelCatalog) lookupInProvider(provID, model string) (ModelCatalogEntry, bool) {
	if c == nil {
		return ModelCatalogEntry{}, false
	}
	idx, ok := c.byProvider[provID]
	if !ok {
		return ModelCatalogEntry{}, false
	}
	m := strings.TrimSpace(model)
	if m == "" {
		return ModelCatalogEntry{}, false
	}
	if e, ok := idx.exact[m]; ok {
		return cloneCatalogEntry(e), true
	}
	if e, ok := idx.lower[strings.ToLower(m)]; ok {
		return cloneCatalogEntry(e), true
	}
	return ModelCatalogEntry{}, false
}

func (c *ModelCatalog) resolveKnownPrefixProvider(prefix string) string {
	canon := canonicalCatalogProvider(prefix)
	if canon == "" {
		return ""
	}
	if _, ok := c.byProvider[canon]; ok {
		return canon
	}
	return ""
}

func normalizeExplicitProviderHint(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == string(ProtocolAuto) {
		return ""
	}
	return canonicalCatalogProvider(s)
}

func canonicalCatalogProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "openai", "openai-responses":
		return "openai"
	case "anthropic":
		return "anthropic"
	case "deepseek":
		return "deepseek"
	case "google", "gemini":
		return "google"
	case "xai":
		return "xai"
	case "mistral":
		return "mistral"
	case "moonshot", "moonshotai":
		return "moonshotai"
	case "zhipu", "zhipuai":
		return "zhipuai"
	case "alibaba", "dashscope", "qwen":
		return "alibaba"
	case "minimax":
		return "minimax"
	case "cohere":
		return "cohere"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// CanonicalCatalogProvider normalizes official provider names and common aliases
// (e.g. "gemini" -> "google", "openai-responses" -> "openai", "zhipu" -> "zhipuai")
// for catalog scoping without affecting wire protocol or routing.
func CanonicalCatalogProvider(raw string) string {
	return canonicalCatalogProvider(raw)
}

// CatalogProviderFromBaseURL recognizes official first-party provider hosts
// strictly by exact hostname match (never substring heuristics that could
// misclassify custom relays or proxies).
func CatalogProviderFromBaseURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	switch host {
	case "api.openai.com":
		return "openai"
	case "api.anthropic.com":
		return "anthropic"
	case "api.deepseek.com":
		return "deepseek"
	case "generativelanguage.googleapis.com":
		return "google"
	case "api.x.ai":
		return "xai"
	case "api.mistral.ai":
		return "mistral"
	case "api.moonshot.ai", "api.moonshot.cn":
		return "moonshotai"
	case "open.bigmodel.cn":
		return "zhipuai"
	case "dashscope.aliyuncs.com", "dashscope-intl.aliyuncs.com", "dashscope-us.aliyuncs.com":
		return "alibaba"
	case "api.minimax.io", "api.minimax.cn", "api.minimax.chat":
		return "minimax"
	case "api.cohere.com", "api.cohere.ai":
		return "cohere"
	default:
		return ""
	}
}

func cloneCatalogEntry(e ModelCatalogEntry) ModelCatalogEntry {
	cp := e
	cp.Reasoning = cloneBoolPtr(e.Reasoning)
	cp.ToolCall = cloneBoolPtr(e.ToolCall)
	cp.StructuredOutput = cloneBoolPtr(e.StructuredOutput)
	return cp
}

// Command genmodels builds a compact, deterministically sorted offline
// models.dev capability snapshot for embedding in internal/llm.
//
// It uses only the Go standard library so snapshot generation has zero
// third-party dependencies and produces byte-identical output for identical
// inputs. Invalid or empty inputs never overwrite an existing snapshot file.
package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultSourceURL    = "https://models.dev/api.json"
	defaultOutputPath   = "models_snapshot.json"
	defaultFetchTimeout = 30 * time.Second
	maxInputBytes       = 64 << 20 // 64 MiB safety cap
	snapshotSchemaVer   = 1
)

// defaultOfficialProviders lists curated first-party model provider IDs in
// models.dev. Keeping an explicit official allowlist avoids third-party
// aggregators/relays and prevents cross-provider collisions.
var defaultOfficialProviders = []string{
	"alibaba",
	"anthropic",
	"cohere",
	"deepseek",
	"google",
	"minimax",
	"mistral",
	"moonshotai",
	"openai",
	"xai",
	"zhipuai",
}

type rawProvider struct {
	ID        string          `json:"id"`
	ModelsRaw json.RawMessage `json:"models"`
}

type rawModel struct {
	ID               string         `json:"id"`
	Type             string         `json:"type"`
	Modalities       *rawModalities `json:"modalities"`
	Limit            *rawLimit      `json:"limit"`
	Reasoning        *bool          `json:"reasoning"`
	ToolCall         *bool          `json:"tool_call"`
	StructuredOutput *bool          `json:"structured_output"`
}

type rawModalities struct {
	Output []string `json:"output"`
}

type rawLimit struct {
	Context *int `json:"context"`
	Output  *int `json:"output"`
}

type snapshotFile struct {
	SchemaVersion int                `json:"schema_version"`
	Source        string             `json:"source"`
	InputSHA256   string             `json:"input_sha256"`
	Providers     []snapshotProvider `json:"providers"`
}

type snapshotProvider struct {
	ID     string          `json:"id"`
	Models []snapshotModel `json:"models"`
}

type snapshotModel struct {
	ID               string `json:"id"`
	Context          int    `json:"context,omitempty"`
	Output           int    `json:"output,omitempty"`
	Reasoning        *bool  `json:"reasoning,omitempty"`
	ToolCall         *bool  `json:"tool_call,omitempty"`
	StructuredOutput *bool  `json:"structured_output,omitempty"`
}

type generateOptions struct {
	InPath       string
	URL          string
	OutPath      string
	Source       string
	ProvidersCSV string
	Timeout      time.Duration
	HTTPClient   *http.Client
}

func main() {
	var opts generateOptions
	flag.StringVar(&opts.InPath, "in", "", "optional local models.dev api.json file path (offline generation)")
	flag.StringVar(&opts.URL, "url", defaultSourceURL, "upstream models.dev api.json URL (used when -in is empty)")
	flag.StringVar(&opts.OutPath, "out", defaultOutputPath, "output path for the embedded snapshot JSON")
	flag.StringVar(&opts.Source, "source", "", "source metadata label recorded in the snapshot (defaults to -url)")
	flag.StringVar(&opts.ProvidersCSV, "providers", "", "optional comma-separated allowlist of official provider IDs")
	flag.DurationVar(&opts.Timeout, "timeout", defaultFetchTimeout, "HTTP fetch timeout when reading from -url")
	flag.Parse()

	stats, err := run(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "genmodels: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stdout, "genmodels: wrote %s (%d providers, %d models, sha256=%s)\n",
		opts.OutPath, stats.Providers, stats.Models, stats.InputSHA256[:12])
}

type generateStats struct {
	Providers   int
	Models      int
	InputSHA256 string
}

func run(opts generateOptions) (generateStats, error) {
	outPath := strings.TrimSpace(opts.OutPath)
	if outPath == "" {
		return generateStats{}, errors.New("output path (-out) must not be empty")
	}

	providers, err := parseProviderAllowlist(opts.ProvidersCSV)
	if err != nil {
		return generateStats{}, err
	}

	raw, err := loadInputBytes(opts)
	if err != nil {
		return generateStats{}, err
	}

	sourceLabel := strings.TrimSpace(opts.Source)
	if sourceLabel == "" {
		sourceLabel = strings.TrimSpace(opts.URL)
	}
	if sourceLabel == "" {
		sourceLabel = defaultSourceURL
	}

	snap, err := buildSnapshot(raw, sourceLabel, providers)
	if err != nil {
		return generateStats{}, err
	}

	encoded, err := encodeSnapshot(snap)
	if err != nil {
		return generateStats{}, err
	}

	if err := writeFileAtomic(outPath, encoded); err != nil {
		return generateStats{}, err
	}

	modelCount := 0
	for _, p := range snap.Providers {
		modelCount += len(p.Models)
	}
	return generateStats{
		Providers:   len(snap.Providers),
		Models:      modelCount,
		InputSHA256: snap.InputSHA256,
	}, nil
}

func parseProviderAllowlist(csv string) ([]string, error) {
	officialSet := make(map[string]bool, len(defaultOfficialProviders))
	for _, p := range defaultOfficialProviders {
		officialSet[p] = true
	}
	trimmed := strings.TrimSpace(csv)
	if trimmed == "" {
		out := slices.Clone(defaultOfficialProviders)
		slices.Sort(out)
		return out, nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, part := range strings.Split(trimmed, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		if !officialSet[p] {
			return nil, fmt.Errorf("provider %q is not in the curated official provider allowlist", p)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("provider allowlist must not be empty")
	}
	slices.Sort(out)
	return out, nil
}

func loadInputBytes(opts generateOptions) ([]byte, error) {
	if inPath := strings.TrimSpace(opts.InPath); inPath != "" {
		f, err := os.Open(inPath)
		if err != nil {
			return nil, fmt.Errorf("open input %q: %w", inPath, err)
		}
		defer f.Close()
		return readBounded(f, inPath)
	}

	fetchURL := strings.TrimSpace(opts.URL)
	if fetchURL == "" {
		return nil, errors.New("either -in or -url must be specified")
	}
	hc := opts.HTTPClient
	if hc == nil {
		timeout := opts.Timeout
		if timeout <= 0 {
			timeout = defaultFetchTimeout
		}
		hc = &http.Client{Timeout: timeout}
	}
	req, err := http.NewRequest(http.MethodGet, fetchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request for %q: %w", fetchURL, err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %q: %w", fetchURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %q: unexpected HTTP status %d", fetchURL, resp.StatusCode)
	}
	return readBounded(resp.Body, fetchURL)
}

func readBounded(r io.Reader, label string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", label, err)
	}
	if len(data) > maxInputBytes {
		return nil, fmt.Errorf("input %q exceeds maximum allowed size (%d bytes)", label, maxInputBytes)
	}
	return data, nil
}

func buildSnapshot(raw []byte, source string, allowProviders []string) (snapshotFile, error) {
	if !utf8.Valid(raw) {
		return snapshotFile{}, errors.New("input is not valid UTF-8")
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("\xEF\xBB\xBF")))
	if len(trimmed) == 0 {
		return snapshotFile{}, errors.New("input JSON is empty")
	}
	if trimmed[0] != '{' {
		return snapshotFile{}, errors.New("input JSON root must be an object keyed by provider ID")
	}

	root, err := decodeUniqueObjectMembers(trimmed, true)
	if err != nil {
		return snapshotFile{}, fmt.Errorf("decode input JSON: %w", err)
	}
	if len(root) == 0 {
		return snapshotFile{}, errors.New("input JSON contains no providers")
	}

	sortedAllow := slices.Clone(allowProviders)
	slices.Sort(sortedAllow)

	var outProviders []snapshotProvider
	totalModels := 0

	for _, provID := range sortedAllow {
		rawProvBytes, ok := root[provID]
		if !ok {
			continue
		}
		trimmedProv := bytes.TrimSpace(rawProvBytes)
		if len(trimmedProv) == 0 || bytes.Equal(trimmedProv, []byte("null")) || trimmedProv[0] != '{' {
			return snapshotFile{}, fmt.Errorf("provider %q: record must be a non-null JSON object", provID)
		}
		if err := validateNoDuplicateJSONKeys(trimmedProv); err != nil {
			return snapshotFile{}, fmt.Errorf("provider %q: %w", provID, err)
		}
		var rp rawProvider
		if err := json.Unmarshal(trimmedProv, &rp); err != nil {
			return snapshotFile{}, fmt.Errorf("decode provider %q: %w", provID, err)
		}
		if id := strings.ToLower(strings.TrimSpace(rp.ID)); id != "" && id != provID {
			return snapshotFile{}, fmt.Errorf("provider %q: mismatched id field %q", provID, rp.ID)
		}
		trimmedModels := bytes.TrimSpace(rp.ModelsRaw)
		if len(trimmedModels) == 0 || bytes.Equal(trimmedModels, []byte("null")) || trimmedModels[0] != '{' {
			return snapshotFile{}, fmt.Errorf("provider %q: missing or invalid models object", provID)
		}
		rawModelsMap, err := decodeUniqueObjectMembers(trimmedModels, false)
		if err != nil {
			return snapshotFile{}, fmt.Errorf("provider %q models: %w", provID, err)
		}
		if len(rawModelsMap) == 0 {
			return snapshotFile{}, fmt.Errorf("provider %q: models object is empty", provID)
		}

		// Sort raw map keys first for deterministic duplicate detection and error reporting.
		rawModelKeys := make([]string, 0, len(rawModelsMap))
		for mk := range rawModelsMap {
			rawModelKeys = append(rawModelKeys, mk)
		}
		slices.Sort(rawModelKeys)

		var models []snapshotModel
		seenModels := make(map[string]bool, len(rawModelKeys))

		for _, mk := range rawModelKeys {
			trimmedKey := strings.TrimSpace(mk)
			if trimmedKey == "" {
				return snapshotFile{}, fmt.Errorf("provider %q contains empty or whitespace-only model key", provID)
			}
			rawModelBytes := bytes.TrimSpace(rawModelsMap[mk])
			if len(rawModelBytes) == 0 || bytes.Equal(rawModelBytes, []byte("null")) || rawModelBytes[0] != '{' {
				return snapshotFile{}, fmt.Errorf("provider %q model %q: null or non-object model record", provID, mk)
			}
			var rm rawModel
			if err := json.Unmarshal(rawModelBytes, &rm); err != nil {
				return snapshotFile{}, fmt.Errorf("provider %q model %q: %w", provID, mk, err)
			}
			trimmedID := strings.TrimSpace(rm.ID)
			if trimmedID != "" && trimmedID != trimmedKey {
				return snapshotFile{}, fmt.Errorf("provider %q model %q: mismatched id field %q", provID, mk, rm.ID)
			}
			if !isLanguageModel(rm) {
				continue
			}

			modelID := trimmedKey

			entry := snapshotModel{ID: modelID}
			if rm.Limit != nil {
				if rm.Limit.Context != nil {
					if *rm.Limit.Context < 0 {
						return snapshotFile{}, fmt.Errorf("provider %q model %q: negative limit.context %d", provID, modelID, *rm.Limit.Context)
					}
					entry.Context = *rm.Limit.Context
				}
				if rm.Limit.Output != nil {
					if *rm.Limit.Output < 0 {
						return snapshotFile{}, fmt.Errorf("provider %q model %q: negative limit.output %d", provID, modelID, *rm.Limit.Output)
					}
					entry.Output = *rm.Limit.Output
				}
			}
			if rm.Reasoning != nil {
				v := *rm.Reasoning
				entry.Reasoning = &v
			}
			if rm.ToolCall != nil {
				v := *rm.ToolCall
				entry.ToolCall = &v
			}
			if rm.StructuredOutput != nil {
				v := *rm.StructuredOutput
				entry.StructuredOutput = &v
			}

			// Skip records carrying zero usable capability/limit metadata.
			if entry.Context == 0 && entry.Output == 0 &&
				entry.Reasoning == nil && entry.ToolCall == nil && entry.StructuredOutput == nil {
				continue
			}

			lowerID := strings.ToLower(modelID)
			if seenModels[lowerID] {
				return snapshotFile{}, fmt.Errorf("provider %q contains duplicate model ID %q", provID, modelID)
			}
			seenModels[lowerID] = true
			models = append(models, entry)
		}

		if len(models) == 0 {
			continue
		}
		slices.SortFunc(models, func(a, b snapshotModel) int {
			return cmp.Compare(a.ID, b.ID)
		})
		outProviders = append(outProviders, snapshotProvider{
			ID:     provID,
			Models: models,
		})
		totalModels += len(models)
	}

	if len(outProviders) == 0 || totalModels == 0 {
		return snapshotFile{}, errors.New("input JSON yielded zero matching official provider models")
	}

	sum := sha256.Sum256(raw)
	return snapshotFile{
		SchemaVersion: snapshotSchemaVer,
		Source:        source,
		InputSHA256:   hex.EncodeToString(sum[:]),
		Providers:     outProviders,
	}, nil
}

// decodeUniqueObjectMembers streams a JSON object and rejects duplicate member
// keys (exact, or case-folded when normalizeLower is true) plus any trailing data.
func decodeUniqueObjectMembers(data []byte, normalizeLower bool) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}

	out := make(map[string]json.RawMessage)
	seenExact := make(map[string]bool)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		rawKey, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected JSON object key string")
		}
		if seenExact[rawKey] {
			return nil, fmt.Errorf("duplicate JSON key %q", rawKey)
		}
		seenExact[rawKey] = true

		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, fmt.Errorf("decode value for key %q: %w", rawKey, err)
		}

		mapKey := rawKey
		if normalizeLower {
			mapKey = strings.ToLower(strings.TrimSpace(rawKey))
			if mapKey == "" {
				continue
			}
		}
		if _, dup := out[mapKey]; dup {
			return nil, fmt.Errorf("duplicate JSON key %q", mapKey)
		}
		out[mapKey] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("expected closing '}'")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON object")
	}
	return out, nil
}

// validateNoDuplicateJSONKeys checks every JSON object in a provider entry for
// exact duplicate keys, and additionally rejects case-folded duplicates on the
// declared struct fields consumed by rawProvider/rawModel/rawModalities/rawLimit
// (matching encoding/json's case-insensitive struct field matching without false
// positives on unrelated metadata objects). UseNumber() avoids float64 overflow
// on large numbers in unconsumed metadata fields.
func validateNoDuplicateJSONKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := checkDuplicateKeysValue(dec, structScopeProvider); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

type jsonStructScope uint8

const (
	structScopeAny jsonStructScope = iota
	structScopeProvider
	structScopeModelsMap
	structScopeModel
	structScopeModalities
	structScopeLimit
)

func checkDuplicateKeysValue(dec *json.Decoder, scope jsonStructScope) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seenExact := make(map[string]bool)
		seenFolded := make(map[string]bool)
		for dec.More() {
			kTok, err := dec.Token()
			if err != nil {
				return err
			}
			k, ok := kTok.(string)
			if !ok {
				return errors.New("expected object key string")
			}
			if seenExact[k] {
				return fmt.Errorf("duplicate JSON key %q", k)
			}
			seenExact[k] = true

			childScope := structScopeAny
			lk := strings.ToLower(k)
			if isConsumedStructField(scope, lk) {
				if seenFolded[lk] {
					return fmt.Errorf("duplicate JSON key %q", k)
				}
				seenFolded[lk] = true
				childScope = childStructScope(scope, lk)
			} else if scope == structScopeModelsMap {
				childScope = structScopeModel
			}
			if err := checkDuplicateKeysValue(dec, childScope); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := endTok.(json.Delim); !ok || d != '}' {
			return errors.New("expected closing '}'")
		}
	case '[':
		for dec.More() {
			if err := checkDuplicateKeysValue(dec, structScopeAny); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := endTok.(json.Delim); !ok || d != ']' {
			return errors.New("expected closing ']'")
		}
	}
	return nil
}

func isConsumedStructField(scope jsonStructScope, lowerKey string) bool {
	switch scope {
	case structScopeProvider:
		return lowerKey == "id" || lowerKey == "models"
	case structScopeModel:
		switch lowerKey {
		case "id", "type", "modalities", "limit", "reasoning", "tool_call", "structured_output":
			return true
		}
	case structScopeModalities:
		return lowerKey == "output"
	case structScopeLimit:
		return lowerKey == "context" || lowerKey == "output"
	}
	return false
}

func childStructScope(scope jsonStructScope, lowerKey string) jsonStructScope {
	switch scope {
	case structScopeProvider:
		if lowerKey == "models" {
			return structScopeModelsMap
		}
	case structScopeModel:
		switch lowerKey {
		case "modalities":
			return structScopeModalities
		case "limit":
			return structScopeLimit
		}
	}
	return structScopeAny
}

func isLanguageModel(m rawModel) bool {
	if t := strings.ToLower(strings.TrimSpace(m.Type)); t != "" {
		switch t {
		case "chat", "text", "llm":
		default:
			return false
		}
	}
	if m.Modalities != nil && len(m.Modalities.Output) > 0 {
		hasText := false
		for _, out := range m.Modalities.Output {
			if strings.EqualFold(strings.TrimSpace(out), "text") {
				hasText = true
				break
			}
		}
		if !hasText {
			return false
		}
	}
	return true
}

func encodeSnapshot(snap snapshotFile) ([]byte, error) {
	if snap.SchemaVersion != snapshotSchemaVer {
		return nil, fmt.Errorf("unsupported schema_version %d", snap.SchemaVersion)
	}
	if len(snap.Providers) == 0 {
		return nil, errors.New("snapshot contains no providers")
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal snapshot JSON: %w", err)
	}
	data = append(data, '\n')

	// Round-trip sanity check before touching disk.
	var check snapshotFile
	if err := json.Unmarshal(data, &check); err != nil {
		return nil, fmt.Errorf("verify generated snapshot JSON: %w", err)
	}
	if len(check.Providers) != len(snap.Providers) {
		return nil, errors.New("generated snapshot failed round-trip verification")
	}
	return data, nil
}

func writeFileAtomic(path string, data []byte) error {
	clean := filepath.Clean(path)
	dir := filepath.Dir(clean)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create output directory %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".models_snapshot-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %q: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := os.Rename(tmpPath, clean); err != nil {
		cleanup()
		return fmt.Errorf("replace %q: %w", clean, err)
	}
	return nil
}

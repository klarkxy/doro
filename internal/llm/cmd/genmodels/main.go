// Command genmodels builds a compact, deterministically sorted offline
// models.dev capability snapshot for embedding in internal/llm.
//
// It uses only the Go standard library so snapshot generation has zero
// third-party dependencies and produces byte-identical output for identical
// inputs. Invalid or empty inputs never overwrite an existing snapshot file.
package main

import (
	"bytes"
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
	"sort"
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
	ID     string                     `json:"id"`
	Models map[string]json.RawMessage `json:"models"`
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
	trimmed := strings.TrimSpace(csv)
	if trimmed == "" {
		out := slices.Clone(defaultOfficialProviders)
		sort.Strings(out)
		return out, nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, part := range strings.Split(trimmed, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("provider allowlist must not be empty")
	}
	sort.Strings(out)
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

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var root map[string]json.RawMessage
	if err := dec.Decode(&root); err != nil {
		return snapshotFile{}, fmt.Errorf("decode input JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return snapshotFile{}, errors.New("input JSON contains trailing data after root object")
	}
	if len(root) == 0 {
		return snapshotFile{}, errors.New("input JSON contains no providers")
	}

	// Build a normalized lookup from lowercase provider key to raw JSON object
	// while rejecting ambiguous duplicate keys differing only by case.
	normalizedRoot := make(map[string]json.RawMessage, len(root))
	for k, v := range root {
		nk := strings.ToLower(strings.TrimSpace(k))
		if nk == "" {
			continue
		}
		if _, dup := normalizedRoot[nk]; dup {
			return snapshotFile{}, fmt.Errorf("duplicate provider key %q in input JSON", nk)
		}
		normalizedRoot[nk] = v
	}

	sortedAllow := slices.Clone(allowProviders)
	sort.Strings(sortedAllow)

	var outProviders []snapshotProvider
	totalModels := 0

	for _, provID := range sortedAllow {
		rawProvBytes, ok := normalizedRoot[provID]
		if !ok {
			continue
		}
		var rp rawProvider
		if err := json.Unmarshal(rawProvBytes, &rp); err != nil {
			return snapshotFile{}, fmt.Errorf("decode provider %q: %w", provID, err)
		}
		if rp.Models == nil {
			continue
		}

		// Sort raw map keys first for deterministic duplicate detection and error reporting.
		rawModelKeys := make([]string, 0, len(rp.Models))
		for mk := range rp.Models {
			rawModelKeys = append(rawModelKeys, mk)
		}
		sort.Strings(rawModelKeys)

		var models []snapshotModel
		seenModels := make(map[string]bool, len(rawModelKeys))

		for _, mk := range rawModelKeys {
			rawModelBytes := bytes.TrimSpace(rp.Models[mk])
			if len(rawModelBytes) == 0 || bytes.Equal(rawModelBytes, []byte("null")) {
				return snapshotFile{}, fmt.Errorf("provider %q model %q: null or empty model record", provID, mk)
			}
			var rm rawModel
			if err := json.Unmarshal(rawModelBytes, &rm); err != nil {
				return snapshotFile{}, fmt.Errorf("provider %q model %q: %w", provID, mk, err)
			}
			if !isLanguageModel(rm) {
				continue
			}

			modelID := strings.TrimSpace(rm.ID)
			if modelID == "" {
				modelID = strings.TrimSpace(mk)
			}
			if modelID == "" {
				return snapshotFile{}, fmt.Errorf("provider %q contains model with empty ID", provID)
			}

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
		sort.Slice(models, func(i, j int) bool {
			return models[i].ID < models[j].ID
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

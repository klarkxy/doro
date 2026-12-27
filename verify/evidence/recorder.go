package evidence

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const SchemaVersion = "doro-verify-evidence/v1"

const maxFieldRunes = 600

var (
	// Strip Windows drive paths like C:\Users\..., D:\workspace\..., and UNC paths like \\server\share\...
	reWinAbsPath = regexp.MustCompile(`(?i)(?:[A-Z]:[\\/]|\\\\[^\\/\s"'` + "`" + `,;)}\]]+\\)[^\s"'` + "`" + `,;)}\]]+`)
	// Strip POSIX home / tmp / workspace paths.
	reUnixAbsPath = regexp.MustCompile(`(?:/(?:Users|home|tmp|var|etc|mnt|root|workspace)/[^\s"'` + "`" + `,;)}\]]+)`)
	// Strip common API key / bearer token / secret assignment patterns (real or synthetic).
	reSecretPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(sk-[a-z0-9_-]{8,})`),
		regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]{6,}`),
		regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:api[_-]?key|secret|token|password|passwd|auth[_-]?key|private[_-]?key)|key|bearer)\s*[:=]\s*[^\s"',;}\]]+`),
		regexp.MustCompile(`(?i)(doro-synth-secret-[a-z0-9_-]+|fake-secret-[a-z0-9_-]+)`),
	}
)

// SanitizeString removes local absolute paths, secret-like tokens, and bounds length.
func SanitizeString(s string) string {
	if s == "" {
		return ""
	}
	out := s
	for _, re := range reSecretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_SECRET]")
	}
	out = reWinAbsPath.ReplaceAllString(out, "<ABS_PATH>")
	out = reUnixAbsPath.ReplaceAllString(out, "<ABS_PATH>")
	out = strings.ReplaceAll(out, "\r\n", "\n")
	runes := []rune(out)
	if len(runes) > maxFieldRunes {
		out = string(runes[:maxFieldRunes]) + "...[truncated]"
	}
	return out
}

// SanitizeStrings sanitizes a slice of strings without mutating the caller slice.
func SanitizeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, SanitizeString(s))
	}
	return out
}

// SanitizeRecord returns a whitelisted, sanitized deep copy of a Record.
// Private thinking/reasoning events are dropped or stripped to metadata only.
func SanitizeRecord(rec Record) Record {
	cp := rec
	if cp.Timestamp.IsZero() {
		cp.Timestamp = time.Now().UTC()
	}
	if cp.Env.GoVersion == "" {
		cp.Env.GoVersion = runtime.Version()
	}
	if cp.Env.GOOS == "" {
		cp.Env.GOOS = runtime.GOOS
	}
	if cp.Env.GOARCH == "" {
		cp.Env.GOARCH = runtime.GOARCH
	}
	cp.Env.Commit = SanitizeString(cp.Env.Commit)
	cp.Env.Entry = SanitizeString(cp.Env.Entry)

	if rec.ModelBudget != nil {
		mb := *rec.ModelBudget
		mb.Model = SanitizeString(mb.Model)
		mb.Protocol = SanitizeString(mb.Protocol)
		mb.Effort = SanitizeString(mb.Effort)
		mb.Temperature = SanitizeString(mb.Temperature)
		cp.ModelBudget = &mb
	}

	cp.ModelPromptBrief = SanitizeString(rec.ModelPromptBrief)
	cp.PublicFeedback = SanitizeStrings(rec.PublicFeedback)
	cp.SessionID = SanitizeString(rec.SessionID)
	cp.SideEffects = SanitizeStrings(rec.SideEffects)
	cp.Expected = SanitizeString(rec.Expected)
	cp.Actual = SanitizeString(rec.Actual)
	cp.ReproCommand = SanitizeString(rec.ReproCommand)
	cp.UnverifiedReason = SanitizeString(rec.UnverifiedReason)

	if len(rec.ToolReceipts) > 0 {
		cp.ToolReceipts = make([]PublicToolReceipt, len(rec.ToolReceipts))
		for i, tr := range rec.ToolReceipts {
			cp.ToolReceipts[i] = PublicToolReceipt{
				CallID:       SanitizeString(tr.CallID),
				ToolName:     SanitizeString(tr.ToolName),
				CodeSummary:  SanitizeString(tr.CodeSummary),
				Status:       SanitizeString(tr.Status),
				IsError:      tr.IsError,
				HasResult:    tr.HasResult,
				ResultBrief:  SanitizeString(tr.ResultBrief),
				Truncated:    tr.Truncated,
				ErrorKind:    SanitizeString(tr.ErrorKind),
				ErrorBrief:   SanitizeString(tr.ErrorBrief),
				VMGeneration: tr.VMGeneration,
				TurnIndex:    tr.TurnIndex,
			}
		}
	}

	if len(rec.Events) > 0 {
		cp.Events = make([]EventSummary, 0, len(rec.Events))
		for _, ev := range rec.Events {
			// Enforce strict isolation: private reasoning content must never be stored.
			detail := SanitizeString(ev.Detail)
			if strings.Contains(strings.ToLower(ev.Type), "thinking") || strings.Contains(strings.ToLower(ev.Type), "reasoning") {
				detail = "[private_reasoning_omitted]"
			}
			cp.Events = append(cp.Events, EventSummary{
				Type:   SanitizeString(ev.Type),
				Step:   ev.Step,
				Detail: detail,
			})
		}
	}

	if rec.Attribution != nil {
		ar := *rec.Attribution
		ar.Summary = SanitizeString(ar.Summary)
		ar.SupportingEvidence = SanitizeStrings(ar.SupportingEvidence)
		ar.ReferenceTrajectory = SanitizeString(ar.ReferenceTrajectory)
		cp.Attribution = &ar
	}

	return cp
}

// Recorder safely accumulates sanitized evidence records across parallel tests.
type Recorder struct {
	mu      sync.Mutex
	commit  string
	records []Record
}

// NewRecorder creates a new thread-safe evidence recorder.
func NewRecorder(commit string) *Recorder {
	return &Recorder{commit: SanitizeString(commit)}
}

var defaultRecorder = NewRecorder(strings.TrimSpace(os.Getenv("DORO_VERIFY_COMMIT")))

// Default returns the process-wide evidence recorder.
func Default() *Recorder {
	return defaultRecorder
}

// Record sanitizes and appends an evidence record.
func (r *Recorder) Record(rec Record) {
	if rec.Env.Commit == "" && r.commit != "" {
		rec.Env.Commit = r.commit
	}
	sanitized := SanitizeRecord(rec)
	r.mu.Lock()
	r.records = append(r.records, sanitized)
	r.mu.Unlock()
}

// HasRecord reports whether at least one record matching (id, layer, runIndex, entry)
// has already been recorded. When entry is empty, any entry matches.
func (r *Recorder) HasRecord(id string, layer Layer, runIndex int, entry string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range r.records {
		if rec.ID == id && rec.Layer == layer && rec.RunIndex == runIndex {
			if entry == "" || rec.Env.Entry == entry {
				return true
			}
		}
	}
	return false
}

// HasFailedRecord reports whether at least one non-pass failure/blocked/unverified
// record matching (id, layer, runIndex, entry) has already been recorded.
func (r *Recorder) HasFailedRecord(id string, layer Layer, runIndex int, entry string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range r.records {
		if rec.ID == id && rec.Layer == layer && rec.RunIndex == runIndex &&
			(rec.Status == StatusFail || rec.Status == StatusBlocked || rec.Status == StatusUnverified) {
			if entry == "" || rec.Env.Entry == entry {
				return true
			}
		}
	}
	return false
}

// Records returns a snapshot of recorded entries sorted by ID, Layer, RunIndex.
func (r *Recorder) Records() []Record {
	r.mu.Lock()
	out := append([]Record(nil), r.records...)
	r.mu.Unlock()
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		if out[i].Layer != out[j].Layer {
			return out[i].Layer < out[j].Layer
		}
		return out[i].RunIndex < out[j].RunIndex
	})
	return out
}

func statusPrecedence(s Status) int {
	switch s {
	case StatusFail:
		return 5
	case StatusBlocked:
		return 4
	case StatusUnverified:
		return 3
	case StatusSkip:
		return 2
	case StatusPass:
		return 1
	default:
		return 0
	}
}

// BuildReport compiles layer denominators, live metrics, attribution counts, and deferred specs.
func (r *Recorder) BuildReport(deferred []DeferredSpec) Report {
	return r.BuildReportWithCatalog(nil, deferred)
}

// BuildReportWithCatalog compiles layer denominators aligned with catalog (when
// provided), deduplicating multi-run/multi-entry canonical (ID, Layer) records
// by worst-status precedence while keeping L2 per-run metrics separated.
func (r *Recorder) BuildReportWithCatalog(catalog []CatalogEntry, deferred []DeferredSpec) Report {
	recs := r.Records()
	layerStats := map[Layer]LayerSummary{
		LayerL0: {Layer: LayerL0},
		LayerL1: {Layer: LayerL1},
		LayerL2: {Layer: LayerL2},
		LayerL3: {Layer: LayerL3},
	}
	attrCounts := map[AttributionCategory]int{}
	var live LiveMetrics

	// Optional canonical catalog index: ID -> allowed layers.
	var (
		catalogLayers      map[string]map[Layer]bool
		catalogLayerTotals map[Layer]int
		coveredIDs         map[string]bool
		nonCanonicalCount  int
	)
	if len(catalog) > 0 {
		catalogLayers = make(map[string]map[Layer]bool, len(catalog))
		catalogLayerTotals = map[Layer]int{
			LayerL0: 0,
			LayerL1: 0,
			LayerL3: 0,
		}
		coveredIDs = make(map[string]bool, len(catalog))
		for _, entry := range catalog {
			lm := make(map[Layer]bool, len(entry.Layers))
			for _, l := range entry.Layers {
				lm[l] = true
				catalogLayerTotals[l]++
			}
			catalogLayers[entry.ID] = lm
		}
	}

	type idLayerKey struct {
		id    string
		layer Layer
	}
	type canonicalAggEntry struct {
		status Status
		attr   AttributionCategory
	}
	canonicalAgg := make(map[idLayerKey]canonicalAggEntry)

	for _, rec := range recs {
		recAttr := AttrNone
		if rec.Attribution != nil && rec.Attribution.Category != AttrNone {
			recAttr = rec.Attribution.Category
		} else if rec.Status == StatusFail {
			recAttr = AttrUnknown
		}

		if rec.Layer == LayerL2 {
			if recAttr != AttrNone {
				attrCounts[recAttr]++
			}
			ls := layerStats[LayerL2]
			ls.Layer = LayerL2
			ls.Total++
			switch rec.Status {
			case StatusPass:
				ls.Pass++
			case StatusFail:
				ls.Fail++
			case StatusSkip:
				ls.Skip++
			case StatusBlocked:
				ls.Blocked++
			case StatusUnverified:
				ls.Unverified++
			}
			layerStats[LayerL2] = ls

			live.TotalRuns++
			switch rec.Status {
			case StatusBlocked:
				live.BlockedRuns++
			case StatusSkip, StatusUnverified:
				live.SkippedRuns++
			default:
				live.EvaluatedRuns++
				if rec.TaskCompleted != nil && *rec.TaskCompleted {
					live.CompletedRuns++
				}
				if rec.CorrectToolUse != nil && *rec.CorrectToolUse {
					live.CorrectToolUseRuns++
				}
			}
			continue
		}

		// Non-L2 records: enforce catalog membership when catalog is supplied,
		// and deduplicate per unique (ID, Layer) using worst-status precedence.
		if catalogLayers != nil {
			allowedLayers, isCanonical := catalogLayers[rec.ID]
			if !isCanonical {
				nonCanonicalCount++
				continue
			}
			if len(allowedLayers) > 0 && !allowedLayers[rec.Layer] {
				nonCanonicalCount++
				continue
			}
			coveredIDs[rec.ID] = true
		}

		k := idLayerKey{id: rec.ID, layer: rec.Layer}
		prev, exists := canonicalAgg[k]
		if !exists {
			canonicalAgg[k] = canonicalAggEntry{status: rec.Status, attr: recAttr}
		} else if statusPrecedence(rec.Status) > statusPrecedence(prev.status) {
			chosenAttr := recAttr
			if chosenAttr == AttrNone && prev.attr != AttrNone {
				chosenAttr = prev.attr
			}
			canonicalAgg[k] = canonicalAggEntry{status: rec.Status, attr: chosenAttr}
		} else if statusPrecedence(rec.Status) == statusPrecedence(prev.status) &&
			(prev.attr == AttrNone || (prev.attr == AttrUnknown && recAttr != AttrNone && recAttr != AttrUnknown)) {
			canonicalAgg[k] = canonicalAggEntry{status: rec.Status, attr: recAttr}
		}
	}

	for k, agg := range canonicalAgg {
		ls := layerStats[k.layer]
		ls.Layer = k.layer
		ls.Total++
		switch agg.status {
		case StatusPass:
			ls.Pass++
		case StatusFail:
			ls.Fail++
		case StatusSkip:
			ls.Skip++
		case StatusBlocked:
			ls.Blocked++
		case StatusUnverified:
			ls.Unverified++
		}
		layerStats[k.layer] = ls
		if agg.attr != AttrNone {
			attrCounts[agg.attr]++
		}
	}

	var (
		coveredCount int
		missingIDs   []string
	)
	if len(catalog) > 0 {
		coveredCount = len(coveredIDs)
		for _, entry := range catalog {
			if !coveredIDs[entry.ID] {
				missingIDs = append(missingIDs, entry.ID)
			}
		}
	}

	if live.EvaluatedRuns > 0 {
		live.CompletionRate = float64(live.CompletedRuns) / float64(live.EvaluatedRuns)
		live.CorrectToolUseRate = float64(live.CorrectToolUseRuns) / float64(live.EvaluatedRuns)
	}

	if len(attrCounts) == 0 {
		attrCounts = nil
	}

	return Report{
		SchemaVersion:      SchemaVersion,
		GeneratedAt:        time.Now().UTC(),
		Commit:             r.commit,
		Canonical68:        68,
		CoveredCanonical:   coveredCount,
		MissingCanonical:   missingIDs,
		NonCanonicalCount:  nonCanonicalCount,
		DeferredCount:      len(deferred),
		CatalogLayerTotals: catalogLayerTotals,
		LayerStats:         layerStats,
		LiveMetrics:        live,
		Attribution:        attrCounts,
		Deferred:           append([]DeferredSpec(nil), deferred...),
		Records:            recs,
	}
}

// WriteReportFile writes the sanitized JSON report to path atomically using a unique temp file.
func WriteReportFile(path string, report Report) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".doro-verify-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// BoolPtr returns a pointer to b.
func BoolPtr(b bool) *bool { return &b }

// IntPtr returns a pointer to n.
func IntPtr(n int) *int { return &n }

// DeferredSpecs returns the canonical list of post-v0.1 deferred visions,
// explicitly separated from the 68 v0.1 verification denominator.
func DeferredSpecs() []DeferredSpec {
	return []DeferredSpec{
		{
			ID:                "DEF-01",
			Area:              "async_observation",
			Specification:     "Async observation ops (yield_time_ms, list/read/write/wait with independent cursors and any/all targets, emit/input/In[n]/Out[n]/inspect).",
			CurrentContract:   "Post-v0.1; v0.1 provides synchronous exec/Submit with soft interrupt and background_logs.",
			ExcludedFromDenom: true,
		},
		{
			ID:                "DEF-02",
			Area:              "npm_and_hot_reload",
			Specification:     "On-demand npm search/install, require.dependencies(), and reload policies for remote or version-locked sources.",
			CurrentContract:   "v0.1 supports require.resolve(name) for visible catalog IDs and require.reload(name) for loaded local CommonJS modules in the current window. A failed reload keeps the previous instance.",
			ExcludedFromDenom: true,
		},
		{
			ID:                "DEF-03",
			Area:              "fine_grained_approval_and_full_secrets",
			Specification:     "Fine-grained in-place runtime approval (#17) and opaque secrets handle object / secrets.ref / secrets.format (#82).",
			CurrentContract:   "Post-v0.1; v0.1 defaults to YOLO (--trust-mode=true), supports --confirm, strips doro model API keys, and enforces path guardrails.",
			ExcludedFromDenom: true,
		},
		{
			ID:                "DEF-04",
			Area:              "process_isolation",
			Specification:     "Worker subprocess / OS sandbox isolation (#5/#7) confining exec/$ child process filesystem & memory.",
			CurrentContract:   "Post-v0.1; v0.1 runs in-process trusted JS with physical safety valves and fs/path guardrails (exec/$ child is NOT an OS sandbox).",
			ExcludedFromDenom: true,
		},
		{
			ID:                "DEF-05",
			Area:              "shared_daemon",
			Specification:     "Optional local shared daemon enabling cross-process live M:N attach to the same hot session.",
			CurrentContract:   "Post-v0.1; v0.1 embeds Host in each client process and shares named sessions across restarts via cold archive on disk.",
			ExcludedFromDenom: true,
		},
		{
			ID:                "DEF-06",
			Area:              "tui_multi_agent",
			Specification:     "TUI/GUI multi-agent collaboration (doro.new, doro.fork, @agent comment routing, #83).",
			CurrentContract:   "Post-v0.1 TUI/GUI specialization; MCP and ACP explicitly MUST NOT expose subagent capabilities (enforced as a current negative contract).",
			ExcludedFromDenom: true,
		},
		{
			ID:                "DEF-07",
			Area:              "gui_and_doro_code",
			Specification:     "Dedicated GUI client and per-session coding subcommand doro code (#57).",
			CurrentContract:   "Unscheduled post-v0.1.",
			ExcludedFromDenom: true,
		},
	}
}

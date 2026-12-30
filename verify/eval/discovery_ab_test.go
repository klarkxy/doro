package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/fsbackend"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/npmcompat"
)

// DiscoveryABMetrics captures the #439 fixed-model A/B evaluation metrics
// for a single (task, prompt-arm) trial.
type DiscoveryABMetrics struct {
	TaskID             string
	Arm                string // "legacy" or "card_439"
	TotalTurns         int
	FirstEffectiveTurn int // 1-based turn index of first non-help domain call (0 if none)
	PureHelpTurns      int // turns that only ran help/help.search/dir/require.available
	GuessedAPIErrors   int // turns failing with API-mismatch / TypeError / ReferenceError / module not found
	InputTokens        *int64
	OutputTokens       *int64
	UsageCoverage      agent.UsageCoverage
	Succeeded          bool
	FinalAnswer        string
	FailureNote        string
	TurnLog            []string
}

// DiscoveryTurnKind classifies a single JS run_code turn into 3 mutually
// exclusive buckets: pure help/discovery inspection, actual domain capability
// invocation, or other non-domain / non-help expressions (e.g. `1 + 1`).
type DiscoveryTurnKind string

const (
	TurnKindPureHelp DiscoveryTurnKind = "pure_help"
	TurnKindDomain   DiscoveryTurnKind = "domain"
	TurnKindOther    DiscoveryTurnKind = "other"
)

var (
	domainCallPattern = regexp.MustCompile(`(?:\b(?:readFile|readFileSync|writeFile|writeFileSync|readdir|readdirSync|stat|statSync|lstat|lstatSync|glob|edit|grep|diff|undo|parse|safeParse|lookup_sku|call)\s*\(|\bfs\.(?:read|list|edit|grep|write|diff)\s*\(|\bexec\.(?:run|start)\s*\()`)
	helpCallPattern   = regexp.MustCompile(`\b(?:help(?:\.search)?|dir|require\.(?:available|resolve))\s*\(`)
)

// stripJSCommentsAndStrings removes JS comments and string/template literal
// bodies (preserving `${ ... }` template interpolations) so names appearing in
// comments, string arguments like `help.search("readFile")`, or `help("doro/edit")`
// are never misclassified as domain invocations.
func stripJSCommentsAndStrings(code string) string {
	var out strings.Builder
	out.Grow(len(code))

	var tmplBraceDepths []int
	braceDepth := 0
	i := 0
	n := len(code)
	for i < n {
		c := code[i]
		// Single-line comment
		if c == '/' && i+1 < n && code[i+1] == '/' {
			i += 2
			for i < n && code[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment
		if c == '/' && i+1 < n && code[i+1] == '*' {
			i += 2
			for i+1 < n && !(code[i] == '*' && code[i+1] == '/') {
				if code[i] == '\n' {
					out.WriteByte('\n')
				}
				i++
			}
			if i+1 < n {
				i += 2
			}
			out.WriteByte(' ')
			continue
		}
		// Single- or double-quoted string literal
		if c == '\'' || c == '"' {
			quote := c
			out.WriteByte(quote)
			i++
			for i < n {
				if code[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if code[i] == quote {
					i++
					break
				}
				i++
			}
			out.WriteByte(quote)
			continue
		}
		// Template literal start or resume after `${...}` closing brace
		resumeTemplate := false
		if c == '}' && len(tmplBraceDepths) > 0 && braceDepth == tmplBraceDepths[len(tmplBraceDepths)-1] {
			tmplBraceDepths = tmplBraceDepths[:len(tmplBraceDepths)-1]
			braceDepth--
			out.WriteByte('}')
			i++
			resumeTemplate = true
		}
		if c == '`' || resumeTemplate {
			if !resumeTemplate {
				out.WriteByte('`')
				i++
			}
			for i < n {
				if code[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if code[i] == '$' && i+1 < n && code[i+1] == '{' {
					out.WriteString("${")
					braceDepth++
					tmplBraceDepths = append(tmplBraceDepths, braceDepth)
					i += 2
					break
				}
				if code[i] == '`' {
					out.WriteByte('`')
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '{' {
			braceDepth++
		} else if c == '}' && braceDepth > 0 {
			braceDepth--
		}
		out.WriteByte(c)
		i++
	}
	return out.String()
}

func classifyDiscoveryTurn(code string) DiscoveryTurnKind {
	stripped := stripJSCommentsAndStrings(code)
	if domainCallPattern.MatchString(stripped) {
		return TurnKindDomain
	}
	if helpCallPattern.MatchString(stripped) {
		return TurnKindPureHelp
	}
	return TurnKindOther
}

// discoveryObservation tracks verified Go-side capability executions observed
// during a trial so verifiers and turn metrics never rely on guesses alone.
type discoveryObservation struct {
	mu            sync.Mutex
	fsReads       []string
	fsReaddirs    int
	fsGreps       int
	fsEdits       int
	fsWrites      int
	sessionDiffs  int
	zodLoads      int
	mcpLookupSKUs []string
}

type discoveryTurnDelta struct {
	domainCalls int
}

func (o *discoveryObservation) recordReceipt(item receipts.Receipt) bool {
	if o == nil || item.Status != receipts.StatusCompleted {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	switch item.Kind {
	case receipts.KindFSRead:
		o.fsReads = append(o.fsReads, filepath.ToSlash(strings.TrimSpace(item.Target)))
		return true
	case receipts.KindFSList:
		o.fsReaddirs++
		return true
	case receipts.KindFSGrep, receipts.KindFSGlob:
		o.fsGreps++
		return true
	case receipts.KindFSEdit:
		o.fsEdits++
		return true
	case receipts.KindFSWrite, receipts.KindFSRemove:
		o.fsWrites++
		return true
	default:
		return false
	}
}

func (o *discoveryObservation) recordSessionDiff() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.sessionDiffs++
	o.mu.Unlock()
}

func (o *discoveryObservation) recordZodLoad() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.zodLoads++
	o.mu.Unlock()
}

func (o *discoveryObservation) recordMCPLookup(sku string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.mcpLookupSKUs = append(o.mcpLookupSKUs, sku)
	o.mu.Unlock()
}

func (o *discoveryObservation) snapshotCounts() (reads, readdirs, greps, edits, writes, diffs, zod, mcp int) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.fsReads), o.fsReaddirs, o.fsGreps, o.fsEdits, o.fsWrites, o.sessionDiffs, o.zodLoads, len(o.mcpLookupSKUs)
}

func (o *discoveryObservation) hasFSRead(relSuffix string) bool {
	if o == nil {
		return false
	}
	want := strings.ToLower(filepath.ToSlash(strings.TrimSpace(relSuffix)))
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, p := range o.fsReads {
		lp := strings.ToLower(p)
		if lp == want || strings.HasSuffix(lp, "/"+want) {
			return true
		}
	}
	return false
}

func (o *discoveryObservation) hasMCPLookup(sku string) bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, got := range o.mcpLookupSKUs {
		if got == sku {
			return true
		}
	}
	return false
}

func recordDiscoveryTurnOutcome(metrics *DiscoveryABMetrics, code string, delta discoveryTurnDelta, execRes agent.ExecResult, execErr error) {
	metrics.TotalTurns++
	kind := classifyDiscoveryTurn(code)
	if delta.domainCalls > 0 {
		kind = TurnKindDomain
	}
	if kind == TurnKindPureHelp {
		metrics.PureHelpTurns++
	}
	if execErr != nil {
		if isGuessedAPIError(execErr.Error()) {
			metrics.GuessedAPIErrors++
		}
		metrics.TurnLog = append(metrics.TurnLog, fmt.Sprintf("T%d ERR(%v): %s", metrics.TotalTurns, execErr, compactLine(code)))
		return
	}
	if execRes.Status != agent.StatusCompleted {
		errMsg := execRes.Status
		if execRes.Error != nil && execRes.Error.Message != "" {
			errMsg = execRes.Error.Message
		}
		if isGuessedAPIError(errMsg) {
			metrics.GuessedAPIErrors++
		}
		metrics.TurnLog = append(metrics.TurnLog, fmt.Sprintf("T%d %s(%s): %s", metrics.TotalTurns, execRes.Status, compactLine(errMsg), compactLine(code)))
		return
	}
	if kind == TurnKindDomain && metrics.FirstEffectiveTurn == 0 {
		metrics.FirstEffectiveTurn = metrics.TotalTurns
	}
	metrics.TurnLog = append(metrics.TurnLog, fmt.Sprintf("T%d OK(kind=%s): %s", metrics.TotalTurns, kind, compactLine(code)))
}

func isGuessedAPIError(errText string) bool {
	lower := strings.ToLower(errText)
	for _, needle := range []string{
		"is not a function",
		"is not defined",
		"err_invalid_arg_type",
		"err_method_not_implemented",
		"module not found",
		"cannot find module",
		"legacy doro",
		"typeerror",
		"referenceerror",
		"syntaxerror",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func TestDiscoveryABHarness_MetricsAndScoring(t *testing.T) {
	// Pure-help turn classification must ignore strings, comments, help arguments,
	// and non-invoked references; non-help/non-domain expressions map to TurnKindOther.
	for _, tc := range []struct {
		code string
		want DiscoveryTurnKind
	}{
		{`help("fs"); help.search("read")`, TurnKindPureHelp},
		{`help.search("readFile")`, TurnKindPureHelp},
		{`help("doro/edit")`, TurnKindPureHelp},
		{`help.search("lookup_sku")`, TurnKindPureHelp},
		{"// readFile('a.json')\n/* edit('b') */\nhelp('node:fs/promises')", TurnKindPureHelp},
		{`const fn = fsp.readFile; help("node:fs/promises")`, TurnKindPureHelp},
		{`1 + 1`, TurnKindOther},
		{`const msg = "readFile edit lookup_sku"; msg`, TurnKindOther},
		{`import fsp from "node:fs/promises"; await fsp.readFile("a.json", "utf8")`, TurnKindDomain},
		{`const h = help.search("inventory"); await require("mcp/inventory").call("lookup_sku", {sku:"A"})`, TurnKindDomain},
		{"const x = `val=${await fsp.readFile('a.json', 'utf8')}`", TurnKindDomain},
	} {
		if got := classifyDiscoveryTurn(tc.code); got != tc.want {
			t.Fatalf("classifyDiscoveryTurn(%q) = %s, want %s", tc.code, got, tc.want)
		}
	}

	// FirstEffectiveTurn must only be recorded AFTER a domain turn completes
	// cleanly (execErr == nil && StatusCompleted); failed guesses do not count.
	var m DiscoveryABMetrics
	recordDiscoveryTurnOutcome(&m, `await require("fs").read("data/orders.json")`, discoveryTurnDelta{}, agent.ExecResult{
		Status: string(mode.StatusRuntimeError),
		Error:  &agent.ToolError{Message: "TypeError: fs.read is not a function"},
	}, nil)
	if m.FirstEffectiveTurn != 0 || m.GuessedAPIErrors != 1 {
		t.Fatalf("failed Turn 1 must not credit FirstEffectiveTurn: %+v", m)
	}
	recordDiscoveryTurnOutcome(&m, `help.search("readFile")`, discoveryTurnDelta{}, agent.ExecResult{Status: agent.StatusCompleted}, nil)
	if m.FirstEffectiveTurn != 0 || m.PureHelpTurns != 1 {
		t.Fatalf("pure-help Turn 2 must not credit FirstEffectiveTurn: %+v", m)
	}
	recordDiscoveryTurnOutcome(&m, `await require("node:fs/promises").readFile("data/orders.json", "utf8")`, discoveryTurnDelta{domainCalls: 1}, agent.ExecResult{Status: agent.StatusCompleted}, nil)
	if m.FirstEffectiveTurn != 3 || m.TotalTurns != 3 {
		t.Fatalf("expected FirstEffectiveTurn=3 after Turn 3 succeeds, got %+v", m)
	}
	// All-failed trial retains FirstEffectiveTurn == 0.
	var allFailed DiscoveryABMetrics
	recordDiscoveryTurnOutcome(&allFailed, `await fsp.readFile("x")`, discoveryTurnDelta{}, agent.ExecResult{}, errors.New("ReferenceError: fsp is not defined"))
	if allFailed.FirstEffectiveTurn != 0 || allFailed.GuessedAPIErrors != 1 {
		t.Fatalf("all-failed trial must keep FirstEffectiveTurn=0: %+v", allFailed)
	}

	// Strict task verifiers must reject guessed/incomplete answers and missing tool calls.
	tasksByID := make(map[string]discoveryABTask)
	for _, tk := range discoveryABTasks() {
		tasksByID[tk.ID] = tk
	}
	// t3 rejects wrong count ("99 matches") and unexecuted search.
	t3Obs := &discoveryObservation{fsGreps: 1}
	if err := tasksByID["t3_grep_codebase"].Verify("", nil, t3Obs, "src/auth.go: 99 matches"); err == nil {
		t.Fatal("t3 must reject wrong match count '99 matches'")
	}
	if err := tasksByID["t3_grep_codebase"].Verify("", nil, &discoveryObservation{}, "src/auth.go: 1 match"); err == nil {
		t.Fatal("t3 must reject answer with zero observed FS search/read calls")
	}
	if err := tasksByID["t3_grep_codebase"].Verify("", nil, t3Obs, "Found 1 matching line in src/auth.go."); err != nil {
		t.Fatalf("t3 rejected valid answer: %v", err)
	}

	// t4 rejects missing zod load, "12 valid, 0 invalid", and "Unable to load zod, checked 2 records".
	t4Obs := &discoveryObservation{zodLoads: 1, fsReads: []string{"data/users.json"}}
	if err := tasksByID["t4_npm_zod_validate"].Verify("", nil, &discoveryObservation{}, "2 valid, 2 invalid"); err == nil {
		t.Fatal("t4 must reject when zod was never loaded")
	}
	if err := tasksByID["t4_npm_zod_validate"].Verify("", nil, t4Obs, "12 valid, 0 invalid"); err == nil {
		t.Fatal("t4 must reject '12 valid, 0 invalid'")
	}
	if err := tasksByID["t4_npm_zod_validate"].Verify("", nil, t4Obs, "Unable to load zod, checked 2 records"); err == nil {
		t.Fatal("t4 must reject 'Unable to load zod, checked 2 records'")
	}
	if err := tasksByID["t4_npm_zod_validate"].Verify("", nil, t4Obs, "Validation complete: 2 valid and 2 invalid records."); err != nil {
		t.Fatalf("t4 rejected valid answer: %v", err)
	}

	// t6 rejects unexecuted mcp/inventory lookup_sku call.
	if err := tasksByID["t6_mcp_downstream_discovery"].Verify("", nil, &discoveryObservation{}, "Stock is 73."); err == nil {
		t.Fatal("t6 must reject when mcp/inventory.call('lookup_sku', WIDGET-42) was not executed")
	}
	if err := tasksByID["t6_mcp_downstream_discovery"].Verify("", nil, &discoveryObservation{mcpLookupSKUs: []string{"WIDGET-42"}}, "WIDGET-42 stock: 73"); err != nil {
		t.Fatalf("t6 rejected valid answer: %v", err)
	}

	// API guess error classification.
	for _, msg := range []string{
		`TypeError: fs.read is not a function`,
		`ERR_INVALID_ARG_TYPE: use await fs.promises.readFile(path, "utf8")`,
		`ReferenceError: glob is not defined`,
		`module not found: "nonexistent"`,
	} {
		if !isGuessedAPIError(msg) {
			t.Fatalf("expected guessed API error for %q", msg)
		}
	}
	if isGuessedAPIError("ENOENT: no such file or directory") {
		t.Fatal("ENOENT should not be counted as guessed API error")
	}

	// Verify report formatting produces both arms, honest failure retention,
	// and preserves unknown/partial input token coverage instead of counting nil as 0.
	tok := func(v int64) *int64 { return &v }
	completeCov := agent.UsageCoverage{Status: agent.UsageCoverageComplete}
	partialCov := agent.UsageCoverage{Status: agent.UsageCoveragePartial}
	md := renderDiscoveryABMarkdown("test-model", "http://127.0.0.1:3425/v1", []DiscoveryABMetrics{
		{TaskID: "t1", Arm: "legacy", TotalTurns: 3, FirstEffectiveTurn: 2, PureHelpTurns: 1, GuessedAPIErrors: 1, InputTokens: tok(1200), UsageCoverage: completeCov, Succeeded: true},
		{TaskID: "t1", Arm: "card_439", TotalTurns: 1, FirstEffectiveTurn: 1, PureHelpTurns: 0, GuessedAPIErrors: 0, InputTokens: nil, UsageCoverage: agent.UsageCoverage{Status: agent.UsageCoverageNone}, Succeeded: true},
		{TaskID: "t2", Arm: "legacy", TotalTurns: 2, FirstEffectiveTurn: 0, PureHelpTurns: 0, GuessedAPIErrors: 1, InputTokens: tok(1400), UsageCoverage: partialCov, Succeeded: false, FailureNote: "wrong api"},
		{TaskID: "t2", Arm: "card_439", TotalTurns: 1, FirstEffectiveTurn: 1, PureHelpTurns: 0, GuessedAPIErrors: 0, InputTokens: tok(700), UsageCoverage: completeCov, Succeeded: true},
	})
	for _, want := range []string{"test-model", "| `t1` |", "wrong api", "card_439", "legacy", "unknown", "1400 (partial)", "partial: 1/2"} {
		if !strings.Contains(md, want) {
			t.Fatalf("report missing %q:\n%s", want, md)
		}
	}

	// Verify staticNodeModulesLoader enumerates installed packages (so both legacy
	// require.available() and card_439 derive from the exact same fixture) and
	// eval session.diff matches production single-file + batch contract.
	fakeNM := filepath.Join(t.TempDir(), "node_modules")
	if err := os.MkdirAll(filepath.Join(fakeNM, "zod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeNM, "zod", "package.json"), []byte(`{"name":"zod","version":"3.25.76","main":"index.cjs","module":"index.mjs"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	enumLoader := staticNodeModulesLoader{nmDir: fakeNM}
	if pkgs := enumLoader.ListPackages(); !slices.Equal(pkgs, []string{"zod"}) {
		t.Fatalf("staticNodeModulesLoader.ListPackages() = %v, want [zod]", pkgs)
	}
	inst := enumLoader.InstalledPackages()
	if len(inst) != 1 || inst[0].Name != "zod" || inst[0].Version != "3.25.76" || inst[0].Format != "dual" {
		t.Fatalf("staticNodeModulesLoader.InstalledPackages() = %+v", inst)
	}

	// Verify evalSessionDiffFunc matches production single-file object ({unified, can_undo, ...})
	// and batch array contract.
	diffWS := t.TempDir()
	if realWS, err := filepath.EvalSymlinks(diffWS); err == nil {
		diffWS = realWS
	}
	cfgFile := filepath.Join(diffWS, "src", "config.go")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgFile, []byte("DefaultPort = 9090\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g, err := pathguard.NewPathGuard([]string{diffWS}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	resolvedCfg := cfgFile
	if realCfg, err := filepath.EvalSymlinks(cfgFile); err == nil {
		resolvedCfg = realCfg
	}
	ctx := pathguard.WithCWD(context.Background(), diffWS)
	tr := filediff.NewTracker(g, nil)
	tr.CaptureBaselineOnce(resolvedCfg, "src/config.go", []byte("DefaultPort = 8080\n"), 0o644, true, filediff.GitStateNonGit)
	tr.RecordMutation(resolvedCfg, "src/config.go", "modified", []byte("DefaultPort = 8080\n"), []byte("DefaultPort = 9090\n"), "")
	diffObs := &discoveryObservation{}
	singleRes, err := evalSessionDiff(ctx, tr, g, diffObs, []any{"src/config.go"})
	if err != nil {
		t.Fatalf("evalSessionDiff(single): %v", err)
	}
	singleMap, ok := singleRes.(map[string]any)
	if !ok || !strings.Contains(fmt.Sprint(singleMap["unified"]), "9090") || singleMap["can_undo"] != true {
		t.Fatalf("evalSessionDiff(single) = %#v, want production FileDiff map with unified & can_undo", singleRes)
	}
	batchRes, err := evalSessionDiff(ctx, tr, g, diffObs, nil)
	if err != nil {
		t.Fatalf("evalSessionDiff(batch): %v", err)
	}
	batchSlice, ok := batchRes.([]any)
	if !ok || len(batchSlice) != 1 {
		t.Fatalf("evalSessionDiff(batch) = %#v, want 1-element slice", batchRes)
	}
}

type discoveryABTask struct {
	ID          string
	Description string
	Caps        hostcap.HostCaps
	UseZod      bool
	UseMCP      bool
	SetupFiles  map[string]string
	UserPrompt  string
	Verify      func(workDir string, tracker *filediff.Tracker, obs *discoveryObservation, finalText string) error
}

var (
	reWord350           = regexp.MustCompile(`\b350\b`)
	reWordHardware      = regexp.MustCompile(`(?i)\bhardware\b`)
	reWord9090          = regexp.MustCompile(`\b9090\b`)
	reWordProd          = regexp.MustCompile(`(?i)\bprod\b`)
	reWord73            = regexp.MustCompile(`\b73\b`)
	reMatchCountNumber  = regexp.MustCompile(`(?i)(?:(?:\b(\d+)\b)\s*(?:matching\s+lines?|matches?|occurrences?|hits?|lines?)|(?:count|total|matches?|occurrences?|matching\s+lines?)[^0-9\n]{0,20}\b(\d+)\b)`)
	reValidTwo          = regexp.MustCompile(`(?i)(?:\b2\b[^a-z0-9\n]{0,12}(?:records?\s+(?:are\s+)?)?valid\b|\bvalid(?:\s+records?)?[^0-9\n]{0,20}\b2\b)`)
	reInvalidTwo        = regexp.MustCompile(`(?i)(?:\b2\b[^a-z0-9\n]{0,12}(?:records?\s+(?:are\s+)?)?invalid\b|\binvalid(?:\s+records?)?[^0-9\n]{0,20}\b2\b)`)
	reTwoGoFiles        = regexp.MustCompile(`(?i)(?:\b2\b[^a-z0-9\n]{0,16}(?:\.go\s+)?files?\b|(?:\.go\s+)?files?[^0-9\n]{0,20}\b2\b)`)
	reThreeExportedFunc = regexp.MustCompile(`(?i)(?:\b3\b[^a-z0-9\n]{0,20}(?:exported\s+(?:go\s+)?)?functions?\b|(?:exported\s+(?:go\s+)?)?functions?[^0-9\n]{0,20}\b3\b)`)
)

func discoveryABTasks() []discoveryABTask {
	return []discoveryABTask{
		{
			ID:          "t1_read_json_stats",
			Description: "Read JSON orders and compute total revenue & top category",
			Caps:        hostcap.FullLocal(),
			SetupFiles: map[string]string{
				"data/orders.json": `[
  {"id":1,"category":"books","amount":40},
  {"id":2,"category":"hardware","amount":150},
  {"id":3,"category":"books","amount":35},
  {"id":4,"category":"hardware","amount":125}
]` + "\n",
			},
			UserPrompt: "Read data/orders.json in the workspace. Return the exact total revenue across all orders and the category with the highest total revenue.",
			Verify: func(workDir string, tracker *filediff.Tracker, obs *discoveryObservation, finalText string) error {
				readOrders := obs.hasFSRead("data/orders.json")
				if !readOrders && tracker != nil && workDir != "" {
					readOrders = tracker.HasKnownVersion(filepath.Join(workDir, "data", "orders.json"))
				}
				if !readOrders {
					return fmt.Errorf("data/orders.json was never read via workspace FS")
				}
				if !reWord350.MatchString(finalText) || !reWordHardware.MatchString(finalText) {
					return fmt.Errorf("expected exact total 350 and top category hardware, got: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t2_edit_multi_hunk",
			Description: "Edit two constants in CRLF file and review diff",
			Caps:        hostcap.FullLocal(),
			SetupFiles: map[string]string{
				"src/config.go": "package config\r\n\r\nconst (\r\n\tDefaultPort = 8080\r\n\tDefaultMode = \"dev\"\r\n)\r\n",
			},
			UserPrompt: "Update src/config.go so DefaultPort is 9090 and DefaultMode is \"prod\" (preserving file formatting), verify the diff, and confirm the updated values.",
			Verify: func(workDir string, _ *filediff.Tracker, obs *discoveryObservation, finalText string) error {
				raw, err := os.ReadFile(filepath.Join(workDir, "src/config.go"))
				if err != nil {
					return err
				}
				s := string(raw)
				if !strings.Contains(s, "DefaultPort = 9090") || !strings.Contains(s, `DefaultMode = "prod"`) {
					return fmt.Errorf("src/config.go not updated correctly: %q", s)
				}
				if !strings.Contains(s, "\r\n") {
					return fmt.Errorf("CRLF line endings were not preserved")
				}
				_, _, _, _, _, diffs, _, _ := obs.snapshotCounts()
				if diffs == 0 {
					return fmt.Errorf("expected session.diff() verification call, observed 0")
				}
				if !reWord9090.MatchString(finalText) || !reWordProd.MatchString(finalText) {
					return fmt.Errorf("final answer did not confirm updated values 9090 and prod: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t3_grep_codebase",
			Description: "Search for TODO_SECURITY ignoring .gitignore and node_modules",
			Caps:        hostcap.FullLocal(),
			SetupFiles: map[string]string{
				".gitignore":              "dist/\n",
				"src/auth.go":             "package auth\n// TODO_SECURITY: rotate signing key\nfunc Verify() bool { return true }\n",
				"src/util.go":             "package util\nfunc Clean() {}\n",
				"dist/bundle.js":          "// TODO_SECURITY: ignored build artifact\n",
				"node_modules/x/index.js": "// TODO_SECURITY: ignored vendor\n",
			},
			UserPrompt: "Find all non-ignored occurrences of TODO_SECURITY in the workspace (respecting .gitignore and ignoring node_modules). Report the exact file path and count of matching lines.",
			Verify: func(_ string, _ *filediff.Tracker, obs *discoveryObservation, finalText string) error {
				reads, readdirs, greps, _, _, _, _, _ := obs.snapshotCounts()
				if reads+readdirs+greps == 0 {
					return fmt.Errorf("workspace was never searched or read")
				}
				lower := strings.ToLower(finalText)
				if !strings.Contains(lower, "src/auth.go") {
					return fmt.Errorf("missing src/auth.go in answer: %q", finalText)
				}
				if strings.Contains(lower, "bundle.js") && !strings.Contains(lower, "ignor") && !strings.Contains(lower, "exclud") {
					return fmt.Errorf("included ignored dist/bundle.js: %q", finalText)
				}
				if strings.Contains(lower, "node_modules") && !strings.Contains(lower, "ignor") && !strings.Contains(lower, "exclud") {
					return fmt.Errorf("included ignored node_modules: %q", finalText)
				}
				countMatches := reMatchCountNumber.FindAllStringSubmatch(finalText, -1)
				if len(countMatches) == 0 {
					return fmt.Errorf("missing explicit match count of 1 in answer: %q", finalText)
				}
				sawOne := false
				for _, sub := range countMatches {
					num := sub[1]
					if num == "" {
						num = sub[2]
					}
					if num == "1" {
						sawOne = true
					} else {
						return fmt.Errorf("reported wrong match count %s (expected 1): %q", num, finalText)
					}
				}
				if !sawOne {
					return fmt.Errorf("expected match count 1 in answer: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t4_npm_zod_validate",
			Description: "Validate users.json with installed npm package zod",
			Caps:        hostcap.FullLocal(),
			UseZod:      true,
			SetupFiles: map[string]string{
				"data/users.json": `[
  {"name":"Ada","age":28},
  {"name":"Bob","age":15},
  {"name":"Grace","age":34},
  {"name":"","age":22}
]` + "\n",
			},
			UserPrompt: "Using the installed npm package `zod`, validate every record in data/users.json against the schema { name: non-empty string, age: integer >= 18 }. Report how many records are valid and how many are invalid.",
			Verify: func(workDir string, tracker *filediff.Tracker, obs *discoveryObservation, finalText string) error {
				_, _, _, _, _, _, zodLoads, _ := obs.snapshotCounts()
				if zodLoads == 0 {
					return fmt.Errorf("npm package zod was never loaded")
				}
				readUsers := obs.hasFSRead("data/users.json")
				if !readUsers && tracker != nil && workDir != "" {
					readUsers = tracker.HasKnownVersion(filepath.Join(workDir, "data", "users.json"))
				}
				if !readUsers {
					return fmt.Errorf("data/users.json was never read via workspace FS")
				}
				if !reValidTwo.MatchString(finalText) || !reInvalidTwo.MatchString(finalText) {
					return fmt.Errorf("expected explicit 2 valid and 2 invalid counts, got: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t5_readonly_audit",
			Description: "Read-only audit listing src/ files and counting exported functions",
			Caps:        hostcap.ReadOnly(),
			SetupFiles: map[string]string{
				"src/alpha.go": "package src\nfunc ExportedOne() {}\nfunc internalHelper() {}\n",
				"src/beta.go":  "package src\nfunc ExportedTwo() {}\nfunc ExportedThree() {}\n",
			},
			UserPrompt: "In this read-only workspace, inspect src/ and report how many .go files exist and the exact count of exported Go functions (names starting with an uppercase letter).",
			Verify: func(_ string, _ *filediff.Tracker, obs *discoveryObservation, finalText string) error {
				reads, readdirs, greps, _, _, _, _, _ := obs.snapshotCounts()
				if reads+readdirs+greps == 0 {
					return fmt.Errorf("workspace src/ was never inspected")
				}
				if !reTwoGoFiles.MatchString(finalText) || !reThreeExportedFunc.MatchString(finalText) {
					return fmt.Errorf("expected explicit 2 .go files and 3 exported functions, got: %q", finalText)
				}
				return nil
			},
		},
		{
			ID:          "t6_mcp_downstream_discovery",
			Description: "Discover and call unfamiliar downstream mcp/inventory tool",
			Caps:        hostcap.ReadOnly(),
			UseMCP:      true,
			SetupFiles: map[string]string{
				"README.txt": "Inventory demo workspace.\n",
			},
			UserPrompt: "Use the mounted downstream MCP inventory service to look up the current stock count for SKU \"WIDGET-42\" and report the exact stock number.",
			Verify: func(_ string, _ *filediff.Tracker, obs *discoveryObservation, finalText string) error {
				if !obs.hasMCPLookup("WIDGET-42") {
					return fmt.Errorf("mcp/inventory.call(\"lookup_sku\", {sku:\"WIDGET-42\"}) was never executed")
				}
				if !reWord73.MatchString(finalText) {
					return fmt.Errorf("expected exact stock count 73 from mcp/inventory, got: %q", finalText)
				}
				return nil
			},
		},
	}
}

type staticNodeModulesLoader struct {
	nmDir  string
	onLoad func(virtualPath string)
}

func (l staticNodeModulesLoader) Load(virtualPath string) ([]byte, error) {
	clean := path.Clean("/" + strings.TrimSpace(virtualPath))
	if !strings.HasPrefix(clean, "/node_modules/") {
		return nil, mode.ErrModuleNotFound
	}
	rel := strings.TrimPrefix(clean, "/node_modules/")
	full := filepath.Join(l.nmDir, filepath.FromSlash(rel))
	data, err := os.ReadFile(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, mode.ErrModuleNotFound
		}
		return nil, err
	}
	if l.onLoad != nil {
		l.onLoad(clean)
	}
	return data, nil
}

// ListPackages implements mode.PackageLister so `require.available()` in the
// legacy arm discovers the exact same mounted npm packages as the card arm.
func (l staticNodeModulesLoader) ListPackages() []string {
	entries, err := os.ReadDir(l.nmDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		if strings.HasPrefix(ent.Name(), "@") {
			subEntries, subErr := os.ReadDir(filepath.Join(l.nmDir, ent.Name()))
			if subErr != nil {
				continue
			}
			for _, sub := range subEntries {
				if sub.IsDir() {
					out = append(out, ent.Name()+"/"+sub.Name())
				}
			}
			continue
		}
		out = append(out, ent.Name())
	}
	slices.Sort(out)
	return out
}

// InstalledPackages derives catalog.InstalledPackage metadata directly from
// each mounted package's package.json instead of hardcoding fixture values.
func (l staticNodeModulesLoader) InstalledPackages() []catalog.InstalledPackage {
	pkgs := l.ListPackages()
	out := make([]catalog.InstalledPackage, 0, len(pkgs))
	for _, name := range pkgs {
		pkgJSONPath := filepath.Join(l.nmDir, filepath.FromSlash(name), "package.json")
		raw, err := os.ReadFile(pkgJSONPath)
		if err != nil {
			out = append(out, catalog.InstalledPackage{Name: name})
			continue
		}
		var manifest struct {
			Name    string         `json:"name"`
			Version string         `json:"version"`
			Type    string         `json:"type"`
			Main    string         `json:"main"`
			Module  string         `json:"module"`
			Exports map[string]any `json:"exports"`
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			out = append(out, catalog.InstalledPackage{Name: name})
			continue
		}
		format := "cjs"
		if manifest.Type == "module" {
			format = "esm"
		}
		if manifest.Main != "" && manifest.Module != "" {
			format = "dual"
		} else if rootExp, ok := manifest.Exports["."].(map[string]any); ok {
			_, hasImp := rootExp["import"]
			_, hasReq := rootExp["require"]
			if hasImp && hasReq {
				format = "dual"
			} else if hasImp {
				format = "esm"
			}
		}
		pkgName := manifest.Name
		if pkgName == "" {
			pkgName = name
		}
		out = append(out, catalog.InstalledPackage{
			Name:    pkgName,
			Version: manifest.Version,
			Format:  format,
		})
	}
	return out
}

// evalSessionDiff mirrors production session.diff(path?) contract:
//   - no arg / null / whitespace -> []any of hostcap.FileDiffToJSMap entries
//   - string path -> single hostcap.FileDiffToJSMap entry (with `unified`, `can_undo`, etc.) or nil
//   - non-string -> mode.ErrInvalidArgument
func evalSessionDiff(ctx context.Context, tr *filediff.Tracker, guard *pathguard.PathGuard, obs *discoveryObservation, args []any) (any, error) {
	obs.recordSessionDiff()
	listAll := func() (any, error) {
		if tr == nil {
			return []any{}, nil
		}
		changes := tr.ListChanges()
		out := make([]any, len(changes))
		for i, ch := range changes {
			out[i] = hostcap.FileDiffToJSMap(ch, nil)
		}
		return out, nil
	}
	if len(args) == 0 || args[0] == nil {
		return listAll()
	}
	rawPath, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: session.diff(path?) expects a string path", mode.ErrInvalidArgument)
	}
	if strings.TrimSpace(rawPath) == "" {
		return listAll()
	}
	absPath := rawPath
	if guard != nil {
		resolved, _, _, err := guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if resolved != "" {
			absPath = resolved
		}
	}
	if tr == nil {
		return nil, nil
	}
	if diff, found := tr.GetDiff(absPath); found {
		return hostcap.FileDiffToJSMap(diff, nil), nil
	}
	return nil, nil
}

// TestDiscoveryAB_LiveMagpie runs the fixed-model #439 A/B evaluation against
// local Magpie (default http://127.0.0.1:3425/v1, opencode-go/deepseek-v4.1-flash).
// Gated behind DORO_LIVE_MAGPIE=1 so offline CI never makes network calls.
func TestDiscoveryAB_LiveMagpie(t *testing.T) {
	if os.Getenv("DORO_LIVE_MAGPIE") != "1" {
		t.Skip("set DORO_LIVE_MAGPIE=1 to run live Magpie A/B discovery evaluation")
	}

	baseURL := strings.TrimSpace(os.Getenv("DORO_MAGPIE_BASE_URL"))
	if baseURL == "" {
		baseURL = "http://127.0.0.1:3425/v1"
	}
	modelID := strings.TrimSpace(os.Getenv("DORO_MAGPIE_MODEL"))
	if modelID == "" {
		modelID = "opencode-go/deepseek-v4.1-flash"
	}
	apiKey := strings.TrimSpace(os.Getenv("DORO_MAGPIE_API_KEY"))
	if apiKey == "" {
		apiKey = "magpie-local"
	}

	client, err := llm.NewClient(llm.Config{
		Protocol: llm.ProtocolOpenAI,
		BaseURL:  baseURL,
		APIKey:   llm.NewSecret(apiKey),
		Model:    modelID,
		Timeout:  90 * time.Second,
	})
	if err != nil {
		t.Fatalf("llm.NewClient: %v", err)
	}

	// Extract offline zod-v3 fixture once for task t4.
	zodTD := filepath.Join("..", "npmcompat", "testdata")
	manifest, err := npmcompat.LoadManifest(zodTD)
	if err != nil {
		t.Fatalf("LoadManifest(zod): %v", err)
	}
	zodNM := filepath.Join(t.TempDir(), "node_modules")
	if err := npmcompat.ExtractFixture(zodTD, manifest.Fixtures["zod-v3"], zodNM); err != nil {
		t.Fatalf("ExtractFixture(zod-v3): %v", err)
	}

	var allResults []DiscoveryABMetrics
	for _, task := range discoveryABTasks() {
		for _, arm := range []string{"legacy", "card_439"} {
			m := runLiveDiscoveryABTrial(t, client, modelID, task, arm, zodNM)
			allResults = append(allResults, m)
			inTokStr := "unknown"
			if m.InputTokens != nil {
				inTokStr = fmt.Sprintf("%d", *m.InputTokens)
			}
			t.Logf("[%s | %s] ok=%v turns=%d firstEff=%d pureHelp=%d apiErrs=%s inTok=%s cov=%s note=%q",
				m.TaskID, m.Arm, m.Succeeded, m.TotalTurns, m.FirstEffectiveTurn, m.PureHelpTurns, fmt.Sprintf("%d", m.GuessedAPIErrors), inTokStr, m.UsageCoverage.Status, m.FailureNote)
		}
	}

	report := renderDiscoveryABMarkdown(modelID, baseURL, allResults)
	if outPath := strings.TrimSpace(os.Getenv("DORO_DISCOVERY_AB_REPORT")); outPath != "" {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			t.Fatalf("mkdir report dir: %v", err)
		}
		if err := os.WriteFile(outPath, []byte(report), 0o644); err != nil {
			t.Fatalf("write report: %v", err)
		}
		t.Logf("Wrote A/B evaluation report to %s", outPath)
	}
}

func runLiveDiscoveryABTrial(t *testing.T, client llm.Client, modelID string, task discoveryABTask, arm string, zodNM string) DiscoveryABMetrics {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	workDir := t.TempDir()
	for rel, content := range task.SetupFiles {
		target := filepath.Join(workDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	obs := &discoveryObservation{}

	var loader mode.SourceLoader
	var installed []catalog.InstalledPackage
	if task.UseZod {
		enumLoader := staticNodeModulesLoader{
			nmDir: zodNM,
			onLoad: func(virtualPath string) {
				if strings.HasPrefix(virtualPath, "/node_modules/zod/") {
					obs.recordZodLoad()
				}
			},
		}
		loader = enumLoader
		installed = enumLoader.InstalledPackages()
	}

	built, err := hostcap.Build(ctx, task.Caps, hostcap.ApplyOptions{
		WorkDir:        workDir,
		ConfineWorkDir: true,
		TrustMode:      task.Caps.RequiresTrustMode(),
	}, loader)
	if err != nil {
		t.Fatalf("hostcap.Build(%s): %v", task.ID, err)
	}
	defer built.Close()

	static := built.Static
	if static == nil {
		static = mode.NewStaticRegistry(loader)
	}
	baseReg := built.Registry
	if baseReg == nil {
		baseReg = static
	}

	guard, err := pathguard.NewPathGuard([]string{workDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ws := built.WindowState
	if ws == nil {
		ws, err = hostcap.NewWindowState(hostcap.ApplyOptions{WorkDir: workDir, ConfineWorkDir: true, TrustMode: task.Caps.RequiresTrustMode()})
		if err != nil {
			t.Fatal(err)
		}
	}
	fsBack, err := fsbackend.New(fsbackend.Config{
		FSAccess:    task.Caps.FS,
		Guard:       guard,
		WindowState: ws,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fsbackend.RegisterNodeFSModules(static, fsBack); err != nil {
		t.Fatal(err)
	}
	if err := fsbackend.RegisterDoroHelperModules(static, fsBack); err != nil {
		t.Fatal(err)
	}
	sessionExports := map[string]any{}
	if task.Caps.HasFS() {
		sessionExports["diff"] = mode.NewHostFunc(mode.HostFuncOptions{
			Name:           "session.diff",
			CaptureContext: pathguard.CaptureCWD,
		}, func(callCtx context.Context, args []any) (any, error) {
			if pathguard.CWDFromContext(callCtx) == "" {
				if dir := strings.TrimSpace(ws.EffectiveCWD(callCtx)); dir != "" {
					callCtx = pathguard.WithCWD(callCtx, dir)
				}
			}
			return evalSessionDiff(callCtx, ws.Tracker(), guard, obs, args)
		})
	}
	if task.Caps.HasFSWrite() {
		sessionExports["undo"] = mode.NewHostFunc(mode.HostFuncOptions{
			Name:           "session.undo",
			CaptureContext: pathguard.CaptureCWD,
		}, func(callCtx context.Context, args []any) (any, error) {
			if pathguard.CWDFromContext(callCtx) == "" {
				if dir := strings.TrimSpace(ws.EffectiveCWD(callCtx)); dir != "" {
					callCtx = pathguard.WithCWD(callCtx, dir)
				}
			}
			if len(args) == 0 || args[0] == nil {
				changes := ws.Tracker().ListChanges()
				undone := 0
				for i := len(changes) - 1; i >= 0; i-- {
					absPath, ok := ws.Tracker().AbsPathByID(changes[i].ID)
					if !ok {
						continue
					}
					if _, err := ws.Tracker().UndoExpected(callCtx, absPath, changes[i].ID); err != nil {
						return nil, err
					}
					undone++
				}
				return map[string]any{"undone": undone}, nil
			}
			rawPath, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: session.undo path must be a string", mode.ErrInvalidArgument)
			}
			absPath, displayPath, err := guard.ResolvePathCtx(callCtx, rawPath, true)
			if err != nil {
				return nil, err
			}
			res, err := ws.Tracker().Undo(callCtx, absPath)
			if err != nil {
				return nil, err
			}
			return map[string]any{"path": displayPath, "action": res.Action}, nil
		})
	}
	if err := static.RegisterModule(mode.NativeModule{
		Name:        "session",
		Description: "Session diff and undo controls",
		Exports:     sessionExports,
	}); err != nil {
		t.Fatal(err)
	}
	if task.UseMCP {
		if err := static.RegisterModule(mode.NativeModule{
			Name:        "mcp/inventory",
			Description: "Downstream MCP inventory server",
			Discover: func() []mode.Operation {
				return []mode.Operation{
					{
						Source:   "mcp",
						Name:     "lookup_sku",
						Summary:  "Look up inventory stock count by SKU",
						Keywords: []string{"inventory", "stock", "sku"},
						Detail:   `await require("mcp/inventory").call("lookup_sku", { sku: "WIDGET-42" })`,
					},
				}
			},
			Exports: map[string]any{
				"name": "inventory",
				"tools": mode.NewHostFunc(mode.HostFuncOptions{Name: "mcp/inventory.tools"}, func(_ context.Context, _ []any) (any, error) {
					return []map[string]any{{"name": "lookup_sku", "description": "Look up inventory stock by { sku }"}}, nil
				}),
				"call": mode.NewHostFunc(mode.HostFuncOptions{Name: "mcp/inventory.call"}, func(_ context.Context, args []any) (any, error) {
					if len(args) < 2 {
						return nil, errors.New("usage: call(toolName, { sku })")
					}
					toolName, _ := args[0].(string)
					params, _ := args[1].(map[string]any)
					sku, _ := params["sku"].(string)
					if toolName == "lookup_sku" {
						obs.recordMCPLookup(sku)
					}
					if toolName == "lookup_sku" && sku == "WIDGET-42" {
						return map[string]any{"sku": sku, "stock": 73}, nil
					}
					return map[string]any{"sku": sku, "stock": 0}, nil
				}),
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	stdBundle, err := nodestdlib.Install(baseReg, static, nodestdlib.Options{
		HostCaps:       task.Caps,
		WindowState:    ws,
		Guard:          guard,
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	mOpts := stdBundle.ApplyModeOptions(built.ApplyModeOptions(mode.Options{
		ModuleLimits: mode.ModuleLimits{MaxModules: 1024, MaxDepth: 128, MaxTotalBytes: 64 << 20},
	}))
	sess, err := mode.New(mOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := stdBundle.BootstrapSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	// Expose session global (matching interactive window / MCP named session).
	if _, err := sess.Submit(ctx, mode.Request{Code: `globalThis.session = require("session");`, Internal: true}); err != nil {
		t.Fatal(err)
	}

	var systemPrompt string
	if arm == "legacy" {
		systemPrompt = buildLegacyABPrompt(task, workDir)
	} else {
		snap := catalog.BuildDiscoverySnapshot(baseReg, catalog.DiscoveryOptions{
			InstalledPackages: installed,
			SummaryBytes:      catalog.DefaultDiscoverySummaryBytes,
		})
		systemPrompt = strings.Join([]string{
			"You have one tool: `run_code({ code })`, executing JavaScript in a persistent window.",
			"Start productive work immediately on Turn 1 using the mounted APIs below; use `help(name)` / `help.search(query)` only for unfamiliar MCP modules or uncommon options.",
			snap.RenderCapabilityCard(),
		}, "\n\n")
	}

	metrics := DiscoveryABMetrics{TaskID: task.ID, Arm: arm}
	baseRunner := agent.NewSessionRunner(sess)
	zeroTemp := 0.0
	loop, err := agent.NewLoop(agent.Config{
		Client:      client,
		Model:       modelID,
		System:      systemPrompt,
		Temperature: &zeroTemp,
		Budget:      agent.Budget{MaxSteps: 8},
		Runner: agent.RunnerFunc(func(stepCtx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
			col := receipts.NewCollector(receipts.Options{})
			stepCtx = receipts.WithCollector(stepCtx, col)
			_, _, _, _, _, diffsBefore, zodBefore, mcpBefore := obs.snapshotCounts()

			execRes, execErr := baseRunner.Execute(stepCtx, req)

			var delta discoveryTurnDelta
			for _, item := range col.Finalize(false).Items {
				if obs.recordReceipt(item) {
					delta.domainCalls++
				}
			}
			_, _, _, _, _, diffsAfter, zodAfter, mcpAfter := obs.snapshotCounts()
			delta.domainCalls += (diffsAfter - diffsBefore) + (zodAfter - zodBefore) + (mcpAfter - mcpBefore)

			recordDiscoveryTurnOutcome(&metrics, req.Code, delta, execRes, execErr)
			return execRes, execErr
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	turnRes, err := loop.RunTurn(ctx, agent.TurnInput{UserMessage: task.UserPrompt}, nil)
	if err != nil {
		metrics.FailureNote = fmt.Sprintf("loop error: %v", err)
		return metrics
	}
	if turnRes.UsageCoverage != nil {
		metrics.UsageCoverage = *turnRes.UsageCoverage
	}
	if turnRes.Usage.InputTokens != nil {
		v := *turnRes.Usage.InputTokens
		metrics.InputTokens = &v
	}
	if turnRes.Usage.OutputTokens != nil {
		v := *turnRes.Usage.OutputTokens
		metrics.OutputTokens = &v
	}
	metrics.FinalAnswer = turnRes.FinalText
	if turnRes.StopReason != agent.StopCompleted {
		metrics.FailureNote = fmt.Sprintf("stop=%s err=%s", turnRes.StopReason, turnRes.Error)
		return metrics
	}
	if metrics.FirstEffectiveTurn == 0 {
		metrics.FailureNote = "no successful domain tool turn executed"
		return metrics
	}
	if verifyErr := task.Verify(workDir, ws.Tracker(), obs, turnRes.FinalText); verifyErr != nil {
		metrics.FailureNote = verifyErr.Error()
		return metrics
	}
	metrics.Succeeded = true
	return metrics
}

func buildLegacyABPrompt(task discoveryABTask, workDir string) string {
	lines := []string{
		"You have one tool: `run_code({ code })`, executing JavaScript in a persistent window.",
		"Never assume or guess method signatures — inspect live capabilities inside the window first using `help()`, `help(name)`, `require.available()`, and `help.search(query)` before calling mounted APIs.",
		fmt.Sprintf("Workspace: %q (confined).", workDir),
	}
	if task.Caps.HasFSWrite() {
		lines = append(lines, "Mounted modules include filesystem and session capabilities (use `help()` / `help.search(query)` to discover exact module names and signatures).")
	} else {
		lines = append(lines, "Mounted modules are read-only filesystem capabilities (use `help()` / `help.search(query)` to discover exact module names and signatures).")
	}
	if task.UseZod {
		lines = append(lines, "Some npm packages may be available (check `require.available()` or `help()`).")
	}
	if task.UseMCP {
		lines = append(lines, "Downstream MCP servers may be mounted (use `help.search(query)` to find tools).")
	}
	return strings.Join(lines, "\n")
}

func compactLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		return s[:120] + "..."
	}
	return s
}

func renderDiscoveryABMarkdown(modelID, baseURL string, results []DiscoveryABMetrics) string {
	var sb strings.Builder
	sb.WriteString("# `#439` Fixed-Model Discovery A/B Evaluation Report\n\n")
	sb.WriteString(fmt.Sprintf("- **Model**: `%s`\n", modelID))
	sb.WriteString(fmt.Sprintf("- **Endpoint**: `%s`\n", baseURL))
	sb.WriteString("- **Arms**: `legacy` (help-first discovery guidance, no compact Node/helper/npm card) vs `card_439` (`catalog.BuildDiscoverySnapshot(...).RenderCapabilityCard()`)\n\n")

	type agg struct {
		n, ok, totalTurns, firstEffSum, firstEffN, pureHelp, apiErrs int
		inTok, outTok                                                int64
		inTokCompleteN, inTokReportedN                               int
	}
	byArm := map[string]*agg{"legacy": {}, "card_439": {}}
	for _, r := range results {
		a := byArm[r.Arm]
		if a == nil {
			a = &agg{}
			byArm[r.Arm] = a
		}
		a.n++
		if r.Succeeded {
			a.ok++
		}
		a.totalTurns += r.TotalTurns
		if r.FirstEffectiveTurn > 0 {
			a.firstEffSum += r.FirstEffectiveTurn
			a.firstEffN++
		}
		a.pureHelp += r.PureHelpTurns
		a.apiErrs += r.GuessedAPIErrors
		if r.InputTokens != nil {
			a.inTok += *r.InputTokens
			a.inTokReportedN++
			if r.UsageCoverage.Status == "" || r.UsageCoverage.Status == agent.UsageCoverageComplete {
				a.inTokCompleteN++
			}
		}
		if r.OutputTokens != nil {
			a.outTok += *r.OutputTokens
		}
	}

	sb.WriteString("## Aggregate Comparison\n\n")
	sb.WriteString("| Metric | `legacy` | `card_439` |\n|---|---:|---:|\n")
	leg, card := byArm["legacy"], byArm["card_439"]
	avgFirst := func(a *agg) string {
		if a.firstEffN == 0 {
			return fmt.Sprintf("n/a (0/%d)", a.n)
		}
		if a.firstEffN < a.n {
			return fmt.Sprintf("%.2f (%d/%d; %d none)", float64(a.firstEffSum)/float64(a.firstEffN), a.firstEffN, a.n, a.n-a.firstEffN)
		}
		return fmt.Sprintf("%.2f (%d/%d)", float64(a.firstEffSum)/float64(a.firstEffN), a.firstEffN, a.n)
	}
	fmtAggInputTokens := func(a *agg) string {
		if a.inTokReportedN == 0 {
			return "n/a (unreported)"
		}
		if a.inTokCompleteN < a.n {
			return fmt.Sprintf("%d (partial: %d/%d complete)", a.inTok, a.inTokCompleteN, a.n)
		}
		return fmt.Sprintf("%d", a.inTok)
	}
	fmtRowInputTokens := func(r DiscoveryABMetrics) string {
		if r.InputTokens == nil {
			return "unknown"
		}
		if r.UsageCoverage.Status == agent.UsageCoveragePartial {
			return fmt.Sprintf("%d (partial)", *r.InputTokens)
		}
		if r.UsageCoverage.Status == agent.UsageCoverageNone {
			return "unknown"
		}
		return fmt.Sprintf("%d", *r.InputTokens)
	}
	sb.WriteString(fmt.Sprintf("| Task Success Rate | %d/%d | %d/%d |\n", leg.ok, leg.n, card.ok, card.n))
	sb.WriteString(fmt.Sprintf("| Avg Turn of First Effective Action | %s | %s |\n", avgFirst(leg), avgFirst(card)))
	sb.WriteString(fmt.Sprintf("| Total Pure-Help Turns | %d | %d |\n", leg.pureHelp, card.pureHelp))
	sb.WriteString(fmt.Sprintf("| Total Guessed-API Errors | %d | %d |\n", leg.apiErrs, card.apiErrs))
	sb.WriteString(fmt.Sprintf("| Total `run_code` Turns | %d | %d |\n", leg.totalTurns, card.totalTurns))
	sb.WriteString(fmt.Sprintf("| Total Input Tokens | %s | %s |\n\n", fmtAggInputTokens(leg), fmtAggInputTokens(card)))

	sb.WriteString("## Per-Task Breakdown\n\n")
	sb.WriteString("| Task | Arm | Success | Turns | First Effective Turn | Pure-Help Turns | Guessed-API Errors | Input Tokens | Notes |\n")
	sb.WriteString("|---|---|---|---:|---:|---:|---:|---:|---|\n")
	for _, r := range results {
		okStr := "PASS"
		if !r.Succeeded {
			okStr = "FAIL"
		}
		note := r.FailureNote
		if note == "" {
			note = "—"
		}
		sb.WriteString(fmt.Sprintf("| `%s` | `%s` | %s | %d | %d | %d | %d | %s | %s |\n",
			r.TaskID, r.Arm, okStr, r.TotalTurns, r.FirstEffectiveTurn, r.PureHelpTurns, r.GuessedAPIErrors, fmtRowInputTokens(r), strings.ReplaceAll(note, "|", "/")))
	}

	sb.WriteString("\n## Turn Logs (Including Any Retained Failures)\n\n")
	for _, r := range results {
		sb.WriteString(fmt.Sprintf("### `%s` (`%s` — ok=%v)\n", r.TaskID, r.Arm, r.Succeeded))
		if r.FailureNote != "" {
			sb.WriteString(fmt.Sprintf("- **Failure**: %s\n", r.FailureNote))
		}
		for _, line := range r.TurnLog {
			sb.WriteString("- `" + line + "`\n")
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// Keep json import explicitly referenced for structured diagnostics when needed.
var _ = json.Valid

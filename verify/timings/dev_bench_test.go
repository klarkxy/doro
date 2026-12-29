package timings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/mcpserver"
)

type devPercentileDist struct {
	N   int   `json:"n"`
	P50 int64 `json:"p50"`
	P95 int64 `json:"p95"`
}

func summarizeP50P95(values []int64) devPercentileDist {
	cp := slices.Clone(values)
	slices.Sort(cp)
	n := len(cp)
	if n == 0 {
		return devPercentileDist{}
	}
	p50Idx := (n - 1) / 2
	p95Idx := (95*n - 1) / 100
	if p95Idx >= n {
		p95Idx = n - 1
	}
	return devPercentileDist{
		N:   n,
		P50: cp[p50Idx],
		P95: cp[p95Idx],
	}
}

type devBenchReport struct {
	Environment map[string]any                          `json:"environment"`
	Unavailable []string                                `json:"unavailable"`
	Scenarios   map[string]map[string]devPercentileDist `json:"scenarios"`
}

func TestProfileOperationAllowlistExpanded(t *testing.T) {
	allowed := []string{
		"fs.read", "fs.write", "fs.edit", "fs.remove", "fs.list", "fs.grep", "fs.glob", "fs.stat",
		"exec.run", "exec.start", "exec.stop", "exec.restart", "mcp.call",
	}
	for _, opName := range allowed {
		line := fmt.Sprintf(
			`{"pid":7,"mode":"mcp","session_id":"s","status":"completed","duration_ms":5,"profile":{"lookup_us":10,"active_us":200,"operations":{%q:{"calls":1,"total_us":50,"max_us":50}}}}`+"\n",
			opName,
		)
		m := &Call{ID: "op-" + opName, sessionID: "s", Status: "completed", logEnd: int64(len(line))}
		if err := join(strings.NewReader(line), 7, map[string]*Call{m.ID: m}); err != nil {
			t.Fatalf("expected allowed operation %q to pass profile validation: %v", opName, err)
		}
		if m.Debug == nil || m.Debug.Operations[opName].Calls != 1 {
			t.Fatalf("missing parsed operation %q in Debug.Operations: %+v", opName, m.Debug)
		}
	}

	// Unknown / disallowed operations must still be rejected.
	badLine := `{"pid":7,"mode":"mcp","session_id":"s","status":"completed","duration_ms":5,"profile":{"lookup_us":10,"active_us":200,"operations":{"net.fetch":{"calls":1,"total_us":50,"max_us":50}}}}` + "\n"
	badCall := &Call{ID: "bad", sessionID: "s", Status: "completed", logEnd: int64(len(badLine))}
	if err := join(strings.NewReader(badLine), 7, map[string]*Call{"bad": badCall}); err == nil {
		t.Fatal("expected unknown operation net.fetch to be rejected")
	}
}

// TestDevTimingProfileAndBench measures #419 development latency profiles across
// cold start, named-window reuse, archive wake, and repeated small calls on a
// real -tags debug doro binary, verifying observable vs inseparable stage
// attribution and zero leakage of raw source code, file bodies, or secrets.
func TestDevTimingProfileAndBench(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and measures real doro executable")
	}

	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	binPath := filepath.Join(t.TempDir(), "doro-debug"+ext)
	build := exec.CommandContext(t.Context(), "go", "build", "-tags", "debug", "-o", binPath, ".")
	build.Dir = "../.."
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build -tags debug: %v\n%s", err, string(out))
	}

	bin, err := inspectBinary(binPath)
	if err != nil {
		t.Fatalf("inspectBinary: %v", err)
	}

	const (
		trials          = 3
		smallCallsCount = 5
		synthSecret     = "doro-synth-timing-secret-44332211"
		rawBodyMarker   = "UNIQUE_FILE_BODY_MARKER_DO_NOT_RECORD"
		rawCodeMarker   = "UNIQUE_JS_SOURCE_MARKER_DO_NOT_RECORD"
	)

	buckets := map[string]map[string][]int64{
		"cold_start":        {},
		"named_reuse":       {},
		"archive_wake":      {},
		"repeated_small_5x": {},
	}
	addMetric := func(scenario, metric string, val int64) {
		buckets[scenario][metric] = append(buckets[scenario][metric], val)
	}

	for rep := 1; rep <= trials; rep++ {
		dir := t.TempDir()
		work := filepath.Join(dir, "work")
		if err := os.MkdirAll(work, 0o700); err != nil {
			t.Fatalf("mkdir work: %v", err)
		}
		if err := os.WriteFile(filepath.Join(work, "sample.txt"), []byte(rawBodyMarker+"\n"+synthSecret+"\n"), 0o600); err != nil {
			t.Fatalf("write sample.txt: %v", err)
		}

		session := fmt.Sprintf("dev-bench-%d", rep)
		var sessionID string

		// Server instance 1: cold_start -> named_reuse -> repeated_small_5x.
		// Capture *Call pointers so post-join Debug observations can be verified
		// after withServer closes stdin and reconciles debug.jsonl.
		var coldCall, reuseCall *Call
		var coldStartupUS int64
		var smallCalls []*Call
		err := withServer(t.Context(), bin, dir, true, func(c *client) error {
			coldStartupUS = c.startupUS
			// 1. Cold start (process startup + first named-window turn with fs.read).
			coldCode := fmt.Sprintf(`/* %s */ const s = (await require("fs").read("sample.txt")).content; globalThis.counter = 1; s.length`, rawCodeMarker)
			mCold, outCold, err := c.call(fmt.Sprintf("cold-%d", rep), mcpserver.RunCodeInput{Session: session, Code: coldCode}, nil)
			if err != nil {
				return fmt.Errorf("cold call: %w", err)
			}
			if outCold.Status != "completed" || outCold.VMGeneration != 1 || outCold.TurnSeq != 1 {
				return fmt.Errorf("unexpected cold output: %+v", outCold)
			}
			coldCall = mCold
			sessionID = outCold.SessionID

			// 2. Named-window reuse (reads persistent JS state without VM rebuild).
			mReuse, outReuse, err := c.call(fmt.Sprintf("reuse-%d", rep), mcpserver.RunCodeInput{Session: session, Code: `globalThis.counter += 1; globalThis.counter`}, nil)
			if err != nil {
				return fmt.Errorf("reuse call: %w", err)
			}
			if outReuse.Status != "completed" || outReuse.SessionID != sessionID || outReuse.VMGeneration != 1 || outReuse.TurnSeq != 2 || outReuse.Result != float64(2) {
				return fmt.Errorf("unexpected reuse output: %+v", outReuse)
			}
			reuseCall = mReuse

			// 3. Repeated small calls (5 sequential turns in the same named window).
			for i := 1; i <= smallCallsCount; i++ {
				mSmall, outSmall, err := c.call(fmt.Sprintf("small-%d-%d", rep, i), mcpserver.RunCodeInput{
					Session: session,
					Code:    `const f = await require("fs").read("sample.txt"); globalThis.counter += 1; f.bytes`,
				}, nil)
				if err != nil {
					return fmt.Errorf("small call %d: %w", i, err)
				}
				if outSmall.Status != "completed" || outSmall.SessionID != sessionID || outSmall.VMGeneration != 1 {
					return fmt.Errorf("unexpected small call %d output: %+v", i, outSmall)
				}
				smallCalls = append(smallCalls, mSmall)
			}
			// Inspect actual debug.jsonl on disk before withServer deletes it:
			// private debuglog records JS "code" for -tags debug diagnostics,
			// but must NEVER capture raw file bodies or secrets read via fs.read.
			rawLog, err := os.ReadFile(filepath.Join(dir, "debug.jsonl"))
			if err != nil {
				return fmt.Errorf("read server 1 debug.jsonl: %w", err)
			}
			if len(rawLog) == 0 {
				return fmt.Errorf("server 1 debug.jsonl unexpectedly empty")
			}
			for _, forbidden := range []string{synthSecret, rawBodyMarker} {
				if bytes.Contains(rawLog, []byte(forbidden)) {
					return fmt.Errorf("server 1 debug.jsonl leaked forbidden marker %q", forbidden)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("trial %d server 1: %v", rep, err)
		}

		// Server instance 2: two-beat archive wake on the persisted named session.
		var wakeBeat1, wakeBeat2 *Call
		var wakeStartupUS int64
		err = withServer(t.Context(), bin, dir, true, func(c *client) error {
			wakeStartupUS = c.startupUS
			m1, out1, err := c.call(fmt.Sprintf("wake1-%d", rep), mcpserver.RunCodeInput{Session: session, Code: `1 + 1`}, nil)
			if err != nil {
				return fmt.Errorf("wake beat 1: %w", err)
			}
			if out1.Status != "session_archived" || out1.SessionID != sessionID || out1.VMGeneration != 2 || out1.HasResult {
				return fmt.Errorf("expected non-executing wake beat 1, got %+v", out1)
			}
			wakeBeat1 = m1

			m2, out2, err := c.call(fmt.Sprintf("wake2-%d", rep), mcpserver.RunCodeInput{Session: session, Code: `1 + 1`}, nil)
			if err != nil {
				return fmt.Errorf("wake beat 2: %w", err)
			}
			if out2.Status != "completed" || out2.SessionID != sessionID || out2.VMGeneration != 2 || out2.Result != float64(2) {
				return fmt.Errorf("expected completed wake beat 2, got %+v", out2)
			}
			wakeBeat2 = m2
			rawLog, err := os.ReadFile(filepath.Join(dir, "debug.jsonl"))
			if err != nil {
				return fmt.Errorf("read wake server debug.jsonl: %w", err)
			}
			if len(rawLog) == 0 {
				return fmt.Errorf("wake server debug.jsonl unexpectedly empty")
			}
			for _, forbidden := range []string{synthSecret, rawBodyMarker} {
				if bytes.Contains(rawLog, []byte(forbidden)) {
					return fmt.Errorf("wake server debug.jsonl leaked forbidden marker %q", forbidden)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("trial %d wake server: %v", rep, err)
		}

		if coldCall.Debug == nil || coldCall.Debug.Operations["fs.read"].Calls != 1 {
			t.Fatalf("trial %d cold_start missing expected fs.read operation count: %+v", rep, coldCall.Debug)
		}
		for i, sc := range smallCalls {
			if sc.Debug == nil || sc.Debug.Operations["fs.read"].Calls != 1 {
				t.Fatalf("trial %d small call %d missing expected fs.read operation count: %+v", rep, i+1, sc.Debug)
			}
		}

		recordCall := func(scenario string, startupUS int64, calls ...*Call) {
			var elapsedUS, waitReadUS, lookupUS, activeUS, handlerMS, hostOpUS int64
			for _, m := range calls {
				if m == nil || m.Debug == nil {
					t.Fatalf("scenario %s missing joined debug profile", scenario)
				}
				elapsedUS += m.ElapsedUS
				waitReadUS += m.WaitReadUS
				lookupUS += m.Debug.LookupUS
				activeUS += m.Debug.ActiveUS
				handlerMS += m.Debug.HandlerMS
				for _, op := range m.Debug.Operations {
					hostOpUS += op.TotalUS
				}
			}
			inseparableUS := max(int64(0), waitReadUS-lookupUS-activeUS)
			if startupUS > 0 {
				addMetric(scenario, "startup_us", startupUS)
			}
			addMetric(scenario, "elapsed_us", elapsedUS)
			addMetric(scenario, "lookup_us", lookupUS)
			addMetric(scenario, "active_us", activeUS)
			addMetric(scenario, "host_op_us", hostOpUS)
			addMetric(scenario, "handler_ms", handlerMS)
			addMetric(scenario, "inseparable_wait_us", inseparableUS)
		}

		recordCall("cold_start", coldStartupUS, coldCall)
		recordCall("named_reuse", 0, reuseCall)
		recordCall("archive_wake", wakeStartupUS, wakeBeat1, wakeBeat2)
		recordCall("repeated_small_5x", 0, smallCalls...)

		// Verify projected *Call + joined *observation JSON never retains raw
		// JS source code, file bodies, or secrets.
		allCalls := append([]*Call{coldCall, reuseCall, wakeBeat1, wakeBeat2}, smallCalls...)
		callsJSON, err := json.Marshal(allCalls)
		if err != nil {
			t.Fatalf("trial %d marshal calls: %v", rep, err)
		}
		for _, forbidden := range []string{synthSecret, rawBodyMarker, rawCodeMarker} {
			if bytes.Contains(callsJSON, []byte(forbidden)) {
				t.Fatalf("trial %d projected Call/Debug JSON leaked forbidden marker %q", rep, forbidden)
			}
		}
	}

	report := devBenchReport{
		Environment: map[string]any{
			"os":           runtime.GOOS,
			"arch":         runtime.GOARCH,
			"logical_cpus": runtime.NumCPU(),
			"go_version":   runtime.Version(),
			"clock":        clockName,
			"doro_sha256":  bin.digest,
			"host_caps":    []string{"fs", "exec"},
			"trials":       trials,
		},
		Unavailable: []string{
			"server_queue",
			"vm_only",
			"js_only",
			"server_encode",
			"pipe_transit",
			"external_host_wait",
		},
		Scenarios: make(map[string]map[string]devPercentileDist, len(buckets)),
	}

	for scen, cols := range buckets {
		report.Scenarios[scen] = make(map[string]devPercentileDist, len(cols))
		for metric, vals := range cols {
			dist := summarizeP50P95(vals)
			if dist.N != trials {
				t.Fatalf("%s.%s N=%d, want %d", scen, metric, dist.N, trials)
			}
			if dist.P50 < 0 || dist.P95 < dist.P50 {
				t.Fatalf("%s.%s invalid percentiles: %+v", scen, metric, dist)
			}
			report.Scenarios[scen][metric] = dist
		}
	}

	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	for _, forbidden := range []string{synthSecret, rawBodyMarker, rawCodeMarker} {
		if bytes.Contains(encoded, []byte(forbidden)) {
			t.Fatalf("timing report leaked forbidden content %q", forbidden)
		}
	}
	t.Logf("dev timing profile summary:\n%s", string(encoded))
}

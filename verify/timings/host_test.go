package timings

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Synthetic receipts exercise the importer; no external host is invoked.
func checkPlan(t *testing.T, r *Report) {
	t.Helper()
	var b bytes.Buffer
	dir := filepath.Join(t.TempDir(), "host")
	if err := PrepareHost(dir, 1, 3, &b); err != nil {
		t.Fatal(err)
	}
	if err := PrepareHost(dir, 1, 3, &b); err == nil {
		t.Fatal("overwrote existing directory")
	}
	d := json.NewDecoder(&b)
	host := hostRun{Host: "test", Version: "1", OS: "test", Arch: "test", DoroVersion: "test", Rows: 3}
	elapsed := int64(100)
	for _, s := range r.Samples {
		if s.Profile {
			continue
		}
		for _, m := range s.Calls {
			var plan plannedCall
			if err := d.Decode(&plan); err != nil {
				t.Fatal(err)
			}
			if plan.Task != s.Task || plan.Phase != s.Phase || plan.ID != hostPlanPrefix+m.ID || plan.Arguments.Inputs != nil {
				t.Fatalf("unexpected host plan entry for %s", m.ID)
			}
			host.Calls = append(host.Calls, hostCall{ID: plan.ID, SessionID: "private-" + m.sessionID, Session: &plan.Arguments.Session, Status: m.Status,
				Generation: m.Generation, TurnSeq: m.TurnSeq, Elapsed: &elapsed, Result: m.expected})
		}
	}
	if d.Decode(new(any)) != io.EOF {
		t.Fatal("extra plan entries")
	}
	// A partial set of wake beats must not become a completed sample.
	last := host.Calls[len(host.Calls)-1]
	host.Calls = host.Calls[:len(host.Calls)-1]
	partial, err := json.Marshal(host)
	if err != nil || r.CompareHost(bytes.NewReader(partial)) == nil {
		t.Fatal("accepted incomplete wake")
	}
	host.Calls = append(host.Calls, last)
	host.Calls[len(host.Calls)-1].Wait = &elapsed
	data, err := json.Marshal(host)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.CompareHost(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if r.Summary["host/four_calls/wake"]["rpc_elapsed_us"].P50 != 500 {
		t.Fatal("omitted wake or small calls")
	}
	if _, ok := r.Summary["host/batch/wake"]["host_wait_us"]; ok {
		t.Fatal("invented host wait")
	}
	out, err := json.Marshal(r)
	if err != nil || bytes.Contains(out, []byte("private-")) || bytes.Contains(out, []byte("small.json")) ||
		bytes.Contains(out, []byte(`"session":`)) || bytes.Contains(out, []byte(`"result":`)) || bytes.Contains(out, []byte(`"code":`)) {
		t.Fatal("leaked raw data")
	}
}

type planWriter func([]byte) (int, error)

func (w planWriter) Write(p []byte) (int, error) { return w(p) }

func TestHostReportBounds(t *testing.T) {
	n := int64(len(validHostJSON))
	if !decodeBoundedHost(strings.NewReader(validHostJSON), &hostRun{}, n) ||
		decodeBoundedHost(strings.NewReader(validHostJSON+" "), &hostRun{}, n) {
		t.Fatal("size boundary must include trailing whitespace")
	}
	elapsed, active := int64(300), int64(50)
	h := hostCall{Status: "session_archived", Elapsed: &elapsed, Active: &active}
	if h.validDurations() {
		t.Fatal("archive notice cannot report module execution")
	}
	active = 0
	if !h.validDurations() {
		t.Fatal("empty notice rejected")
	}
}

func TestPrepareHostUsesPhysicalParent(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real", "nested")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	dir := link + string(filepath.Separator) + ".." + string(filepath.Separator) + "fixture"
	if err := PrepareHost(dir, 1, 1, io.Discard); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := root.Stat("work/small.json"); err != nil {
		t.Fatalf("created directory did not receive the fixture: %v", err)
	}
}

func TestPrepareHostConcurrentDirectory(t *testing.T) {
	for _, tc := range []struct {
		name              string
		replace           bool
		writeErr, wantErr error
	}{
		{"unrelated file", false, io.ErrClosedPipe, io.ErrClosedPipe},
		{"replacement directory", true, io.ErrClosedPipe, io.ErrClosedPipe},
		{"path claimed before successful output", false, nil, os.ErrExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "fixture")
			keep := filepath.Join(dir, "keep")
			claimed := false
			dst := planWriter(func(p []byte) (int, error) {
				if !claimed {
					claimed = true
					if err := os.MkdirAll(dir, 0700); err != nil {
						t.Fatal(err)
					}
					if tc.replace {
						if err := os.Rename(dir, dir+".moved"); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(dir, 0700); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(keep, []byte("unrelated"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.writeErr != nil {
					return 0, tc.writeErr
				}
				return len(p), nil
			})
			if err := PrepareHost(dir, 1, 1, dst); !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
			if data, err := os.ReadFile(keep); err != nil || string(data) != "unrelated" {
				t.Errorf("unrelated file changed: %q, %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "work")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unexpected fixture in claimed directory: %v", err)
			}
		})
	}
}

func TestPrepareHostRetry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fixture")
	lines := 0
	dst := planWriter(func(p []byte) (int, error) {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("created fixture during output: %v", err)
		}
		lines++
		if lines == 2 {
			return 0, io.ErrClosedPipe
		}
		return len(p), nil
	})
	if err := PrepareHost(dir, 1, 1, dst); !errors.Is(err, io.ErrClosedPipe) || lines != 2 {
		t.Fatalf("expected interrupted plan, got %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed preparation left its directory: %v", err)
	}
	if err := PrepareHost(dir, 1, 1, io.Discard); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := PrepareHost(dir, 1, 2, io.Discard); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected existing directory error, got %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "work", "1.jsonl")); err != nil || string(data) != "{\"n\":1}\n" {
		t.Fatalf("existing fixture changed: %q, %v", data, err)
	}
}

const validHostJSON = `{"host":"test","version":"1","os":"test","arch":"test","doro_version":"test","rows_per_shard":1,
	"calls":[{"id":"v2-test","elapsed_us":90,"host_wait_us":5,"session_id":"private","vm_generation":1,"turn_seq":1,"status":"completed","result":0}]}`

func hostTestReport() *Report {
	zero := 0
	m := &Call{ID: "test", Status: "completed", Generation: 1, TurnSeq: 1, expected: &zero, sessionID: "local"}
	return &Report{Environment: map[string]any{"rows_per_shard": 1}, Summary: map[string]map[string]distribution{},
		Samples: []Sample{{Task: "noop", Phase: "cold", session: "b0001-0-a", Calls: []*Call{m}}, {Task: "noop", Phase: "reuse", Calls: []*Call{{ID: "other"}}}}}
}

func TestHostDuplicateFields(t *testing.T) {
	for _, tc := range []struct{ name, field, replacement string }{
		{"replaced calls", `"calls":`, `"calls":[{"id":"private"}],"calls":`},
		{"folded calls", `"calls":`, `"CALLS":[],"calls":`},
		{"escaped calls", `"calls":`, `"call\u0073":[],"calls":`},
		{"repeated label", `"host":"test"`, `"host":"test","host":"test"`},
		{"negative overwritten", `"elapsed_us":90`, `"elapsed_us":-1,"elapsed_us":90`},
		{"folded receipt", `"elapsed_us":90`, `"ELAPSED_US":-1,"elapsed_us":90`},
		{"unicode fold", `"elapsed_us":90`, `"elap\u017fed_us":-1,"elapsed_us":90`},
		{"null overwrite", `"result":0`, `"sent_bytes":-1,"sent_bytes":null,"result":0`},
		{"duplicate identity", `"id":"v2-test"`, `"id":"private","id":"v2-test"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := hostTestReport()
			src := strings.Replace(validHostJSON, tc.field, tc.replacement, 1)
			err := r.CompareHost(strings.NewReader(src))
			if err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected redacted rejection, got %v", err)
			}
			if r.Host != nil || len(r.Summary) != 0 {
				t.Fatal("published an invalid report")
			}
		})
	}
	// A single alternate spelling was already accepted by encoding/json.
	src := strings.NewReplacer(`"calls"`, `"CALLS"`, `"elapsed_us"`, `"elapsed_\u0055s"`).Replace(validHostJSON)
	if err := hostTestReport().CompareHost(strings.NewReader(src)); err != nil {
		t.Fatal(err)
	}
}

func TestHostJSONFraming(t *testing.T) {
	for _, src := range []string{
		"", validHostJSON[:len(validHostJSON)-1], validHostJSON + " null", validHostJSON + " private",
		strings.Replace(validHostJSON, `"calls":`, `"private":1,"calls":`, 1),
	} {
		if err := hostTestReport().CompareHost(strings.NewReader(src)); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("expected redacted rejection, got %v", err)
		}
	}
	if err := hostTestReport().CompareHost(strings.NewReader(validHostJSON + "\r\n")); err != nil {
		t.Fatal(err)
	}
}

func TestHostColdReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, fields  string
		valid, legacy bool
	}{
		{"named", `"session_id":"private","session":"b0001-0-a","session_closed":false`, true, false},
		{"session ID only", `"session_id":"匿名窗口"`, true, true},
		{"one shot", `"session_id":"private","session_closed":true`, false, false},
		{"closed named", `"session_id":"private","session":"b0001-0-a","session_closed":true`, false, false},
		{"empty name", `"session_id":"private","session":""`, false, false},
		{"wrong task", `"session_id":"private","session":"b0001-1-a"`, false, false},
		{"wrong trial", `"session_id":"private","session":"b0002-0-a"`, false, false},
		{"invalid utf8", `"session_id":"private` + "\xff" + `"`, false, false},
		{"unpaired surrogate", `"session_id":"private\ud800"`, false, false},
		{"replacement rune", `"session_id":"private\ufffd"`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := hostTestReport()
			src := strings.Replace(validHostJSON, `"session_id":"private"`, tc.fields, 1)
			err := r.CompareHost(strings.NewReader(src))
			if (err == nil) != tc.valid || (err != nil && strings.Contains(err.Error(), "private")) {
				t.Fatalf("want valid=%t, got %v", tc.valid, err)
			}
			if !tc.valid && (r.Host != nil || len(r.Summary) != 0 || len(r.Unavailable) != 0) {
				t.Fatal("failed import changed the report")
			}
			if slices.Contains(r.Unavailable, "external_host_session_name") != tc.legacy {
				t.Fatalf("unexpected session evidence: %v", r.Unavailable)
			}
		})
	}
}

func TestHostElapsedBudget(t *testing.T) {
	for _, tc := range []struct {
		fields string
		valid  bool
	}{
		{`"elapsed_us":0,"handler_ms":0,"active_us":0`, true},
		{`"elapsed_us":999,"handler_ms":1`, false},
		{`"elapsed_us":1000,"handler_ms":1`, true},
		{`"elapsed_us":1000,"lookup_us":400,"active_us":600`, true},
		{`"elapsed_us":1000,"lookup_us":400,"active_us":601`, false},
		{`"elapsed_us":1000,"handler_ms":1,"active_us":1001`, false},
		{`"elapsed_us":9223372036854775807,"handler_ms":9223372036854775807`, false},
		{`"elapsed_us":9223372036854775807,"lookup_us":9223372036854775807,"active_us":1`, false},
	} {
		src := strings.Replace(validHostJSON, `"elapsed_us":90,"host_wait_us":5`, tc.fields, 1)
		if err := hostTestReport().CompareHost(strings.NewReader(src)); (err == nil) != tc.valid {
			t.Errorf("%s: want valid=%t, got %v", tc.fields, tc.valid, err)
		}
	}
}

func TestHostHandlerBudget(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		valid        bool
	}{
		{"combined exceeds", `"handler_ms":1,"lookup_us":1200,"active_us":800`, false},
		{"truncated", `"handler_ms":1,"lookup_us":1200,"active_us":799`, true},
		{"sub millisecond", `"handler_ms":0,"lookup_us":999,"active_us":0`, true},
		{"lookup only", `"handler_ms":0,"lookup_us":1000`, false},
		{"active only", `"handler_ms":1,"active_us":1999`, true},
		{"active exceeds", `"handler_ms":1,"active_us":2000`, false},
		{"missing handler", `"lookup_us":1000,"active_us":1000`, true},
		{"negative phase", `"handler_ms":1,"lookup_us":-1,"active_us":1000`, false},
		{"negative handler", `"handler_ms":-1`, false},
		{"large sum", `"handler_ms":18446744073709550,"lookup_us":9223372036854775807,"active_us":9223372036854775807`, false},
		{"large valid", `"handler_ms":9223372036854775,"lookup_us":4611686018427387903,"active_us":4611686018427387904`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := strings.Replace(validHostJSON, `"elapsed_us":90`, `"elapsed_us":9223372036854775807`, 1)
			src = strings.Replace(src, `"result":0`, tc.fields+`,"result":0`, 1)
			if err := hostTestReport().CompareHost(strings.NewReader(src)); (err == nil) != tc.valid {
				t.Fatalf("want valid=%t, got %v", tc.valid, err)
			}
		})
	}
}

func compareReceipts(t *testing.T, r *Report, calls []hostCall) error {
	t.Helper()
	run := hostRun{Host: "test", Version: "1", OS: "test", Arch: "test", DoroVersion: "test", Rows: 1, Calls: calls}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	return r.CompareHost(bytes.NewReader(data))
}

func hostWindowSamples() ([]Sample, []hostCall) {
	var samples []Sample
	var calls []hostCall
	add := func(task, phase string, trial, index, result int, turn int64) {
		local := sessionName(trial, index, false)
		id := callID(local, phase, 0)
		m := &Call{ID: id, sessionID: local, Status: "completed", Generation: 1, TurnSeq: turn, expected: &result}
		samples = append(samples, Sample{Task: task, Phase: phase, Trial: trial, session: local, Calls: []*Call{m}})
		elapsed := int64(50)
		calls = append(calls, hostCall{ID: hostPlanPrefix + id, SessionID: "private-" + local, Session: &local, Status: m.Status,
			Generation: 1, TurnSeq: turn, Elapsed: &elapsed, Wait: &elapsed, Result: &result})
	}
	add("noop", "cold", 1, 0, 0, 1)
	add("noop", "reuse", 1, 0, 0, 2)
	add("small_read", "cold", 1, 1, 42, 1)
	add("noop", "cold", 2, 0, 0, 1)
	return samples, calls
}

func TestHostPlanVersion(t *testing.T) {
	samples, calls := hostWindowSamples()
	r := &Report{Environment: map[string]any{"rows_per_shard": 1}, Samples: samples,
		Summary: map[string]map[string]distribution{}, Unavailable: []string{"external_host_wait"}}

	// The old plan also sent this ID in inputs.timing_id. Its receipt
	// otherwise matches, even when mixed with a current reuse sample.
	legacy := calls[0]
	legacy.ID = "b0001-0-a-cold-1"
	for _, bad := range [][]hostCall{{legacy}, {calls[1], legacy}} {
		if err := compareReceipts(t, r, bad); err == nil || !strings.Contains(err.Error(), "-prepare-host") {
			t.Fatalf("expected a request to regenerate the host plan, got %v", err)
		}
		if r.Host != nil || len(r.Summary) != 0 || !slices.Equal(r.Unavailable, []string{"external_host_wait"}) {
			t.Fatal("failed import changed the report")
		}
	}
	if err := compareReceipts(t, r, calls); err != nil {
		t.Fatalf("retry with current plan: %v", err)
	}
	if r.Host.Calls[0].ID != "v2-b0001-0-a-cold-1" || r.Summary["matched_stdio/noop/cold"]["rpc_calls"].N != 2 {
		t.Fatal("lost the plan ID or matched trials")
	}
}

func TestHostWindowMapping(t *testing.T) {
	samples, calls := hostWindowSamples()
	for _, tc := range []struct {
		name    string
		index   int
		session string
	}{
		{"changed on reuse", 1, "private-changed"},
		{"shared across tasks", 2, calls[0].SessionID},
		{"shared across trials", 3, calls[0].SessionID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Report{Environment: map[string]any{"rows_per_shard": 1}, Samples: samples, Unavailable: []string{"external_host_wait"},
				Summary: map[string]map[string]distribution{"stdio/false/noop/cold": {"rpc_calls": {2, 1, 1}}}}
			bad := slices.Clone(calls)
			bad[tc.index].SessionID = tc.session
			if err := compareReceipts(t, r, bad); err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected redacted mismatch, got %v", err)
			}
			if r.Host != nil || len(r.Summary) != 1 || !slices.Equal(r.Unavailable, []string{"external_host_wait"}) {
				t.Fatal("failed import changed the report")
			}
			if err := compareReceipts(t, r, calls); err != nil {
				t.Fatalf("retry with distinct windows: %v", err)
			}
			if len(r.Unavailable) != 0 || r.Summary["host/noop/cold"]["rpc_calls"].N != 2 {
				t.Fatal("lost valid trials or host wait")
			}
		})
	}
}

func TestHostSparseMetrics(t *testing.T) {
	r := &Report{Environment: map[string]any{"rows_per_shard": 1}}
	var calls []hostCall
	original := series{}
	for trial := 1; trial <= 2; trial++ {
		local := sessionName(trial, 0, false)
		notice := &Call{ID: callID(local, "wake", -1), sessionID: local, Status: "session_archived", Generation: 2,
			Sent: int64(10 * trial), Received: int64(100 * trial)}
		zero := 0
		exec := &Call{ID: callID(local, "wake", 0), sessionID: local, Status: "completed", Generation: 2,
			TurnSeq: 3, expected: &zero, Sent: 1, Received: 2}
		s := Sample{Task: "noop", Phase: "wake", Trial: trial, session: local, Calls: []*Call{notice, exec}}
		r.Samples = append(r.Samples, s)
		original.add("stdio/false/noop/wake", metrics(s))

		elapsed, sent, received, wait, handler := int64(1200), int64(4), int64(5), int64(0), int64(1)
		for _, m := range s.Calls {
			h := hostCall{ID: hostPlanPrefix + m.ID, SessionID: "private-" + local, Session: &local, Status: m.Status, Generation: m.Generation,
				TurnSeq: m.TurnSeq, Result: m.expected, Elapsed: &elapsed, Sent: &sent, Received: &received,
				Wait: &wait, Handler: &handler}
			// Opposite missing beats leave disjoint complete trials for each direction.
			if trial == 1 && m == notice {
				h.Received, h.Wait = nil, nil
			}
			if trial == 2 && m == exec {
				h.Sent = nil
			}
			calls = append(calls, h)
		}
	}
	r.Summary = original.summary()
	slices.Reverse(calls)
	bad := slices.Clone(calls)
	bad[0].SessionID = "private-wrong-wake"
	if err := compareReceipts(t, r, bad); err == nil {
		t.Fatal("accepted window change during wake")
	}
	if err := compareReceipts(t, r, calls); err != nil {
		t.Fatal(err)
	}
	host := r.Summary["host/noop/wake"]
	paired := r.Summary["matched_stdio/noop/wake"]
	base := r.Summary["stdio/false/noop/wake"]
	if host["sent_bytes"] != (distribution{1, 8, 8}) || paired["sent_bytes"] != (distribution{1, 11, 11}) ||
		host["received_bytes"] != (distribution{1, 10, 10}) || paired["received_bytes"] != (distribution{1, 202, 202}) {
		t.Fatalf("wrong per-metric pairs: host=%v paired=%v", host, paired)
	}
	if host["host_wait_us"] != (distribution{1, 0, 0}) || host["handler_ms"].N != 2 ||
		host["rpc_elapsed_us"].N != 2 || paired["rpc_elapsed_us"].N != 2 || paired["elapsed_us"].N != 2 ||
		base["sent_bytes"] != (distribution{2, 11, 21}) || base["received_bytes"] != (distribution{2, 102, 202}) {
		t.Fatalf("lost independent metrics: host=%v paired=%v base=%v", host, paired, base)
	}
}

func TestHostValidation(t *testing.T) {
	r := hostTestReport()
	for _, pair := range [][2]string{
		{`"result":0`, `"result":1`}, {`"vm_generation":1`, `"vm_generation":2`}, {`"turn_seq":1,`, ``},
		{`"turn_seq":1`, `"turn_seq":2`}, {`"elapsed_us":90`, `"elapsed_us":null`},
		{`"host_wait_us":5`, `"host_wait_us":91`}, {`"host_wait_us":5`, `"handler_ms":1,"lookup_us":2000`},
		{`"host_wait_us":5`, `"sent_bytes":-1`}, {`"host_wait_us":5`, `"code":"private"`},
		{`"rows_per_shard":1`, `"rows_per_shard":2`}, {`"id":"v2-test"`, `"id":"v2-unknown"`},
		{`"version":"1"`, `"version":"/private"`}, {`}]}`, `},{"id":"v2-test","elapsed_us":1}]}`},
	} {
		if err := r.CompareHost(strings.NewReader(strings.Replace(validHostJSON, pair[0], pair[1], 1))); err == nil {
			t.Fatalf("accepted %s", pair[1])
		}
	}
	if err := r.CompareHost(strings.NewReader(validHostJSON)); err != nil {
		t.Fatal(err)
	}
	if len(r.Summary) != 2 || r.Summary["host/noop/cold"]["host_wait_us"].P50 != 5 || r.Summary["matched_stdio/noop/cold"]["rpc_calls"].N != 1 {
		t.Fatalf("wrong paired subset: %v", r.Summary)
	}
	for _, name := range []string{"sent_bytes", "received_bytes"} {
		if _, ok := r.Summary["matched_stdio/noop/cold"][name]; ok {
			t.Fatalf("reported %s without a host measurement", name)
		}
	}
}

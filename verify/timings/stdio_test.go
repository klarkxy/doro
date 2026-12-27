package timings

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/mcpserver"
)

func TestFraming(t *testing.T) {
	const raw = `{"jsonrpc":"2.0","id":"one","result":{"structuredContent":{"session":"s","session_id":"private","status":"completed","result":42}}}` + "\n"
	for _, id := range []string{"one", "wrong"} {
		var in bytes.Buffer
		c := &client{in: &in, out: bufio.NewReader(strings.NewReader(raw)), calls: map[string]*Call{}}
		m, out, err := c.call(id, mcpserver.RunCodeInput{Code: "6*7", Session: "s"}, nil)
		if id != "one" {
			if err == nil {
				t.Fatal("accepted wrong response ID")
			}
			continue
		}
		if err != nil || out.Result != float64(42) || m.Received != int64(len(raw)) || m.Sent != int64(in.Len()) ||
			!strings.HasSuffix(in.String(), "\n") || !strings.Contains(in.String(), `"id":"one"`) || strings.Contains(in.String(), `"inputs"`) {
			t.Fatalf("framing: %v, %+v, %s", err, m, &in)
		}
	}
}

func TestProfileRequiresLogGrowth(t *testing.T) {
	const raw = `{"jsonrpc":"2.0","id":"one","result":{"structuredContent":{"session":"s","session_id":"private","status":"completed"}}}` + "\n"
	path := filepath.Join(t.TempDir(), "debug.jsonl")
	for _, data := range []string{"", "old\n"} {
		if data != "" {
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		c := &client{in: &bytes.Buffer{}, out: bufio.NewReader(strings.NewReader(raw)),
			calls: map[string]*Call{}, logPath: path, logEnd: int64(len(data))}
		_, _, err := c.call("one", mcpserver.RunCodeInput{Code: "0", Session: "s"}, nil)
		if err == nil || len(c.calls) != 0 {
			t.Fatal("accepted a receipt without a new debug record")
		}
	}
}

func TestDebugProfileValidation(t *testing.T) {
	const prefix = `{"pid":7,"mode":"mcp","session_id":"s","status":"completed","duration_ms":0,"profile":`
	check := func(profile string, valid bool) {
		t.Helper()
		line := prefix + profile + "}\n"
		m := &Call{ID: "a", sessionID: "s", Status: "completed", logEnd: int64(len(line))}
		err := join(strings.NewReader(line), 7, map[string]*Call{"a": m})
		if (err == nil) != valid || (m.Debug != nil) != valid {
			t.Fatalf("profile %s: want valid=%t, got %v, %+v", profile, valid, err, m.Debug)
		}
	}
	for _, p := range []string{
		`null`, `{}`, `{"lookup_us":0}`, `{"active_us":null}`, `{"active_us":-1}`,
		`{"active_us":0,"lookup_us":-1}`, `{"active_us":1000}`, `{"active_us":0,"lookup_us":1000}`,
		`{"active_us":0,"operations":{"unknown":{"calls":1,"total_us":0,"max_us":0}}}`,
	} {
		check(p, false)
	}
	const op = `{"active_us":10,"operations":{"fs.read":`
	for _, bad := range []string{
		`null`, `{}`, `{"total_us":0,"max_us":0}`, `{"calls":1,"max_us":0}`, `{"calls":1,"total_us":0}`,
		`{"calls":1,"total_us":null,"max_us":0}`, `{"calls":1,"total_us":0,"max_us":null}`,
		`{"calls":0,"total_us":0,"max_us":0}`, `{"calls":-1,"total_us":0,"max_us":0}`,
		`{"calls":1,"errors":-1,"total_us":0,"max_us":0}`, `{"calls":1,"pending":-1,"total_us":0,"max_us":0}`,
		`{"calls":1,"total_us":-1,"max_us":0}`, `{"calls":1,"total_us":0,"max_us":-1}`,
		`{"calls":1,"pending":2,"total_us":0,"max_us":0}`, `{"calls":1,"errors":2,"total_us":0,"max_us":0}`,
		`{"calls":2,"errors":1,"pending":2,"total_us":0,"max_us":0}`,
		`{"calls":1,"pending":1,"total_us":1,"max_us":1}`, `{"calls":1,"total_us":1,"max_us":2}`,
		`{"calls":2,"total_us":9,"max_us":4}`, `{"calls":2,"total_us":11,"max_us":11}`,
	} {
		check(op+bad+"}}", false)
	}
	check(`{"active_us":0}`, true)
	check(op+`{"calls":1,"total_us":0,"max_us":0}}}`, true)
	check(op+`{"calls":1,"pending":1,"total_us":0,"max_us":0}}}`, true)
	// Concurrent completions may sum to more than active_us.
	check(op+`{"calls":3,"errors":1,"pending":1,"total_us":20,"max_us":10}}}`, true)
}

func TestDebugJoin(t *testing.T) {
	// Same session, status and process. The second row's legacy preview is
	// deliberately misleading. Only the observed record boundaries matter.
	const a = `{"pid":7,"mode":"mcp","session_id":"private","status":"completed","duration_ms":0,"profile":{"active_us":55},"code":"private","workdir":"private","result_preview":"private"}` + "\n"
	const b = `{"pid":7,"mode":"mcp","session_id":"private","status":"completed","duration_ms":0,"profile":{"active_us":20},"inputs_preview":"{\"timing_id\":\"a\"}"}` + "\n"
	fresh := func(first, end int) map[string]*Call {
		return map[string]*Call{
			"a": {ID: "a", sessionID: "private", Status: "completed", logEnd: int64(first)},
			"b": {ID: "b", sessionID: "private", Status: "completed", logEnd: int64(end)},
		}
	}
	calls := fresh(len(a), len(a+b))
	if err := join(strings.NewReader(a+b), 7, calls); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(calls)
	if err != nil || bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("timing_id")) ||
		calls["a"].Debug.ActiveUS != 55 || calls["b"].Debug.ActiveUS != 20 {
		t.Fatalf("unsafe or mismatched projection: %s, %v", raw, err)
	}
	for _, bad := range []string{
		"{\n", b + b, strings.TrimSuffix(b, "\n"), strings.Replace(b, ":7", ":8", 1),
		strings.Replace(b, "mcp", "cli", 1), strings.Replace(b, "completed", "timeout", 1),
		strings.Replace(b, "private", "other", 1), strings.Replace(b, "profile", "other", 1),
		strings.Replace(b, `"duration_ms":0`, `"duration_ms":-1`, 1), strings.Replace(b, `"duration_ms":0,`, ``, 1),
	} {
		if err := join(strings.NewReader(a+bad), 7, fresh(len(a), len(a+bad))); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	for _, pair := range [][2]int{{0, len(a + b)}, {len(a), len(a)}, {len(a) - 1, len(a + b)}, {len(a), len(a+b) + 1}} {
		if err := join(strings.NewReader(a+b), 7, fresh(pair[0], pair[1])); err == nil {
			t.Fatalf("accepted invalid boundaries %v", pair)
		}
	}
	if err := join(strings.NewReader(a), 7, fresh(len(a), len(a+b))); err == nil {
		t.Fatal("accepted missing last record")
	}
}

func TestProfileStatDistinguishesZeroFromUnmeasured(t *testing.T) {
	for _, measured := range []bool{false, true} {
		call := &Call{}
		if measured {
			call.ProfileStatUS = new(int64)
		}
		b, err := json.Marshal(call)
		if err != nil {
			t.Fatal(err)
		}
		var row map[string]json.RawMessage
		if err := json.Unmarshal(b, &row); err != nil {
			t.Fatal(err)
		}
		v, present := row["profile_stat_us"]
		if present != measured || (present && string(v) != "0") {
			t.Errorf("measured=%v: profile_stat_us=%q", measured, v)
		}
	}
}

package timings

import (
	"bufio"
	"bytes"
	"encoding/json"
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
			!strings.HasSuffix(in.String(), "\n") || !strings.Contains(in.String(), `"timing_id":"one"`) {
			t.Fatalf("framing: %v, %+v, %s", err, m, &in)
		}
	}
}

func TestDebugProfileValidation(t *testing.T) {
	const prefix = `{"pid":7,"mode":"mcp","inputs_preview":"{\"timing_id\":\"a\"}","session_id":"s","status":"completed","duration_ms":0,"profile":`
	check := func(profile string, valid bool) {
		t.Helper()
		m := &Call{ID: "a", sessionID: "s", Status: "completed"}
		err := join(strings.NewReader(prefix+profile+"}"), 7, map[string]*Call{"a": m})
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
	const a = `{"pid":7,"mode":"mcp","inputs_preview":"{\"timing_id\":\"a\"}","session_id":"private","status":"completed","duration_ms":0,"profile":{"active_us":55},"code":"private","workdir":"private","result_preview":"private"}`
	b := strings.Replace(strings.Replace(a, `\"a\"`, `\"b\"`, 1), ":55", ":20", 1)
	fresh := func() map[string]*Call {
		return map[string]*Call{
			"a": {ID: "a", sessionID: "private", Status: "completed"},
			"b": {ID: "b", sessionID: "private", Status: "completed"},
		}
	}
	calls := fresh()
	if err := join(strings.NewReader(b+"\n"+a), 7, calls); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(calls)
	if err != nil || bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("timing_id")) ||
		calls["a"].Debug.ActiveUS != 55 || calls["b"].Debug.ActiveUS != 20 {
		t.Fatalf("unsafe or mismatched projection: %s, %v", raw, err)
	}
	for _, bad := range []string{
		a, a + a, a + "{", a + strings.Replace(b, ":7", ":8", 1),
		a + strings.Replace(b, "completed", "timeout", 1), a + strings.Replace(b, "private", "other", 1),
		a + strings.Replace(b, "profile", "other", 1), a + strings.Replace(b, `"active_us":20`, `"operations":{"private":{}}`, 1),
	} {
		if err := join(strings.NewReader(bad), 7, fresh()); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

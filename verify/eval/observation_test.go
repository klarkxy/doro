package eval

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"math/big"
	"os"
	"regexp"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/verify/evidence"
)

var observationFile = flag.String("eval-observation", "", "one manually curated, anonymous pair JSON file to check offline")

// Host logical IDs (internal/host/session.go) and VM IDs
// (mode/internal/session/logbuf.go), including their fallback formats.
// A public label may accidentally include an ID as just one component.
var sessionID = regexp.MustCompile(`(?i)sess_([0-9a-f]{16}|[0-9]+)_[0-9]+|sess-([0-9a-f]{32}|seq-[0-9]+)`)

// Use the local schema compiler only. No client, credentials, user config,
// live evaluation toggle or session directory is involved. Never echo a
// submitted document or validation error that may contain its values.
func validPair(schema *llm.OutputSchema, data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') || !validPairFields(dec, true) {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF && schema.ValidateJSON(string(data)) == nil
}

// Check the pair, its arms and any per-arm versions before schema decoding
// can overwrite duplicate keys or round numbers. The opening brace is consumed.
func validPairFields(dec *json.Decoder, root bool) bool {
	seen := make(map[string]bool)
	var success bool
	var firstVersion string
	var input, output uint64
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || seen[key] {
			return false
		}
		seen[key] = true
		value, err := dec.Token()
		if err != nil {
			return false
		}
		switch v := value.(type) {
		case json.Delim:
			if !root || v != '{' || !validPairFields(dec, false) {
				return false
			}
		case string:
			if sessionID.MatchString(v) || v != evidence.SanitizeString(v) {
				return false
			}
			switch key {
			case "result":
				success = v == "ok"
			case "a", "b":
				// Only version pairs have string-valued a/b. JSON Schema
				// cannot compare the values of sibling properties.
				if v == firstVersion {
					return false
				}
				firstVersion = v
			}
		case json.Number:
			// Accept exact integers such as 1.0 and 10e-1 in the same
			// range as the schema compiler's unsigned integer literals.
			n, ok := new(big.Rat).SetString(v.String())
			if !ok || !n.IsInt() || !n.Num().IsUint64() || (root && n.Sign() == 0) {
				return false
			}
			// Cache and reasoning may already be included in the totals.
			switch key {
			case "input_tokens", "cached_input_tokens":
				input = max(input, n.Num().Uint64())
			case "output_tokens", "reasoning_tokens":
				output = max(output, n.Num().Uint64())
			}
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return false
	}
	const maxTotalTokens = 40_000
	return !success || (input <= maxTotalTokens && output <= maxTotalTokens-input)
}

func expectPair(t *testing.T, schema *llm.OutputSchema, pair map[string]any, want bool) {
	t.Helper()
	data, err := json.Marshal(pair)
	check(t, err)
	if validPair(schema, data) != want {
		t.Errorf("expected valid=%t", want)
	}
}

func TestObservation(t *testing.T) {
	schema, err := llm.LoadOutputSchemaFile("observation.schema.json")
	check(t, err)
	if *observationFile != "" {
		f, err := os.Open(*observationFile)
		if err != nil {
			t.Fatal("cannot open the supplied pair file")
		}
		defer f.Close()
		const limit = 64 << 10
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil || len(data) > limit || !validPair(schema, data) {
			t.Fatal("invalid pair: check JSON schema, safe public labels and 64 KiB size limit")
		}
		t.Log("pair validated offline")
		return
	}

	checkObservation(t, schema, observationFixture(t, schema))
}

func observationFixture(t *testing.T, schema *llm.OutputSchema) map[string]any {
	t.Helper()
	// Exercise the contract with in-memory unit inputs only. A blank form
	// cannot be mistaken for an observation, and unknowns must stay null.
	blank, err := os.ReadFile("observation.template.json")
	check(t, err)
	if validPair(schema, blank) {
		t.Fatal("accepted blank form")
	}
	var pair map[string]any
	check(t, json.Unmarshal(blank, &pair))
	for _, k := range []string{"host", "doro", "server", "skill", "rules", "prompt", "tools", "permissions"} {
		pair[k] = "unit-test"
	}
	pair["layer"], pair["comparison"], pair["task"] = "host", "execution", "logs.first"
	pair["trial"], pair["order"], pair["install"], pair["description_limit_bytes"] = 1, "AB", "stdio-fresh", 2048
	for _, k := range []string{"a", "b"} {
		arm := pair[k].(map[string]any)
		for key, v := range arm {
			if v != nil {
				t.Fatalf("template %s.%s must be null", k, key)
			}
		}
		arm["result"] = "unverified"
	}
	return pair
}

func checkObservation(t *testing.T, schema *llm.OutputSchema, pair map[string]any) {
	expect := func(want bool) {
		t.Helper()
		expectPair(t, schema, pair, want)
	}
	expect(true)
	a := pair["a"].(map[string]any)
	for _, key := range []string{"input_tokens", "context_bytes", "output_bytes"} {
		a[key] = 0
		expect(false)
		a[key] = nil
	}
	pair["layer"] = "model"
	expect(false)
	pair["model"], pair["effort"] = "unit-test", "medium"
	expect(true)
	a["result"] = "ok"
	expect(false)
	a["answer_ok"], a["complete"], a["effects_ok"] = true, true, true
	a["rereads"] = 0
	expect(true)

	// Exercise raw JSON before a map or float conversion can discard evidence.
	data, err := json.Marshal(pair)
	check(t, err)
	for _, tc := range []struct{ name, from, to string }{
		{"duplicate label", `"host":`, `"host":"doro-synth-secret-redaction","host":`},
		{"duplicate arm", `"a":`, `"a":{"extra":true},"a":`},
		{"escaped duplicate", `"result":`, `"res\u0075lt":"other","result":`},
		{"rounded trial", `"trial":1`, `"trial":0.99999999999999999999`},
		{"rounded count", `"rereads":0`, `"rereads":9007199254740992.1`},
		{"underflow", `"rereads":0`, `"rereads":-1e-999`},
	} {
		if validPair(schema, bytes.Replace(data, []byte(tc.from), []byte(tc.to), 1)) {
			t.Errorf("accepted %s", tc.name)
		}
	}

	a["context_bytes"], a["output_bytes"] = 0, 42
	pair["trial"], a["rereads"] = json.Number("1.0"), json.Number("10e-1")
	a["model_rounds"], a["tool_calls"], a["elapsed_ms"] = 8, 8, 45000
	a["input_tokens"], a["output_tokens"] = 35000, 5000
	a["cached_input_tokens"], a["reasoning_tokens"] = 20000, 1000
	expect(true)
	for _, key := range []string{"model_rounds", "tool_calls", "elapsed_ms", "input_tokens", "output_tokens"} {
		saved := a[key].(int)
		a[key] = saved + 1
		expect(false)
		a["result"] = "budget"
		expect(true)
		a[key], a["result"] = saved, "ok"
	}
	a["input_tokens"], a["output_tokens"] = nil, nil
	a["cached_input_tokens"] = json.Number("18446744073709551615")
	expect(false)
	a["result"] = "budget"
	expect(true)
	a["result"], a["cached_input_tokens"] = "ok", nil
	expect(true)

	a["rereads"] = -1
	expect(false)
	a["rereads"] = nil
	a["transcript"] = "unexpected"
	expect(false)
	delete(a, "transcript")
	pair["model"] = "doro-synth-secret-redaction"
	expect(false)
}

func TestObservationComparisons(t *testing.T) {
	schema, err := llm.LoadOutputSchemaFile("observation.schema.json")
	check(t, err)
	versions := map[string]string{"a": "old", "b": "new"}
	for _, tc := range []struct {
		comparison, task, field string
	}{
		{"naming", "logs.first", "skill"},
		{"routing", "stock_zh", "rules"},
		{"routing", "single", "prompt"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			pair := observationFixture(t, schema)
			pair["comparison"], pair["task"] = tc.comparison, tc.task
			expectPair(t, schema, pair, false) // no factor changed
			pair[tc.field] = versions
			expectPair(t, schema, pair, true)
			pair["layer"], pair["model"], pair["effort"] = "model", "unit-test", "off"
			expectPair(t, schema, pair, true)
			for _, other := range []string{"skill", "rules", "prompt"} {
				if other != tc.field {
					pair[other] = versions
					expectPair(t, schema, pair, false)
					pair[other] = "unit-test"
				}
			}
			for _, invalid := range []map[string]string{
				{"a": "old"}, {"b": "new"}, {"a": "same", "b": "same"},
				{"a": "old", "b": "new", "extra": "unknown"},
				{"a": "old", "b": "sess_0123456789abcdef_7"},
				{"a": "doro-synth-secret-redaction", "b": "new"},
			} {
				pair[tc.field] = invalid
				expectPair(t, schema, pair, false)
			}
			pair[tc.field] = versions
			data, err := json.Marshal(pair)
			check(t, err)
			duplicate := bytes.Replace(data, []byte(`"a":"old"`), []byte(`"\u0061":"hidden","a":"old"`), 1)
			if validPair(schema, duplicate) {
				t.Error("accepted duplicate version key")
			}
			pair["task"] = "unknown"
			expectPair(t, schema, pair, false)
			pair["task"] = "single"
			for _, fixed := range []string{"execution", "discovery"} {
				pair["comparison"] = fixed
				expectPair(t, schema, pair, false)
			}
		})
	}
}

func TestObservationEvidence(t *testing.T) {
	schema, err := llm.LoadOutputSchemaFile("observation.schema.json")
	check(t, err)
	for _, side := range []string{"a", "b"} {
		t.Run(side, func(t *testing.T) {
			pair := observationFixture(t, schema)
			pair["comparison"], pair["skill"] = "naming", map[string]string{"a": "old", "b": "new"}
			arm := pair[side].(map[string]any)
			// A host can show a tool without describing the task, and
			// load the service without loading the Skill.
			arm["loaded"], arm["skill_loaded"] = true, false
			arm["capability_visible"], arm["run_code_visible"] = false, true
			expectPair(t, schema, pair, true)
			arm["first_selected"] = false
			expectPair(t, schema, pair, false) // no model decision on the host layer
			pair["layer"], pair["model"], pair["effort"] = "model", "unit-test", "off"
			expectPair(t, schema, pair, true)
			arm["first_selected"] = true
			expectPair(t, schema, pair, true)
			arm["result"] = "not_selected"
			expectPair(t, schema, pair, false)
			arm["result"] = "unverified"
			for _, field := range []string{"skill_loaded", "run_code_visible"} {
				for _, value := range []any{true, false, nil} {
					arm[field] = value
					expectPair(t, schema, pair, true)
				}
				arm[field] = "unknown"
				expectPair(t, schema, pair, false)
				delete(arm, field)
				expectPair(t, schema, pair, false)
				arm[field] = nil
			}
			// The original closed form has neither field, even as null.
			pair["schema"] = "doro-eval/v1"
			for _, k := range []string{"a", "b"} {
				old := pair[k].(map[string]any)
				delete(old, "skill_loaded")
				delete(old, "run_code_visible")
			}
			expectPair(t, schema, pair, true)
			for _, field := range []string{"skill_loaded", "run_code_visible"} {
				arm[field] = nil
				expectPair(t, schema, pair, false)
				delete(arm, field)
			}
			arm["result"] = "not_selected"
			expectPair(t, schema, pair, false)
			arm["first_selected"] = nil
			expectPair(t, schema, pair, true)
			pair["schema"] = "doro-eval/v2"
			expectPair(t, schema, pair, false)
		})
	}
}

func TestObservationPublicLabels(t *testing.T) {
	schema, err := llm.LoadOutputSchemaFile("observation.schema.json")
	check(t, err)
	pair := observationFixture(t, schema)
	pair["host"], pair["server"] = "session-tests", "doro-v0.1"
	expectPair(t, schema, pair, true)
	for _, tc := range []struct{ field, value string }{
		{"host", "sess_0123456789abcdef_7"},
		{"server", "test.SESS_0123456789ABCDEF_42.local"},
		{"doro", "sess_1700000000000000000_1"},
		{"skill", "sess-0123456789abcdef0123456789abcdef"},
		{"rules", "test-sess-seq-123"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			pair := observationFixture(t, schema)
			pair[tc.field] = tc.value
			expectPair(t, schema, pair, false)
		})
	}
}

func TestObservationOutcomes(t *testing.T) {
	schema, err := llm.LoadOutputSchemaFile("observation.schema.json")
	check(t, err)
	for _, side := range []string{"a", "b"} {
		t.Run(side+"/selection", func(t *testing.T) {
			pair := observationFixture(t, schema)
			pair[side].(map[string]any)["result"] = "not_selected"
			expectPair(t, schema, pair, false)
			pair["layer"], pair["model"], pair["effort"] = "model", "unit-test", "off"
			expectPair(t, schema, pair, true)
		})
		for _, tc := range []struct {
			comparison, task, metric string
			valid, invalid           int
		}{
			{"execution", "recover.first", "failed_calls", 1, 0},
			{"discovery", "absent", "business_calls", 0, 1},
			{"discovery", "stock_zh", "business_calls", 1, 0},
			{"discovery", "price_en", "business_calls", 1, 0},
			{"discovery", "format_zh", "business_calls", 1, 0},
			{"discovery", "format_en", "business_calls", 1, 0},
			{"discovery", "cli_named", "business_calls", 1, 0},
			{"execution", "join.first", "business_calls", 5, 4},
			{"discovery", "join.first", "business_calls", 5, 4},
		} {
			t.Run(side+"/"+tc.comparison+"/"+tc.task, func(t *testing.T) {
				pair := observationFixture(t, schema)
				pair["comparison"], pair["task"] = tc.comparison, tc.task
				arm := pair[side].(map[string]any)
				arm["answer_ok"], arm["complete"], arm["effects_ok"] = true, true, true
				arm["result"] = "ok"
				expectPair(t, schema, pair, true) // unavailable counter
				arm[tc.metric] = tc.valid
				expectPair(t, schema, pair, true)
				arm[tc.metric] = tc.invalid
				expectPair(t, schema, pair, false)
				arm["result"] = "execution"
				expectPair(t, schema, pair, true) // retain failure evidence
			})
		}
	}
}

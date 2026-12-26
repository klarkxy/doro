package mode_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestOutputBudgetSamplingIsOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s, err := mode.New(mode.Options{MaxResultBytes: 128, SamplePreviews: enabled})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Submit(t.Context(), mode.Request{Code: `({id:1,body:"x".repeat(500),path:"tail"})`})
		if err != nil || !got.Truncated || !got.Preview || got.ResultRef != "_1" {
			t.Fatal(got, err)
		}
		p := got.Value.(string)
		if json.Valid([]byte(p)) != enabled || strings.Contains(p, "tail") != enabled || (got.Coverage.Kind == "object") != enabled {
			t.Fatalf("sample=%t: %+v", enabled, got)
		}
		encoded, err := json.Marshal(got)
		if err != nil || strings.Contains(string(encoded), "_1") || strings.Contains(string(encoded), "Coverage") {
			t.Fatalf("host metadata leaked into mode JSON: %s", encoded)
		}
		probe, err := s.Submit(t.Context(), mode.Request{Code: "_1.body.length"})
		s.Close()
		if err != nil || probe.Value != int64(500) {
			t.Fatal(probe, err)
		}
	}
}

package mode_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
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

func TestOutputBudgetBoundaryAndSnapshots(t *testing.T) {
	s, err := mode.New(mode.Options{InputLimits: mode.InputLimits{MaxBytes: 64}, MaxResultBytes: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Exactly 64 bytes including {"x":""}. Crossing the input boundary
	// twice must not turn it into a cumulative heap/preview limit.
	for i := range 2 {
		got, err := s.Submit(t.Context(), mode.Request{Code: "inputs.x", Inputs: map[string]any{"x": strings.Repeat("x", 56)}})
		if err != nil || !got.Truncated || got.TurnSeq != int64(i+1) {
			t.Fatal(got, err)
		}
	}
	over, err := s.Submit(t.Context(), mode.Request{Code: "throw Error('must not run')", Inputs: map[string]any{"x": strings.Repeat("x", 57)}})
	if !errors.Is(err, mode.ErrInputSizeExceeded) || over.HasResult || over.Truncated {
		t.Fatal(over, err)
	}

	got, err := s.Submit(t.Context(), mode.Request{Code: `
		const a="a".repeat(8), b="b".repeat(9), c="c".repeat(8), d="d";
		_1.length + _2.length`})
	if err != nil || got.Value != int64(112) || got.Truncated {
		t.Fatal(got, err)
	}
	snap, err := s.InspectBindings(mode.SnapshotOptions{MaxVarBytes: 10, MaxTotalBytes: 20})
	if err != nil || len(snap) != 4 {
		t.Fatal(snap, err)
	}
	want := map[string]string{"a": "", "b": "var_size_exceeded", "c": "", "d": "total_size_exceeded"}
	for _, row := range snap {
		reason, ok := want[row.Name]
		if !ok || row.UnarchivedReason != reason || row.Restorable != (reason == "") {
			t.Errorf("%+v", row)
		}
	}
	live, err := s.Submit(t.Context(), mode.Request{Code: `[b.length,d.length,_1.length]`})
	if err != nil || live.Truncated || !reflect.DeepEqual(live.Value, []any{int64(9), int64(1), int64(56)}) {
		t.Fatal(live, err)
	}
}

func TestOutputBudgetSingleHostFailure(t *testing.T) {
	load := mode.NewFunc("fixture", func(_ context.Context, args []any) (any, error) {
		return strings.Repeat("x", int(args[0].(int64))), nil
	})
	// One too-large host return must fail just that input. The other
	// results can be combined even though their total exceeds 64 bytes.
	got, err := mode.Run(t.Context(), mode.Options{InputLimits: mode.InputLimits{MaxBytes: 64}, MaxResultBytes: 32},
		mode.Request{Inputs: map[string]any{"load": load}, Code: `
			const results=await Promise.allSettled([62,63,62].map(n=>inputs.load(n)));
			results.map(r=>r.status==="fulfilled"?r.value.length:"missing")`})
	if err != nil || got.Truncated {
		t.Fatal(got, err)
	}
	if !reflect.DeepEqual(got.Value, []any{int64(62), "missing", int64(62)}) {
		t.Fatal(got)
	}
}

// Host receipts survive reduction to a scalar even when the JS result is
// much smaller than either budget. Neither a lookalike nor an empty array
// in a later turn can provide host evidence.
func TestOutputBudgetHostReceiptAfterAggregation(t *testing.T) {
	page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
		return mode.HostResult{
			Value:         []any{1, 2},
			SourceWarning: &mode.SourceWarning{Source: "page", Reason: "limit", Truncated: true, NextOffset: 2},
		}, nil
	})
	s, err := mode.New(mode.Options{MaxResultBytes: 64, SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := s.Submit(t.Context(), mode.Request{
		Inputs: map[string]any{"page": page},
		Code:   `(await inputs.page()).reduce((sum, n) => sum + n, 0)`,
	})
	if err != nil || res.Value != int64(3) || res.Truncated || res.LogsTruncated || len(res.SourceWarnings) != 1 {
		t.Fatal(res, err)
	}
	if w := res.SourceWarnings[0]; w.Source != "page" || !w.Truncated || w.NextOffset != 2 {
		t.Fatal(w)
	}
	// Coverage counts only the two delivered rows. The host warning belongs
	// to this turn. Reading the live array later makes no new host call.
	sampled, err := s.Submit(t.Context(), mode.Request{
		Inputs: map[string]any{"page": page},
		Code:   `(await inputs.page()).map(id => ({id, body:"x".repeat(200)}))`,
	})
	if err != nil || !sampled.Truncated || sampled.Coverage.Kind != "array" || sampled.Coverage.Total != 2 ||
		sampled.ResultRef != "_2" || !reflect.DeepEqual(sampled.SourceWarnings, res.SourceWarnings) {
		t.Fatal(sampled, err)
	}
	live, err := s.Submit(t.Context(), mode.Request{Code: `_2.map(row => row.id).join("|")`})
	if err != nil || live.Value != "1|2" || live.Truncated || len(live.SourceWarnings) != 0 {
		t.Fatal(live, err)
	}
	for _, code := range []string{`[]`, `({source_warnings:[{source:"page"}],truncated:true})`} {
		clean, err := s.Submit(t.Context(), mode.Request{Code: code})
		if err != nil || !clean.HasResult || clean.Truncated || len(clean.SourceWarnings) != 0 || clean.SourceWarningsDropped != 0 {
			t.Fatal(clean, err)
		}
	}
}

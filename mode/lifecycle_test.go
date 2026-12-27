package mode_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestMode_LifecycleDefaultsRunAndZeroGojaBoundary(t *testing.T) {
	if mode.DefaultMaxResultBytes != 64*1024 {
		t.Fatalf("DefaultMaxResultBytes = %d, want 65536", mode.DefaultMaxResultBytes)
	}
	if mode.DefaultMaxCallStackSize != 1024 {
		t.Fatalf("DefaultMaxCallStackSize = %d, want 1024", mode.DefaultMaxCallStackSize)
	}
	if mode.DefaultMaxInputDepth != 128 {
		t.Fatalf("DefaultMaxInputDepth = %d, want 128", mode.DefaultMaxInputDepth)
	}
	if mode.DefaultMaxInputBytes != 32<<20 {
		t.Fatalf("DefaultMaxInputBytes = %d, want 32 MiB", mode.DefaultMaxInputBytes)
	}
	if mode.DefaultMaxModuleDepth != 64 || mode.DefaultMaxModules != 512 || mode.DefaultMaxTotalBytes != 32<<20 {
		t.Fatalf("unexpected module defaults: depth=%d modules=%d bytes=%d",
			mode.DefaultMaxModuleDepth, mode.DefaultMaxModules, mode.DefaultMaxTotalBytes)
	}
	if mode.DefaultMaxLogBytes != 16*1024 {
		t.Fatalf("DefaultMaxLogBytes = %d, want 16384", mode.DefaultMaxLogBytes)
	}
	if mode.DefaultMaxBackgroundLogBytes != 16*1024 {
		t.Fatalf("DefaultMaxBackgroundLogBytes = %d, want 16384", mode.DefaultMaxBackgroundLogBytes)
	}

	res, err := mode.Run(context.Background(), mode.Options{}, mode.Request{
		Code:   `console.log("hello", inputs.who); ({ greeting: "hi " + inputs.who })`,
		Inputs: map[string]any{"who": "doro"},
	})
	if err != nil {
		t.Fatalf("mode.Run: %v", err)
	}
	if res.SessionID == "" || res.Status != mode.StatusCompleted || !res.HasResult || res.Preview || res.Truncated {
		t.Fatalf("unexpected mode.Run result: %+v", res)
	}
	if len(res.Logs) != 1 || res.Logs[0].Message != "hello doro" {
		t.Fatalf("unexpected logs: %+v", res.Logs)
	}

	// Verify JSON serialization carries #35/#43 fields cleanly.
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal(mode.Result): %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if wire["session_id"] != res.SessionID || wire["status"] != "completed" || wire["has_result"] != true {
		t.Fatalf("unexpected wire JSON: %s", string(raw))
	}

	// Verify zero engine-specific types leak through mode.Run or (*mode.Session).ID.
	for _, fn := range []any{
		mode.Run,
		(*mode.Session).ID,
	} {
		ft := reflect.TypeOf(fn).String()
		for _, forbidden := range []string{"goja", "moejs", "moego"} {
			if strings.Contains(ft, forbidden) {
				t.Fatalf("exported mode API exposes %s type: %s", forbidden, ft)
			}
		}
	}
}

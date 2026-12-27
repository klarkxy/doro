package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
)

func TestDetachedPreviewStopsAfterFirstEdge(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	edges := 0
	r, err := NewRuntime(RuntimeOptions{
		SamplePreviews: true, MaxResultBytes: 64, InterruptGrace: 20 * time.Millisecond,
		Redact: func(s string) string { return s },
		RedactPreviewEdge: func(s string, tail bool) (string, bool) {
			edges++
			if !tail {
				cancel()
				<-release
			}
			return s, false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	got, err := r.Eval(ctx, "inputs.text", map[string]any{"text": strings.Repeat("界", 100000)})
	// Eval has already unregistered the interrupted scope, but the runtime
	// itself is still open. Let the callback resume and drain the loop.
	close(release)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || !ev.Stuck || got.HasResult {
		t.Fatalf("expected a detached turn, got %+v, %v", got, err)
	}
	idle := make(chan struct{})
	if !r.loop.RunOnLoop(func(*goja.Runtime) { close(idle) }) {
		t.Fatal("loop closed")
	}
	select {
	case <-idle:
	case <-time.After(2 * time.Second):
		t.Fatal("preview did not unwind")
	}
	if edges != 1 {
		t.Fatalf("detached preview invoked %d edge callbacks", edges)
	}
}

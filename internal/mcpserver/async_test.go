package mcpserver

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func openAsyncWindow(t *testing.T, exports map[string]any) windowClient {
	t.Helper()
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", exports); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{TrustMode: true, Modules: reg, DisableArchive: true, DisableReaper: true})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	t.Cleanup(cleanup)
	return windowClient{srv, cs, cleanup}
}

func TestMCPWindowCrossTurnPromise(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan context.Context, 1)
	c := openAsyncWindow(t, map[string]any{
		"work": mode.NewFunc("probe.work", func(ctx context.Context, _ []any) (any, error) {
			calls.Add(1)
			started <- ctx
			select {
			case <-release:
				return "done", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})
	runAs := func(name, code string) RunCodeOutput {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := c.cs.CallTool(ctx, &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": "shared", "inputs": map[string]any{"name": name}, "code": code,
		}})
		if err != nil {
			t.Fatal(err)
		}
		out := decodeRunCodeOutput(t, res)
		if res.IsError || out.Status != "completed" {
			t.Fatalf("%s: %+v", name, out)
		}
		return out
	}

	// Leave the actual host operation outstanding across two completed MCP requests.
	first := runAs("Alice", `
		const work = require("probe").work();
		const readName = () => inputs.name;
		const a = work.then(v => { console.log(inputs.name); return inputs.name + ":" + v });
	`)
	if first.HasResult {
		t.Fatalf("declaration returned a result: %+v", first)
	}
	select {
	case ctx := <-started:
		if _, bounded := ctx.Deadline(); !bounded || ctx.Err() != nil {
			t.Fatalf("expected a live host call with the original deadline, got bounded=%v err=%v", bounded, ctx.Err())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host call never started")
	}
	second := runAs("Bob", `
		const b = work.then(v => { console.log(inputs.name); return inputs.name + ":" + v });
		const reused = work.then(readName); // Defined by Alice, registered by Bob.
		console.log("foreground", inputs.name);
		"other work"
	`)
	if second.Result != "other work" || !reflect.DeepEqual(second.Logs, []mode.LogEntry{{Level: "log", Message: "foreground Bob"}}) {
		t.Fatalf("intervening foreground: %+v", second)
	}

	close(release)
	third := c.run(t, "shared", `[await a, await b, await reused, await work, await work].join("|")`)
	if third.Result != "Alice:done|Bob:done|Alice|done|done" || len(third.Logs) != 0 || calls.Load() != 1 {
		t.Fatalf("await: %+v, calls=%d", third, calls.Load())
	}
	// The callbacks can finish on either side of the third submission's log drain.
	fourth := c.run(t, "shared", `"next"`)
	bg := append(third.BackgroundLogs, fourth.BackgroundLogs...)
	if !reflect.DeepEqual(bg, []mode.LogEntry{{Level: "log", Message: "Alice"}, {Level: "log", Message: "Bob"}}) {
		t.Fatalf("background logs: %+v", bg)
	}
}

func TestMCPWindowReturnedPromiseKeepsForeground(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	c := openAsyncWindow(t, map[string]any{
		"wait": mode.NewFunc("probe.wait", func(ctx context.Context, _ []any) (any, error) {
			close(started)
			select {
			case <-release:
				return "ready", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	call := func(code string) (*mcp.CallToolResult, error) {
		return c.cs.CallTool(ctx, &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": "serial", "code": code,
		}})
	}
	type reply struct {
		res *mcp.CallToolResult
		err error
	}
	done := make(chan reply, 1)
	go func() {
		res, err := call(`return require("probe").wait()`)
		done <- reply{res, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The existing run_code contract rejects concurrent submissions; none may overtake.
	res, err := call(`globalThis.overtook = true`)
	if err != nil || !res.IsError || decodeRunCodeOutput(t, res).Status != "busy" {
		t.Fatalf("competing request: %v, %v", res, err)
	}
	close(release)
	got := <-done
	if got.err != nil || got.res.IsError || decodeRunCodeOutput(t, got.res).Result != "ready" {
		t.Fatalf("foreground: %v, %v", got.res, got.err)
	}
	c.want(t, "serial", `[_, _1, typeof overtook].join("|")`, "ready|ready|undefined")
}

func TestMCPWindowDelayedErrorsStayInBackground(t *testing.T) {
	c := openAsyncWindow(t, nil)
	c.run(t, "logs", `
		let resume;
		const gate = new Promise(resolve => { resume = resolve });
		const done = gate.then(() => new Promise(resolve => setTimeout(() => {
			console.log("timer log");
			Promise.reject(new Error("detached"));
			resolve();
			throw new Error("timer threw");
		}, 0)));
		_error = "previous";
	`)
	// Trigger the old turn's timer during this foreground turn. Wait one more
	// loop job so the error hooks have run before the next background log drain.
	got := c.run(t, "logs", `resume(); await done; await sleep(0); "foreground"`)
	if got.Result != "foreground" || len(got.Logs) != 0 {
		t.Fatalf("foreground: %+v", got)
	}
	next := c.run(t, "logs", `[_, _error].join("|")`)
	if next.Result != "foreground|previous" || len(next.Logs) != 0 || len(next.BackgroundLogs) != 3 {
		t.Fatalf("next turn: %+v", next)
	}
	for _, want := range []string{"timer log", "timer threw", "detached"} {
		found := false
		for _, entry := range next.BackgroundLogs {
			if strings.Contains(entry.Message, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("missing %q in %+v", want, next.BackgroundLogs)
		}
	}
	if logs := c.run(t, "logs", "1").BackgroundLogs; len(logs) != 0 {
		t.Errorf("background logs delivered twice: %+v", logs)
	}
}

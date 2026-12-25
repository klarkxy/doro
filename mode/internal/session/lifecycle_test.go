package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

func TestSession_MultiTurnFetchAnalyzeSummarizeAndErrorRecovery(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("data", map[string]any{
		"fetchRows": session.NewFunc("data.fetchRows", func(_ context.Context, _ []any) (any, error) {
			return []map[string]any{
				{"service": "auth", "latency": 120, "ok": true},
				{"service": "billing", "latency": 450, "ok": false},
				{"service": "search", "latency": 310, "ok": false},
			}, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	if sess.ID() == "" {
		t.Fatalf("expected non-empty session ID")
	}

	ctx := context.Background()

	// Turn 1: fetch
	r1, err := sess.Submit(ctx, session.Request{
		Code: `const rows = await require("data").fetchRows(); rows.length`,
	})
	if err != nil || r1.Status != session.StatusCompleted || r1.Value != int64(3) || r1.SessionID != sess.ID() {
		t.Fatalf("turn 1 fetch mismatch: res=%+v err=%v", r1, err)
	}

	// Turn 2: intentional runtime exception must NOT corrupt window state.
	rErr, err := sess.Submit(ctx, session.Request{
		Code: `throw new Error("transient analysis mistake")`,
	})
	if !errors.Is(err, session.ErrRuntime) || rErr.SessionClosed || sess.Closed() || rErr.SessionID != sess.ID() {
		t.Fatalf("turn 2 error mismatch: res=%+v err=%v", rErr, err)
	}

	// Turn 3: analyze using Turn 1's variable
	r3, err := sess.Submit(ctx, session.Request{
		Code: `const failing = rows.filter(r => !r.ok); failing.length`,
	})
	if err != nil || r3.Value != int64(2) {
		t.Fatalf("turn 3 analyze mismatch: res=%+v err=%v", r3, err)
	}

	// Turn 4: summarize using Turn 3's variable
	r4, err := sess.Submit(ctx, session.Request{
		Code: `({ count: failing.length, services: failing.map(r => r.service), maxLatency: Math.max(...failing.map(r => r.latency)) })`,
	})
	if err != nil || r4.Preview || r4.Truncated {
		t.Fatalf("turn 4 summarize failed: res=%+v err=%v", r4, err)
	}
	wantSummary := map[string]any{
		"count":      int64(2),
		"services":   []any{"billing", "search"},
		"maxLatency": int64(450),
	}
	if !reflect.DeepEqual(r4.Value, wantSummary) {
		t.Fatalf("turn 4 summary = %#v, want %#v", r4.Value, wantSummary)
	}
}

func TestSession_TwoIndependentSessionsAndBusy(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("gate", map[string]any{
		"wait": session.NewFunc("gate.wait", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-release:
				return "released", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})

	sessA, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New A: %v", err)
	}
	defer sessA.Close()

	sessB, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New B: %v", err)
	}
	defer sessB.Close()

	if sessA.ID() == sessB.ID() {
		t.Fatalf("expected distinct session IDs, both got %q", sessA.ID())
	}

	// Start A running a blocking async host call.
	aDone := make(chan session.Result, 1)
	aErr := make(chan error, 1)
	go func() {
		res, sErr := sessA.Submit(context.Background(), session.Request{
			Code: `const secret = "A-only"; await require("gate").wait()`,
		})
		aDone <- res
		aErr <- sErr
	}()

	<-started

	// While A is busy, concurrent submit on A fails immediately with StatusBusy / ErrBusy.
	busyRes, busyErr := sessA.Submit(context.Background(), session.Request{Code: `1 + 1`})
	if !errors.Is(busyErr, session.ErrBusy) || busyRes.Status != session.StatusBusy || busyRes.SessionID != sessA.ID() {
		t.Fatalf("expected StatusBusy on A, got res=%+v err=%v", busyRes, busyErr)
	}

	// While A is still running, Session B executes and completes independently without seeing A's globals.
	resB, errB := sessB.Submit(context.Background(), session.Request{
		Code: `typeof secret === "undefined" ? "isolated-B" : "leaked"`,
	})
	if errB != nil || resB.Status != session.StatusCompleted || resB.Value != "isolated-B" || resB.SessionID != sessB.ID() {
		t.Fatalf("Session B failed while A running: res=%+v err=%v", resB, errB)
	}

	close(release)
	if sErr := <-aErr; sErr != nil {
		t.Fatalf("Session A failed: %v", sErr)
	}
	if resA := <-aDone; resA.Value != "released" {
		t.Fatalf("Session A result = %+v, want 'released'", resA)
	}
}

func TestSession_SoftTimeoutPreservesWindowAndVars(t *testing.T) {
	sess1, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New 1: %v", err)
	}
	defer sess1.Close()

	ctx := context.Background()
	if _, err := sess1.Submit(ctx, session.Request{Code: `const legacy = "kept-state"`}); err != nil {
		t.Fatalf("seed turn: %v", err)
	}

	// Infinite loop hits timeout -> soft interrupt preserves session & variables (StatePartial: true, SessionClosed: false).
	entered := make(chan struct{})
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("p", map[string]any{
		"ready": session.NewSyncFunc("p.ready", func(context.Context, []any) (any, error) {
			close(entered)
			return nil, nil
		}),
	})
	_ = sess1.Close()
	sess1, err = session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New 1b: %v", err)
	}
	defer sess1.Close()
	if _, err := sess1.Submit(ctx, session.Request{Code: `const legacy = "kept-state"`}); err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	toCtx, toCancel := context.WithCancel(ctx)
	defer toCancel()
	go func() {
		<-entered
		toCancel()
	}()
	resTO, err := sess1.Submit(toCtx, session.Request{
		Code: `let partial = 7; require("p").ready(); while (true) {}`,
	})
	if !errors.Is(err, session.ErrInterrupted) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected ErrInterrupted wrapping Canceled, got %v", err)
	}
	if resTO.Status != session.StatusInterrupted || resTO.SessionClosed || !resTO.StatePartial || resTO.SessionID != sess1.ID() {
		t.Fatalf("soft interrupt result mismatch: res=%+v err=%v", resTO, err)
	}
	if sess1.Closed() {
		t.Fatalf("expected soft-interrupted session to remain open")
	}

	// Same session remains usable and retains prior + partial variables.
	resAfter, err := sess1.Submit(ctx, session.Request{Code: `[legacy, partial]`})
	if err != nil || !reflect.DeepEqual(resAfter.Value, []any{"kept-state", int64(7)}) {
		t.Fatalf("post-soft-timeout submit failed: res=%+v err=%v", resAfter, err)
	}

	// Explicit Close marks session closed and prevents reuse; fresh session has distinct ID and clean globals.
	if err := sess1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	resClosed, err := sess1.Submit(ctx, session.Request{Code: `legacy`})
	if !errors.Is(err, session.ErrClosed) || resClosed.Status != session.StatusClosed || !resClosed.SessionClosed || resClosed.SessionID != sess1.ID() {
		t.Fatalf("expected StatusClosed on dead session, got res=%+v err=%v", resClosed, err)
	}

	sess2, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New 2: %v", err)
	}
	defer sess2.Close()

	if sess2.ID() == sess1.ID() {
		t.Fatalf("session ID reused across windows: %q", sess2.ID())
	}
	resFresh, err := sess2.Submit(ctx, session.Request{Code: `typeof legacy`})
	if err != nil || resFresh.Value != "undefined" {
		t.Fatalf("fresh session saw old variable: res=%+v err=%v", resFresh, err)
	}
}

func TestSession_PreviewsTruncationAndBoundedLogsOverflow(t *testing.T) {
	sess, err := session.New(session.Options{
		MaxResultBytes:        128,
		MaxLogBytes:           80,
		MaxBackgroundLogBytes: 120,
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// 1. Non-JSON results return Preview: true and keep window healthy.
	for _, code := range []string{
		`undefined`,
		`123456789012345678901234567890n`,
		`function f() {}; f`,
		`const o = { a: 1 }; o.self = o; o`,
		`new Map([["k", "v"]])`,
		`new Set([1, 2, 3])`,
	} {
		res, err := sess.Submit(ctx, session.Request{Code: code})
		if err != nil {
			t.Fatalf("code %q unexpected error: %v", code, err)
		}
		if !res.HasResult || !res.Preview {
			t.Fatalf("code %q expected HasResult=true Preview=true, got %+v", code, res)
		}
		if _, jErr := json.Marshal(res); jErr != nil {
			t.Fatalf("json.Marshal(Result) failed for %q: %v", code, jErr)
		}
	}

	// 2. Oversized result truncates with Truncated: true and Preview: true.
	resBig, err := sess.Submit(ctx, session.Request{Code: `"x".repeat(500)`})
	if err != nil {
		t.Fatalf("oversized result error: %v", err)
	}
	if !resBig.HasResult || !resBig.Preview || !resBig.Truncated {
		t.Fatalf("expected Preview=true Truncated=true, got %+v", resBig)
	}
	if s := fmt.Sprint(resBig.Value); len(s) > 128 {
		t.Fatalf("truncated result exceeded 128 bytes: len=%d", len(s))
	}

	// 3. Foreground console log overflow sets LogsTruncated & LogsDropped.
	resLogs, err := sess.Submit(ctx, session.Request{
		Code: `
			for (let i = 0; i < 10; i++) {
				console.log("fg-entry-" + i + "-padding-12345");
			}
			"ok-logs"
		`,
	})
	if err != nil {
		t.Fatalf("foreground log overflow turn error: %v", err)
	}
	if !resLogs.LogsTruncated || resLogs.LogsDropped <= 0 || len(resLogs.Logs) == 0 {
		t.Fatalf("expected foreground log truncation & drops, got truncated=%v dropped=%d count=%d",
			resLogs.LogsTruncated, resLogs.LogsDropped, len(resLogs.Logs))
	}

	// 4. Single oversized foreground log entry is truncated cleanly instead of disappearing.
	resSingleHuge, err := sess.Submit(ctx, session.Request{
		Code: `console.log("你好世界".repeat(50)); "ok-single"`,
	})
	if err != nil {
		t.Fatalf("single huge log turn error: %v", err)
	}
	if !resSingleHuge.LogsTruncated || len(resSingleHuge.Logs) != 1 || len(resSingleHuge.Logs[0].Message) > 80 {
		t.Fatalf("single huge log not cleanly truncated: %+v", resSingleHuge)
	}

	// 5. Immediate detached unhandled Promise rejection is flushed before turn completes (no sleep needed!).
	_, err = sess.Submit(ctx, session.Request{
		Code: `
			Promise.reject(new Error("detached-unhandled-err"));
			Promise.reject(new Error("handled-later")).catch(() => {});
			"turn-with-rejection"
		`,
	})
	if err != nil {
		t.Fatalf("turn with rejection failed: %v", err)
	}
	resNext, err := sess.Submit(ctx, session.Request{Code: `"drain-detached"`})
	if err != nil {
		t.Fatalf("drain turn failed: %v", err)
	}
	var sawDetached, sawHandled bool
	for _, entry := range resNext.BackgroundLogs {
		if strings.Contains(entry.Message, "detached-unhandled-err") {
			sawDetached = true
		}
		if strings.Contains(entry.Message, "handled-later") {
			sawHandled = true
		}
	}
	if !sawDetached || sawHandled {
		t.Fatalf("background rejection tracking mismatch: sawDetached=%v sawHandled=%v logs=%+v",
			sawDetached, sawHandled, resNext.BackgroundLogs)
	}

	// 6. Background timer logs + timer unhandled rejections overflow -> reports BackgroundLogsTruncated & BackgroundLogsDropped.
	_, err = sess.Submit(ctx, session.Request{
		Code: `
			setTimeout(() => {
				for (let i = 0; i < 12; i++) {
					console.log("bg-burst-entry-" + i + "-padding-12345");
				}
				Promise.reject(new Error("bg-timer-unhandled"));
			}, 15);
			"scheduled"
		`,
	})
	if err != nil {
		t.Fatalf("schedule bg burst failed: %v", err)
	}
	var resBg session.Result
	bgDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(bgDeadline) {
		resBg, err = sess.Submit(ctx, session.Request{Code: `"after-bg"`})
		if err != nil {
			t.Fatalf("after-bg turn failed: %v", err)
		}
		if resBg.BackgroundLogsTruncated && resBg.BackgroundLogsDropped > 0 && len(resBg.BackgroundLogs) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !resBg.BackgroundLogsTruncated || resBg.BackgroundLogsDropped <= 0 || len(resBg.BackgroundLogs) == 0 {
		t.Fatalf("expected background log overflow with dropped count, got truncated=%v dropped=%d logs=%+v",
			resBg.BackgroundLogsTruncated, resBg.BackgroundLogsDropped, resBg.BackgroundLogs)
	}
}

func TestSession_CloseIdleAndRunningZeroLeaksAndOneShotParity(t *testing.T) {
	// Warm up Go runtime before recording baseline goroutine count.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	var postCloseTicks atomic.Int32
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("probe", map[string]any{
		"tick": session.NewSyncFunc("probe.tick", func(context.Context, []any) (any, error) {
			return postCloseTicks.Add(1), nil
		}),
	})

	// A. Close while idle with active setInterval & setTimeout -> zero post-close callbacks.
	for range 3 {
		sess, err := session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New idle: %v", err)
		}
		if _, err := sess.Submit(context.Background(), session.Request{
			Code: `
				const p = require("probe");
				setInterval(() => { p.tick(); }, 15);
				setTimeout(() => { p.tick(); }, 20);
				"armed"
			`,
		}); err != nil {
			t.Fatalf("arm timers: %v", err)
		}
		if err := sess.Close(); err != nil {
			t.Fatalf("Close idle: %v", err)
		}
		// Repeated Close() is idempotent.
		if err := sess.Close(); err != nil {
			t.Fatalf("repeated Close: %v", err)
		}
	}
	afterIdleClose := postCloseTicks.Load()
	time.Sleep(80 * time.Millisecond)
	if postCloseTicks.Load() != afterIdleClose {
		t.Fatalf("timers fired after idle Close(): before=%d after=%d", afterIdleClose, postCloseTicks.Load())
	}

	// B. Close while actively running while(true){} and active setInterval.
	for range 3 {
		entered := make(chan struct{})
		gateReg := modules.NewStaticRegistry(nil)
		_ = gateReg.RegisterNative("gate", map[string]any{
			"enter": session.NewSyncFunc("gate.enter", func(context.Context, []any) (any, error) {
				select {
				case <-entered:
				default:
					close(entered)
				}
				return nil, nil
			}),
			"tick": session.NewSyncFunc("gate.tick", func(context.Context, []any) (any, error) {
				return postCloseTicks.Add(1), nil
			}),
		})

		sess, err := session.New(session.Options{Modules: gateReg})
		if err != nil {
			t.Fatalf("session.New running: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, sErr := sess.Submit(context.Background(), session.Request{
				Code: `
					const g = require("gate");
					setInterval(() => { g.tick(); }, 10);
					g.enter();
					while (true) {}
				`,
			})
			done <- sErr
		}()

		<-entered
		if err := sess.Close(); err != nil {
			t.Fatalf("Close running: %v", err)
		}
		select {
		case sErr := <-done:
			if !errors.Is(sErr, session.ErrClosed) {
				t.Fatalf("expected ErrClosed on Close during while(true), got %v", sErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Submit hung after Close() during while(true)")
		}
	}
	afterRunningClose := postCloseTicks.Load()
	time.Sleep(80 * time.Millisecond)
	if postCloseTicks.Load() != afterRunningClose {
		t.Fatalf("timers fired after running Close(): before=%d after=%d", afterRunningClose, postCloseTicks.Load())
	}

	// C. One-shot session.Run matches explicit New + Submit + Close.
	runCases := []session.Request{
		{Code: `console.log("hi"); inputs.x * 2`, Inputs: map[string]any{"x": 21}},
		{Code: `new Set([1, 2])`},
		{Code: `const x = ;`},
		{Code: `throw new Error("boom")`},
		{Code: `while (true) {}`, Timeout: 150 * time.Millisecond},
	}
	for i, req := range runCases {
		rOne, eOne := session.Run(context.Background(), session.Options{}, req)

		sess, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("case %d New: %v", i, err)
		}
		rExp, eExp := sess.Submit(context.Background(), req)
		_ = sess.Close()

		if (eOne == nil) != (eExp == nil) {
			t.Fatalf("case %d err mismatch: Run=%v explicit=%v", i, eOne, eExp)
		}
		if rOne.SessionID == "" || rOne.SessionID == rExp.SessionID {
			t.Fatalf("case %d expected unique SessionID: Run=%q explicit=%q", i, rOne.SessionID, rExp.SessionID)
		}
		// Compare every field except the unique SessionID.
		rOne.SessionID = ""
		rExp.SessionID = ""
		if !reflect.DeepEqual(rOne, rExp) {
			t.Fatalf("case %d Result mismatch:\nRun:      %+v\nExplicit: %+v", i, rOne, rExp)
		}
	}

	// Verify goroutine count returns to baseline (allow small runtime GC/finalizer jitter <= 2).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d final=%d", baseGoroutines, runtime.NumGoroutine())
}

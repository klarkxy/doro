package mode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestMode_OnConsoleStreamingLevelsRedactionAndAttribution(t *testing.T) {
	const (
		secret      = "sk-live-CONSOLE-SECRET-42"
		tricky      = "sk-line1\n\"quoted\\secret\""
		splitSecret = "SPLIT SECRET TOKEN"
	)
	redact := func(s string) string {
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
		s = strings.ReplaceAll(s, tricky, "[REDACTED]")
		s = strings.ReplaceAll(s, splitSecret, "[REDACTED]")
		return s
	}

	firstArrived := make(chan struct{})
	releaseTurn := make(chan struct{})
	var firstOnce sync.Once

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("gate", map[string]any{
		"wait": mode.NewFunc("gate.wait", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-releaseTurn:
				return "released", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var (
		mu     sync.Mutex
		events []mode.ConsoleEvent
	)
	sess, err := mode.New(mode.Options{
		Modules: reg,
		Redact:  redact,
		OnConsole: func(ev mode.ConsoleEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			if ev.Entry.Message == "FIRST_LIVE" {
				firstOnce.Do(func() { close(firstArrived) })
			}
		},
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer func() {
		select {
		case <-releaseTurn:
		default:
			close(releaseTurn)
		}
		_ = sess.Close()
	}()

	ctx := context.Background()

	// Internal Bootstrap logs must NOT trigger OnConsole or leak into Turn 1.
	if err := sess.Bootstrap(ctx, `console.log("bootstrap-hidden"); console.error("bootstrap-err");`); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if _, err := sess.Submit(ctx, mode.Request{Code: `console.warn("internal-hidden");`, Internal: true}); err != nil {
		t.Fatalf("Internal Submit: %v", err)
	}
	mu.Lock()
	if len(events) != 0 {
		t.Fatalf("Internal/Bootstrap emitted OnConsole events: %+v", events)
	}
	mu.Unlock()

	// Turn 1: live streaming arrives BEFORE turn completes!
	type submitOut struct {
		res mode.Result
		err error
	}
	doneCh := make(chan submitOut, 1)
	go func() {
		r, e := sess.Submit(ctx, mode.Request{
			Actor: "runner",
			Code: fmt.Sprintf(`
				const liveObj = { token: %q, tricky: %q };
				console.log("FIRST_LIVE");
				await require("gate").wait();
				console.info("info-secret", %q);
				console.warn("SPLIT", "SECRET", "TOKEN");
				console.error({ msg: %q, boxed: new String(%q), [%q]: 1 });
				console.debug(new Error("boom:" + %q));
				console.log();
				liveObj.token === %q && liveObj.tricky === %q
			`, secret, tricky, secret, tricky, tricky, tricky, secret, secret, tricky),
		})
		doneCh <- submitOut{res: r, err: e}
	}()

	select {
	case <-firstArrived:
		select {
		case out := <-doneCh:
			t.Fatalf("turn completed before release gate: %+v", out)
		default:
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for live FIRST_LIVE console event")
	}

	close(releaseTurn)
	var out submitOut
	select {
	case out = <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("turn 1 hung after releasing gate")
	}
	if out.err != nil || out.res.Status != mode.StatusCompleted || out.res.Value != true {
		t.Fatalf("turn 1 = (%+v, %v), want Value=true (live object unmutated)", out.res, out.err)
	}

	// Turn 2: exit() inside console.log toJSON must NOT emit a bogus console event.
	rExit, err := sess.Submit(ctx, mode.Request{
		Actor: "runner",
		Code:  `console.log({ toJSON() { exit(9); return "MUST_NOT_EMIT"; } });`,
	})
	if err != nil || !rExit.ExitRequested || rExit.ExitCode != 9 {
		t.Fatalf("turn 2 exit in toJSON = (%+v, %v)", rExit, err)
	}

	mu.Lock()
	got := append([]mode.ConsoleEvent(nil), events...)
	mu.Unlock()

	wantLevels := []string{"log", "info", "warn", "error", "debug", "log"}
	if len(got) != len(wantLevels) {
		t.Fatalf("OnConsole count = %d, want %d: %+v", len(got), len(wantLevels), got)
	}
	if len(out.res.Logs) != len(wantLevels) {
		t.Fatalf("Result.Logs count = %d, want %d: %+v", len(out.res.Logs), len(wantLevels), out.res.Logs)
	}
	for i, lvl := range wantLevels {
		ev := got[i]
		if ev.SessionID != sess.ID() || ev.TurnSeq != 1 || ev.Actor != "runner" || ev.FloorDepth != 0 || ev.Background || !ev.Buffered {
			t.Errorf("event[%d] attribution mismatch: %+v", i, ev)
		}
		if ev.Entry.Level != lvl {
			t.Errorf("event[%d] level = %q, want %q", i, ev.Entry.Level, lvl)
		}
		if ev.Entry != out.res.Logs[i] {
			t.Errorf("event[%d] Entry = %+v != Result.Logs[%d] = %+v", i, ev.Entry, i, out.res.Logs[i])
		}
		for _, forbidden := range []string{secret, tricky, splitSecret, "sk-line1", "MUST_NOT_EMIT"} {
			if strings.Contains(ev.Entry.Message, forbidden) {
				t.Errorf("event[%d] leaked %q: %q", i, forbidden, ev.Entry.Message)
			}
		}
	}
	if got[1].Entry.Message != "info-secret [REDACTED]" {
		t.Errorf("info message = %q", got[1].Entry.Message)
	}
	if got[2].Entry.Message != "[REDACTED]" {
		t.Errorf("warn split-secret message = %q", got[2].Entry.Message)
	}
	if got[3].Entry.Message != `{"msg":"[REDACTED]","boxed":"[REDACTED]","[REDACTED]":1}` {
		t.Errorf("error object message = %q", got[3].Entry.Message)
	}
	if !strings.Contains(got[4].Entry.Message, "Error: boom:[REDACTED]") {
		t.Errorf("debug error message = %q", got[4].Entry.Message)
	}
	if got[5].Entry.Message != "" {
		t.Errorf("empty console.log() message = %q, want empty string", got[5].Entry.Message)
	}
}

func TestMode_OnConsoleBudgetAndBackgroundParity(t *testing.T) {
	const secret = "sk-budget-secret-777"
	redact := func(s string) string {
		return strings.ReplaceAll(s, secret, "***")
	}

	runBudgetCase := func(withObserver bool) (mode.Result, mode.Result, []mode.ConsoleEvent) {
		t.Helper()
		var (
			mu     sync.Mutex
			events []mode.ConsoleEvent
		)
		bgMarked := make(chan struct{})
		var bgOnce sync.Once
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("probe", map[string]any{
			"done": mode.NewSyncFunc("probe.done", func(context.Context, []any) (any, error) {
				bgOnce.Do(func() { close(bgMarked) })
				return nil, nil
			}),
		}); err != nil {
			t.Fatalf("RegisterNative: %v", err)
		}

		opts := mode.Options{
			Modules:               reg,
			MaxLogBytes:           64,
			MaxBackgroundLogBytes: 80,
			Redact:                redact,
		}
		if withObserver {
			opts.OnConsole = func(ev mode.ConsoleEvent) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			}
		}
		sess, err := mode.New(opts)
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		ctx := context.Background()
		// Turn 1: single oversized entry (>64B) followed by two more entries -> first truncated in Logs, next two dropped.
		r1, err := sess.Submit(ctx, mode.Request{
			Actor: "budget",
			Code: fmt.Sprintf(`
				console.log("HEAD-" + "a".repeat(80) + "-" + %q + "-TAIL");
				console.warn("SECOND-" + %q);
				console.error("THIRD-" + %q);
				"ok1"
			`, secret, secret, secret),
		})
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}

		// Turn 2: schedule background console log, timer error, and unhandled rejection, then drain on Turn 3.
		// Keep console.log -> probe.done() -> throw sequential inside one timer callback so timer
		// firing order cannot race against the 80-byte background log budget.
		if _, err := sess.Submit(ctx, mode.Request{
			Code: fmt.Sprintf(`
				Promise.reject(new Error("rej:" + %q));
				setTimeout(() => {
					console.log("bg-console-" + %q);
					require("probe").done();
					throw new Error("bg-throw-" + %q);
				}, 5);
				"armed"
			`, secret, secret, secret),
		}); err != nil {
			t.Fatalf("turn 2: %v", err)
		}

		select {
		case <-bgMarked:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for background timer")
		}

		var drained mode.Result
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			r3, err := sess.Submit(ctx, mode.Request{Code: `"drain"`})
			if err != nil {
				t.Fatalf("turn 3: %v", err)
			}
			drained.BackgroundLogs = append(drained.BackgroundLogs, r3.BackgroundLogs...)
			drained.BackgroundLogsTruncated = drained.BackgroundLogsTruncated || r3.BackgroundLogsTruncated
			drained.BackgroundLogsDropped += r3.BackgroundLogsDropped
			if len(drained.BackgroundLogs) > 0 && (drained.BackgroundLogsTruncated || len(drained.BackgroundLogs) >= 3) {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		mu.Lock()
		gotEv := append([]mode.ConsoleEvent(nil), events...)
		mu.Unlock()
		return r1, drained, gotEv
	}

	r1NoObs, bgNoObs, _ := runBudgetCase(false)
	r1Obs, bgObs, events := runBudgetCase(true)

	// Result.Logs budget accounting must be IDENTICAL with or without OnConsole!
	if !reflect.DeepEqual(r1Obs.Logs, r1NoObs.Logs) ||
		r1Obs.LogsTruncated != r1NoObs.LogsTruncated ||
		r1Obs.LogsDropped != r1NoObs.LogsDropped {
		t.Fatalf("Result.Logs diverged with OnConsole:\nwith:    %+v (trunc=%v drop=%d)\nwithout: %+v (trunc=%v drop=%d)",
			r1Obs.Logs, r1Obs.LogsTruncated, r1Obs.LogsDropped,
			r1NoObs.Logs, r1NoObs.LogsTruncated, r1NoObs.LogsDropped)
	}
	if !r1Obs.LogsTruncated || r1Obs.LogsDropped != 2 || len(r1Obs.Logs) != 1 || len(r1Obs.Logs[0].Message) > 64 {
		t.Fatalf("unexpected Turn 1 bounded logs: %+v (trunc=%v drop=%d)", r1Obs.Logs, r1Obs.LogsTruncated, r1Obs.LogsDropped)
	}
	if !bgNoObs.BackgroundLogsTruncated || !bgObs.BackgroundLogsTruncated {
		t.Fatalf("expected BackgroundLogsTruncated=true in both runs: noObs=%+v obs=%+v", bgNoObs, bgObs)
	}

	// OnConsole must have received all 3 foreground entries (full redacted!) + 1 background console entry,
	// and MUST NOT have received timer error or unhandled rejection!
	var fgEv, bgEv []mode.ConsoleEvent
	for _, ev := range events {
		if strings.Contains(ev.Entry.Message, secret) {
			t.Fatalf("secret leaked in ConsoleEvent: %+v", ev)
		}
		if strings.Contains(ev.Entry.Message, "timer error") || strings.Contains(ev.Entry.Message, "unhandled promise rejection") {
			t.Fatalf("background runtime diagnostic unexpectedly sent to OnConsole: %+v", ev)
		}
		if ev.Background {
			bgEv = append(bgEv, ev)
		} else {
			fgEv = append(fgEv, ev)
		}
	}
	if len(fgEv) != 3 {
		t.Fatalf("foreground OnConsole count = %d, want 3: %+v", len(fgEv), fgEv)
	}
	wantFull := "HEAD-" + strings.Repeat("a", 80) + "-***-TAIL"
	if fgEv[0].Entry.Message != wantFull || !fgEv[0].Buffered {
		t.Fatalf("fgEv[0] = %+v, want full redacted message with Buffered=true", fgEv[0])
	}
	if fgEv[1].Entry.Message != "SECOND-***" || fgEv[1].Entry.Level != "warn" || fgEv[1].Buffered {
		t.Fatalf("fgEv[1] = %+v, want SECOND-*** warn Buffered=false", fgEv[1])
	}
	if fgEv[2].Entry.Message != "THIRD-***" || fgEv[2].Entry.Level != "error" || fgEv[2].Buffered {
		t.Fatalf("fgEv[2] = %+v, want THIRD-*** error Buffered=false", fgEv[2])
	}
	if len(bgEv) != 1 || bgEv[0].Entry.Message != "bg-console-***" || bgEv[0].TurnSeq != 0 || bgEv[0].Actor != "" || bgEv[0].FloorDepth != 0 {
		t.Fatalf("bgEv = %+v, want single background console event", bgEv)
	}
}

func TestMode_OnConsoleExcludesAndRedactsHostDeliveryDiagnostic(t *testing.T) {
	const secret = "sk-host-delivery-secret-999"
	release := make(chan struct{})
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("bg", map[string]any{
		"work": mode.NewFunc("bg.work", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-release:
				return map[string]any{"ok": true}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var (
		mu       sync.Mutex
		observed []mode.ConsoleEvent
	)
	sess, err := mode.New(mode.Options{
		Modules: reg,
		Redact: func(s string) string {
			return strings.ReplaceAll(s, secret, "[REDACTED]")
		},
		OnConsole: func(ev mode.ConsoleEvent) {
			mu.Lock()
			observed = append(observed, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		_ = sess.Close()
	}()

	// Arm an unawaited async host call whose background Promise settlement triggers
	// reportHostDeliveryError via a throwing Object.prototype.then getter containing secret.
	if _, err := sess.Submit(context.Background(), mode.Request{
		Code: fmt.Sprintf(`
			Object.defineProperty(Object.prototype, "then", {
				configurable: true,
				get() { throw new RangeError("Maximum call stack size exceeded: " + %q); }
			});
			const pending = require("bg").work();
			"armed"
		`, secret),
	}); err != nil {
		t.Fatalf("arm turn: %v", err)
	}

	close(release)

	var allBg []mode.LogEntry
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, err := sess.Submit(context.Background(), mode.Request{
			Code: `"drain"`,
		})
		if err != nil {
			t.Fatalf("drain turn: %v", err)
		}
		allBg = append(allBg, r.BackgroundLogs...)
		for _, entry := range allBg {
			if strings.Contains(entry.Message, "host delivery failed:") {
				goto done
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for host delivery diagnostic in BackgroundLogs; got %+v", allBg)

done:
	if _, err := sess.Submit(context.Background(), mode.Request{Code: `delete Object.prototype.then;`}); err != nil {
		t.Fatalf("cleanup Object.prototype.then: %v", err)
	}
	var sawRedacted bool
	for _, entry := range allBg {
		if strings.Contains(entry.Message, secret) {
			t.Fatalf("secret leaked in BackgroundLogs host delivery diagnostic: %+v", entry)
		}
		if strings.Contains(entry.Message, "host delivery failed:") && strings.Contains(entry.Message, "[REDACTED]") {
			sawRedacted = true
		}
	}
	if !sawRedacted {
		t.Fatalf("expected redacted host delivery diagnostic in BackgroundLogs, got %+v", allBg)
	}

	mu.Lock()
	gotObserved := append([]mode.ConsoleEvent(nil), observed...)
	mu.Unlock()
	if len(gotObserved) != 0 {
		t.Fatalf("host delivery diagnostic leaked to OnConsole: %+v", gotObserved)
	}
}

func TestMode_OnConsoleNestedBorrowFloorAndCallbackSafety(t *testing.T) {
	t.Run("nested_borrow_floor_attribution_and_serialization", func(t *testing.T) {
		var (
			sess     *mode.Session
			inFlight atomic.Int32
			maxConc  atomic.Int32
			mu       sync.Mutex
			timeline []string
			conEvs   []mode.ConsoleEvent
		)
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("agent", map[string]any{
			"ask": mode.NewFunc("agent.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "doro"}, func(childCtx context.Context) (any, error) {
					r, err := sess.Submit(childCtx, mode.Request{
						Actor: "doro",
						Code:  `console.log("nested-doro"); "doro-reply"`,
					})
					if err != nil {
						return nil, err
					}
					return r.Value, nil
				})
			}),
		}); err != nil {
			t.Fatalf("RegisterNative: %v", err)
		}

		var err error
		sess, err = mode.New(mode.Options{
			Modules: reg,
			OnTurnEvent: func(ev mode.TurnEvent) {
				mu.Lock()
				timeline = append(timeline, fmt.Sprintf("%s:%d:%s:%d", ev.Kind, ev.TurnSeq, ev.Actor, ev.FloorDepth))
				mu.Unlock()
			},
			OnConsole: func(ev mode.ConsoleEvent) {
				cur := inFlight.Add(1)
				for {
					prev := maxConc.Load()
					if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)

				// Read-only queries and reentrant Submit must NEVER deadlock inside OnConsole.
				if sess.ID() != ev.SessionID || sess.Closed() || sess.FloorDepth() <= 0 {
					t.Errorf("unexpected read-only session query in OnConsole: id=%q closed=%v depth=%d", sess.ID(), sess.Closed(), sess.FloorDepth())
				}
				if top, ok := sess.FloorTop(); !ok || top.Actor != ev.Actor || top.Depth != ev.FloorDepth {
					t.Errorf("FloorTop = (%+v, %v), want actor=%q depth=%d", top, ok, ev.Actor, ev.FloorDepth)
				}
				if _, busyErr := sess.Submit(context.Background(), mode.Request{Code: `1`}); !errors.Is(busyErr, mode.ErrBusy) {
					t.Errorf("reentrant Submit in OnConsole err = %v, want ErrBusy", busyErr)
				}

				mu.Lock()
				conEvs = append(conEvs, ev)
				timeline = append(timeline, fmt.Sprintf("console:%d:%s:%d:%s", ev.TurnSeq, ev.Actor, ev.FloorDepth, ev.Entry.Message))
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), mode.Request{
			Actor: "user",
			Code: `
				console.log("root-before");
				const reply = await require("agent").ask();
				console.log("root-after:" + reply);
				reply
			`,
		})
		if err != nil || res.Value != "doro-reply" {
			t.Fatalf("nested submit = (%+v, %v)", res, err)
		}
		if maxConc.Load() != 1 {
			t.Fatalf("OnConsole invoked concurrently (max in-flight=%d)", maxConc.Load())
		}
		wantTimeline := []string{
			"turn_start:1:user:0",
			"console:1:user:0:root-before",
			"turn_start:2:doro:1",
			"console:2:doro:1:nested-doro",
			"turn_end:2:doro:1",
			"console:1:user:0:root-after:doro-reply",
			"turn_end:1:user:0",
		}
		mu.Lock()
		gotTimeline := append([]string(nil), timeline...)
		mu.Unlock()
		if !reflect.DeepEqual(gotTimeline, wantTimeline) {
			t.Fatalf("timeline mismatch:\ngot:  %v\nwant: %v", gotTimeline, wantTimeline)
		}
	})

	t.Run("interrupt_top_from_on_console_soft_interrupts_without_deadlock", func(t *testing.T) {
		var sess *mode.Session
		var err error
		sess, err = mode.New(mode.Options{
			OnConsole: func(ev mode.ConsoleEvent) {
				if ev.Entry.Message == "TRIGGER_INTERRUPT" {
					sess.InterruptTop()
				}
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		if _, err := sess.Submit(context.Background(), mode.Request{Code: `const alive = 77;`}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		res, err := sess.Submit(context.Background(), mode.Request{
			Code: `console.log("TRIGGER_INTERRUPT"); while (true) {}`,
		})
		if !errors.Is(err, mode.ErrInterrupted) || res.SessionClosed || sess.Closed() {
			t.Fatalf("InterruptTop from OnConsole = (%+v, %v) closed=%v", res, err, sess.Closed())
		}
		chk, err := sess.Submit(context.Background(), mode.Request{Code: `alive`})
		if err != nil || chk.Value != int64(77) {
			t.Fatalf("post-interrupt check = (%+v, %v)", chk, err)
		}
	})

	t.Run("interrupt_top_from_on_console_under_gomaxprocs_1", func(t *testing.T) {
		prevProcs := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(prevProcs)

		var sess *mode.Session
		var err error
		sess, err = mode.New(mode.Options{
			OnConsole: func(ev mode.ConsoleEvent) {
				if ev.Entry.Message == "stop" {
					sess.InterruptTop()
				}
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), mode.Request{
			Code: `globalThis.after = false; console.log("stop"); globalThis.after = true; exit(7);`,
		})
		if !errors.Is(err, mode.ErrInterrupted) || res.Status != mode.StatusInterrupted || res.ExitRequested || res.ExitCode != 0 {
			t.Fatalf("GOMAXPROCS=1 InterruptTop from OnConsole = (%+v, %v), want ErrInterrupted without exit", res, err)
		}
		chk, err := sess.Submit(context.Background(), mode.Request{Code: `globalThis.after`})
		if err != nil || chk.Value != false {
			t.Fatalf("trailing statement ran after OnConsole InterruptTop under GOMAXPROCS=1: (%+v, %v)", chk, err)
		}
	})

	t.Run("background_on_console_interrupt_top_stops_queued_foreground_promise_under_gomaxprocs_1", func(t *testing.T) {
		prevProcs := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(prevProcs)

		var sess *mode.Session
		var err error
		sess, err = mode.New(mode.Options{
			OnConsole: func(ev mode.ConsoleEvent) {
				if ev.Background && ev.Entry.Message == "stop" {
					sess.InterruptTop()
				}
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		// Turn 1 arms a background Promise reaction on p.
		if _, err := sess.Submit(context.Background(), mode.Request{
			Code: `globalThis.bgFinished = false; globalThis.p = new Promise(r => { globalThis.resolveP = r; }); p.then(() => { console.log("stop"); globalThis.bgFinished = true; }); "armed"`,
		}); err != nil {
			t.Fatalf("turn 1: %v", err)
		}

		// Turn 2 queues a foreground Promise reaction right behind Turn 1's background reaction.
		res, err := sess.Submit(context.Background(), mode.Request{
			Code: `globalThis.after = false; p.then(() => { globalThis.after = true; exit(7); }); resolveP(); await new Promise(() => {})`,
		})
		if !errors.Is(err, mode.ErrInterrupted) || res.Status != mode.StatusInterrupted || res.ExitRequested || res.ExitCode != 0 {
			t.Fatalf("bg OnConsole InterruptTop = (%+v, %v), want ErrInterrupted without exit", res, err)
		}
		chk, err := sess.Submit(context.Background(), mode.Request{Code: `[globalThis.bgFinished, globalThis.after]`})
		if err != nil || !reflect.DeepEqual(chk.Value, []any{true, false}) {
			t.Fatalf("post-bg-interrupt state = (%+v, %v), want [true, false]", chk, err)
		}
	})

	t.Run("on_console_redacts_json_escaped_proxy_and_nonplain_secret_keys", func(t *testing.T) {
		const secretKey = `secret"tok`
		const multiSecret = "sk-line1\n\"quoted\\secret\""
		var (
			mu       sync.Mutex
			observed []mode.ConsoleEvent
		)
		sess, err := mode.New(mode.Options{
			MaxLogBytes: 8, // force 2nd/3rd logs out of Result.Logs while still sent to OnConsole
			Redact: func(s string) string {
				s = strings.ReplaceAll(s, secretKey, "***")
				s = strings.ReplaceAll(s, multiSecret, "***")
				return s
			},
			OnConsole: func(ev mode.ConsoleEvent) {
				mu.Lock()
				observed = append(observed, ev)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), mode.Request{
			Code: fmt.Sprintf(`
				let gets = 0;
				const p = new Proxy({ [%q]: 1 }, {
					get(target, prop, receiver) {
						if (prop === %q) gets++;
						return Reflect.get(target, prop, receiver);
					}
				});
				console.log("abc");
				console.log(p);
				console.log(Object.assign(new Set(), { [%q]: 2 }));
				gets
			`, secretKey, secretKey, multiSecret),
		})
		if err != nil || res.Status != mode.StatusCompleted || res.Value != int64(1) {
			t.Fatalf("proxy escaped-key redaction submit = (%+v, %v), want gets=1", res, err)
		}
		mu.Lock()
		got := append([]mode.ConsoleEvent(nil), observed...)
		mu.Unlock()
		if len(got) != 3 {
			t.Fatalf("observed %d events, want 3: %+v", len(got), got)
		}
		if got[1].Entry.Message != `{"***":1}` || got[2].Entry.Message != `{"***":2}` {
			t.Fatalf("escaped secret property names not redacted in OnConsole: %+v", got)
		}
		for _, ev := range got {
			if strings.Contains(ev.Entry.Message, "secret") || strings.Contains(ev.Entry.Message, "sk-line1") {
				t.Fatalf("leaked secret in OnConsole event: %+v", ev)
			}
		}
	})

	t.Run("unscoped_internal_continuation_suppressed_from_on_console", func(t *testing.T) {
		var (
			mu       sync.Mutex
			observed []mode.ConsoleEvent
		)
		sess, err := mode.New(mode.Options{
			OnConsole: func(ev mode.ConsoleEvent) {
				mu.Lock()
				observed = append(observed, ev)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		// Spawn an unrewritten async continuation via new Function inside Bootstrap
		// whose microtask resumes after a Bootstrap timer pops execScope (scope == 0).
		if err := sess.Bootstrap(context.Background(), `
			globalThis.__bootResolve = null;
			new Function('return (async () => { await new Promise(r => { globalThis.__bootResolve = r; }); console.log("boot-unscoped-after-timer"); })()')();
			setTimeout(() => { globalThis.__bootResolve(); }, 5);
		`); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		var foundBg bool
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			r, err := sess.Submit(context.Background(), mode.Request{Code: `"poll"`})
			if err != nil {
				t.Fatalf("poll: %v", err)
			}
			for _, entry := range r.BackgroundLogs {
				if entry.Message == "boot-unscoped-after-timer" {
					foundBg = true
					break
				}
			}
			if foundBg {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !foundBg {
			t.Fatalf("expected unscoped Bootstrap continuation log in BackgroundLogs")
		}
		mu.Lock()
		gotObs := append([]mode.ConsoleEvent(nil), observed...)
		mu.Unlock()
		if len(gotObs) != 0 {
			t.Fatalf("unscoped Bootstrap continuation leaked to OnConsole: %+v", gotObs)
		}
	})

	t.Run("close_from_on_console_stops_immediately_without_stall", func(t *testing.T) {
		var sess *mode.Session
		var afterCloseSeen atomic.Int32
		var closeElapsed atomic.Int64
		closeDone := make(chan struct{})
		var closeOnce sync.Once
		var err error
		sess, err = mode.New(mode.Options{
			OnConsole: func(ev mode.ConsoleEvent) {
				if ev.Entry.Message == "CLOSE_NOW" {
					closeStart := time.Now()
					_ = sess.Close()
					closeElapsed.Store(int64(time.Since(closeStart)))
					closeOnce.Do(func() { close(closeDone) })
					return
				}
				afterCloseSeen.Add(1)
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}

		submitStart := time.Now()
		res, err := sess.Submit(context.Background(), mode.Request{
			Code: `console.log("CLOSE_NOW"); console.log("MUST_NOT_RUN"); 123`,
		})
		submitElapsed := time.Since(submitStart)
		select {
		case <-closeDone:
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("sess.Close() inside OnConsole did not complete promptly")
		}
		if !errors.Is(err, mode.ErrClosed) || !res.SessionClosed || !sess.Closed() {
			t.Fatalf("Close from OnConsole = (%+v, %v) closed=%v", res, err, sess.Closed())
		}
		if afterCloseSeen.Load() != 0 {
			t.Fatalf("code after Close in OnConsole emitted %d extra console events", afterCloseSeen.Load())
		}
		if gotClose := time.Duration(closeElapsed.Load()); gotClose > 100*time.Millisecond {
			t.Fatalf("sess.Close() inside OnConsole stalled for %s (should not wait for TerminateTimeout grace)", gotClose)
		}
		if submitElapsed > 200*time.Millisecond {
			t.Fatalf("Submit stalled for %s after Close in OnConsole", submitElapsed)
		}
	})

	t.Run("parallel_sessions_independent_observers", func(t *testing.T) {
		const workers = 8
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := range workers {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				secret := fmt.Sprintf("sec-worker-%d", id)
				var mu sync.Mutex
				var msgs []string
				s, err := mode.New(mode.Options{
					Redact: func(v string) string {
						return strings.ReplaceAll(v, secret, "[MASK]")
					},
					OnConsole: func(ev mode.ConsoleEvent) {
						mu.Lock()
						msgs = append(msgs, ev.Entry.Message)
						mu.Unlock()
					},
				})
				if err != nil {
					errCh <- err
					return
				}
				defer s.Close()
				for turn := 1; turn <= 5; turn++ {
					res, err := s.Submit(context.Background(), mode.Request{
						Actor: fmt.Sprintf("w%d", id),
						Code:  fmt.Sprintf(`console.log("w%d-t%d-" + %q); %d`, id, turn, secret, turn),
					})
					if err != nil || res.Value != int64(turn) {
						errCh <- fmt.Errorf("worker %d turn %d: res=%+v err=%v", id, turn, res, err)
						return
					}
				}
				mu.Lock()
				got := append([]string(nil), msgs...)
				mu.Unlock()
				if len(got) != 5 {
					errCh <- fmt.Errorf("worker %d got %d messages: %v", id, len(got), got)
					return
				}
				for idx, m := range got {
					want := fmt.Sprintf("w%d-t%d-[MASK]", id, idx+1)
					if m != want {
						errCh <- fmt.Errorf("worker %d msg[%d] = %q, want %q", id, idx, m, want)
						return
					}
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

func TestMode_RequestExitSharedWithBuiltinExit(t *testing.T) {
	bgDoneCh := make(chan struct{}, 1)
	makeExitReg := func() *mode.StaticRegistry {
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("proc", map[string]any{
			"exit": mode.NewSyncFunc("proc.exit", func(ctx context.Context, args []any) (any, error) {
				code := 0
				if len(args) >= 1 && args[0] != nil {
					n, ok := args[0].(int64)
					if !ok {
						return nil, fmt.Errorf("%w: proc.exit expects an integer code", mode.ErrInvalidArgument)
					}
					if n < math.MinInt32 || n > math.MaxInt32 {
						return nil, fmt.Errorf("%w: proc.exit expects a 32-bit integer code", mode.ErrInvalidArgument)
					}
					code = int(n)
				}
				return nil, mode.RequestExit(ctx, code)
			}),
			"asyncExit": mode.NewFunc("proc.asyncExit", func(ctx context.Context, _ []any) (any, error) {
				return nil, mode.RequestExit(ctx, 1)
			}),
			"markBgDone": mode.NewSyncFunc("proc.markBgDone", func(context.Context, []any) (any, error) {
				select {
				case bgDoneCh <- struct{}{}:
				default:
				}
				return nil, nil
			}),
		}); err != nil {
			t.Fatalf("RegisterNative: %v", err)
		}
		return reg
	}

	t.Run("sync_async_try_catch_finally_shadowed_global_and_on_console", func(t *testing.T) {
		var (
			mu        sync.Mutex
			exitCodes []int
			console   []string
		)
		sess, err := mode.New(mode.Options{
			Modules: makeExitReg(),
			OnConsole: func(ev mode.ConsoleEvent) {
				mu.Lock()
				console = append(console, ev.Entry.Message)
				mu.Unlock()
			},
			OnExit: func(code int) {
				mu.Lock()
				exitCodes = append(exitCodes, code)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		ctx := context.Background()
		if _, err := sess.Submit(ctx, mode.Request{Code: `123`}); err != nil {
			t.Fatalf("seed _: %v", err)
		}

		// 1. Even if user JS overwrites globalThis.exit, sync HostFunc using mode.RequestExit
		//    still stops immediately past try/catch/finally, preserves logs & _, and fires OnExit.
		r1, err := sess.Submit(ctx, mode.Request{
			Code: `
				globalThis.exit = () => { console.log("HIJACKED"); };
				var afterExit = false;
				console.log("before-proc-exit");
				try {
					require("proc").exit(42);
					afterExit = true;
				} catch (e) {
					afterExit = true;
				} finally {
					afterExit = true;
				}
				console.log("after-proc-exit");
			`,
		})
		if err != nil || r1.Status != mode.StatusCompleted || !r1.ExitRequested || r1.ExitCode != 42 {
			t.Fatalf("proc.exit(42) = (%+v, %v)", r1, err)
		}
		if len(r1.Logs) != 1 || r1.Logs[0].Message != "before-proc-exit" {
			t.Fatalf("proc.exit(42) Logs = %+v, want [before-proc-exit]", r1.Logs)
		}
		chk, err := sess.Submit(ctx, mode.Request{Code: `[afterExit, _]`})
		if err != nil || !reflect.DeepEqual(chk.Value, []any{false, int64(123)}) {
			t.Fatalf("post-exit state = (%+v, %v)", chk, err)
		}

		// 2. After await sleep(5), proc.exit(7) stops immediately.
		r2, err := sess.Submit(ctx, mode.Request{
			Code: `await sleep(5); require("proc").exit(7); globalThis.afterAsync = true;`,
		})
		if err != nil || !r2.ExitRequested || r2.ExitCode != 7 {
			t.Fatalf("async proc.exit(7) = (%+v, %v)", r2, err)
		}
		chk2, err := sess.Submit(ctx, mode.Request{Code: `typeof globalThis.afterAsync`})
		if err != nil || chk2.Value != "undefined" {
			t.Fatalf("afterAsync = (%+v, %v)", chk2, err)
		}

		// 3. Inside console.log toJSON: stops without emitting bogus console entry.
		r3, err := sess.Submit(ctx, mode.Request{
			Code: `console.log({ toJSON() { require("proc").exit(11); return "NO_LOG"; } });`,
		})
		if err != nil || !r3.ExitRequested || r3.ExitCode != 11 {
			t.Fatalf("toJSON proc.exit(11) = (%+v, %v)", r3, err)
		}

		// 4. Inside returned object getter: stops cleanly without running getter twice.
		r4, err := sess.Submit(ctx, mode.Request{
			Code: `
				var getterRuns = 0;
				({ get boom() { getterRuns++; require("proc").exit(13); return 1; } })
			`,
		})
		if err != nil || !r4.ExitRequested || r4.ExitCode != 13 {
			t.Fatalf("getter proc.exit(13) = (%+v, %v)", r4, err)
		}
		chk4, err := sess.Submit(ctx, mode.Request{Code: `getterRuns`})
		if err != nil || chk4.Value != int64(1) {
			t.Fatalf("getterRuns = (%+v, %v), want 1", chk4, err)
		}

		// 5. Internal submit using proc.exit must NOT fire OnExit or allocate TurnSeq.
		rInt, err := sess.Submit(ctx, mode.Request{
			Code:     `require("proc").exit(15)`,
			Internal: true,
		})
		if err != nil || rInt.TurnSeq != 0 || !rInt.ExitRequested || rInt.ExitCode != 15 {
			t.Fatalf("internal proc.exit(15) = (%+v, %v)", rInt, err)
		}

		// 6. Background timer calling proc.exit is a safe no-op (synchronized via Go probe).
		if _, err := sess.Submit(ctx, mode.Request{
			Code: `setTimeout(() => { require("proc").exit(99); require("proc").markBgDone(); }, 5); "armed"`,
		}); err != nil {
			t.Fatalf("arm bg timer: %v", err)
		}
		select {
		case <-bgDoneCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for background proc.exit(99) callback to execute")
		}
		rAlive, err := sess.Submit(ctx, mode.Request{Code: `"still-alive"`})
		if err != nil || rAlive.ExitRequested || rAlive.Value != "still-alive" {
			t.Fatalf("post-bg-exit submit = (%+v, %v)", rAlive, err)
		}

		// 7. Calling RequestExit from async HostFunc rejects with ErrInvalidInput (does NOT exit).
		rAsyncErr, err := sess.Submit(ctx, mode.Request{Code: `await require("proc").asyncExit()`})
		if !errors.Is(err, mode.ErrInvalidInput) || rAsyncErr.ExitRequested {
			t.Fatalf("async RequestExit = (%+v, %v), want ErrInvalidInput without exit", rAsyncErr, err)
		}

		// Direct out-of-loop RequestExit and out-of-range code checks.
		if err := mode.RequestExit(context.Background(), 0); !errors.Is(err, mode.ErrInvalidInput) {
			t.Fatalf("RequestExit outside sync host = %v, want ErrInvalidInput", err)
		}
		if math.MaxInt > math.MaxInt32 {
			max32 := int(math.MaxInt32)
			overflow := max32 + 1
			regOverflow := mode.NewStaticRegistry(nil)
			_ = regOverflow.RegisterNative("ovf", map[string]any{
				"bad": mode.NewSyncFunc("ovf.bad", func(ctx context.Context, _ []any) (any, error) {
					return nil, mode.RequestExit(ctx, overflow)
				}),
			})
			resOvf, ovfErr := mode.Run(ctx, mode.Options{Modules: regOverflow}, mode.Request{Code: `require("ovf").bad()`})
			if !errors.Is(ovfErr, mode.ErrInvalidArgument) || resOvf.ExitRequested {
				t.Fatalf("overflow RequestExit = (%+v, %v), want ErrInvalidArgument", resOvf, ovfErr)
			}
		}

		mu.Lock()
		gotCodes := append([]int(nil), exitCodes...)
		gotCon := append([]string(nil), console...)
		mu.Unlock()
		if !reflect.DeepEqual(gotCodes, []int{42, 7, 11, 13}) {
			t.Fatalf("OnExit codes = %v, want [42 7 11 13]", gotCodes)
		}
		if !reflect.DeepEqual(gotCon, []string{"before-proc-exit"}) {
			t.Fatalf("OnConsole messages = %v, want [before-proc-exit]", gotCon)
		}
	})

	t.Run("nested_borrow_floor_exits_inner_only_and_on_exit_can_close", func(t *testing.T) {
		var sess *mode.Session
		reg := makeExitReg()
		if err := reg.RegisterNative("agent", map[string]any{
			"ask": mode.NewFunc("agent.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "child"}, func(childCtx context.Context) (any, error) {
					r, err := sess.Submit(childCtx, mode.Request{
						Actor: "child",
						Code:  `require("proc").exit(23); "unreachable"`,
					})
					if err != nil {
						return nil, err
					}
					return map[string]any{"exited": r.ExitRequested, "code": r.ExitCode}, nil
				})
			}),
		}); err != nil {
			t.Fatalf("RegisterNative: %v", err)
		}

		var err error
		sess, err = mode.New(mode.Options{Modules: reg})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		outer, err := sess.Submit(context.Background(), mode.Request{
			Actor: "parent",
			Code:  `await require("agent").ask()`,
		})
		if err != nil || outer.ExitRequested || !reflect.DeepEqual(outer.Value, map[string]any{"exited": true, "code": int64(23)}) {
			t.Fatalf("outer submit after inner proc.exit = (%+v, %v)", outer, err)
		}

		// OnExit calling sess.Close() directly must not deadlock.
		var sessClose *mode.Session
		sessClose, err = mode.New(mode.Options{
			Modules: makeExitReg(),
			OnExit: func(int) {
				_ = sessClose.Close()
			},
		})
		if err != nil {
			t.Fatalf("mode.New close: %v", err)
		}
		rClose, err := sessClose.Submit(context.Background(), mode.Request{Code: `require("proc").exit(5)`})
		if err != nil || !rClose.ExitRequested || rClose.ExitCode != 5 || !sessClose.Closed() {
			t.Fatalf("OnExit Close with proc.exit = (%+v, %v) closed=%v", rClose, err, sessClose.Closed())
		}
	})

	t.Run("stale_sync_ctx_and_exit_error_rejected", func(t *testing.T) {
		var (
			mu       sync.Mutex
			savedCtx context.Context
			savedErr error
			exited   bool
		)
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("stale", map[string]any{
			"capture": mode.NewSyncFunc("stale.capture", func(ctx context.Context, _ []any) (any, error) {
				mu.Lock()
				savedCtx = ctx
				savedErr = mode.RequestExit(ctx, 17)
				mu.Unlock()
				return "captured", nil
			}),
			"replay": mode.NewSyncFunc("stale.replay", func(_ context.Context, _ []any) (any, error) {
				mu.Lock()
				err := savedErr
				mu.Unlock()
				return nil, err
			}),
		}); err != nil {
			t.Fatalf("RegisterNative: %v", err)
		}

		sess, err := mode.New(mode.Options{
			Modules: reg,
			OnExit: func(int) {
				mu.Lock()
				exited = true
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		r1, err := sess.Submit(context.Background(), mode.Request{Code: `require("stale").capture()`})
		if err != nil || r1.ExitRequested || r1.Value != "captured" {
			t.Fatalf("turn 1 capture = (%+v, %v)", r1, err)
		}

		// Calling RequestExit on the saved ctx after the sync invocation returned MUST fail.
		mu.Lock()
		capturedCtx := savedCtx
		mu.Unlock()
		if staleErr := mode.RequestExit(capturedCtx, 17); !errors.Is(staleErr, mode.ErrInvalidInput) {
			t.Fatalf("RequestExit(savedCtx, 17) after return = %v, want ErrInvalidInput", staleErr)
		}

		// Returning the saved exitRequestError from a later turn's sync HostFunc MUST NOT exit turn 2.
		r2, err := sess.Submit(context.Background(), mode.Request{Code: `require("stale").replay()`})
		if !errors.Is(err, mode.ErrInvalidInput) || r2.ExitRequested || r2.ExitCode != 0 {
			t.Fatalf("turn 2 replay stale exit error = (%+v, %v), want ErrInvalidInput without exit", r2, err)
		}
		mu.Lock()
		gotExited := exited
		mu.Unlock()
		if gotExited {
			t.Fatalf("OnExit unexpectedly fired for stale RequestExit error")
		}
	})

	t.Run("no_engine_type_exposure", func(t *testing.T) {
		for _, typ := range []reflect.Type{
			reflect.TypeOf(mode.ConsoleEvent{}),
			reflect.TypeOf(mode.Options{}),
			reflect.TypeOf(mode.RequestExit),
		} {
			s := typ.String()
			for _, forbidden := range []string{"goja", "moejs", "moego"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("public mode API exposes %s type: %s", forbidden, s)
				}
			}
		}
	})
}

func TestMode_PR404Round3MargoHardening(t *testing.T) {
	// 1. 18dcd4024024: Proxy / non-plain object keys collapsing to the same redacted
	//    string must be disambiguated ("***", "*** [2]") rather than emitting duplicate JSON keys.
	t.Run("proxy_colliding_redacted_json_keys_disambiguated", func(t *testing.T) {
		redact := func(s string) string {
			s = strings.ReplaceAll(s, `secret"one`, "***")
			s = strings.ReplaceAll(s, `secret"two`, "***")
			return s
		}
		var live []string
		sess, err := mode.New(mode.Options{
			Redact: redact,
			OnConsole: func(ev mode.ConsoleEvent) {
				live = append(live, ev.Entry.Message)
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), mode.Request{
			Code: `
				console.log(new Proxy({ 'secret"one': 1, 'secret"two': 2 }, {}));
				console.log(new Proxy({ '***': 0, 'secret"one': 1, 'secret"two': 2 }, {}));
			`,
		})
		if err != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("submit failed: err=%v res=%+v", err, res)
		}
		if len(live) != 2 || len(res.Logs) != 2 {
			t.Fatalf("expected 2 console entries, got live=%v logs=%+v", live, res.Logs)
		}
		var m1 map[string]int
		if err := json.Unmarshal([]byte(live[0]), &m1); err != nil {
			t.Fatalf("live[0] invalid JSON %q: %v", live[0], err)
		}
		if !reflect.DeepEqual(m1, map[string]int{"***": 1, "*** [2]": 2}) {
			t.Fatalf("Proxy colliding keys = %v (raw=%q), want {***:1, *** [2]:2}", m1, live[0])
		}
		var m2 map[string]int
		if err := json.Unmarshal([]byte(live[1]), &m2); err != nil {
			t.Fatalf("live[1] invalid JSON %q: %v", live[1], err)
		}
		if !reflect.DeepEqual(m2, map[string]int{"***": 0, "*** [2]": 1, "*** [3]": 2}) {
			t.Fatalf("Proxy colliding with literal *** = %v (raw=%q), want {***:0, *** [2]:1, *** [3]:2}", m2, live[1])
		}
	})

	// 2. 4388a53e9135: A sync HostFunc saving context.WithoutCancel(ctx) and returning
	//    must NOT allow a subsequent sync HostFunc in the same turn to bypass BorrowFloor.
	t.Run("saved_sync_ctx_cannot_bypass_borrow_floor_reentrancy_guard", func(t *testing.T) {
		var (
			sess     *mode.Session
			savedCtx context.Context
			fnRan    atomic.Bool
		)
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("reenter", map[string]any{
			"save": mode.NewSyncFunc("reenter.save", func(ctx context.Context, _ []any) (any, error) {
				savedCtx = context.WithoutCancel(ctx)
				return "saved", nil
			}),
			"borrow": mode.NewSyncFunc("reenter.borrow", func(_ context.Context, _ []any) (any, error) {
				_, err := sess.BorrowFloor(savedCtx, mode.BorrowOptions{TargetActor: "child"}, func(_ context.Context) (any, error) {
					fnRan.Store(true)
					return "bad", nil
				})
				return nil, err
			}),
		}); err != nil {
			t.Fatalf("RegisterNative: %v", err)
		}

		var err error
		sess, err = mode.New(mode.Options{Modules: reg})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), mode.Request{
			Actor: "parent",
			Code:  `require("reenter").save(); require("reenter").borrow()`,
		})
		if !errors.Is(err, mode.ErrInvalidInput) {
			t.Fatalf("BorrowFloor with saved sync ctx = (%+v, %v), want ErrInvalidInput", res, err)
		}
		if fnRan.Load() {
			t.Fatalf("BorrowFloor callback unexpectedly executed from synchronous HostFunc")
		}
	})

	// 3. d4402f6b64e2: Background OnConsole invoking InterruptTop() as a new turn starts
	//    must not race on evalScope.beginInterrupt or leak interrupt state.
	t.Run("background_on_console_interrupt_during_turn_start_race_free", func(t *testing.T) {
		var (
			sess       *mode.Session
			armed      atomic.Bool
			turn2Start atomic.Bool
		)
		var err error
		sess, err = mode.New(mode.Options{
			OnTurnEvent: func(ev mode.TurnEvent) {
				if ev.Kind == mode.TurnEventStart && ev.TurnSeq >= 2 {
					turn2Start.Store(true)
				}
			},
			OnConsole: func(ev mode.ConsoleEvent) {
				if ev.Background && armed.Load() && turn2Start.Load() {
					sess.InterruptTop()
				}
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()

		// Turn 1 arms a fast background logger.
		if _, err := sess.Submit(context.Background(), mode.Request{
			Code: `const id = setInterval(() => console.log("bg-tick"), 1); globalThis.__stop = () => clearInterval(id); "ok"`,
		}); err != nil {
			t.Fatalf("turn 1: %v", err)
		}
		armed.Store(true)
		for i := 0; i < 8; i++ {
			turn2Start.Store(false)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = sess.Submit(ctx, mode.Request{
				Code: `await new Promise(r => setTimeout(r, 200)); "done"`,
			})
			cancel()
		}
		armed.Store(false)
		res, err := sess.Submit(context.Background(), mode.Request{Code: `globalThis.__stop(); "healthy"`})
		if err != nil || res.Value != "healthy" {
			t.Fatalf("session unhealthy after background interrupt stress: (%+v, %v)", res, err)
		}
	})

	// 4. f3d66b02e4e9: HostFunc argument extraction rejects unpaired UTF-16 surrogate keys.
	t.Run("hostfunc_rejects_lone_surrogate_object_key", func(t *testing.T) {
		var called atomic.Bool
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("sink", map[string]any{
			"accept": mode.NewSyncFunc("sink.accept", func(_ context.Context, args []any) (any, error) {
				called.Store(true)
				return args[0], nil
			}),
		}); err != nil {
			t.Fatalf("RegisterNative: %v", err)
		}
		res, err := mode.Run(context.Background(), mode.Options{Modules: reg}, mode.Request{
			Code: `require("sink").accept({ ["A\ud800"]: null })`,
		})
		if err == nil || res.Status != mode.StatusRuntimeError || !strings.Contains(err.Error(), "unpaired UTF-16 surrogate") {
			t.Fatalf("lone surrogate object key = (%+v, %v), want TypeError mentioning unpaired UTF-16 surrogate", res, err)
		}
		if called.Load() {
			t.Fatalf("host function should not have been invoked for lone-surrogate key")
		}
	})

	// 5. 772ce990cf38 & 13b5cd670ed1: Distinct unmodified lone-surrogate keys
	//    (including case variants A\ud800 / a\ud800 / A\ud801 / a\ud801 alongside a\ufffd)
	//    must NOT be rewritten or collide when Redact is enabled.
	t.Run("distinct_unmodified_lone_surrogate_keys_preserved_verbatim", func(t *testing.T) {
		var live []string
		sess, err := mode.New(mode.Options{
			Redact: func(s string) string { return s },
			OnConsole: func(ev mode.ConsoleEvent) {
				live = append(live, ev.Entry.Message)
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		res, err := sess.Submit(context.Background(), mode.Request{
			Code: `console.log({ ["A\ud800"]: 1, ["a\ud800"]: 2, ["A\ud801"]: 3, ["a\ud801"]: 4, ["a\ufffd"]: 5 })`,
		})
		if err != nil || res.Status != mode.StatusCompleted || len(live) != 1 {
			t.Fatalf("submit = (%+v, %v) live=%v", res, err, live)
		}
		if strings.Contains(live[0], "[2]") {
			t.Fatalf("distinct lone-surrogate/case keys were wrongly rewritten: %q", live[0])
		}
		for _, wantPair := range []string{`"A\ud800":1`, `"a\ud800":2`, `"A\ud801":3`, `"a\ud801":4`, `"a` + "\ufffd" + `":5`} {
			if !strings.Contains(live[0], wantPair) {
				t.Fatalf("expected verbatim pair %q in %q", wantPair, live[0])
			}
		}

		// Key containing real U+2028 must stay intact even when a secret matches literal `\u2028`.
		var liveSep []string
		sessSep, err := mode.New(mode.Options{
			Redact: func(s string) string { return strings.ReplaceAll(s, `prefix\u2028`, "***") },
			OnConsole: func(ev mode.ConsoleEvent) {
				liveSep = append(liveSep, ev.Entry.Message)
			},
		})
		if err != nil {
			t.Fatalf("mode.New sep: %v", err)
		}
		defer sessSep.Close()
		resSep, err := sessSep.Submit(context.Background(), mode.Request{
			Code: `console.log({ ["prefix\u2028field"]: 1 })`,
		})
		if err != nil || resSep.Status != mode.StatusCompleted || len(liveSep) != 1 {
			t.Fatalf("U+2028 key submit = (%+v, %v) live=%v", resSep, err, liveSep)
		}
		if strings.Contains(liveSep[0], "redacted_key_") || !strings.Contains(liveSep[0], "prefix\u2028field") {
			t.Fatalf("safe U+2028 key was wrongly rewritten: %q", liveSep[0])
		}
	})

	// 6. b947e20912fb & 8dc959036ac3: Disambiguating colliding Proxy keys must
	//    re-redact suffixed candidates, scale past 128+ pre-occupied keys without
	//    emitting duplicate JSON keys, and fall back safely under a constant redactor.
	t.Run("proxy_key_disambiguation_re_redacts_suffixed_candidates_and_terminates", func(t *testing.T) {
		const (
			s1 = "secret-one"
			s2 = "secret-two"
			s3 = `prefix"*** [2]`
		)
		redact := func(s string) string {
			s = strings.ReplaceAll(s, s1, "***")
			s = strings.ReplaceAll(s, s2, "***")
			s = strings.ReplaceAll(s, s3, "***")
			return s
		}
		var live []string
		sess, err := mode.New(mode.Options{
			Redact: redact,
			OnConsole: func(ev mode.ConsoleEvent) {
				live = append(live, ev.Entry.Message)
			},
		})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		res, err := sess.Submit(context.Background(), mode.Request{
			Code: `console.log(new Proxy({ 'prefix"secret-one': 1, 'prefix"secret-two': 2 }, {}))`,
		})
		if err != nil || res.Status != mode.StatusCompleted || len(live) != 1 {
			t.Fatalf("submit = (%+v, %v) live=%v", res, err, live)
		}
		var decoded map[string]int
		if err := json.Unmarshal([]byte(live[0]), &decoded); err != nil {
			t.Fatalf("invalid JSON %q: %v", live[0], err)
		}
		if len(decoded) != 2 {
			t.Fatalf("expected 2 distinct keys, got %v (raw=%q)", decoded, live[0])
		}
		for k := range decoded {
			if k == s3 || strings.Contains(k, s1) || strings.Contains(k, s2) {
				t.Fatalf("disambiguated key leaked registered secret %q in %v", k, decoded)
			}
		}

		// Pre-occupy "***", "*** [2]".."*** [129]", and "redacted_key_1".."redacted_key_64",
		// then add "secret-one": all 194 keys must remain distinct in valid JSON.
		live = nil
		resMany, err := sess.Submit(context.Background(), mode.Request{
			Code: `
				const o = { "***": 0 };
				for (let i = 2; i <= 129; i++) o["*** [" + i + "]"] = i;
				for (let i = 1; i <= 64; i++) o["redacted_key_" + i] = 1000 + i;
				o["secret-one"] = 9999;
				console.log(new Proxy(o, {}));
			`,
		})
		if err != nil || resMany.Status != mode.StatusCompleted || len(live) != 1 {
			t.Fatalf("194-key proxy submit = (%+v, %v) live=%v", resMany, err, live)
		}
		var mMany map[string]int
		if err := json.Unmarshal([]byte(live[0]), &mMany); err != nil {
			t.Fatalf("194-key proxy invalid JSON %q: %v", live[0], err)
		}
		if len(mMany) != 194 || mMany["*** [130]"] != 9999 {
			t.Fatalf("194-key proxy lost key: len=%d, *** [130]=%d", len(mMany), mMany["*** [130]"])
		}

		// JSON-escaped candidate matching a registered secret must be skipped so whole-log
		// redact(out) never collapses it into a duplicate key.
		const escapedSecret = `prefix\"*** [130]`
		sessEsc, err := mode.New(mode.Options{
			Redact: func(s string) string {
				s = strings.ReplaceAll(s, "secret-one", "***")
				s = strings.ReplaceAll(s, escapedSecret, "***")
				return s
			},
			OnConsole: func(ev mode.ConsoleEvent) {
				live = append(live, ev.Entry.Message)
			},
		})
		if err != nil {
			t.Fatalf("mode.New esc: %v", err)
		}
		defer sessEsc.Close()
		live = nil
		resEsc, err := sessEsc.Submit(context.Background(), mode.Request{
			Code: `
				const o = { "***": 0, 'prefix"***': 1 };
				for (let i = 2; i <= 129; i++) o['prefix"*** [' + i + ']'] = i;
				o['prefix"secret-one'] = 9999;
				console.log(new Proxy(o, {}));
			`,
		})
		if err != nil || resEsc.Status != mode.StatusCompleted || len(live) != 1 {
			t.Fatalf("escaped secret suffix submit = (%+v, %v) live=%v", resEsc, err, live)
		}
		var mEsc map[string]int
		if err := json.Unmarshal([]byte(live[0]), &mEsc); err != nil {
			t.Fatalf("escaped secret suffix invalid JSON %q: %v", live[0], err)
		}
		if len(mEsc) != 131 || mEsc[`prefix"*** [131]`] != 9999 {
			t.Fatalf("escaped secret suffix collapsed key: len=%d, ***[131]=%d", len(mEsc), mEsc[`prefix"*** [131]`])
		}

		// Constant redactor must fall back safely without re-entering JS (Symbol.toPrimitive)
		// or emitting duplicate JSON keys.
		sessConst, err := mode.New(mode.Options{
			Redact: func(string) string { return "CONSTANT" },
		})
		if err != nil {
			t.Fatalf("mode.New const: %v", err)
		}
		defer sessConst.Close()
		resConst, err := sessConst.Submit(context.Background(), mode.Request{
			Code: `globalThis.__primRan = false; console.log(new Proxy({ a: 1, b: 2, [Symbol.toPrimitive]() { globalThis.__primRan = true; exit(9); } }, {})); 42`,
		})
		if err != nil || resConst.Status != mode.StatusCompleted || resConst.ExitRequested {
			t.Fatalf("constant redactor triggered Symbol.toPrimitive or failed: (%+v, %v)", resConst, err)
		}
		resPrim, err := sessConst.Submit(context.Background(), mode.Request{Code: `globalThis.__primRan`})
		if err != nil || resPrim.Value != false {
			t.Fatalf("Symbol.toPrimitive unexpectedly ran: (%+v, %v)", resPrim, err)
		}
		if len(resConst.Logs) != 1 || strings.Contains(resConst.Logs[0].Message, `"CONSTANT":1,"CONSTANT":2`) {
			t.Fatalf("constant redactor emitted duplicate JSON keys: %+v", resConst.Logs)
		}
	})
}

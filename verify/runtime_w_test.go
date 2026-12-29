package verify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/evidence"
)

func wRecordEvidence(t *testing.T, id, entry, expected string, actualFn func() string, receiptsFn func() []evidence.PublicToolReceipt, sessionIDFn func() string) {
	t.Helper()
	t.Cleanup(func() {
		st := evidence.StatusPass
		if t.Failed() {
			st = evidence.StatusFail
		}
		var receipts []evidence.PublicToolReceipt
		if receiptsFn != nil {
			receipts = receiptsFn()
		}
		var sid string
		if sessionIDFn != nil {
			sid = sessionIDFn()
		}
		evidence.Default().Record(evidence.Record{
			ID:           id,
			Layer:        evidence.LayerL0,
			Status:       st,
			Env:          evidence.EnvSnapshot{Entry: entry},
			SessionID:    sid,
			ToolReceipts: receipts,
			Expected:     expected,
			Actual:       actualFn(),
			ReproCommand: fmt.Sprintf("go test -race -count=1 ./verify -run '^TestVerify_%s$'", id),
		})
	})
}

func wWaitCh(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

// TestVerify_W01 verifies expression turns (trailing expression returns value; statements-only has has_result=false).
func TestVerify_W01(t *testing.T) {
	var (
		actual   string
		sid      string
		receipts []evidence.PublicToolReceipt
	)
	wRecordEvidence(t, "W01", "mode",
		"Trailing expression returns value (has_result=true); statements-only turns return has_result=false",
		func() string { return actual },
		func() []evidence.PublicToolReceipt { return receipts },
		func() string { return sid },
	)

	sess, err := mode.New(mode.Options{})
	if err != nil {
		actual = fmt.Sprintf("mode.New error: %v", err)
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	ctx := context.Background()

	// 1. Trailing arithmetic expression returns value.
	rExpr, err := sess.Submit(ctx, mode.Request{Code: `20 + 22`})
	if err != nil || rExpr.Status != mode.StatusCompleted || !rExpr.HasResult || rExpr.Value != int64(42) {
		actual = fmt.Sprintf("expr turn failed: res=%+v err=%v", rExpr, err)
		t.Fatalf("expr turn: res=%+v err=%v", rExpr, err)
	}
	receipts = append(receipts, evidence.PublicToolReceipt{
		ToolName:    "mode.Submit",
		CodeSummary: "20 + 22",
		Status:      string(rExpr.Status),
		HasResult:   rExpr.HasResult,
		ResultBrief: fmt.Sprint(rExpr.Value),
		TurnIndex:   rExpr.TurnSeq,
	})

	// 2. Multi-statement turn with trailing expression returns trailing expression value.
	rMulti, err := sess.Submit(ctx, mode.Request{Code: "const base = 10;\nconst delta = 5;\nbase * delta"})
	if err != nil || rMulti.Status != mode.StatusCompleted || !rMulti.HasResult || rMulti.Value != int64(50) {
		actual = fmt.Sprintf("multi-stmt expr failed: res=%+v err=%v", rMulti, err)
		t.Fatalf("multi-stmt expr: res=%+v err=%v", rMulti, err)
	}

	// 3. Statements-only / declaration-only turns return HasResult=false.
	stmtCases := []string{
		`const d1 = 1;`,
		`let d2 = 2;`,
		`var d3 = 3;`,
		`function fnOnly() { return 1; }`,
		`class ClsOnly {}`,
		`if (true) { d1; }`,
		`;`,
		``,
	}
	for _, code := range stmtCases {
		rStmt, err := sess.Submit(ctx, mode.Request{Code: code})
		if err != nil || rStmt.Status != mode.StatusCompleted || rStmt.HasResult {
			actual = fmt.Sprintf("stmt %q expected HasResult=false, got res=%+v err=%v", code, rStmt, err)
			t.Fatalf("stmt %q: res=%+v err=%v", code, rStmt, err)
		}
	}

	actual = fmt.Sprintf("expr=42, multi=50, all %d statement-only cases had has_result=false", len(stmtCases))
}

// TestVerify_W02 verifies cross-turn state persistence + per-turn inputs immutable snapshot
// (delayed callback retains its own turn's inputs).
func TestVerify_W02(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W02", "mode",
		"Cross-turn bindings persist; per-turn inputs is isolated and retained by delayed callbacks; omitted inputs defaults to {}",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	callbackVal := make(chan string, 1)
	var once sync.Once
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"capture": mode.NewSyncFunc("probe.capture", func(_ context.Context, args []any) (any, error) {
			once.Do(func() { callbackVal <- fmt.Sprint(args[0]) })
			return nil, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		actual = fmt.Sprintf("mode.New error: %v", err)
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	ctx := context.Background()

	// Turn 1: bind state from inputs, verify per-turn inputs snapshot, and schedule delayed callback.
	turn1Meta := map[string]any{"env": "staging"}
	turn1Inputs := map[string]any{
		"tag":  "turn-1-alice",
		"meta": turn1Meta,
		"rows": []map[string]any{
			{"name": "parser", "ok": false},
			{"name": "queue", "ok": true},
		},
	}
	r1, err := sess.Submit(ctx, mode.Request{
		Code: `
			const failures = inputs.rows.filter(r => !r.ok);
			const turn1Tag = inputs.tag;
			setTimeout(() => { require("probe").capture(inputs.tag + ":" + inputs.meta.env); }, 25);
			({ failCount: failures.length, tag: turn1Tag })
		`,
		Inputs: turn1Inputs,
	})
	if err != nil || !reflect.DeepEqual(r1.Value, map[string]any{"failCount": int64(1), "tag": "turn-1-alice"}) {
		actual = fmt.Sprintf("turn 1 failed: res=%+v err=%v", r1, err)
		t.Fatalf("turn 1: res=%+v err=%v", r1, err)
	}
	// Mutating the caller's Go map after Submit must not mutate the turn's snapshotted JS inputs.
	turn1Inputs["tag"] = "mutated-by-host"
	turn1Meta["env"] = "mutated-env"

	// Turn 2: runs immediately with different inputs; verifies failures persisted from Turn 1 and own inputs is Bob.
	r2, err := sess.Submit(ctx, mode.Request{
		Code: `({ names: failures.map(r => r.name), tag: inputs.tag })`,
		Inputs: map[string]any{
			"tag":  "turn-2-bob",
			"meta": map[string]any{"env": "prod"},
		},
	})
	if err != nil || !reflect.DeepEqual(r2.Value, map[string]any{"names": []any{"parser"}, "tag": "turn-2-bob"}) {
		actual = fmt.Sprintf("turn 2 failed: res=%+v err=%v", r2, err)
		t.Fatalf("turn 2: res=%+v err=%v", r2, err)
	}

	// Wait deterministically for Turn 1's delayed callback and confirm it retained Turn 1's inputs snapshot.
	var captured string
	select {
	case captured = <-callbackVal:
	case <-time.After(3 * time.Second):
		actual = "timed out waiting for Turn 1 delayed callback"
		t.Fatalf("timed out waiting for Turn 1 delayed callback")
	}
	if captured != "turn-1-alice:staging" {
		actual = fmt.Sprintf("delayed callback saw %q, want turn-1-alice:staging", captured)
		t.Fatalf("delayed callback saw %q, want turn-1-alice:staging", captured)
	}

	// Turn 3: omitted inputs defaults to empty object {}.
	r3, err := sess.Submit(ctx, mode.Request{Code: `Object.keys(inputs).length`})
	if err != nil || r3.Value != int64(0) {
		actual = fmt.Sprintf("turn 3 empty inputs mismatch: res=%+v err=%v", r3, err)
		t.Fatalf("turn 3: res=%+v err=%v", r3, err)
	}

	actual = fmt.Sprintf("cross-turn failures=['parser'], turn2Tag='turn-2-bob', delayedCallback=%q, omittedInputsKeys=0", captured)
}

// TestVerify_W03 verifies assignments produce no result (has_result=false),
// distinct from falsy/undefined values (undefined, null, false, 0, "" -> has_result=true).
func TestVerify_W03(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W03", "mode",
		"Assignments (x=1, a.b=2, x+=1) have has_result=false; undefined/null/false/0/\"\" have has_result=true",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()
	ctx := context.Background()

	if _, err := sess.Submit(ctx, mode.Request{Code: `let x = 0; const a = {};`}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	for _, code := range []string{`x = 1`, `a.b = 2`, `x += 1`} {
		res, err := sess.Submit(ctx, mode.Request{Code: code})
		if err != nil || res.Status != mode.StatusCompleted || res.HasResult {
			actual = fmt.Sprintf("assignment %q expected has_result=false, got res=%+v err=%v", code, res, err)
			t.Fatalf("assignment %q: res=%+v err=%v", code, res, err)
		}
	}

	// Verify side effects of assignments persisted, and explicit return of assignment returns value.
	rCheck, err := sess.Submit(ctx, mode.Request{Code: `[x, a.b]`})
	if err != nil || !reflect.DeepEqual(rCheck.Value, []any{int64(2), int64(2)}) {
		actual = fmt.Sprintf("post-assignment values = %+v (err=%v)", rCheck, err)
		t.Fatalf("post-assignment values: res=%+v err=%v", rCheck, err)
	}
	rRetAssign, err := sess.Submit(ctx, mode.Request{Code: `return (x = 9)`})
	if err != nil || !rRetAssign.HasResult || rRetAssign.Value != int64(9) {
		actual = fmt.Sprintf("explicit return assignment failed: res=%+v err=%v", rRetAssign, err)
		t.Fatalf("explicit return assignment: res=%+v err=%v", rRetAssign, err)
	}

	// Falsy / undefined values MUST all produce HasResult=true with exact flags/values.
	rUndef, err := sess.Submit(ctx, mode.Request{Code: `undefined`})
	if err != nil || !rUndef.HasResult || !rUndef.IsUndefined {
		actual = fmt.Sprintf("undefined mismatch: %+v (%v)", rUndef, err)
		t.Fatalf("undefined: res=%+v err=%v", rUndef, err)
	}
	rNull, err := sess.Submit(ctx, mode.Request{Code: `null`})
	if err != nil || !rNull.HasResult || !rNull.IsNull {
		actual = fmt.Sprintf("null mismatch: %+v (%v)", rNull, err)
		t.Fatalf("null: res=%+v err=%v", rNull, err)
	}
	rFalse, err := sess.Submit(ctx, mode.Request{Code: `false`})
	if err != nil || !rFalse.HasResult || rFalse.Value != false {
		actual = fmt.Sprintf("false mismatch: %+v (%v)", rFalse, err)
		t.Fatalf("false: res=%+v err=%v", rFalse, err)
	}
	rZero, err := sess.Submit(ctx, mode.Request{Code: `0`})
	if err != nil || !rZero.HasResult || rZero.Value != int64(0) {
		actual = fmt.Sprintf("0 mismatch: %+v (%v)", rZero, err)
		t.Fatalf("0: res=%+v err=%v", rZero, err)
	}
	rEmpty, err := sess.Submit(ctx, mode.Request{Code: `""`})
	if err != nil || !rEmpty.HasResult || rEmpty.Value != "" {
		actual = fmt.Sprintf("empty string mismatch: %+v (%v)", rEmpty, err)
		t.Fatalf("empty string: res=%+v err=%v", rEmpty, err)
	}

	actual = "assignments(x=1,a.b=2,x+=1) -> has_result=false; undefined/null/false/0/\"\" -> has_result=true"
}

// TestVerify_W04 verifies object expressions ({a: 1}) / return {a: 1}, early return vs bare return;,
// and legal bare block {a: 1} parsed once as JS without retry.
func TestVerify_W04(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W04", "mode",
		"({a:1}) and return {a:1} return object; early return returns value; bare return; has_result=false; bare {a:1} parsed once as block without retry",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	var hits atomic.Int32
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"hit": mode.NewSyncFunc("probe.hit", func(context.Context, []any) (any, error) {
			return hits.Add(1), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()
	ctx := context.Background()

	// 1. Parenthesized object expression and return object literal.
	rParen, err := sess.Submit(ctx, mode.Request{Code: `({a: 1})`})
	if err != nil || !rParen.HasResult || !reflect.DeepEqual(rParen.Value, map[string]any{"a": int64(1)}) {
		actual = fmt.Sprintf("({a:1}) failed: res=%+v err=%v", rParen, err)
		t.Fatalf("({a:1}): res=%+v err=%v", rParen, err)
	}
	rRetObj, err := sess.Submit(ctx, mode.Request{Code: `return {a: 1}`})
	if err != nil || !rRetObj.HasResult || !reflect.DeepEqual(rRetObj.Value, map[string]any{"a": int64(1)}) {
		actual = fmt.Sprintf("return {a:1} failed: res=%+v err=%v", rRetObj, err)
		t.Fatalf("return {a:1}: res=%+v err=%v", rRetObj, err)
	}

	// 2. Early return vs bare return;.
	rEarly, err := sess.Submit(ctx, mode.Request{Code: "if (true) return 'early'\n'late'"})
	if err != nil || !rEarly.HasResult || rEarly.Value != "early" {
		actual = fmt.Sprintf("early return failed: res=%+v err=%v", rEarly, err)
		t.Fatalf("early return: res=%+v err=%v", rEarly, err)
	}
	rBare, err := sess.Submit(ctx, mode.Request{Code: "if (true) return;\n123"})
	if err != nil || rBare.HasResult {
		actual = fmt.Sprintf("bare return failed: res=%+v err=%v", rBare, err)
		t.Fatalf("bare return: res=%+v err=%v", rBare, err)
	}

	// 3. Legal bare block {a: 1} is parsed ONCE as a labeled statement inside a block (HasResult=false, NOT retried as object!).
	rBlock, err := sess.Submit(ctx, mode.Request{Code: `{a: 1}`})
	if err != nil || rBlock.Status != mode.StatusCompleted || rBlock.HasResult {
		actual = fmt.Sprintf("bare block {a:1} mismatch: res=%+v err=%v", rBlock, err)
		t.Fatalf("bare block {a:1}: res=%+v err=%v", rBlock, err)
	}
	// Prove single-parse execution without retry using a side-effect counter inside a labeled block.
	rBlockSide, err := sess.Submit(ctx, mode.Request{Code: `{a: require("probe").hit()}`})
	if err != nil || rBlockSide.HasResult || hits.Load() != 1 {
		actual = fmt.Sprintf("labeled block executed %d times (want 1): res=%+v err=%v", hits.Load(), rBlockSide, err)
		t.Fatalf("labeled block single-exec: hits=%d res=%+v err=%v", hits.Load(), rBlockSide, err)
	}

	// Multi-field bare `{a: 1, b: 2}` fails single-parse with ErrSyntax without retry or side effects.
	if _, err := sess.Submit(ctx, mode.Request{Code: `{a: 1, b: 2}`}); !errors.Is(err, mode.ErrSyntax) {
		actual = fmt.Sprintf("bare {a:1,b:2} expected ErrSyntax, got %v", err)
		t.Fatalf("bare {a:1,b:2}: err=%v", err)
	}

	actual = "({a:1})/return {a:1} returned object; early return='early'; bare return; has_result=false; {a:1} parsed once as block (hits=1); {a:1,b:2} -> ErrSyntax"
}

// TestVerify_W05 verifies top-level await, returned Promise awaited, and async host function.
func TestVerify_W05(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W05", "mode",
		"Top-level await resolves; returned/trailing Promises are awaited; async host functions resolve and reject cleanly",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("asyncmod", map[string]any{
		"double": mode.NewFunc("asyncmod.double", func(_ context.Context, args []any) (any, error) {
			n, _ := args[0].(int64)
			return n * 2, nil
		}),
		"fail": mode.NewFunc("asyncmod.fail", func(context.Context, []any) (any, error) {
			return nil, errors.New("async-host-boom")
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()
	ctx := context.Background()

	// 1. Top-level await on async host function.
	rAwait, err := sess.Submit(ctx, mode.Request{
		Code: `const v = await require("asyncmod").double(21); v + 1`,
	})
	if err != nil || !rAwait.HasResult || rAwait.Value != int64(43) {
		actual = fmt.Sprintf("top-level await failed: res=%+v err=%v", rAwait, err)
		t.Fatalf("top-level await: res=%+v err=%v", rAwait, err)
	}

	// 2. Returned Promise is awaited automatically.
	rRetProm, err := sess.Submit(ctx, mode.Request{
		Code: `return Promise.resolve("awaited-return")`,
	})
	if err != nil || !rRetProm.HasResult || rRetProm.Value != "awaited-return" {
		actual = fmt.Sprintf("return Promise failed: res=%+v err=%v", rRetProm, err)
		t.Fatalf("return Promise: res=%+v err=%v", rRetProm, err)
	}

	// 3. Trailing Promise expression is awaited automatically.
	rTrailProm, err := sess.Submit(ctx, mode.Request{
		Code: `require("asyncmod").double(10)`,
	})
	if err != nil || !rTrailProm.HasResult || rTrailProm.Value != int64(20) {
		actual = fmt.Sprintf("trailing Promise failed: res=%+v err=%v", rTrailProm, err)
		t.Fatalf("trailing Promise: res=%+v err=%v", rTrailProm, err)
	}

	// 4. Async host rejection surfaces as ErrRuntime and leaves session healthy.
	rFail, err := sess.Submit(ctx, mode.Request{Code: `await require("asyncmod").fail()`})
	if !errors.Is(err, mode.ErrRuntime) || rFail.Error == nil || !strings.Contains(rFail.Error.Message, "async-host-boom") {
		actual = fmt.Sprintf("async host rejection mismatch: res=%+v err=%v", rFail, err)
		t.Fatalf("async host rejection: res=%+v err=%v", rFail, err)
	}

	actual = "top-level await=43, return Promise='awaited-return', trailing async host Promise=20, rejected async host -> ErrRuntime"
}

// TestVerify_W06 verifies syntax error maps line/col to original source with zero execution,
// and runtime error + stack overflow (RangeError) recover cleanly.
func TestVerify_W06(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W06", "mode",
		"Syntax error reports original line/col with 0 side effects; runtime error & stack overflow (RangeError) recover cleanly",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	var sideEffects atomic.Int32
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"hit": mode.NewSyncFunc("probe.hit", func(context.Context, []any) (any, error) {
			return sideEffects.Add(1), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()
	ctx := context.Background()

	// 1. Syntax error on line 2, col 13 with side-effect statement on line 1 -> zero execution!
	resSyn, err := sess.Submit(ctx, mode.Request{
		Code: "require(\"probe\").hit()\nconst bad = ;",
	})
	var me *mode.Error
	if !errors.Is(err, mode.ErrSyntax) || !errors.As(err, &me) || resSyn.Status != mode.StatusSyntaxError {
		actual = fmt.Sprintf("expected ErrSyntax, got res=%+v err=%v", resSyn, err)
		t.Fatalf("syntax error: res=%+v err=%v", resSyn, err)
	}
	if me.Line != 2 || me.Column != 13 {
		actual = fmt.Sprintf("syntax line/col = %d:%d, want 2:13", me.Line, me.Column)
		t.Fatalf("syntax error pos = %d:%d, want 2:13 (%+v)", me.Line, me.Column, me)
	}
	if sideEffects.Load() != 0 {
		actual = fmt.Sprintf("syntax error turn executed side effects: %d", sideEffects.Load())
		t.Fatalf("syntax error executed line 1! sideEffects=%d", sideEffects.Load())
	}

	// 2. Runtime error maps line to original source and keeps session open.
	resRun, err := sess.Submit(ctx, mode.Request{
		Code: "const ok = 1;\nmissingSymbol.boom",
	})
	if !errors.Is(err, mode.ErrRuntime) || !errors.As(err, &me) || me.Line != 2 || resRun.SessionClosed {
		actual = fmt.Sprintf("runtime error mismatch: res=%+v err=%v", resRun, err)
		t.Fatalf("runtime error: res=%+v err=%v", resRun, err)
	}

	// 3. Infinite recursion triggers recoverable RangeError stack overflow.
	resOverflow, err := sess.Submit(ctx, mode.Request{
		Code: `function inf() { return inf() + 1; } inf()`,
	})
	if !errors.Is(err, mode.ErrRuntime) || resOverflow.Status != mode.StatusRuntimeError || resOverflow.SessionClosed || sess.Closed() {
		actual = fmt.Sprintf("stack overflow mismatch: res=%+v err=%v closed=%v", resOverflow, err, sess.Closed())
		t.Fatalf("stack overflow: res=%+v err=%v closed=%v", resOverflow, err, sess.Closed())
	}
	if resOverflow.Error == nil || (!strings.Contains(resOverflow.Error.Message, "RangeError") && !strings.Contains(strings.ToLower(resOverflow.Error.Message), "stack")) {
		actual = fmt.Sprintf("stack overflow missing RangeError/stack diagnostic: %+v", resOverflow.Error)
		t.Fatalf("stack overflow message: %+v", resOverflow.Error)
	}

	// 4. Subsequent turn executes cleanly.
	rRecover, err := sess.Submit(ctx, mode.Request{Code: `const recovered = 42; recovered`})
	if err != nil || rRecover.Status != mode.StatusCompleted || rRecover.Value != int64(42) {
		actual = fmt.Sprintf("recovery failed: res=%+v err=%v", rRecover, err)
		t.Fatalf("recovery: res=%+v err=%v", rRecover, err)
	}

	actual = fmt.Sprintf("syntax=2:13 (sideEffects=0), runtime=line 2, stackOverflow=%q, recovered=42", resOverflow.Error.Message)
}

// TestVerify_W07 verifies _, _n, _error references (failure doesn't overwrite _,
// user assignment to _ stops auto-overwrite, _n monotonic across turns).
func TestVerify_W07(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W07", "mode",
		"_ and _n track results monotonically; failures set _error without overwriting _; user assignment to _ stops auto-overwrite",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()
	ctx := context.Background()

	// Turn 1: result -> _ and _1.
	r1, err := sess.Submit(ctx, mode.Request{Code: `10 + 5`})
	if err != nil || r1.TurnSeq != 1 || r1.Value != int64(15) {
		t.Fatalf("turn 1: res=%+v err=%v", r1, err)
	}

	// Turn 2: statement-only -> does not overwrite _.
	r2, err := sess.Submit(ctx, mode.Request{Code: `const stmt = 1;`})
	if err != nil || r2.TurnSeq != 2 || r2.HasResult {
		t.Fatalf("turn 2: res=%+v err=%v", r2, err)
	}

	// Turn 3: runtime error -> sets _error, does not overwrite _, does not bind _3.
	r3, err := sess.Submit(ctx, mode.Request{Code: `throw new Error("boom-w07")`})
	if !errors.Is(err, mode.ErrRuntime) || r3.TurnSeq != 3 {
		t.Fatalf("turn 3: res=%+v err=%v", r3, err)
	}

	// Turn 4: inspect _, _1, _error, typeof _3; returns object -> becomes _4.
	r4, err := sess.Submit(ctx, mode.Request{
		Code: `({ u: _, n1: _1, errMsg: _error && _error.message, has3: typeof _3 })`,
	})
	if err != nil || r4.TurnSeq != 4 {
		t.Fatalf("turn 4: res=%+v err=%v", r4, err)
	}
	want4 := map[string]any{"u": int64(15), "n1": int64(15), "errMsg": "boom-w07", "has3": "undefined"}
	if !reflect.DeepEqual(r4.Value, want4) {
		actual = fmt.Sprintf("turn 4 mismatch: got %#v want %#v", r4.Value, want4)
		t.Fatalf("turn 4: got %#v want %#v", r4.Value, want4)
	}

	// Turn 5: syntax error -> updates _error without overwriting _.
	r5, err := sess.Submit(ctx, mode.Request{Code: `const = ;`})
	if !errors.Is(err, mode.ErrSyntax) || r5.TurnSeq != 5 {
		t.Fatalf("turn 5: res=%+v err=%v", r5, err)
	}
	r6, err := sess.Submit(ctx, mode.Request{Code: `({ prevN1: _.n1, errStr: String(_error) })`})
	if err != nil || r6.TurnSeq != 6 {
		t.Fatalf("turn 6: res=%+v err=%v", r6, err)
	}
	m6 := r6.Value.(map[string]any)
	if m6["prevN1"] != int64(15) || !strings.Contains(fmt.Sprint(m6["errStr"]), "SyntaxError") {
		actual = fmt.Sprintf("turn 6 mismatch: %#v", m6)
		t.Fatalf("turn 6: %#v", m6)
	}

	// Turn 7: user assigns _ directly -> stops auto-overwrite, while _n keeps recording monotonically.
	if _, err := sess.Submit(ctx, mode.Request{Code: `_ = "user-owned"`}); err != nil {
		t.Fatalf("turn 7: %v", err)
	}
	r8, err := sess.Submit(ctx, mode.Request{Code: `777`})
	if err != nil || r8.TurnSeq != 8 || r8.Value != int64(777) {
		t.Fatalf("turn 8: res=%+v err=%v", r8, err)
	}
	r9, err := sess.Submit(ctx, mode.Request{Code: `({ u: _, n1: _1, n8: _8 })`})
	if err != nil || r9.TurnSeq != 9 {
		t.Fatalf("turn 9: res=%+v err=%v", r9, err)
	}
	want9 := map[string]any{"u": "user-owned", "n1": int64(15), "n8": int64(777)}
	if !reflect.DeepEqual(r9.Value, want9) {
		actual = fmt.Sprintf("turn 9 mismatch: got %#v want %#v", r9.Value, want9)
		t.Fatalf("turn 9: got %#v want %#v", r9.Value, want9)
	}

	actual = "monotonic turns 1..9 verified; failures preserved _ and updated _error; user-assigned _ stopped auto-overwrite while _8=777 recorded"
}

// TestVerify_W08 verifies large value folding/truncation never mutates live _n so slicing _n yields full value,
// and session.history(), session.show(n), session.save(file) exports valid JS.
func TestVerify_W08(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W08", "window",
		"Truncated/folded preview never mutates live _n; session.history(), session.show(n), session.save(file) work and export valid JS",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	wsDir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	renderer := console.NewRenderer(nil, console.RenderConfig{Color: false, ResultFoldLines: 3})
	win, err := window.New(window.Config{
		Renderer:     renderer,
		WorkDir:      wsDir,
		ModeOptions:  mode.Options{MaxResultBytes: 128},
		SaveFileFunc: window.PathGuardedSaveFileFunc(guard),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()
	sid = win.Session().ID()
	ctx := context.Background()

	// Turn 1: produce a 10-line large string (> 128 bytes & > 3 lines) -> truncated & folded on output.
	var turn1VMSeq int
	var turn1Trunc bool
	_, err = win.Submit(ctx, console.SubmitRequest{
		Actor: "user",
		Code:  `const rows = Array.from({length: 10}, (_, i) => "ROW_" + i + "_" + "X".repeat(30)).join("\n"); rows`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			turn1VMSeq = ev.TurnIndex
			turn1Trunc = ev.ToolResult.Truncated
		}
		return nil
	})
	if err != nil || !turn1Trunc || turn1VMSeq <= 0 {
		actual = fmt.Sprintf("turn 1 expected truncated preview + positive vmSeq, got seq=%d trunc=%v err=%v", turn1VMSeq, turn1Trunc, err)
		t.Fatalf("turn 1: seq=%d trunc=%v err=%v", turn1VMSeq, turn1Trunc, err)
	}

	// Turn 2: slice live _<vmSeq> directly -> MUST yield the complete untruncated value!
	var sliceRes any
	_, err = win.Submit(ctx, console.SubmitRequest{
		Actor: "user",
		Code:  fmt.Sprintf(`({ fullLen: _%d.length, tail: _%d.slice(-36), lines: _%d.split("\n").length })`, turn1VMSeq, turn1VMSeq, turn1VMSeq),
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			sliceRes = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("turn 2 slice: %v", err)
	}
	sm, ok := sliceRes.(map[string]any)
	if !ok || sm["lines"] != int64(10) || !strings.HasPrefix(fmt.Sprint(sm["tail"]), "ROW_9_") {
		actual = fmt.Sprintf("live _n mutated or truncated: %#v", sliceRes)
		t.Fatalf("live _n slice mismatch: %#v", sliceRes)
	}

	// Turn 3: session.history(), session.show(1), and session.save("export_w08.js").
	var inspectRes any
	_, err = win.Submit(ctx, console.SubmitRequest{
		Actor: "user",
		Code: `
			const hist = session.history();
			const shown = session.show(1);
			const saved = await session.save("export_w08.js");
			({ histLen: hist.length, showTurn: shown.turn_seq, showHasCode: shown.code.includes("ROW_"), savedPath: saved.path, savedTurns: saved.turns })
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			inspectRes = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("turn 3 session ops: %v", err)
	}
	im, ok := inspectRes.(map[string]any)
	if !ok || im["histLen"].(int64) < 2 || im["showTurn"] != int64(1) || im["showHasCode"] != true {
		actual = fmt.Sprintf("session.history/show mismatch: %#v", inspectRes)
		t.Fatalf("session ops mismatch: %#v", inspectRes)
	}

	// Verify exported file exists and parses as valid JS (no syntax errors when validated in a fresh mode.Session).
	exportedBytes, err := os.ReadFile(filepath.Join(wsDir, "export_w08.js"))
	if err != nil {
		actual = fmt.Sprintf("read exported file: %v", err)
		t.Fatalf("read exported file: %v", err)
	}
	exportedJS := string(exportedBytes)
	if !strings.Contains(exportedJS, "// Exported doro session") || !strings.Contains(exportedJS, "// [turn 1] user") {
		actual = "exported JS missing expected headers"
		t.Fatalf("exported JS missing headers:\n%s", exportedJS)
	}

	// Parse exported JS inside a fresh mode.Session using `new Function` / syntax check (wrapped as async function so `await` is legal).
	checkSess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("checkSess mode.New: %v", err)
	}
	defer checkSess.Close()
	rParse, err := checkSess.Submit(ctx, mode.Request{
		Code:   `const AsyncFunction = Object.getPrototypeOf(async function(){}).constructor; new AsyncFunction(inputs.src); "valid-js"`,
		Inputs: map[string]any{"src": exportedJS},
	})
	if err != nil || rParse.Value != "valid-js" {
		actual = fmt.Sprintf("exported JS failed syntax validation: res=%+v err=%v", rParse, err)
		t.Fatalf("exported JS invalid syntax: res=%+v err=%v", rParse, err)
	}

	actual = fmt.Sprintf("truncated=%v, live _%d lines=10 fullLen=%v, historyLen=%v, show(1) ok, exported JS valid (%d bytes)",
		turn1Trunc, turn1VMSeq, sm["fullLen"], im["histLen"], len(exportedBytes))
}

// TestVerify_W09 verifies cross-turn redeclaration (const/let/function/class), const stays read-only
// on reassignment (TypeError), failed initializer keeps old binding, closures read latest global & keep local captures.
func TestVerify_W09(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W09", "mode",
		"Cross-turn const/let/function/class redeclaration works; const reassignment throws TypeError; failed init preserves old binding; closures see latest global & keep local captures",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()
	ctx := context.Background()

	// Seed const, let, function, class, global reader, local capture closure, and saved object ref.
	if _, err := sess.Submit(ctx, mode.Request{
		Code: `
			const multiplier = 2;
			let count = 10;
			function greet(n) { return "hi " + n; }
			function scale(x) { return x * multiplier; }
			class Box { constructor(v) { this.v = v; } get() { return this.v; } }
			function makeAdder(base) { return x => base + x; }
			const add5 = makeAdder(5);
			const obj = { v: 1 };
			const savedObj = obj;
		`,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Reassigning const throws TypeError.
	rReassign, err := sess.Submit(ctx, mode.Request{Code: `multiplier = 99`})
	if !errors.Is(err, mode.ErrRuntime) || rReassign.Error == nil || !strings.Contains(rReassign.Error.Message, "TypeError") {
		actual = fmt.Sprintf("const reassignment expected TypeError, got res=%+v err=%v", rReassign, err)
		t.Fatalf("const reassignment: res=%+v err=%v", rReassign, err)
	}

	// Cross-turn redeclaration succeeds for const, let, function, class.
	if _, err := sess.Submit(ctx, mode.Request{
		Code: `
			const multiplier = 3;
			let count = 20;
			function greet(n) { return "hello " + n; }
			class Box { constructor(v) { this.v = v * 10; } get() { return this.v; } }
			const obj = { v: 2 };
		`,
	}); err != nil {
		t.Fatalf("redeclare: %v", err)
	}

	// Failed initializer preserves old binding!
	if _, err := sess.Submit(ctx, mode.Request{
		Code: `const multiplier = (() => { throw new Error("init-fail"); })()`,
	}); !errors.Is(err, mode.ErrRuntime) {
		t.Fatalf("expected failed init ErrRuntime, got %v", err)
	}

	// Verify everything: old binding preserved, closure reads latest global, local capture intact, saved ref intact.
	rCheck, err := sess.Submit(ctx, mode.Request{
		Code: `({
			multiplier,
			count,
			greet: greet("world"),
			scaled: scale(10),
			box: new Box(4).get(),
			localCapture: add5(10),
			savedV: savedObj.v,
			newObjV: obj.v,
		})`,
	})
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	want := map[string]any{
		"multiplier":   int64(3),
		"count":        int64(20),
		"greet":        "hello world",
		"scaled":       int64(30),
		"box":          int64(40),
		"localCapture": int64(15),
		"savedV":       int64(1),
		"newObjV":      int64(2),
	}
	if !reflect.DeepEqual(rCheck.Value, want) {
		actual = fmt.Sprintf("check mismatch: got %#v want %#v", rCheck.Value, want)
		t.Fatalf("check: got %#v want %#v", rCheck.Value, want)
	}

	actual = "redeclared const/let/function/class; const reassign->TypeError; failed init preserved multiplier=3; scale(10)=30, add5(10)=15, savedObj.v=1/obj.v=2"
}

// TestVerify_W10 verifies CommonJS require(name) caching, circular deps, failed load eviction,
// cross-session isolation, require.list()/require.available(), no disk probing/ESM.
func TestVerify_W10(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W10", "mode",
		"CommonJS require caches per session, handles circular deps, evicts failed loads, isolates across sessions, exposes list/available, blocks disk paths & ESM",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	var (
		initCount     atomic.Int32
		flakyAttempts atomic.Int32
	)
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"onInit": mode.NewSyncFunc("probe.onInit", func(context.Context, []any) (any, error) {
			return initCount.Add(1), nil
		}),
		"flakyAttempt": mode.NewSyncFunc("probe.flakyAttempt", func(context.Context, []any) (any, error) {
			return flakyAttempts.Add(1), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	if err := reg.RegisterPackage("counter", map[string]string{
		"index.js": `
			require("probe").onInit();
			let n = 0;
			exports.inc = () => ++n;
		`,
	}); err != nil {
		t.Fatalf("RegisterPackage counter: %v", err)
	}
	if err := reg.RegisterPackage("cyc", map[string]string{
		"a.js": `exports.step = "a-before"; const b = require("./b"); exports.fromB = b.seenA; exports.step = "a-after";`,
		"b.js": `const a = require("./a"); exports.seenA = a.step;`,
	}); err != nil {
		t.Fatalf("RegisterPackage cyc: %v", err)
	}
	if err := reg.RegisterPackage("flaky", map[string]string{
		"index.js": `const k = require("probe").flakyAttempt(); if (k === 1) throw new Error("fail-once"); exports.attempt = k;`,
	}); err != nil {
		t.Fatalf("RegisterPackage flaky: %v", err)
	}
	if err := reg.RegisterPackage("esm-only", map[string]string{
		"index.js": `export const x = 1;`,
	}); err != nil {
		t.Fatalf("RegisterPackage esm-only: %v", err)
	}

	s1, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New s1: %v", err)
	}
	defer s1.Close()
	sid = s1.ID()

	s2, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New s2: %v", err)
	}
	defer s2.Close()

	ctx := context.Background()

	// 1. Caching across turns in s1.
	r1, err := s1.Submit(ctx, mode.Request{Code: `require("counter").inc()`})
	if err != nil || r1.Value != int64(1) {
		t.Fatalf("s1 turn 1: res=%+v err=%v", r1, err)
	}
	r2, err := s1.Submit(ctx, mode.Request{Code: `require("counter").inc()`})
	if err != nil || r2.Value != int64(2) || initCount.Load() != 1 {
		t.Fatalf("s1 caching failed: res=%+v err=%v initCount=%d", r2, err, initCount.Load())
	}

	// 2. Cross-session isolation in s2 (independent cache & init).
	rS2, err := s2.Submit(ctx, mode.Request{Code: `require("counter").inc()`})
	if err != nil || rS2.Value != int64(1) || initCount.Load() != 2 {
		t.Fatalf("s2 isolation failed: res=%+v err=%v initCount=%d", rS2, err, initCount.Load())
	}

	// 3. Circular dependency partial exports.
	rCyc, err := s1.Submit(ctx, mode.Request{Code: `const a = require("cyc/a"); ({ step: a.step, fromB: a.fromB })`})
	if err != nil || !reflect.DeepEqual(rCyc.Value, map[string]any{"step": "a-after", "fromB": "a-before"}) {
		t.Fatalf("circular dep mismatch: res=%+v err=%v", rCyc, err)
	}

	// 4. Failed load eviction: first require throws, second succeeds with attempt=2.
	if _, err := s1.Submit(ctx, mode.Request{Code: `require("flaky")`}); !errors.Is(err, mode.ErrRuntime) {
		t.Fatalf("flaky 1st require expected ErrRuntime, got %v", err)
	}
	rFlaky, err := s1.Submit(ctx, mode.Request{Code: `require("flaky").attempt`})
	if err != nil || rFlaky.Value != int64(2) {
		t.Fatalf("flaky 2nd require mismatch: res=%+v err=%v", rFlaky, err)
	}

	// 5. require.available() and require.list().
	// Note: StaticRegistry.ListAvailable advertises root-resolvable packages + native modules
	// (cyc has only subpaths a.js/b.js with no index.js, so available lists counter, esm-only, flaky, probe).
	rIntro, err := s1.Submit(ctx, mode.Request{Code: `({ avail: require.available(), loaded: require.list() })`})
	if err != nil {
		t.Fatalf("introspection: %v", err)
	}
	im := rIntro.Value.(map[string]any)
	availList := im["avail"].([]any)
	loadedList := im["loaded"].([]any)
	wantAvail := []any{"counter", "esm-only", "flaky", "probe"}
	wantLoaded := []any{"/node_modules/counter/index.js", "/node_modules/cyc/a.js", "/node_modules/cyc/b.js", "/node_modules/flaky/index.js", "probe"}
	if !reflect.DeepEqual(availList, wantAvail) || !reflect.DeepEqual(loadedList, wantLoaded) {
		actual = fmt.Sprintf("require introspection mismatch: avail=%v (want %v) loaded=%v (want %v)", availList, wantAvail, loadedList, wantLoaded)
		t.Fatalf("unexpected require introspection: avail=%v loaded=%v", availList, loadedList)
	}

	// 6. No host disk probing and no ESM.
	for _, badSpec := range []string{`/etc/passwd`, `C:\\Windows\\win.ini`, `../escape.js`} {
		if _, err := s1.Submit(ctx, mode.Request{Code: fmt.Sprintf(`require(%q)`, badSpec)}); !errors.Is(err, mode.ErrInvalidSpecifier) {
			actual = fmt.Sprintf("require(%q) expected ErrInvalidSpecifier, got %v", badSpec, err)
			t.Fatalf("require(%q): err=%v", badSpec, err)
		}
	}
	if _, err := s1.Submit(ctx, mode.Request{Code: `require("esm-only")`}); !errors.Is(err, mode.ErrUnsupportedFormat) {
		actual = fmt.Sprintf("ESM require expected ErrUnsupportedFormat, got %v", err)
		t.Fatalf("ESM require: err=%v", err)
	}

	actual = fmt.Sprintf("cache initCount=2 (1 per session), circular ok, flaky evicted & passed on attempt 2, avail=%d loaded=%d, disk paths->ErrInvalidSpecifier, ESM->ErrUnsupportedFormat",
		len(availList), len(loadedList))
}

// TestVerify_W11 verifies background timer console.log and unhandled Promise rejection
// are delivered via background_logs on next turn and bounded by MaxBackgroundLogBytes.
func TestVerify_W11(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W11", "mode",
		"Background timer console.log and unhandled Promise rejection delivered in next turn's background_logs and bounded by MaxBackgroundLogBytes",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	ctx := context.Background()

	// Part A: Verify both background timer console.log and unhandled Promise rejection arrive cleanly.
	bgTimerDone := make(chan struct{})
	var bgOnce sync.Once
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"done": mode.NewSyncFunc("probe.done", func(context.Context, []any) (any, error) {
			bgOnce.Do(func() { close(bgTimerDone) })
			return nil, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	r1, err := sess.Submit(ctx, mode.Request{
		Code: `
			console.log("fg-turn-1");
			setTimeout(() => {
				console.log("bg-timer-w11");
				Promise.reject(new Error("bg-unhandled-w11"));
				setTimeout(() => require("probe").done(), 10);
			}, 10);
			"t1-ok"
		`,
	})
	if err != nil || len(r1.Logs) != 1 || r1.Logs[0].Message != "fg-turn-1" {
		t.Fatalf("turn 1: res=%+v err=%v", r1, err)
	}

	wWaitCh(t, bgTimerDone, "background timer & rejection completion")

	r2, err := sess.Submit(ctx, mode.Request{Code: `"t2-ok"`})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	var sawTimerLog, sawRejection bool
	for _, entry := range r2.BackgroundLogs {
		if strings.Contains(entry.Message, "bg-timer-w11") {
			sawTimerLog = true
		}
		if strings.Contains(entry.Message, "bg-unhandled-w11") {
			sawRejection = true
		}
	}
	if !sawTimerLog || !sawRejection {
		actual = fmt.Sprintf("missing background logs: timer=%v rejection=%v logs=%+v", sawTimerLog, sawRejection, r2.BackgroundLogs)
		t.Fatalf("missing background logs: timer=%v rejection=%v logs=%+v", sawTimerLog, sawRejection, r2.BackgroundLogs)
	}

	// Part B: Verify background_logs buffer is strictly bounded when flooded.
	floodDone := make(chan struct{})
	var floodOnce sync.Once
	reg2 := mode.NewStaticRegistry(nil)
	_ = reg2.RegisterNative("probe", map[string]any{
		"done": mode.NewSyncFunc("probe.done", func(context.Context, []any) (any, error) {
			floodOnce.Do(func() { close(floodDone) })
			return nil, nil
		}),
	})

	sessBounded, err := mode.New(mode.Options{
		Modules:               reg2,
		MaxBackgroundLogBytes: 256,
	})
	if err != nil {
		t.Fatalf("mode.New bounded: %v", err)
	}
	defer sessBounded.Close()

	if _, err := sessBounded.Submit(ctx, mode.Request{
		Code: `
			setTimeout(() => {
				for (let i = 0; i < 30; i++) console.log("flood-" + i + "-" + "Z".repeat(40));
				require("probe").done();
			}, 10);
			"armed"
		`,
	}); err != nil {
		t.Fatalf("bounded turn 1: %v", err)
	}
	wWaitCh(t, floodDone, "bounded background log flood")

	rBounded, err := sessBounded.Submit(ctx, mode.Request{Code: `"drain"`})
	if err != nil {
		t.Fatalf("bounded turn 2: %v", err)
	}
	if !rBounded.BackgroundLogsTruncated || rBounded.BackgroundLogsDropped == 0 {
		actual = fmt.Sprintf("expected bounded background logs truncation, got trunc=%v dropped=%d count=%d",
			rBounded.BackgroundLogsTruncated, rBounded.BackgroundLogsDropped, len(rBounded.BackgroundLogs))
		t.Fatalf("expected BackgroundLogsTruncated=true & Dropped>0: %+v", rBounded)
	}

	actual = fmt.Sprintf("bgTimerLog=%v, bgUnhandledRejection=%v, bounded(256B): kept=%d truncated=%v dropped=%d",
		sawTimerLog, sawRejection, len(rBounded.BackgroundLogs), rBounded.BackgroundLogsTruncated, rBounded.BackgroundLogsDropped)
}

// TestVerify_W12 verifies help()/dir() safe read-only discovery: no getter side effects,
// Proxy safe placeholder, unavailable capabilities marked with reason, actionable misuse hints like fs.readFileSync.
func TestVerify_W12(t *testing.T) {
	var (
		actual string
		sid    string
	)
	wRecordEvidence(t, "W12", "mode",
		"help()/dir() have zero getter/Proxy side effects, show Proxy/Getter placeholders, list unavailable capabilities with reason, and emit actionable misuse hints",
		func() string { return actual },
		nil,
		func() string { return sid },
	)

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNativeWithDescription("fs", "Workspace file operations", map[string]any{
		"read": mode.NewHostFunc(mode.HostFuncOptions{
			Name:        "fs.read",
			Description: "read(path) -> Promise<string>: read UTF-8 file",
		}, func(_ context.Context, args []any) (any, error) {
			return "content:" + fmt.Sprint(args[0]), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNativeWithDescription: %v", err)
	}

	sess, err := mode.New(mode.Options{
		Modules: reg,
		UnavailableCapabilities: []mode.UnavailableCapability{
			{Name: "net", Reason: "network disabled by policy"},
		},
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()
	ctx := context.Background()

	// 1. help() discovers available modules and marks unavailable capability with reason.
	rHelp, err := sess.Submit(ctx, mode.Request{Code: `({ top: help(), fsDoc: help("fs"), netDoc: help("net") })`})
	if err != nil {
		t.Fatalf("help(): %v", err)
	}
	hm := rHelp.Value.(map[string]any)
	topHelp := fmt.Sprint(hm["top"])
	fsDoc := fmt.Sprint(hm["fsDoc"])
	netDoc := fmt.Sprint(hm["netDoc"])
	if !strings.Contains(topHelp, "fs (native)") || !strings.Contains(topHelp, "net: unavailable (network disabled by policy)") {
		actual = fmt.Sprintf("help() missing expected entries: %s", topHelp)
		t.Fatalf("help() output mismatch:\n%s", topHelp)
	}
	if !strings.Contains(fsDoc, "read(path) -> Promise<string>") || !strings.Contains(netDoc, "network disabled by policy") {
		actual = fmt.Sprintf("help('fs')/help('net') mismatch: fs=%q net=%q", fsDoc, netDoc)
		t.Fatalf("help detail mismatch: fs=%q net=%q", fsDoc, netDoc)
	}

	// 2. dir() / help() on throwing getters & toxic Proxy / revoked Proxy cause ZERO side effects.
	rSafe, err := sess.Submit(ctx, mode.Request{
		Code: `
			let getterCalls = 0;
			let trapCalls = 0;
			const withGetter = {
				ok: 1,
				get boom() { getterCalls++; throw new Error("must-not-run"); }
			};
			const handler = {
				get() { trapCalls++; throw new Error("get"); },
				ownKeys() { trapCalls++; throw new Error("ownKeys"); },
				getOwnPropertyDescriptor() { trapCalls++; throw new Error("desc"); },
				getPrototypeOf() { trapCalls++; throw new Error("proto"); }
			};
			const toxicProxy = new Proxy({ secret: 1 }, handler);
			const rev = Proxy.revocable({}, handler);
			rev.revoke();
			({
				gDir: dir(withGetter),
				pDir: dir(toxicProxy),
				rDir: dir(rev.proxy),
				gHelp: help(withGetter),
				pHelp: help(toxicProxy),
				rHelp: help(rev.proxy),
				getterCalls,
				trapCalls
			})
		`,
	})
	if err != nil {
		t.Fatalf("safe discovery: %v", err)
	}
	sm := rSafe.Value.(map[string]any)
	if sm["getterCalls"] != int64(0) || sm["trapCalls"] != int64(0) {
		actual = fmt.Sprintf("side effects triggered: getterCalls=%v trapCalls=%v", sm["getterCalls"], sm["trapCalls"])
		t.Fatalf("side effects triggered: getterCalls=%v trapCalls=%v", sm["getterCalls"], sm["trapCalls"])
	}
	if !reflect.DeepEqual(sm["pDir"], []any{"[Proxy]"}) || !reflect.DeepEqual(sm["rDir"], []any{"[Proxy]"}) {
		actual = fmt.Sprintf("Proxy dir placeholder mismatch: pDir=%#v rDir=%#v", sm["pDir"], sm["rDir"])
		t.Fatalf("Proxy dir mismatch: %#v / %#v", sm["pDir"], sm["rDir"])
	}
	if !strings.Contains(fmt.Sprint(sm["gHelp"]), "[Getter]") || !strings.Contains(fmt.Sprint(sm["pHelp"]), "[Proxy") {
		actual = fmt.Sprintf("help placeholder mismatch: gHelp=%q pHelp=%q", sm["gHelp"], sm["pHelp"])
		t.Fatalf("help placeholder mismatch: %#v", sm)
	}

	// 3. Actionable misuse hints (fs.readFileSync, require("node:fs"), require("net")).
	rHint1, err1 := sess.Submit(ctx, mode.Request{Code: `require("fs").readFileSync("a.txt")`})
	if !errors.Is(err1, mode.ErrRuntime) || rHint1.Error == nil || !strings.Contains(rHint1.Error.Message, "use await fs.read(path)") {
		actual = fmt.Sprintf("fs.readFileSync hint missing: res=%+v err=%v", rHint1, err1)
		t.Fatalf("fs.readFileSync hint: res=%+v err=%v", rHint1, err1)
	}
	rHint2, err2 := sess.Submit(ctx, mode.Request{Code: `require("net")`})
	if !errors.Is(err2, mode.ErrCapabilityNotFound) || rHint2.Error == nil || !strings.Contains(rHint2.Error.Message, "network disabled by policy") {
		actual = fmt.Sprintf("unavailable capability hint missing: res=%+v err=%v", rHint2, err2)
		t.Fatalf("require('net') hint: res=%+v err=%v", rHint2, err2)
	}

	actual = "help()/dir() zero getter/Proxy side effects; [Getter]/[Proxy] placeholders verified; unavailable net reason shown; fs.readFileSync hint verified"
}

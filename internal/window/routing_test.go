package window

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestDirectPromptDoesNotBorrowAnnouncedSubmission(t *testing.T) {
	var prompt, request, announced console.SubmissionID
	w, err := New(Config{UserAsker: JSONEventUserAsker(func(ev console.WindowEvent) error {
		prompt = ev.Submission
		return nil
	}, func(_ context.Context, r UserAskRequest) (UserAskReply, error) {
		request = r.Submission
		return UserAskReply{HasDirectValue: true, DirectValue: 42}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: "1"}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventInput {
			announced = ev.Submission
			res, e := w.Session().Submit(t.Context(), mode.Request{Actor: "doro", Code: "await user.ask('n')"})
			if e != nil || res.Value != int64(42) {
				t.Errorf("direct: %+v, %v", res, e)
			}
		}
		return nil
	})
	if err != nil || request.Window == 0 || request == announced || request != prompt || request.Number != 0 {
		t.Fatalf("request=%+v prompt=%+v submit=%+v err=%v", request, prompt, announced, err)
	}
}

func TestSubmitWithFailedHostReplacement(t *testing.T) {
	key := host.SessionKey{Name: "replace"}
	b := NewHostBridge(key, mode.Options{})
	mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: b.VMFactory()})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err = mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	original := b.CurrentSession()
	w, err := New(Config{HostBridge: b, HostSessionControl: mgr.SessionControl(key),
		OnSessionReady: func(_ context.Context, s *mode.Session) error {
			if s != original {
				return errors.New("replacement rejected")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "session.reset()"}, nil)
	if err == nil || !out.SessionClosed || !original.Closed() {
		t.Fatalf("failed replacement %+v err=%v", out, err)
	}
}

func TestFailedStandaloneResetDoesNotRetireBindings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		original := w.Session()
		ready := make(chan struct{})
		fail := errors.New("replacement rejected")
		w.cfg.OnSessionReady = func(context.Context, *mode.Session) error { <-ready; return fail }
		if _, err := original.Submit(t.Context(), mode.Request{Code: "const retained=42;session.reset()"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.AfterFunc(time.Millisecond, func() { close(ready) })
		out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "1"}, nil)
		if !errors.Is(err, fail) || out.SessionClosed || out.VMGeneration != 1 || w.Session() != original {
			t.Fatalf("failed reset %+v err=%v", out, err)
		}
		r, err := original.Submit(t.Context(), mode.Request{Code: "retained"})
		if err != nil || r.Value != int64(42) {
			t.Fatalf("original binding: %+v, %v", r, err)
		}
	})
}

func TestPromptConsumerBlockedPastSubmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prompts := make(chan *Prompt)
		w, err := New(Config{UserAsker: PromptAsker(prompts)})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		blocked, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		returned := false
		go func() {
			defer close(done)
			_, _ = w.Submit(ctx, console.SubmitRequest{Actor: "doro", Code: "await user.ask('n')"}, func(ev console.WindowEvent) error {
				if ev.Type == console.EventInput && ev.FloorDepth > 0 {
					close(blocked)
					<-resume
				} else if returned {
					t.Errorf("late event: %s", ev.Type)
				}
				return nil
			})
		}()
		select {
		case p := <-prompts:
			p.Reply(p.Request.Submission, UserAskReply{EvaluateAsJS: true, RawInput: "42"})
		case <-done:
			t.Fatal("ended before prompt")
		}
		<-blocked
		cancel()
		select {
		case <-done:
			returned = true
		case <-time.After(5 * time.Second):
			close(resume)
			t.Fatal("submit could not unwind")
		}
		close(resume)
		synctest.Wait()
	})
}

func TestRecreatedHostSessionInvalidatesReference(t *testing.T) {
	key := host.SessionKey{Name: "same-name"}
	b := NewHostBridge(key, mode.Options{})
	mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: b.VMFactory()})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	acquire := func() {
		t.Helper()
		if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	acquire()
	w, err := New(Config{HostBridge: b, HostSessionControl: mgr.SessionControl(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	before, err := w.Submit(t.Context(), console.SubmitRequest{Code: "const original=42"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.CloseSession(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	acquire()
	after, err := w.Submit(t.Context(), console.SubmitRequest{Code: "typeof original"}, nil)
	if err != nil || before.SessionID == "" || after.SessionID == "" || before.SessionID == after.SessionID || before.VMGeneration != after.VMGeneration {
		t.Fatalf("before %+v after %+v: %v", before, after, err)
	}
}

func TestDirectAgentToolPromptOrigin(t *testing.T) {
	ask := make(chan UserAskRequest, 1)
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			call := llm.ToolCall{ID: "ask-1", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"await user.ask('n')"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		}, func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
			return llm.Response{Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	w, err := New(Config{Agent: &DoroConfig{Client: client, Model: "mock"}, UserAsker: func(_ context.Context, r UserAskRequest) (UserAskReply, error) {
		ask <- r
		return UserAskReply{HasDirectValue: true, DirectValue: 42}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	result, err := w.Session().Submit(t.Context(), mode.Request{Actor: "user", Code: "await doro.ask('test')"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-ask:
		if req.Submission.Number != 0 || req.ToolCallID != "ask-1" {
			t.Fatalf("bad direct tool identity %+v", req)
		}
	default:
		t.Fatalf("no ask: %+v", result)
	}
}

func TestHardInterruptInvalidatesLiveReference(t *testing.T) {
	w, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "42"}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventInput {
			return w.HardInterrupt()
		}
		return nil
	})
	if !out.SessionClosed || out.VMGeneration == 0 {
		t.Fatalf("hard interruption not visible: %+v, %v", out, err)
	}
	for _, comment := range []string{"   ", "//", "// no model"} {
		noOp, e := w.Submit(t.Context(), console.SubmitRequest{Code: comment}, nil)
		if e != nil || !noOp.SessionClosed || noOp.VMGeneration != out.VMGeneration {
			t.Fatalf("no-op after interrupt: %+v %v", noOp, e)
		}
	}
	next, err := w.Submit(t.Context(), console.SubmitRequest{Code: "42"}, nil)
	if err != nil || next.SessionClosed || next.SessionID != out.SessionID || next.VMGeneration <= out.VMGeneration {
		t.Fatalf("old=%+v next=%+v err=%v", out, next, err)
	}
}

type gateDelete struct {
	entered, release chan struct{}
}

func (*gateDelete) Load(context.Context, host.SessionKey) (*host.PersistedSession, error) {
	return nil, nil
}
func (*gateDelete) Save(context.Context, host.PersistedSession, host.VM) (*host.ArchiveRecord, error) {
	return nil, nil
}
func (g *gateDelete) Delete(ctx context.Context, _ host.SessionKey) error {
	if g.entered == nil {
		return nil
	}
	select {
	case g.entered <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestWindowWaitsForHostPublication(t *testing.T) {
	store := &gateDelete{}
	key := host.SessionKey{Name: "publishing"}
	b := NewHostBridge(key, mode.Options{})
	mgr, err := host.NewManager(host.Config{ArchiveStore: store, DisableReaper: true, VMFactory: b.VMFactory()})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if _, err := mgr.Acquire(ctx, key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	w, err := New(Config{HostBridge: b, HostSessionControl: mgr.SessionControl(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	store.entered = make(chan struct{}, 1)
	store.release = make(chan struct{})
	reset := make(chan error, 1)
	go func() { _, err := mgr.Reset(ctx, key); reset <- err }()
	select {
	case <-store.entered:
	case err := <-reset:
		t.Fatalf("no publication barrier: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	out, e := w.Submit(ctx, console.SubmitRequest{Code: "globalThis.leaked=42"}, nil)
	close(store.release)
	if err := <-reset; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(e, mode.ErrBusy) || !out.SessionClosed {
		t.Fatalf("used candidate: %+v, %v", out, e)
	}
	var result any
	out, e = w.Submit(ctx, console.SubmitRequest{Code: "typeof leaked"}, func(ev console.WindowEvent) error {
		if ev.ToolResult != nil {
			result = ev.ToolResult.Result
		}
		return nil
	})
	if e != nil || result != "undefined" || out.SessionClosed || out.VMGeneration != 2 {
		t.Fatalf("published VM: %+v, %v %v", out, result, e)
	}
}

func TestNewSubmissionDoesNotInheritTool(t *testing.T) {
	var ask UserAskRequest
	win, err := New(Config{UserAsker: func(_ context.Context, r UserAskRequest) (UserAskReply, error) {
		ask = r
		return UserAskReply{HasDirectValue: true, DirectValue: 42}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	ctx := context.WithValue(t.Context(), toolKey{}, toolOrigin{window: win.id, id: "previous"})
	out, err := win.Submit(ctx, console.SubmitRequest{Actor: "doro", Code: "await user.ask('test')"}, nil)
	if err != nil || ask.ToolCallID != "" || ask.Submission != out.Submission || ask.Submission.Number == 0 {
		t.Fatalf("ask=%+v out=%+v err=%v", ask, out, err)
	}
}

func TestResultVMAndHostClose(t *testing.T) {
	key := host.SessionKey{Name: "live"}
	b := NewHostBridge(key, mode.Options{})
	mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: b.VMFactory()})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err = mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	w, err := New(Config{HostBridge: b, HostSessionControl: mgr.SessionControl(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	run := func(code string) console.SubmitOutcome {
		t.Helper()
		out, err := w.Submit(t.Context(), console.SubmitRequest{Code: code}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	reset := run("session.reset(); 42")
	if reset.Execution.Generation != 1 || reset.VMGeneration != 2 || reset.ResultsLive() {
		t.Fatalf("reset %+v", reset)
	}
	live := run("42")
	if !live.ResultsLive() || live.Execution.Generation != 2 {
		t.Fatalf("live %+v", live)
	}
	closed := run("session.close()")
	if closed.SessionID != live.SessionID || closed.VMGeneration != 2 || !closed.SessionClosed || closed.ResultsLive() {
		t.Fatalf("close %+v", closed)
	}
}

func TestDirectSubmitReusingPreviousPromptContext(t *testing.T) {
	var saved context.Context
	var second UserAskRequest
	w, err := New(Config{UserAsker: func(ctx context.Context, r UserAskRequest) (UserAskReply, error) {
		if saved == nil {
			saved = context.WithoutCancel(ctx)
		} else {
			second = r
		}
		return UserAskReply{DirectValue: 42, HasDirectValue: true}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err = w.Submit(t.Context(), console.SubmitRequest{Actor: "doro", Code: "await user.ask('a')"}, nil); err != nil || saved == nil {
		t.Fatalf("first: %v", err)
	}
	result, err := w.Session().Submit(saved, mode.Request{Actor: "doro", Code: "await user.ask('b')"})
	if err != nil || second.Question != "b" || second.ToolCallID != "" || second.Submission.Number != 0 {
		t.Fatalf("second: %+v %+v %v", second, result, err)
	}
}

func TestPromptContextReusedWhileDeliveringResult(t *testing.T) {
	var saved context.Context
	var second UserAskRequest
	w, err := New(Config{UserAsker: func(ctx context.Context, r UserAskRequest) (UserAskReply, error) {
		if saved == nil {
			saved = context.WithoutCancel(ctx)
		} else {
			second = r
		}
		return UserAskReply{DirectValue: 42, HasDirectValue: true}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Actor: "doro", Code: "await user.ask('first')"}, func(ev console.WindowEvent) error {
		if ev.ToolResult != nil && saved != nil {
			if _, err := w.Session().Submit(saved, mode.Request{Actor: "doro", Code: "await user.ask('next')"}); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	if err != nil || second.Question != "next" || second.Submission.Number != 0 {
		t.Fatalf("%+v, %v", second, err)
	}
}

func TestCloseDuringRebuild(t *testing.T) {
	w, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = w.HardInterrupt(); err != nil {
		t.Fatal(err)
	}
	w.cfg.OnSessionReady = func(context.Context, *mode.Session) error { return w.Close() }
	out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "1"}, nil)
	if !errors.Is(err, mode.ErrClosed) || !out.Exit || !out.SessionClosed {
		t.Fatalf("out=%+v err=%v", out, err)
	}
}

func TestHostToolInterruptCancelsOwningExecution(t *testing.T) {
	key := host.SessionKey{Name: "host-tool"}
	bridge := NewHostBridge(key, mode.Options{})
	mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: bridge.VMFactory()})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err = mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	w, err := New(Config{HostBridge: bridge, HostSessionControl: mgr.SessionControl(key), UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) { return "", console.ErrInterrupted })})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	result, _ := w.ExecuteAgentTool(t.Context(), agent.ExecRequest{CallID: "p", Code: "try{await user.ask('wait')}catch(e){globalThis.caught=true}"})
	if result.Status == string(mode.StatusCompleted) {
		t.Fatalf("turn was not cancelled: %+v", result)
	}
	if r, err := w.Session().Submit(t.Context(), mode.Request{Code: "typeof globalThis.caught"}); err != nil || r.Value != "undefined" {
		t.Fatalf("aborted turn resumed: %+v, %v", r, err)
	}
}

func TestSavedModelContextCannotRouteAfterRootReturns(t *testing.T) {
	var saved context.Context
	client := llm.NewMockClient(func(ctx context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
		saved = context.WithoutCancel(ctx)
		return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
	})
	var req UserAskRequest
	w, err := New(Config{Agent: &DoroConfig{Client: client, Model: "mock"}, UserAsker: func(_ context.Context, r UserAskRequest) (UserAskReply, error) {
		req = r
		return UserAskReply{HasDirectValue: true, DirectValue: 1}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: "await doro.ask('first')"}, func(ev console.WindowEvent) error {
		if ev.ToolResult != nil && ev.FloorDepth == 0 && saved != nil {
			_, e := w.Session().Submit(saved, mode.Request{Actor: "doro", Code: "await user.ask('second')"})
			if e != nil {
				t.Error(e)
			}
		}
		return nil
	})
	if err != nil || req.Question != "second" || req.Submission.Number != 0 {
		t.Fatalf("ask=%+v, err=%v", req, err)
	}
}

func TestInterruptedNestedJSRemainsRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const answer = "globalThis.changed=42; console.log('entered'); await sleep(10000)"
		w, err := New(Config{UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) { return answer, nil })})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		_, _ = w.Submit(ctx, console.SubmitRequest{Actor: "doro", Code: "await user.ask('next')"}, nil)
		synctest.Wait()
		for _, r := range w.Record().Since(0) {
			if r.Code == answer && r.FloorDepth == 1 && len(r.Logs) == 1 && r.Logs[0].Message == "entered" {
				return
			}
		}
		t.Fatalf("missing executed answer: %+v", w.Record().Since(0))
	})
}

type decoratedVM struct{ host.VM }

func (d decoratedVM) ID() string        { return "wrapper-" + d.VM.ID() }
func (d decoratedVM) UnwrapVM() host.VM { return d.VM }

func TestPublishedVMWithDecoratedID(t *testing.T) {
	key := host.SessionKey{Name: "wrapped"}
	b := NewHostBridge(key, mode.Options{})
	create := b.VMFactory()
	mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
		v, err := create(ctx, spec)
		if err != nil {
			return nil, err
		}
		return decoratedVM{v}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err = mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	w, err := New(Config{HostBridge: b, HostSessionControl: mgr.SessionControl(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "42"}, nil); err != nil || !out.ResultsLive() {
		t.Fatalf("decorated VM: %+v, %v", out, err)
	}
}

func TestPromptCopyKeepsOwnerAndSharedReplySlot(t *testing.T) {
	q := make(chan *Prompt)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	owner := console.SubmissionID{Window: 1, Number: 2}
	done := make(chan error, 1)
	go func() { _, err := PromptAsker(q)(ctx, UserAskRequest{Submission: owner}); done <- err }()
	p := <-q
	copied := *p
	copied.Request.Submission.Number++
	if copied.Reply(copied.Request.Submission, UserAskReply{}) || !p.Reply(owner, UserAskReply{}) || copied.Reply(owner, UserAskReply{}) {
		t.Fatal("copied or edited metadata changed delivery")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDirectExitDoesNotOwnAnnouncedTurn(t *testing.T) {
	var id console.SubmissionID
	w, err := New(Config{UserAsker: func(_ context.Context, req UserAskRequest) (UserAskReply, error) {
		id = req.Submission
		return UserAskReply{HasDirectValue: true, DirectValue: 42}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	result, err := w.Submit(t.Context(), console.SubmitRequest{Actor: "doro", Code: "await user.ask('n')"}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventInput && ev.FloorDepth == 0 {
			if res, e := w.Session().Submit(t.Context(), mode.Request{Code: "exit(7)"}); e != nil || !res.ExitRequested {
				t.Error(res, e)
			}
		}
		return nil
	})
	if err != nil || result.Exit || id != result.Submission || id.Number == 0 {
		t.Fatalf("wrong root %+v %+v %v", result, id, err)
	}
}

func TestPublishedIdentityDuringWakeNotification(t *testing.T) {
	key := host.SessionKey{Name: "wake-observer"}
	b := NewHostBridge(key, mode.Options{})
	var w *Window
	var notified bool
	mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: b.VMFactory(), ArchiveObserver: host.ArchiveObserverFuncs{
		Woken: func(snap host.SessionSnapshot, _ *host.ArchiveRecord) {
			if w == nil {
				return
			}
			notified = true
			id, live := w.LiveVM()
			if !live || id.SessionID != snap.SessionID || id.Generation != snap.VMGeneration {
				t.Errorf("published during wake %+v %v", id, live)
			}
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	w, err = New(Config{HostBridge: b, HostSessionControl: mgr.SessionControl(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err = mgr.Archive(t.Context(), key, host.ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	if _, err = mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil || !notified {
		t.Fatalf("wake %v, err %v", notified, err)
	}
}

func TestExitRejectsNextToolInBatch(t *testing.T) {
	client := llm.NewMockClient(func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		calls := []llm.ToolCall{{ID: "exit", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"exit(7)"}`)}, {ID: "late", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"await user.ask('late')"}`)}}
		for i := range calls {
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &calls[i]})
		}
		return llm.Response{ToolCalls: calls, StopReason: llm.StopReasonToolUse}, nil
	})
	w, err := New(Config{Agent: &DoroConfig{Client: client, Model: "mock"}, UserAsker: func(_ context.Context, r UserAskRequest) (UserAskReply, error) {
		t.Errorf("prompt after exit %+v", r)
		return UserAskReply{}, context.Canceled
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// exit now"}, nil)
	if !out.Exit || out.ExitCode != 7 {
		t.Fatalf("exit %+v, %v", out, err)
	}
}

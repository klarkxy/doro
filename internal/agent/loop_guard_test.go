package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

type mockStreamFunc func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error)

func (f mockStreamFunc) Stream(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	return f(ctx, req, emit)
}

func decodeToolFeedback(t *testing.T, msg llm.Message) toolFeedbackPayload {
	t.Helper()
	if msg.Role != llm.RoleTool || msg.ToolResult == nil {
		t.Fatalf("expected RoleTool message, got %+v", msg)
	}
	var p toolFeedbackPayload
	if err := json.Unmarshal([]byte(msg.ToolResult.Content), &p); err != nil {
		t.Fatalf("unmarshal tool feedback %q: %v", msg.ToolResult.Content, err)
	}
	return p
}

func TestLoopGuard_RepeatedCallTriggersOncePerStreakAndDoesNotTerminate(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	var feedbacks []toolFeedbackPayload
	step := 0
	mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step > 1 {
			feedbacks = append(feedbacks, decodeToolFeedback(t, req.Messages[len(req.Messages)-1]))
		}
		switch step {
		case 1:
			return llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"const x = inputs.a + inputs.b;\nx","inputs":{"a":1,"b":2}}`),
				}},
			}, nil
		case 2:
			// Equivalent after CRLF -> LF and leading/trailing whitespace trim, plus reordered input keys.
			return llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:        "c2",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"  \r\nconst x = inputs.a + inputs.b;\r\nx  \r\n","inputs":{"b":2,"a":1}}`),
				}},
			}, nil
		case 3:
			return llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:        "c3",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"\tconst x = inputs.a + inputs.b;\nx\n","inputs":{"a":1,"b":2}}`),
				}},
			}, nil
		case 4:
			// 4th identical call in the same streak must NOT trigger a second alert.
			return llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:        "c4",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"const x = inputs.a + inputs.b;\nx","inputs":{"a":1,"b":2}}`),
				}},
			}, nil
		case 5:
			// Break streak with a new call, then repeat it 3 times to verify a new streak can warn once.
			return llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:        "c5",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"42"}`),
				}},
			}, nil
		case 6:
			return llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:        "c6",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"42"}`),
				}},
			}, nil
		case 7:
			return llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:        "c7",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"42"}`),
				}},
			}, nil
		default:
			return llm.Response{Content: "recovered cleanly"}, nil
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: NewSessionRunner(sess),
	})
	if err != nil {
		t.Fatal(err)
	}

	var guardEvents []*LoopGuardEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "loop test"}, func(ev Event) error {
		if ev.Type == EventLoopGuard && ev.LoopGuard != nil {
			cp := *ev.LoopGuard
			guardEvents = append(guardEvents, &cp)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "recovered cleanly" {
		t.Fatalf("expected warn-only completion, got stop=%q text=%q", res.StopReason, res.FinalText)
	}
	if len(guardEvents) != 2 {
		t.Fatalf("expected exactly 2 loop_guard events (once per streak), got %d: %+v", len(guardEvents), guardEvents)
	}
	if guardEvents[0].Reason != LoopGuardRepeatedCall || guardEvents[0].Count != 3 || guardEvents[0].CallID != "c3" {
		t.Fatalf("unexpected first loop_guard event: %+v", guardEvents[0])
	}
	if guardEvents[1].Reason != LoopGuardRepeatedCall || guardEvents[1].Count != 3 || guardEvents[1].CallID != "c7" {
		t.Fatalf("unexpected second loop_guard event: %+v", guardEvents[1])
	}

	if len(feedbacks) != 7 {
		t.Fatalf("expected 7 tool feedbacks, got %d", len(feedbacks))
	}
	// Reminders appear ONLY on call 3 (index 2) and call 7 (index 6), never on calls 1, 2, 4, 5, 6.
	for i, fb := range feedbacks {
		hasGuard := strings.Contains(strings.ToLower(fb.Notice), "loop guard")
		want := i == 2 || i == 6
		if hasGuard != want {
			t.Fatalf("call %d feedback notice = %q, want loop guard = %v", i+1, fb.Notice, want)
		}
	}
}

func TestLoopGuard_RepeatedErrorTriggersOncePerStreak(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	var feedbacks []toolFeedbackPayload
	step := 0
	mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step > 1 {
			feedbacks = append(feedbacks, decodeToolFeedback(t, req.Messages[len(req.Messages)-1]))
		}
		switch step {
		case 1:
			// Three distinct snippets that all throw the exact same ReferenceError message across turn-1/2/3.js.
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: "e1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"missingSym + 1"}`)}}}, nil
		case 2:
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: "e2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"missingSym + 2"}`)}}}, nil
		case 3:
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: "e3", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"missingSym + 3"}`)}}}, nil
		case 4:
			// 4th consecutive identical error must not spam another alert.
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: "e4", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"missingSym + 4"}`)}}}, nil
		case 5:
			// Fix the error -> turn continues and completes cleanly.
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: "ok1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"const missingSym = 10; missingSym + 4"}`)}}}, nil
		default:
			return llm.Response{Content: "fixed: 14"}, nil
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: NewSessionRunner(sess),
	})
	if err != nil {
		t.Fatal(err)
	}

	var guardEvents []*LoopGuardEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "error loop"}, func(ev Event) error {
		if ev.Type == EventLoopGuard && ev.LoopGuard != nil {
			cp := *ev.LoopGuard
			guardEvents = append(guardEvents, &cp)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "fixed: 14" {
		t.Fatalf("expected completion after recovery, got %+v", res)
	}
	if len(guardEvents) != 1 {
		t.Fatalf("expected 1 loop_guard event, got %d: %+v", len(guardEvents), guardEvents)
	}
	if guardEvents[0].Reason != LoopGuardRepeatedError || guardEvents[0].Count != 3 || guardEvents[0].CallID != "e3" || guardEvents[0].ErrorKind != string(mode.StatusRuntimeError) {
		t.Fatalf("unexpected loop_guard event: %+v", guardEvents[0])
	}
	if !strings.Contains(strings.ToLower(feedbacks[2].Notice), "loop guard") {
		t.Fatalf("expected loop guard reminder on 3rd error feedback, got %q", feedbacks[2].Notice)
	}
	if strings.Contains(strings.ToLower(feedbacks[3].Notice), "loop guard") {
		t.Fatalf("expected no duplicate reminder on 4th consecutive error, got %q", feedbacks[3].Notice)
	}
}

func TestLoopGuard_IdenticalFailingCodeEmitsSingleAlertAndNoFollowUpSpam(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	step := 0
	mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		switch step {
		case 1, 2, 3:
			// Exact same failing code 3 times -> both callStreak and errStreak hit 3 on step 3.
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: fmt.Sprintf("f%d", step), Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"doesNotExist()"}`)}}}, nil
		case 4:
			// Same error with different code -> must still NOT spam another alert.
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: "f4", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"const y = 1; doesNotExist()"}`)}}}, nil
		default:
			return llm.Response{Content: "done"}, nil
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: NewSessionRunner(sess),
	})
	if err != nil {
		t.Fatal(err)
	}

	var guardEvents []*LoopGuardEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "identical failing code"}, func(ev Event) error {
		if ev.Type == EventLoopGuard && ev.LoopGuard != nil {
			cp := *ev.LoopGuard
			guardEvents = append(guardEvents, &cp)
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if len(guardEvents) != 1 {
		t.Fatalf("expected exactly 1 loop_guard event for identical failing streak, got %d: %+v", len(guardEvents), guardEvents)
	}
	if guardEvents[0].Reason != LoopGuardRepeatedError || guardEvents[0].CallID != "f3" {
		t.Fatalf("unexpected guard event: %+v", guardEvents[0])
	}
}

func TestLoopGuard_NoFalsePositiveOnProgressingPollingOrDifferentInputs(t *testing.T) {
	t.Run("progressing_polling_result", func(t *testing.T) {
		sess, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if _, err := sess.Submit(context.Background(), mode.Request{Code: "let progress = 0; function poll() { progress += 25; return { status: progress < 100 ? 'running' : 'done', progress }; }"}); err != nil {
			t.Fatal(err)
		}

		step := 0
		mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step <= 4 {
				return llm.Response{ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("p%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"poll()"}`),
				}}}, nil
			}
			return llm.Response{Content: "polling finished"}, nil
		})

		loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
		if err != nil {
			t.Fatal(err)
		}
		var guardCount int
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "poll"}, func(ev Event) error {
			if ev.Type == EventLoopGuard {
				guardCount++
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		if guardCount != 0 {
			t.Fatalf("expected 0 loop_guard events during progressing polling, got %d", guardCount)
		}
	})

	t.Run("progressing_logs_without_return_value", func(t *testing.T) {
		sess, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if _, err := sess.Submit(context.Background(), mode.Request{Code: "let n = 0;"}); err != nil {
			t.Fatal(err)
		}

		step := 0
		mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step <= 4 {
				return llm.Response{ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("l%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"n++; console.log('tick-' + n);"}`),
				}}}, nil
			}
			return llm.Response{Content: "logs progressed"}, nil
		})

		loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
		if err != nil {
			t.Fatal(err)
		}
		var guardCount int
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "log poll"}, func(ev Event) error {
			if ev.Type == EventLoopGuard {
				guardCount++
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		if guardCount != 0 {
			t.Fatalf("expected 0 loop_guard events when console logs progress, got %d", guardCount)
		}
	})

	t.Run("same_code_different_inputs", func(t *testing.T) {
		sess, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		files := []string{"a.go", "b.go", "c.go", "d.go"}
		step := 0
		mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step <= len(files) {
				args, _ := json.Marshal(map[string]any{
					"code":   "inputs.path ? 'ok' : 'empty'",
					"inputs": map[string]any{"path": files[step-1]},
				})
				return llm.Response{ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("i%d", step),
					Name:      DefaultToolName,
					Arguments: args,
				}}}, nil
			}
			return llm.Response{Content: "all checked"}, nil
		})

		loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
		if err != nil {
			t.Fatal(err)
		}
		var guardCount int
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "check files"}, func(ev Event) error {
			if ev.Type == EventLoopGuard {
				guardCount++
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		if guardCount != 0 {
			t.Fatalf("expected 0 loop_guard events for same code with different inputs, got %d", guardCount)
		}
	})

	t.Run("conservative_normalization_preserves_internal_whitespace", func(t *testing.T) {
		snippets := []string{
			"const s = 'a b'; 'same'",
			"const s = 'a  b'; 'same'",
			"const s = 'a   b'; 'same'",
		}
		sess, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		step := 0
		mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step <= len(snippets) {
				args, _ := json.Marshal(map[string]any{"code": snippets[step-1]})
				return llm.Response{ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("w%d", step),
					Name:      DefaultToolName,
					Arguments: args,
				}}}, nil
			}
			return llm.Response{Content: "done"}, nil
		})

		loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
		if err != nil {
			t.Fatal(err)
		}
		var guardCount int
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "ws"}, func(ev Event) error {
			if ev.Type == EventLoopGuard {
				guardCount++
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		if guardCount != 0 {
			t.Fatalf("expected 0 loop_guard events when internal string whitespace differs, got %d", guardCount)
		}
	})
}

func TestLoopGuard_IsolatedPerRunTurn(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	turnCall := 0
	mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		turnCall++
		if turnCall%3 != 0 {
			return llm.Response{ToolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("t%d", turnCall),
				Name:      DefaultToolName,
				Arguments: json.RawMessage(`{"code":"1 + 1"}`),
			}}}, nil
		}
		return llm.Response{Content: "ok"}, nil
	})

	loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
	if err != nil {
		t.Fatal(err)
	}

	var guardCount int
	for i := 0; i < 2; i++ {
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: fmt.Sprintf("turn %d", i+1)}, func(ev Event) error {
			if ev.Type == EventLoopGuard {
				guardCount++
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn %d failed: res=%+v err=%v", i+1, res, err)
		}
	}
	if guardCount != 0 {
		t.Fatalf("expected loop guard state to reset per RunTurn, got %d events", guardCount)
	}
}

func TestTurnRef_OutputBudgetTruncationEmitsIndexHintAndAllowsSlicing(t *testing.T) {
	sess, err := mode.New(mode.Options{MaxResultBytes: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	var feedbacks []toolFeedbackPayload
	var toolEvents []ToolCallResultEvent
	step := 0
	mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step > 1 {
			feedbacks = append(feedbacks, decodeToolFeedback(t, req.Messages[len(req.Messages)-1]))
		}
		switch step {
		case 1:
			// Turn 1: small result -> no truncation hint.
			return llm.Response{ToolCalls: []llm.ToolCall{{
				ID:        "tr1",
				Name:      DefaultToolName,
				Arguments: json.RawMessage(`{"code":"'small'"}`),
			}}}, nil
		case 2:
			// Turn 2: oversized result -> output-budget truncated (Preview=true, Truncated=true), full array stored in _2.
			return llm.Response{ToolCalls: []llm.ToolCall{{
				ID:        "tr2",
				Name:      DefaultToolName,
				Arguments: json.RawMessage(`{"code":"Array.from({length: 100}, (_, i) => 'row-' + i)"}`),
			}}}, nil
		case 3:
			// Turn 3: directly slice _2 in the live VM to confirm the full value is retained.
			return llm.Response{ToolCalls: []llm.ToolCall{{
				ID:        "tr3",
				Name:      DefaultToolName,
				Arguments: json.RawMessage(`{"code":"[_2.length, _2[0], _2[99]]"}`),
			}}}, nil
		default:
			return llm.Response{Content: "sliced _2"}, nil
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: NewSessionRunner(sess),
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "slice test"}, func(ev Event) error {
		if ev.Type == EventToolCallResult && ev.ToolResult != nil {
			toolEvents = append(toolEvents, *ev.ToolResult)
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if len(toolEvents) != 3 || len(feedbacks) != 3 {
		t.Fatalf("expected 3 tool events & feedbacks, got %d / %d", len(toolEvents), len(feedbacks))
	}

	// Turn 1: index=1, vm_generation=1, not truncated, no _1 hint.
	if toolEvents[0].Index != 1 || toolEvents[0].VMGeneration != 1 || feedbacks[0].Index != 1 || feedbacks[0].VMGeneration != 1 {
		t.Fatalf("turn 1 index/vm_gen mismatch: ev=%+v fb=%+v", toolEvents[0], feedbacks[0])
	}
	if strings.Contains(feedbacks[0].Notice, "_1") {
		t.Fatalf("unexpected _1 hint on non-truncated turn: %q", feedbacks[0].Notice)
	}

	// Turn 2: index=2, vm_generation=1, output-budget truncated -> explicit _2 hint.
	if toolEvents[1].Index != 2 || toolEvents[1].VMGeneration != 1 || !toolEvents[1].Truncated {
		t.Fatalf("turn 2 expected index=2 vm_gen=1 truncated=true, got %+v", toolEvents[1])
	}
	if feedbacks[1].Index != 2 || feedbacks[1].VMGeneration != 1 || !feedbacks[1].Truncated {
		t.Fatalf("turn 2 feedback mismatch: %+v", feedbacks[1])
	}
	if !strings.Contains(feedbacks[1].Notice, "_2") || !strings.Contains(toolEvents[1].Notice, "_2") {
		t.Fatalf("expected explicit _2 slicing hint on output truncation, got ev=%q fb=%q", toolEvents[1].Notice, feedbacks[1].Notice)
	}

	// Turn 3: verified _2 had full untruncated 100 items in the VM!
	wantJSON := `["row-0","row-99"]`
	gotSlice, ok := feedbacks[2].Result.([]any)
	if !ok || len(gotSlice) != 3 || gotSlice[0] != float64(100) || gotSlice[1] != "row-0" || gotSlice[2] != "row-99" {
		t.Fatalf("expected _2 slice [100, %s], got %#v", wantJSON, feedbacks[2].Result)
	}
}

func TestTurnRef_NonTruncatedPreviewDoesNotEmitHint(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	var fb toolFeedbackPayload
	step := 0
	mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step == 1 {
			return llm.Response{ToolCalls: []llm.ToolCall{{
				ID:        "m1",
				Name:      DefaultToolName,
				Arguments: json.RawMessage(`{"code":"new Map([['a', 1]])"}`),
			}}}, nil
		}
		fb = decodeToolFeedback(t, req.Messages[len(req.Messages)-1])
		return llm.Response{Content: "done"}, nil
	})

	loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "map"}, nil); err != nil {
		t.Fatal(err)
	}
	if !fb.Preview || fb.Truncated {
		t.Fatalf("expected non-truncated preview, got preview=%v truncated=%v", fb.Preview, fb.Truncated)
	}
	if strings.Contains(fb.Notice, "_1") {
		t.Fatalf("non-truncated Preview must not emit _1 hint, got %q", fb.Notice)
	}
}

func TestTurnRef_DataSourceTruncationDoesNotMislead(t *testing.T) {
	cases := []struct {
		name     string
		execRes  ExecResult
		wantHint bool
	}{
		{
			name: "fs_read_source_truncated_not_output_truncated",
			execRes: ExecResult{
				Index:        1,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				Truncated:    false,
				Value: map[string]any{
					"path":      "big.log",
					"content":   "partial...",
					"bytes":     int64(10),
					"truncated": true,
				},
			},
			wantHint: false,
		},
		{
			name: "fs_read_source_truncated_even_if_output_flagged_truncated",
			execRes: ExecResult{
				Index:        2,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				Truncated:    true,
				Value: map[string]any{
					"path":      "big.log",
					"content":   "partial...",
					"bytes":     int64(10),
					"truncated": true,
				},
			},
			wantHint: false,
		},
		{
			name: "exec_run_stdout_truncated",
			execRes: ExecResult{
				Index:        3,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				Truncated:    true,
				Value: map[string]any{
					"exitCode":        int64(0),
					"stdout":          "partial stdout",
					"stderr":          "",
					"stdoutTruncated": true,
					"stderrTruncated": false,
				},
			},
			wantHint: false,
		},
		{
			name: "exec_run_stderr_truncated",
			execRes: ExecResult{
				Index:        4,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				Truncated:    true,
				Value: map[string]any{
					"exitCode":        int64(1),
					"stdout":          "",
					"stderr":          "partial stderr",
					"stdoutTruncated": false,
					"stderrTruncated": true,
				},
			},
			wantHint: false,
		},
		{
			name: "mcp_structured_cap_truncated",
			execRes: ExecResult{
				Index:        5,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				Truncated:    true,
				Value: map[string]any{
					"truncated": true,
					"bytes":     int64(20000000),
					"preview":   "{...}",
					"notice":    "mcp result exceeded limit",
				},
			},
			wantHint: false,
		},
		{
			name: "mcp_text_cap_truncated",
			execRes: ExecResult{
				Index:        6,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				Truncated:    true,
				Value:        "some mcp text\n...[truncated]",
			},
			wantHint: false,
		},
		{
			name: "explicit_source_truncated_flag",
			execRes: ExecResult{
				Index:           8,
				VMGeneration:    1,
				Status:          StatusCompleted,
				HasResult:       true,
				Preview:         true,
				Truncated:       true,
				SourceTruncated: true,
				Value:           "opaque preview... [truncated]",
			},
			wantHint: false,
		},
		{
			name: "fs_read_not_source_truncated_but_output_budget_truncated",
			execRes: ExecResult{
				Index:        7,
				VMGeneration: 2,
				Status:       StatusCompleted,
				HasResult:    true,
				Truncated:    true,
				Value: map[string]any{
					"path":      "ok.log",
					"content":   "full file in VM",
					"bytes":     int64(100000),
					"truncated": false,
				},
			},
			wantHint: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fb toolFeedbackPayload
			step := 0
			mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				step++
				if step == 1 {
					return llm.Response{ToolCalls: []llm.ToolCall{{
						ID:        "ds1",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"data()"}`),
					}}}, nil
				}
				fb = decodeToolFeedback(t, req.Messages[len(req.Messages)-1])
				return llm.Response{Content: "ok"}, nil
			})

			loop, err := NewLoop(Config{
				Client: mockLLM,
				Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
					return tc.execRes, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "check"}, nil); err != nil {
				t.Fatal(err)
			}

			wantRef := fmt.Sprintf("_%d", tc.execRes.Index)
			gotHint := strings.Contains(fb.Notice, wantRef)
			if gotHint != tc.wantHint {
				t.Fatalf("notice = %q, contains %q = %v, want %v", fb.Notice, wantRef, gotHint, tc.wantHint)
			}
		})
	}
}

func TestTurnRef_NoHintWhenUnavailableOrVMInvalidated(t *testing.T) {
	cases := []struct {
		name    string
		execRes ExecResult
	}{
		{
			name: "has_result_false",
			execRes: ExecResult{
				Index:        1,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    false,
				Truncated:    true,
			},
		},
		{
			name: "turn_seq_zero",
			execRes: ExecResult{
				Index:        0,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				Truncated:    true,
				Value:        "abc... [truncated]",
			},
		},
		{
			name: "is_undefined",
			execRes: ExecResult{
				Index:        2,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				IsUndefined:  true,
				Preview:      true,
				Truncated:    true,
				Value:        "undef",
			},
		},
		{
			name: "is_null",
			execRes: ExecResult{
				Index:        3,
				VMGeneration: 1,
				Status:       StatusCompleted,
				HasResult:    true,
				IsNull:       true,
				Truncated:    true,
			},
		},
		{
			name: "session_closed",
			execRes: ExecResult{
				Index:         4,
				VMGeneration:  1,
				Status:        StatusCompleted,
				HasResult:     true,
				Truncated:     true,
				SessionClosed: true,
				Value:         "big... [truncated]",
			},
		},
		{
			name: "session_rebuilt",
			execRes: ExecResult{
				Index:          5,
				VMGeneration:   2,
				Status:         StatusCompleted,
				HasResult:      true,
				Truncated:      true,
				SessionRebuilt: true,
				Value:          "big... [truncated]",
			},
		},
		{
			name: "session_archived",
			execRes: ExecResult{
				Index:          6,
				VMGeneration:   2,
				Status:         "session_archived",
				HasResult:      true,
				Truncated:      true,
				SessionRebuilt: true,
				Notice:         "Session was archived while idle.",
			},
		},
		{
			name: "runtime_error",
			execRes: ExecResult{
				Index:        7,
				VMGeneration: 1,
				Status:       string(mode.StatusRuntimeError),
				HasResult:    true,
				Truncated:    true,
				Error:        &ToolError{Status: string(mode.StatusRuntimeError), Message: "boom"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fb toolFeedbackPayload
			step := 0
			mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				step++
				if step == 1 {
					return llm.Response{ToolCalls: []llm.ToolCall{{
						ID:        "inv1",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"x"}`),
					}}}, nil
				}
				fb = decodeToolFeedback(t, req.Messages[len(req.Messages)-1])
				return llm.Response{Content: "ok"}, nil
			})

			loop, err := NewLoop(Config{
				Client: mockLLM,
				Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
					return tc.execRes, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "invalidated"}, nil); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(fb.Notice, "Slice or filter") || strings.Contains(fb.Notice, fmt.Sprintf("_%d", tc.execRes.Index)) {
				t.Fatalf("must not emit _n hint for %s, got notice=%q", tc.name, fb.Notice)
			}
		})
	}
}

func TestLoopGuard_TruncatedProgressingPollingAndInvalidArgs(t *testing.T) {
	t.Run("progressing_polling_past_truncation_cutoff_does_not_false_trigger", func(t *testing.T) {
		sess, err := mode.New(mode.Options{MaxResultBytes: 64})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		step := 0
		mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step <= 4 {
				// Changes occur past the 64-byte preview cutoff; all 4 previews have identical prefix.
				return llm.Response{ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("tr%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"globalThis.n = (globalThis.n || 0) + 1; ({ blob: 'x'.repeat(300), tick: globalThis.n })"}`),
				}}}, nil
			}
			return llm.Response{Content: "done"}, nil
		})

		loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
		if err != nil {
			t.Fatal(err)
		}
		var guardEvents []*LoopGuardEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "big poll"}, func(ev Event) error {
			if ev.Type == EventLoopGuard && ev.LoopGuard != nil {
				cp := *ev.LoopGuard
				guardEvents = append(guardEvents, &cp)
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		if len(guardEvents) != 0 {
			t.Fatalf("expected 0 loop_guard events when output is truncated (cannot prove unchanged tail), got %+v", guardEvents)
		}
	})

	t.Run("lossy_preview_without_truncated_flag_does_not_false_trigger", func(t *testing.T) {
		sess, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		step := 0
		mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step <= 3 {
				// Map own property changes each turn while mode Preview stays "Map(0) {}" with Truncated=false.
				return llm.Response{ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("mp%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"globalThis.k = (globalThis.k || 0) + 1; const m = new Map(); m.tick = globalThis.k; m"}`),
				}}}, nil
			}
			return llm.Response{Content: "done"}, nil
		})

		loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
		if err != nil {
			t.Fatal(err)
		}
		var guardCount int
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "map poll"}, func(ev Event) error {
			if ev.Type == EventLoopGuard {
				guardCount++
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		if guardCount != 0 {
			t.Fatalf("expected 0 loop_guard events for lossy non-JSON Preview, got %d", guardCount)
		}
	})

	t.Run("repeated_invalid_arguments_triggers_once", func(t *testing.T) {
		step := 0
		mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step <= 4 {
				return llm.Response{ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("bad%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"inputs":{"x":1}}`),
				}}}, nil
			}
			return llm.Response{Content: "done"}, nil
		})

		loop, err := NewLoop(Config{Client: mockLLM})
		if err != nil {
			t.Fatal(err)
		}
		var guardEvents []*LoopGuardEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "bad args"}, func(ev Event) error {
			if ev.Type == EventLoopGuard && ev.LoopGuard != nil {
				cp := *ev.LoopGuard
				guardEvents = append(guardEvents, &cp)
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		if len(guardEvents) != 1 || guardEvents[0].Reason != LoopGuardRepeatedError || guardEvents[0].Count != 3 {
			t.Fatalf("expected 1 repeated_error loop_guard event for invalid_arguments, got %+v", guardEvents)
		}
	})
}

func TestTurnRef_RealModePreviewSourceTruncationAndTypeAwareHints(t *testing.T) {
	t.Run("real_mode_preview_envelopes_fail_closed_when_source_flags_cut_off", func(t *testing.T) {
		cases := []struct {
			name string
			code string
		}{
			{
				name: "fs_read_preview_truncated",
				// Sorted key order produced by mode prepareMap for fs.read.
				code: `({ bytes: 100000, content: 'a'.repeat(500), path: 'big.log', truncated: true })`,
			},
			{
				name: "exec_run_preview_truncated",
				// Sorted key order produced by mode prepareMap for exec.run.
				code: `({ durationMs: 15, exitCode: 0, stderr: '', stderrTruncated: false, stdout: 'b'.repeat(500), stdoutTruncated: true, timedOut: false })`,
			},
			{
				name: "dollar_exec_preview_truncated",
				// JS property order produced by internal/preset/dollar.go decorateOutput.
				code: `({ stdout: 'c'.repeat(500), stderr: '', exitCode: 0, stdoutTruncated: true, stderrTruncated: false, timedOut: false, durationMs: 15 })`,
			},
			{
				name: "mcp_structured_cap_preview_truncated",
				// Sorted key order produced by mode prepareMap for mcpbridge capResultSize.
				code: `({ bytes: 20000000, notice: 'mcp "srv" tool "fetch" result exceeded 16777216 bytes and was truncated', preview: 'd'.repeat(500), truncated: true })`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sess, err := mode.New(mode.Options{MaxResultBytes: 128})
				if err != nil {
					t.Fatal(err)
				}
				defer sess.Close()

				var fb toolFeedbackPayload
				step := 0
				mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					step++
					if step == 1 {
						args, _ := json.Marshal(map[string]any{"code": tc.code})
						return llm.Response{ToolCalls: []llm.ToolCall{{
							ID:        "src1",
							Name:      DefaultToolName,
							Arguments: args,
						}}}, nil
					}
					fb = decodeToolFeedback(t, req.Messages[len(req.Messages)-1])
					return llm.Response{Content: "ok"}, nil
				})

				loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "check"}, nil); err != nil {
					t.Fatal(err)
				}
				if !fb.Preview || !fb.Truncated {
					t.Fatalf("expected real mode Preview=true Truncated=true, got preview=%v truncated=%v result=%#v", fb.Preview, fb.Truncated, fb.Result)
				}
				if strings.Contains(fb.Notice, "_1") {
					t.Fatalf("real mode source-truncated preview %q must not emit _1 hint, got notice=%q", fb.Result, fb.Notice)
				}
			})
		}
	})

	t.Run("real_mode_neutral_hints_for_map_set_object_array_and_json_string", func(t *testing.T) {
		cases := []struct {
			name        string
			code        string
			wantContain string
			forbid      string
		}{
			{
				name:        "map_truncated_by_preview_items",
				code:        `new Map(Array.from({ length: 150 }, (_, i) => [i, i]))`,
				wantContain: "Inspect or slice _1 directly in JS",
				forbid:      "Object.keys(_1)",
			},
			{
				name:        "set_truncated_by_preview_items",
				code:        `new Set(Array.from({ length: 150 }, (_, i) => i))`,
				wantContain: "Inspect or slice _1 directly in JS",
				forbid:      "Slice or filter _1",
			},
			{
				name:        "plain_object_truncated",
				code:        `({ items: Array.from({ length: 100 }, (_, i) => 'v' + i) })`,
				wantContain: "Inspect or slice _1 directly in JS",
				forbid:      "Object.keys(_1)",
			},
			{
				name:        "json_string_starting_with_brace_does_not_suggest_object_keys",
				code:        `JSON.stringify({ items: Array.from({ length: 100 }, (_, i) => 'v' + i) })`,
				wantContain: "Inspect or slice _1 directly in JS",
				forbid:      "Object.keys(_1)",
			},
			{
				name:        "array_truncated",
				code:        `Array.from({ length: 100 }, (_, i) => 'v' + i)`,
				wantContain: "Inspect or slice _1 directly in JS",
				forbid:      "Object.keys(_1)",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sess, err := mode.New(mode.Options{MaxResultBytes: 128})
				if err != nil {
					t.Fatal(err)
				}
				defer sess.Close()

				var fb toolFeedbackPayload
				step := 0
				mockLLM := mockStreamFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					step++
					if step == 1 {
						args, _ := json.Marshal(map[string]any{"code": tc.code})
						return llm.Response{ToolCalls: []llm.ToolCall{{
							ID:        "type1",
							Name:      DefaultToolName,
							Arguments: args,
						}}}, nil
					}
					fb = decodeToolFeedback(t, req.Messages[len(req.Messages)-1])
					return llm.Response{Content: "ok"}, nil
				})

				loop, err := NewLoop(Config{Client: mockLLM, Runner: NewSessionRunner(sess)})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "type"}, nil); err != nil {
					t.Fatal(err)
				}
				if !fb.Truncated {
					t.Fatalf("expected truncated result for %s, got %+v", tc.name, fb)
				}
				if !strings.Contains(fb.Notice, tc.wantContain) {
					t.Fatalf("%s: notice = %q, want substring %q", tc.name, fb.Notice, tc.wantContain)
				}
				if tc.forbid != "" && strings.Contains(fb.Notice, tc.forbid) {
					t.Fatalf("%s: notice = %q must not contain %q", tc.name, fb.Notice, tc.forbid)
				}
			})
		}
	})
}

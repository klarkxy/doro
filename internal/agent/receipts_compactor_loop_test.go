package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func TestLoop_ReceiptsAndUnknownWriteWarningPropagation(t *testing.T) {
	t.Run("completed_and_timeout_unknown_write", func(t *testing.T) {
		step := 0
		var secondReqMsgs []llm.Message
		client := &capMockClient{
			proto: llm.ProtocolOpenAI,
			caps:  llm.Capabilities{ContextWindow: 16000, MaxOutputTokens: 1024},
			stream: func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				step++
				if step == 1 {
					return llm.Response{
						ToolCalls: []llm.ToolCall{{
							ID:        "tc_write_timeout",
							Name:      DefaultToolName,
							Arguments: json.RawMessage(`{"code":"await fs.write('pkg/app.go', 'x')"}`),
						}},
					}, nil
				}
				secondReqMsgs = cloneMessages(req.Messages)
				return llm.Response{Content: "Checked disk state before retrying."}, nil
			},
		}

		runner := RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
			return ExecResult{
				Status:       string(mode.StatusTimeout),
				StatePartial: true,
				Error:        &ToolError{Status: string(mode.StatusTimeout), Message: "execution timed out"},
				Receipts: &receipts.TurnSummary{
					Total:           1,
					Unknown:         1,
					HasUnknownWrite: true,
					UnknownPaths:    []string{"pkg/app.go"},
					Items: []receipts.Receipt{{
						ID:       "rcpt_1",
						Kind:     receipts.KindFSWrite,
						Status:   receipts.StatusUnknown,
						Mutating: true,
						Target:   "pkg/app.go",
					}},
				},
			}, mode.ErrTimeout
		})

		loop, err := NewLoop(Config{
			Client: client,
			Runner: runner,
			Model:  "gpt-test",
		})
		if err != nil {
			t.Fatalf("NewLoop: %v", err)
		}

		var gotEv *ToolCallResultEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "Update pkg/app.go"}, func(ev Event) error {
			if ev.Type == EventToolCallResult && ev.ToolResult != nil {
				cp := *ev.ToolResult
				gotEv = &cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.StopReason != StopCompleted {
			t.Fatalf("StopReason = %q, want completed", res.StopReason)
		}
		if gotEv == nil || gotEv.Receipts == nil || !gotEv.Receipts.HasUnknownWrite || gotEv.Receipts.Total != 1 {
			t.Fatalf("ToolCallResultEvent missing Receipts: %+v", gotEv)
		}
		if !strings.Contains(gotEv.Notice, "unknown outcome") || !strings.Contains(gotEv.Notice, "pkg/app.go") || !strings.Contains(gotEv.Notice, "do NOT blindly replay") {
			t.Fatalf("ToolCallResultEvent.Notice missing unknown-write warning: %q", gotEv.Notice)
		}

		// Verify model-visible tool result message includes both the receipts JSON
		// and the explicit unknown-write inspection warning.
		var toolPayload string
		for _, m := range secondReqMsgs {
			if m.Role == llm.RoleTool && toolResultID(m) == "tc_write_timeout" {
				toolPayload = m.ToolResult().Content
			}
		}
		if !strings.Contains(toolPayload, `"has_unknown_write":true`) || !strings.Contains(toolPayload, "do NOT blindly replay") {
			t.Fatalf("model tool feedback missing receipts/warning:\n%s", toolPayload)
		}
	})

	t.Run("canceled_turn_preserves_receipts_and_unknown_write_warning", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &capMockClient{
			proto: llm.ProtocolOpenAI,
			stream: func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:        "tc_cancel",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"await fs.write('a.go', '1')"}`),
					}},
				}, nil
			},
		}
		runner := RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
			cancel()
			return ExecResult{
				Status:       string(mode.StatusCanceled),
				StatePartial: true,
				Receipts: &receipts.TurnSummary{
					Total:           1,
					Unknown:         1,
					HasUnknownWrite: true,
					UnknownPaths:    []string{"a.go"},
				},
			}, mode.ErrCanceled
		})

		loop, err := NewLoop(Config{Client: client, Runner: runner})
		if err != nil {
			t.Fatalf("NewLoop: %v", err)
		}
		var gotEv *ToolCallResultEvent
		res, err := loop.RunTurn(ctx, TurnInput{UserMessage: "Edit a.go"}, func(ev Event) error {
			if ev.Type == EventToolCallResult && ev.ToolResult != nil {
				cp := *ev.ToolResult
				gotEv = &cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.StopReason != StopCanceled {
			t.Fatalf("StopReason = %q, want canceled", res.StopReason)
		}
		if gotEv == nil || gotEv.Receipts == nil || !gotEv.Receipts.HasUnknownWrite {
			t.Fatalf("canceled ToolCallResultEvent missing unknown-write receipts: %+v", gotEv)
		}
		if !strings.Contains(gotEv.Notice, "do NOT blindly replay") || !strings.Contains(gotEv.Notice, "a.go") {
			t.Fatalf("canceled Notice missing unknown-write warning: %q", gotEv.Notice)
		}
	})
}

func TestSessionRunner_AutoCollectsPerTurnReceipts(t *testing.T) {
	const synthSecret = "doro-synth-runner-secret-5566"
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterModule(mode.NativeModule{
		Name: "probe",
		Exports: map[string]any{
			"write": mode.NewHostFunc(mode.HostFuncOptions{Name: "probe.write"}, func(ctx context.Context, args []any) (any, error) {
				col := receipts.FromContext(ctx)
				h := col.Attempt(receipts.KindFSWrite, true, "file_"+synthSecret+".go")
				h.MarkStarted(nil)
				h.MarkCompleted(&receipts.DiffStat{ChangeType: "modified", Additions: 2, Deletions: 1}, nil)
				return map[string]any{"ok": true}, nil
			}),
		},
	}); err != nil {
		t.Fatalf("RegisterModule: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	runner := NewSessionRunner(sess)
	runner.SetReceiptRedactor(secrets.NewSecretScrubber(synthSecret))

	// 1. Pure JS turn with zero host operations leaves Receipts == nil (backward compatible).
	pureRes, err := runner.Execute(context.Background(), ExecRequest{Code: "1 + 2"})
	if err != nil {
		t.Fatalf("pure Execute: %v", err)
	}
	if pureRes.Receipts != nil {
		t.Fatalf("expected nil Receipts on pure JS turn, got %+v", pureRes.Receipts)
	}

	// 2. Host-op turn automatically captures redacted per-turn receipts.
	opRes, err := runner.Execute(context.Background(), ExecRequest{Code: `await require("probe").write()`})
	if err != nil {
		t.Fatalf("host-op Execute: %v", err)
	}
	if opRes.Receipts == nil || opRes.Receipts.Total != 1 || opRes.Receipts.Completed != 1 {
		t.Fatalf("expected 1 completed receipt, got %+v", opRes.Receipts)
	}
	if strings.Contains(opRes.Receipts.Items[0].Target, synthSecret) || !strings.Contains(opRes.Receipts.Items[0].Target, "***") {
		t.Fatalf("receipt target not redacted: %+v", opRes.Receipts.Items[0])
	}
}

func TestLoop_DevCompactorCompactNowAndInTurnRequestCompact(t *testing.T) {
	initial := buildLongDevHistory(8, "")

	var loop *Loop
	step := 0
	var step2History []llm.Message
	client := &capMockClient{
		proto: llm.ProtocolOpenAI,
		caps:  llm.Capabilities{ContextWindow: 128000, MaxOutputTokens: 4096},
		stream: func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			step++
			if step == 1 {
				return llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:        "tc_compact",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"doro.compact()"}`),
					}},
				}, nil
			}
			step2History = cloneMessages(req.Messages)
			return llm.Response{Content: "Compacted and continued cleanly."}, nil
		},
	}

	// Runner invokes loop.RequestCompact() FROM INSIDE Runner.Execute (simulating
	// an in-turn `doro.compact()` call) to verify lock-free non-deadlocking compaction!
	runner := RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
		loop.RequestCompact()
		return ExecResult{Status: StatusCompleted, HasResult: true, Value: "scheduled"}, nil
	})

	var err error
	loop, err = NewLoop(Config{
		Client: client,
		Runner: runner,
		Model:  "gpt-test",
		Compactor: &DevCompactor{
			KeepRecent: 4,
			State: func() TaskStateSnapshot {
				return TaskStateSnapshot{
					ProjectRoot:    "/repo/alpha",
					RuleDigest:     "Prefix IDs with ALPHA-",
					CompletedEdits: []string{"M pkg/billing/calc.go (+2/-1)"},
					PendingTodos:   []string{"Verify rounding tests"},
				}
			},
		},
		InitialHistory: initial,
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "Compact history and continue."}, nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.StopReason != StopCompleted {
		t.Fatalf("StopReason = %q, want completed", res.StopReason)
	}
	if err := ValidateMessagePairs(step2History); err != nil {
		t.Fatalf("step2History invalid pairing: %v", err)
	}
	if len(step2History) >= len(initial) {
		t.Fatalf("in-turn RequestCompact did not shrink history: before=%d step2=%d", len(initial), len(step2History))
	}
	foundCheckpoint := false
	for _, m := range step2History {
		if IsCheckpointMessage(m) && strings.Contains(m.TextContent(), "Prefix IDs with ALPHA-") {
			foundCheckpoint = true
			break
		}
	}
	if !foundCheckpoint {
		t.Fatalf("step2History missing refreshed [Task State Checkpoint]: %+v", step2History)
	}

	// Verify between-turn CompactNow works cleanly on a long history and validates pairs.
	loop.SetHistory(buildLongDevHistory(9, ""))
	cr, err := loop.CompactNow(context.Background())
	if err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	if !cr.Compacted || cr.MessagesAfter >= cr.MessagesBefore {
		t.Fatalf("CompactNow did not shrink history: %+v", cr)
	}
	if err := ValidateMessagePairs(loop.History()); err != nil {
		t.Fatalf("history after CompactNow invalid: %v", err)
	}
}

func TestLoop_CompactNowInheritsCapabilitiesAndResetsBaseline(t *testing.T) {
	// Build a short history (<= KeepRecent=6) with a large historical thinking block
	// so Stage 3 content compaction does NOT drop messages; only Stage 1 ThinkingPruner
	// reduces history size — and ONLY if CompactNow propagates Loop's Capabilities
	// (ContextWindow/ReservedOutputTokens/Protocol) into DevCompactor/ThinkingPruner.
	bigThinking := strings.Repeat("deep chain of thought reasoning ", 180)
	historyWithThinking := []llm.Message{
		llm.TextMessage(llm.RoleUser, "Investigate billing bug"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock(bigThinking, "", llm.ProtocolOpenAI),
			llm.TextBlock("Found the root cause."),
		),
		llm.TextMessage(llm.RoleUser, "Apply the fix"),
		llm.TextMessage(llm.RoleAssistant, "Applied fix and verified."),
	}

	for _, tc := range []struct {
		name      string
		compactor Compactor
		wantPrune bool
	}{
		{
			name: "dev_compactor_with_zero_window_thinking_pruner",
			compactor: &DevCompactor{
				KeepRecent: 6,
				Thinking: NewThinkingPruner(ThinkingPrunerConfig{
					PruneThreshold: 0.50,
				}),
			},
			wantPrune: true,
		},
		{
			name: "direct_thinking_pruner_with_zero_window",
			compactor: NewThinkingPruner(ThinkingPrunerConfig{
				PruneThreshold: 0.50,
			}),
			wantPrune: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &capMockClient{
				proto: llm.ProtocolOpenAI,
				caps:  llm.Capabilities{ContextWindow: 2000, MaxOutputTokens: 200},
				stream: func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
					return llm.Response{Content: "ok"}, nil
				},
			}
			loop, err := NewLoop(Config{
				Client: client,
				Runner: RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
					return ExecResult{Status: StatusCompleted}, nil
				}),
				Model:          "gpt-test",
				Compactor:      tc.compactor,
				InitialHistory: cloneMessages(historyWithThinking),
				InitialBaseline: &ContextBaselineSnapshot{
					Valid:       true,
					Model:       "gpt-test",
					InputTokens: 1500,
					MsgCount:    len(historyWithThinking),
				},
			})
			if err != nil {
				t.Fatalf("NewLoop: %v", err)
			}

			cr, err := loop.CompactNow(context.Background())
			if err != nil {
				t.Fatalf("CompactNow: %v", err)
			}
			if tc.wantPrune && (!cr.Compacted || cr.CharsAfter >= cr.CharsBefore) {
				t.Fatalf("CompactNow did not prune thinking via inherited capabilities: %+v", cr)
			}
			if cr.MessagesAfter != cr.MessagesBefore {
				t.Fatalf("expected same message count while pruning thinking, got before=%d after=%d", cr.MessagesBefore, cr.MessagesAfter)
			}
			if loop.ContextBaseline().Valid {
				t.Fatalf("expected CompactNow to reset ContextBaseline when chars changed")
			}
		})
	}
}

func TestLoop_RunTurnResetsBaselineWhenCompactorShrinksCharsWithSameMsgCount(t *testing.T) {
	// Custom compactor rewrites message text shorter without changing len(messages).
	shrinker := CompactorFunc(func(_ context.Context, msgs []llm.Message) ([]llm.Message, error) {
		out := cloneMessages(msgs)
		for i := range out {
			if out[i].Role == llm.RoleUser && len(out[i].Blocks) == 1 && len(out[i].Blocks[0].Text) > 20 {
				out[i].Blocks[0].Text = "short"
			}
		}
		return out, nil
	})

	client := &capMockClient{
		proto: llm.ProtocolOpenAI,
		caps:  llm.Capabilities{ContextWindow: 16000, MaxOutputTokens: 1024},
		stream: func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			// Return zero usage so RunTurn does not establish a fresh provider baseline;
			// if RunTurn failed to reset the stale baseline on same-length char compaction,
			// ContextBaseline().Valid would remain true!
			return llm.Response{Content: "done"}, nil
		},
	}

	loop, err := NewLoop(Config{
		Client: client,
		Runner: RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted}, nil
		}),
		Model:     "gpt-test",
		Compactor: shrinker,
		InitialHistory: []llm.Message{
			llm.TextMessage(llm.RoleUser, strings.Repeat("verbose prior context ", 20)),
			llm.TextMessage(llm.RoleAssistant, "acknowledged"),
		},
		InitialBaseline: &ContextBaselineSnapshot{
			Valid:       true,
			Model:       "gpt-test",
			InputTokens: 900,
			MsgCount:    2,
		},
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "continue"}, nil)
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn: res=%+v err=%v", res, err)
	}
	if loop.ContextBaseline().Valid {
		t.Fatalf("expected stale ContextBaseline to be reset when compactor altered chars with same message count, got %+v", loop.ContextBaseline())
	}
}

func TestLoop_DevCompactorThinkingPrunerParityEventsAndContextLimit(t *testing.T) {
	t.Run("emits_context_pruned_event_when_stage1_prunes_thinking", func(t *testing.T) {
		seedHistory := []llm.Message{
			llm.TextMessage(llm.RoleUser, "old task"),
			llm.BlocksMessage(
				llm.RoleAssistant,
				llm.ThinkingContentBlock(strings.Repeat("reasoning ", 400), "sig_old", llm.ProtocolAnthropic),
				llm.TextBlock("old reply"),
			),
		}

		step := 0
		client := &capMockClient{
			proto: llm.ProtocolAnthropic,
			caps:  llm.Capabilities{ContextWindow: 2000, MaxOutputTokens: 200},
			stream: func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				step++
				if step == 1 {
					return llm.Response{
						Model: "claude-sonnet-4-5",
						ToolCalls: []llm.ToolCall{{
							ID:        "c1",
							Name:      DefaultToolName,
							Arguments: json.RawMessage(`{"code":"1 + 1"}`),
						}},
						Usage: llm.Usage{
							InputTokens:      llm.Int64Ptr(1400),
							CacheReadTokens:  llm.Int64Ptr(150),
							CacheWriteTokens: llm.Int64Ptr(50),
							OutputTokens:     llm.Int64Ptr(40),
						},
					}, nil
				}
				return llm.Response{Model: "claude-sonnet-4-5", Content: "done"}, nil
			},
		}

		loop, err := NewLoop(Config{
			Client: client,
			Runner: RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: 2}, nil
			}),
			Model:          "claude-sonnet-4-5",
			MaxTokens:      200,
			Compactor:      &DevCompactor{Thinking: NewThinkingPruner(ThinkingPrunerConfig{})},
			InitialHistory: seedHistory,
		})
		if err != nil {
			t.Fatalf("NewLoop: %v", err)
		}

		var sawPruned bool
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "continue"}, func(ev Event) error {
			if ev.Type == EventContextPruned && ev.ContextPruned != nil && ev.ContextPruned.RemovedBlocks > 0 {
				sawPruned = true
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn: res=%+v err=%v", res, err)
		}
		if !sawPruned {
			t.Fatalf("expected EventContextPruned from DevCompactor Stage 1 ThinkingPruner")
		}
	})

	t.Run("returns_ErrContextLimitExceeded_when_uncompactable_history_overflows_reliable_window", func(t *testing.T) {
		client := &capMockClient{
			proto: llm.ProtocolAnthropic,
			caps:  llm.Capabilities{ContextWindow: 1000, MaxOutputTokens: 100},
			stream: func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					Model: "claude-sonnet-4-5",
					ToolCalls: []llm.ToolCall{{
						ID:        "c1",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"'x'.repeat(2000)"}`),
					}},
					Usage: llm.Usage{InputTokens: llm.Int64Ptr(950), OutputTokens: llm.Int64Ptr(20)},
				}, nil
			},
		}

		loop, err := NewLoop(Config{
			Client: client,
			Runner: RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: strings.Repeat("x", 2000)}, nil
			}),
			Model:     "claude-sonnet-4-5",
			MaxTokens: 100,
			Compactor: &DevCompactor{Thinking: NewThinkingPruner(ThinkingPrunerConfig{})},
		})
		if err != nil {
			t.Fatalf("NewLoop: %v", err)
		}

		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "overflow"}, nil)
		if err != nil {
			t.Fatalf("unexpected fatal RunTurn err = %v", err)
		}
		if !errors.Is(res.Err, ErrContextLimitExceeded) {
			t.Fatalf("res.Err = %v, want ErrContextLimitExceeded (res=%+v)", res.Err, res)
		}
		if res.StopReason != StopBudgetExhausted || res.Outcome != OutcomeContextLimit || res.ErrorCategory != OutcomeContextLimit {
			t.Fatalf("unexpected StopReason/Outcome: stop=%q outcome=%q cat=%q", res.StopReason, res.Outcome, res.ErrorCategory)
		}
	})

	t.Run("emits_context_limit_reminder_when_post_compaction_occupancy_meets_warn_threshold", func(t *testing.T) {
		// Short uncompactable history at ~92% occupancy with reliable baseline
		// (within window, >= WarnThreshold=0.90) emits LimitReminderReasonContextLimit.
		client := &capMockClient{
			proto: llm.ProtocolOpenAI,
			caps:  llm.Capabilities{ContextWindow: 1000, MaxOutputTokens: 100},
			stream: func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				return llm.Response{Content: "wrapping up cleanly"}, nil
			},
		}
		loop, err := NewLoop(Config{
			Client: client,
			Runner: RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted}, nil
			}),
			Model:     "gpt-test",
			MaxTokens: 100, // AvailableWindow = 900; 830 / 900 = 92.2% >= 90%
			Compactor: &DevCompactor{Thinking: NewThinkingPruner(ThinkingPrunerConfig{})},
			InitialHistory: []llm.Message{
				llm.TextMessage(llm.RoleUser, "start"),
				llm.TextMessage(llm.RoleAssistant, "working"),
			},
			InitialBaseline: &ContextBaselineSnapshot{
				Valid:       true,
				Model:       "gpt-test",
				InputTokens: 690, // + ~168 tool-def/new-msg delta => ~858 / 900 (~95% >= 90%, <= 900)
				MsgCount:    2,
			},
		})
		if err != nil {
			t.Fatalf("NewLoop: %v", err)
		}

		var sawCtxReminder bool
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, func(ev Event) error {
			if ev.Type == EventLimitReminder && ev.LimitReminder != nil && ev.LimitReminder.Reason == LimitReminderReasonContextLimit {
				sawCtxReminder = true
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn: res=%+v err=%v", res, err)
		}
		if !sawCtxReminder {
			t.Fatalf("expected LimitReminderReasonContextLimit event from DevCompactor Stage 4")
		}
	})

	t.Run("stage3_content_compaction_recovers_long_history_overflow_and_emits_warn_when_high", func(t *testing.T) {
		longHist := buildLongDevHistory(8, "")
		var sentMsgs []llm.Message
		client := &capMockClient{
			proto: llm.ProtocolOpenAI,
			caps:  llm.Capabilities{ContextWindow: 1200, MaxOutputTokens: 100},
			stream: func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				sentMsgs = cloneMessages(req.Messages)
				return llm.Response{Content: "recovered after compaction"}, nil
			},
		}
		loop, err := NewLoop(Config{
			Client: client,
			Runner: RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted}, nil
			}),
			Model:     "gpt-test",
			MaxTokens: 100,
			Compactor: &DevCompactor{
				Thinking:   NewThinkingPruner(ThinkingPrunerConfig{}),
				KeepRecent: 4,
				State: func() TaskStateSnapshot {
					return TaskStateSnapshot{RuleDigest: "Keep API stable"}
				},
			},
			InitialHistory: longHist,
			InitialBaseline: &ContextBaselineSnapshot{
				Valid:       true,
				Model:       "gpt-test",
				InputTokens: 1500, // exceeds available 1100 before Stage 3 compaction
				MsgCount:    len(longHist),
			},
		})
		if err != nil {
			t.Fatalf("NewLoop: %v", err)
		}

		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "finish"}, nil)
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("expected Stage 3 compaction to recover overflow, got res=%+v err=%v", res, err)
		}
		if len(sentMsgs) >= len(longHist) {
			t.Fatalf("expected Stage 3 to shrink history: before=%d sent=%d", len(longHist), len(sentMsgs))
		}
	})
}

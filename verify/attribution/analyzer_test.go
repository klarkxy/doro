package attribution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/doro/verify/evidence"
)

func TestAnalyze_AllCategoriesPositive(t *testing.T) {
	tests := []struct {
		name string
		in   ReplayInput
		want evidence.AttributionCategory
	}{
		{
			name: "doro_mechanism_via_failed_replay",
			in: ReplayInput{
				CaseID:              "L2-01",
				Layer:               evidence.LayerL2,
				Expected:            "sum=42",
				Actual:              "vm state lost",
				ReplayMatchedRef:    evidence.BoolPtr(false),
				ScriptedPassed:      evidence.BoolPtr(true),
				ContextInspected:    true,
				FeedbackClear:       evidence.BoolPtr(true),
				ReferenceTrajectory: []string{"run_code:load", "run_code:sum"},
			},
			want: evidence.AttrDoroMechanism,
		},
		{
			name: "doro_mechanism_via_hint",
			in: ReplayInput{
				CaseID:          "W04",
				Layer:           evidence.LayerL1,
				ProductAreaHint: "mechanism",
				Expected:        "persisted var x=10",
				Actual:          "ReferenceError: x is not defined",
			},
			want: evidence.AttrDoroMechanism,
		},
		{
			name: "doro_protocol_via_hint",
			in: ReplayInput{
				CaseID:          "C02",
				Layer:           evidence.LayerL3,
				ProductAreaHint: "protocol",
				Expected:        "valid JSON-RPC response",
				Actual:          "corrupted stdout framing",
			},
			want: evidence.AttrDoroProtocol,
		},
		{
			name: "doro_protocol_inferred_from_failed_replay",
			in: ReplayInput{
				CaseID:           "L2-08",
				Layer:            evidence.LayerL2,
				Expected:         "strict JSON matching output_schema",
				Actual:           "output_schema wire payload rejected",
				ReplayMatchedRef: evidence.BoolPtr(false),
			},
			want: evidence.AttrDoroProtocol,
		},
		{
			name: "doro_tui_via_hint",
			in: ReplayInput{
				CaseID:          "T03",
				Layer:           evidence.LayerL3,
				ProductAreaHint: "tui",
				Expected:        "bracketed paste preserved newlines",
				Actual:          "submitted early on first newline",
			},
			want: evidence.AttrDoroTUI,
		},
		{
			name: "doro_tui_inferred_from_failed_replay",
			in: ReplayInput{
				CaseID:           "T04",
				Layer:            evidence.LayerL3,
				Actual:           "readline ime candidate buffer corrupted",
				ReplayMatchedRef: evidence.BoolPtr(false),
			},
			want: evidence.AttrDoroTUI,
		},
		{
			name: "doro_discoverability_via_unclear_feedback",
			in: ReplayInput{
				CaseID:           "L2-04",
				Layer:            evidence.LayerL2,
				ModelContext:     "system prompt + tool receipt",
				PublicFeedback:   []string{"Error: failed"},
				ContextInspected: true,
				FeedbackClear:    evidence.BoolPtr(false),
				ReplayMatchedRef: evidence.BoolPtr(true),
			},
			want: evidence.AttrDoroDiscoverability,
		},
		{
			name: "doro_discoverability_via_hint",
			in: ReplayInput{
				CaseID:          "W01",
				Layer:           evidence.LayerL2,
				ProductAreaHint: "discoverability",
				PublicFeedback:  []string{"missing help() listing"},
			},
			want: evidence.AttrDoroDiscoverability,
		},
		{
			name: "harness_tester",
			in: ReplayInput{
				CaseID:       "P02",
				Layer:        evidence.LayerL1,
				HarnessFault: "fixture temp file missing before run",
			},
			want: evidence.AttrHarnessTester,
		},
		{
			name: "env_gateway",
			in: ReplayInput{
				CaseID:            "L2-01",
				Layer:             evidence.LayerL2,
				EnvOrGatewayError: "HTTP 503 upstream gateway unavailable",
			},
			want: evidence.AttrEnvGateway,
		},
		{
			name: "budget",
			in: ReplayInput{
				CaseID:           "L2-03",
				Layer:            evidence.LayerL2,
				BudgetExhausted:  true,
				ContextInspected: true,
				FeedbackClear:    evidence.BoolPtr(true),
				ReplayMatchedRef: evidence.BoolPtr(true),
			},
			want: evidence.AttrBudget,
		},
		{
			name: "model_behavior_with_full_evidence",
			in: ReplayInput{
				CaseID:              "L2-01",
				Layer:               evidence.LayerL2,
				Expected:            "42",
				Actual:              "41",
				ModelContext:        "full prompt and receipts inspected",
				PublicFeedback:      []string{"status=ok result=42"},
				ToolReceipts:        []evidence.PublicToolReceipt{{ToolName: "run_code", Status: "ok", HasResult: true, ResultBrief: "42"}},
				ActualTrajectory:    []string{"run_code:compute", "final:41"},
				ReferenceTrajectory: []string{"run_code:compute", "final:42"},
				ContextInspected:    true,
				FeedbackClear:       evidence.BoolPtr(true),
				ReplayMatchedRef:    evidence.BoolPtr(true),
				ScriptedPassed:      evidence.BoolPtr(true),
			},
			want: evidence.AttrModelBehavior,
		},
		{
			name: "unknown_when_no_evidence",
			in: ReplayInput{
				CaseID:   "L2-02",
				Layer:    evidence.LayerL2,
				Expected: "fixed output",
				Actual:   "wrong output",
			},
			want: evidence.AttrUnknown,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Analyze(tc.in)
			if got.Category != tc.want {
				t.Fatalf("Analyze() category = %q, want %q (summary=%q, evidence=%v)",
					got.Category, tc.want, got.Summary, got.SupportingEvidence)
			}
			if got.Summary == "" {
				t.Fatalf("Analyze() returned empty summary for %q", tc.want)
			}
		})
	}
}

func TestAnalyze_NegativeInvariants_ScriptedPassNeverAutoBlamesModel(t *testing.T) {
	t.Run("scripted_passed_and_uninspected_context_yields_unknown_not_model_behavior", func(t *testing.T) {
		got := Analyze(ReplayInput{
			CaseID:           "L2-02",
			Layer:            evidence.LayerL2,
			Expected:         "parsed total=15",
			Actual:           "total=0",
			ScriptedPassed:   evidence.BoolPtr(true),
			ReplayMatchedRef: evidence.BoolPtr(true),
			ContextInspected: false,
			FeedbackClear:    evidence.BoolPtr(true),
		})
		if got.Category == evidence.AttrModelBehavior {
			t.Fatalf("CRITICAL INVARIANT VIOLATION: ScriptedPassed=true + ContextInspected=false must NEVER yield model_behavior")
		}
		if got.Category != evidence.AttrUnknown {
			t.Fatalf("got category = %q, want %q", got.Category, evidence.AttrUnknown)
		}
	})

	t.Run("scripted_passed_and_unclear_feedback_yields_doro_discoverability_not_model_behavior", func(t *testing.T) {
		got := Analyze(ReplayInput{
			CaseID:           "L2-04",
			Layer:            evidence.LayerL2,
			Expected:         "inventory.count() => 7",
			Actual:           "gave up after unknown module error",
			ModelContext:     "native system prompt without module docs",
			PublicFeedback:   []string{"TypeError: undefined is not a function"},
			ScriptedPassed:   evidence.BoolPtr(true),
			ReplayMatchedRef: evidence.BoolPtr(true),
			ContextInspected: true,
			FeedbackClear:    evidence.BoolPtr(false),
		})
		if got.Category == evidence.AttrModelBehavior {
			t.Fatalf("CRITICAL INVARIANT VIOLATION: ScriptedPassed=true + unclear feedback must NEVER yield model_behavior")
		}
		if got.Category != evidence.AttrDoroDiscoverability {
			t.Fatalf("got category = %q, want %q", got.Category, evidence.AttrDoroDiscoverability)
		}
	})

	t.Run("scripted_passed_without_feedback_clarity_check_yields_unknown", func(t *testing.T) {
		got := Analyze(ReplayInput{
			CaseID:           "L2-05",
			Layer:            evidence.LayerL2,
			ScriptedPassed:   evidence.BoolPtr(true),
			ReplayMatchedRef: evidence.BoolPtr(true),
			ContextInspected: true,
			FeedbackClear:    nil,
		})
		if got.Category != evidence.AttrUnknown {
			t.Fatalf("got category = %q, want %q", got.Category, evidence.AttrUnknown)
		}
	})

	t.Run("scripted_passed_without_identical_state_replay_yields_unknown", func(t *testing.T) {
		got := Analyze(ReplayInput{
			CaseID:           "L2-06",
			Layer:            evidence.LayerL2,
			ScriptedPassed:   evidence.BoolPtr(true),
			ReplayMatchedRef: nil,
			ContextInspected: true,
			FeedbackClear:    evidence.BoolPtr(true),
		})
		if got.Category != evidence.AttrUnknown {
			t.Fatalf("got category = %q, want %q", got.Category, evidence.AttrUnknown)
		}
	})

	t.Run("budget_exhausted_does_not_mask_failed_reference_replay", func(t *testing.T) {
		got := Analyze(ReplayInput{
			CaseID:           "L2-03",
			Layer:            evidence.LayerL2,
			BudgetExhausted:  true,
			ReplayMatchedRef: evidence.BoolPtr(false),
			ScriptedPassed:   evidence.BoolPtr(true),
			ContextInspected: true,
			FeedbackClear:    evidence.BoolPtr(true),
		})
		if got.Category != evidence.AttrDoroMechanism {
			t.Fatalf("got category = %q, want %q", got.Category, evidence.AttrDoroMechanism)
		}
	})

	t.Run("budget_exhausted_does_not_mask_unclear_feedback", func(t *testing.T) {
		got := Analyze(ReplayInput{
			CaseID:           "L2-04",
			Layer:            evidence.LayerL2,
			BudgetExhausted:  true,
			ReplayMatchedRef: evidence.BoolPtr(true),
			ContextInspected: true,
			FeedbackClear:    evidence.BoolPtr(false),
		})
		if got.Category != evidence.AttrDoroDiscoverability {
			t.Fatalf("got category = %q, want %q", got.Category, evidence.AttrDoroDiscoverability)
		}
	})

	t.Run("harness_fault_takes_precedence_over_env_and_model", func(t *testing.T) {
		got := Analyze(ReplayInput{
			CaseID:            "L2-07",
			Layer:             evidence.LayerL2,
			HarnessFault:      "invalid JSON schema fixture",
			EnvOrGatewayError: "timeout",
			ContextInspected:  true,
			FeedbackClear:     evidence.BoolPtr(true),
			ReplayMatchedRef:  evidence.BoolPtr(true),
		})
		if got.Category != evidence.AttrHarnessTester {
			t.Fatalf("got category = %q, want %q", got.Category, evidence.AttrHarnessTester)
		}
	})
}

func TestReplayAndAnalyze_AndSanitization(t *testing.T) {
	t.Run("replay_pass_leads_to_model_behavior_when_context_and_feedback_clear", func(t *testing.T) {
		rec := ReplayAndAnalyze(context.Background(), ReplayInput{
			CaseID:           "L2-01",
			Layer:            evidence.LayerL2,
			ModelContext:     "inspected context from C:\\Users\\secret\\work with sk-testsecret123456",
			ActualTrajectory: []string{"run_code:bad"},
			ContextInspected: true,
			FeedbackClear:    evidence.BoolPtr(true),
		}, func(ctx context.Context) ReplayResult {
			return ReplayResult{
				MatchedReference: true,
				Trajectory:       []string{"run_code:good", "final:42"},
			}
		})
		if rec.Category != evidence.AttrModelBehavior {
			t.Fatalf("category = %q, want %q", rec.Category, evidence.AttrModelBehavior)
		}
		if rec.ReplayMatchedRef == nil || !*rec.ReplayMatchedRef {
			t.Fatalf("expected ReplayMatchedRef=true")
		}
		if !strings.Contains(rec.ReferenceTrajectory, "run_code:good -> final:42") {
			t.Fatalf("unexpected ReferenceTrajectory: %q", rec.ReferenceTrajectory)
		}
	})

	t.Run("replay_error_leads_to_product_defect_and_sanitizes_paths_and_secrets", func(t *testing.T) {
		rec := ReplayAndAnalyze(context.Background(), ReplayInput{
			CaseID:            "L2-05",
			Layer:             evidence.LayerL2,
			ContextInspected:  true,
			FeedbackClear:     evidence.BoolPtr(true),
			EnvOrGatewayError: "",
		}, func(ctx context.Context) ReplayResult {
			return ReplayResult{
				MatchedReference: false,
				Err:              errors.New(`failed reading C:\Users\alice\doro\session.json with sk-abcdefgh123456`),
			}
		})
		if rec.Category != evidence.AttrDoroMechanism {
			t.Fatalf("category = %q, want %q", rec.Category, evidence.AttrDoroMechanism)
		}
		joined := rec.Summary + " " + strings.Join(rec.SupportingEvidence, " ")
		if strings.Contains(joined, `C:\Users\alice`) || strings.Contains(joined, "sk-abcdefgh123456") {
			t.Fatalf("attribution record leaked raw path or secret: %q", joined)
		}
	})

	t.Run("runtime_error_and_timeout_not_misclassified_as_tui", func(t *testing.T) {
		rec := Analyze(ReplayInput{
			CaseID:           "W07",
			Layer:            evidence.LayerL0,
			Expected:         "script finishes cleanly within timeout",
			Actual:           "status=runtime_error after execution timeout",
			PublicFeedback:   []string{"runtime_error: execution time exceeded"},
			ReplayMatchedRef: evidence.BoolPtr(false),
			ContextInspected: true,
			FeedbackClear:    evidence.BoolPtr(true),
		})
		if rec.Category != evidence.AttrDoroMechanism {
			t.Fatalf("category = %q, want %q (runtime/timeout must not match 'ime' as doro_tui)", rec.Category, evidence.AttrDoroMechanism)
		}
	})

	t.Run("unrecognized_product_area_hint_never_falls_back_to_model_behavior", func(t *testing.T) {
		rec := Analyze(ReplayInput{
			CaseID:              "P01",
			Layer:               evidence.LayerL1,
			ProductAreaHint:     "unknown_typo_area",
			ReplayMatchedRef:    evidence.BoolPtr(true),
			ActualTrajectory:    []string{"run_code:bad"},
			ReferenceTrajectory: []string{"run_code:good"},
			ContextInspected:    true,
			FeedbackClear:       evidence.BoolPtr(true),
		})
		if rec.Category != evidence.AttrUnknown {
			t.Fatalf("category = %q, want %q", rec.Category, evidence.AttrUnknown)
		}
		// When ReplayMatchedRef=false, confirmed product defect takes precedence over an unrecognized hint.
		recProd := Analyze(ReplayInput{
			CaseID:           "L2-05",
			Layer:            evidence.LayerL2,
			ProductAreaHint:  "unknown_typo_area",
			ReplayMatchedRef: evidence.BoolPtr(false),
			ContextInspected: true,
			FeedbackClear:    evidence.BoolPtr(true),
		})
		if recProd.Category != evidence.AttrDoroMechanism {
			t.Fatalf("confirmed replay failure with invalid hint = %q, want %q", recProd.Category, evidence.AttrDoroMechanism)
		}
	})

	t.Run("english_word_containing_sse_not_misclassified_as_protocol", func(t *testing.T) {
		rec := Analyze(ReplayInput{
			CaseID:           "S02",
			Layer:            evidence.LayerL0,
			Expected:         "asset path assessed cleanly",
			Actual:           "asset possession check failed",
			ReplayMatchedRef: evidence.BoolPtr(false),
			ContextInspected: true,
			FeedbackClear:    evidence.BoolPtr(true),
		})
		if rec.Category != evidence.AttrDoroMechanism {
			t.Fatalf("category = %q, want %q ('asset'/'possession' must not match 'sse')", rec.Category, evidence.AttrDoroMechanism)
		}
	})
}

func TestCompareTrajectories(t *testing.T) {
	div, idx, _ := CompareTrajectories([]string{"a", "b"}, []string{"a", "b"})
	if div || idx != -1 {
		t.Fatalf("identical trajectories reported diverged=%v idx=%d", div, idx)
	}
	div, idx, summary := CompareTrajectories([]string{"a", "x"}, []string{"a", "b"})
	if !div || idx != 1 || !strings.Contains(summary, "step 2") {
		t.Fatalf("unexpected diff result: div=%v idx=%d summary=%q", div, idx, summary)
	}
	div, idx, summary = CompareTrajectories([]string{"a"}, []string{"a", "b"})
	if !div || idx != 1 || !strings.Contains(summary, "length mismatch") {
		t.Fatalf("unexpected length mismatch result: div=%v idx=%d summary=%q", div, idx, summary)
	}
}

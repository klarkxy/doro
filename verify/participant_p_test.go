package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/attribution"
	"github.com/klarkxy/doro/verify/evidence"
	"github.com/klarkxy/doro/verify/scripted"
)

const pL1RepeatRuns = 3

func pEmptyEnv(string) string { return "" }

func pNewCLIApp(stdin string, wsDir string, client llm.Client) (*cli.App, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	app := cli.NewApp("v0.1.0-verify", strings.NewReader(stdin), &stdout, &stderr)
	app.WorkDir = wsDir
	app.Getenv = pEmptyEnv
	app.LLMClient = client
	return app, &stdout, &stderr
}

func pRecordL1(
	id string,
	runIdx int,
	entry string,
	status evidence.Status,
	expected string,
	actual string,
	receipts []evidence.PublicToolReceipt,
	events []evidence.EventSummary,
	feedback []string,
	attr *evidence.AttributionRecord,
) {
	evidence.Default().Record(evidence.Record{
		ID:             id,
		Layer:          evidence.LayerL1,
		RunIndex:       runIdx,
		Status:         status,
		Env:            evidence.EnvSnapshot{Entry: entry},
		PublicFeedback: feedback,
		ToolReceipts:   receipts,
		Events:         events,
		Expected:       expected,
		Actual:         actual,
		ReproCommand:   fmt.Sprintf("go test -count=1 ./verify -run '^TestVerify_%s$'", id),
		Attribution:    attr,
	})
}

func pWindowEventsToSummaries(evs []console.WindowEvent) []evidence.EventSummary {
	out := make([]evidence.EventSummary, 0, len(evs))
	for _, ev := range evs {
		detail := ev.Actor
		if ev.Type == console.EventThinkingDelta {
			detail = ev.Thinking // SanitizeRecord must replace with [private_reasoning_omitted]
		} else if ev.AskPrompt != nil {
			detail = ev.AskPrompt.Question
		}
		out = append(out, evidence.EventSummary{
			Type:   string(ev.Type),
			Detail: detail,
		})
	}
	return out
}

// TestVerify_P01 verifies actor public record (user/doro), screen-aligned
// incremental context folding sent to the model, and strict isolation of
// private thinking/reasoning from PublicRecord, ExportJS, and public events.
func TestVerify_P01(t *testing.T) {
	const (
		secretThoughtA = "PRIVATE_REASONING_ALPHA_DO_NOT_LEAK_9182"
		secretThoughtB = "PRIVATE_REASONING_BETA_DO_NOT_LEAK_7364"
	)

	for run := 1; run <= pL1RepeatRuns; run++ {
		t.Run(fmt.Sprintf("window_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P01", evidence.LayerL1, run, "window", "Public record principle, incremental updates, folded receipts, and private reasoning isolation")
			var expectedFoldedResult string
			drv := scripted.NewDriver(
				scripted.Step{
					Name: "p01-count-folded-lines",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						LastUserContains: []string{
							"[Recent shared window activity",
							"ROW_TOKEN_1_VAL",
							"已折叠",
							"count lines in bigLines",
						},
						LastUserNotContains: []string{
							"ROW_TOKEN_7_VAL",
						},
						Assert: func(req llm.Request, _ *scripted.ToolReceipt) error {
							lastUser := req.Messages[len(req.Messages)-1].TextContent()
							if expectedFoldedResult != "" && !strings.Contains(lastUser, expectedFoldedResult) {
								return fmt.Errorf("model-received incremental context did not match exact screen FoldedResult %q", expectedFoldedResult)
							}
							return nil
						},
					},
					Thinking: secretThoughtA,
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p01-c1", `bigLines.split("\n").length`, nil),
					},
				},
				scripted.Step{
					Name: "p01-report-line-count",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusCompleted),
						ReceiptIsError:            evidence.BoolPtr(false),
						ReceiptHasResult:          evidence.BoolPtr(true),
						ReceiptContentContains:    []string{"12"},
						MustNotContainAny:         []string{secretThoughtA},
					},
					Thinking: secretThoughtB,
					Text:     "P01_COUNT=12",
				},
				scripted.Step{
					Name: "p01-incremental-only-second-ask",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						LastUserContains:          []string{"afterMark = 99", "confirm incremental"},
						LastUserNotContains:       []string{"ROW_TOKEN_1_VAL", "bigLines", secretThoughtA, secretThoughtB},
						MustNotContainAny:         []string{secretThoughtA, secretThoughtB},
					},
					Text: "P01_INCREMENTAL_OK",
				},
			)

			renderer := console.NewRenderer(nil, console.RenderConfig{Color: false, HumanActor: "user"})
			win, err := window.New(window.Config{
				HumanActor: "user",
				Renderer:   renderer,
				Agent: &window.DoroConfig{
					Client: drv,
					Model:  "scripted-p01",
				},
			})
			if err != nil {
				t.Fatalf("window.New: %v", err)
			}
			defer win.Close()

			var allEvents []console.WindowEvent
			collect := func(ev console.WindowEvent) error {
				allEvents = append(allEvents, ev)
				return nil
			}

			if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `session.set({ fold: 4 })`}, collect); err != nil {
				t.Fatalf("session.set fold: %v", err)
			}
			if _, err := win.Submit(context.Background(), console.SubmitRequest{
				Actor: "user",
				Code:  `const bigLines = Array.from({ length: 12 }, (_, i) => "ROW_TOKEN_" + (i + 1) + "_VAL").join("\n"); bigLines`,
			}, collect); err != nil {
				t.Fatalf("define bigLines: %v", err)
			}

			// Verify screen-side folded view matches what the model will receive.
			histBefore := win.Record().History(0)
			if len(histBefore) < 2 || !strings.Contains(histBefore[1].FoldedResult, "已折叠") || strings.Contains(histBefore[1].FoldedResult, "ROW_TOKEN_7_VAL") {
				t.Fatalf("expected screen PublicRecord turn 2 folded, got: %+v", histBefore)
			}
			expectedFoldedResult = histBefore[1].FoldedResult

			if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// count lines in bigLines"}, collect); err != nil {
				t.Fatalf("ask 1: %v", err)
			}
			if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `const afterMark = 99; afterMark`}, collect); err != nil {
				t.Fatalf("turn afterMark: %v", err)
			}
			if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// confirm incremental"}, collect); err != nil {
				t.Fatalf("ask 2: %v", err)
			}

			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("scripted driver check failed: %v", err)
			}

			// Verify actors and strict private reasoning isolation in PublicRecord & ExportJS.
			var sawUser, sawDoro bool
			for _, turn := range win.Record().History(0) {
				if turn.Actor == "user" {
					sawUser = true
				}
				if turn.Actor == "doro" {
					sawDoro = true
				}
				blob := fmt.Sprintf("%s %s %s %v %s", turn.Code, turn.FoldedCode, turn.FoldedResult, turn.Result, turn.ErrorMessage)
				if strings.Contains(blob, secretThoughtA) || strings.Contains(blob, secretThoughtB) {
					t.Fatalf("private reasoning leaked into PublicRecord turn #%d: %q", turn.TurnSeq, blob)
				}
			}
			if !sawUser || !sawDoro {
				t.Fatalf("expected both user and doro actors in PublicRecord; sawUser=%v sawDoro=%v", sawUser, sawDoro)
			}
			exported := win.Record().ExportJS()
			if strings.Contains(exported, secretThoughtA) || strings.Contains(exported, secretThoughtB) {
				t.Fatalf("private reasoning leaked into ExportJS")
			}

			// Verify public non-thinking WindowEvents never contain private reasoning.
			for _, ev := range allEvents {
				if ev.Type == console.EventThinkingDelta {
					continue
				}
				raw, _ := json.Marshal(ev)
				if strings.Contains(string(raw), secretThoughtA) || strings.Contains(string(raw), secretThoughtB) {
					t.Fatalf("private reasoning leaked into public WindowEvent %q: %s", ev.Type, string(raw))
				}
			}

			pRecordL1("P01", run, "window", evidence.StatusPass,
				"user/doro public record, screen-folded incremental context, zero private reasoning leak",
				"verified folded incremental context and private thinking isolation",
				drv.EvidenceReceipts(), pWindowEventsToSummaries(allEvents), nil, nil)
		})
	}
}

// TestVerify_P02 verifies ask floor borrowing/returning with shared live VM
// variables across the full collaborative loop:
// human creates data -> Agent processes it -> human edits value -> Agent continues on edited value.
func TestVerify_P02(t *testing.T) {
	for run := 1; run <= pL1RepeatRuns; run++ {
		t.Run(fmt.Sprintf("window_collab_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P02", evidence.LayerL1, run, "window", "Human and Agent share one live JS window and mutate/inspect live state across turns")
			drv := scripted.NewDriver(
				// Ask 1: Agent processes human's `ledger` and defines `summary`.
				scripted.Step{
					Name: "p02-agent-process-ledger",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						LastUserContains:          []string{"ledger", "compute subtotal"},
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p02-c1", `const subtotal = ledger.items.reduce((a, b) => a + b, 0); const summary = { subtotal, total: Math.round(subtotal * (1 + ledger.tax)) }; summary`, nil),
					},
				},
				scripted.Step{
					Name: "p02-agent-report-initial",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusCompleted),
						ReceiptIsError:            evidence.BoolPtr(false),
						ReceiptContentContains:    []string{`"subtotal":60`, `"total":66`},
					},
					Text: "INITIAL_TOTAL=66",
				},
				// Ask 2: After human mutates `ledger`, Agent computes on the edited live value & prior `summary`.
				scripted.Step{
					Name: "p02-agent-continue-after-human-edit",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						LastUserContains:          []string{"ledger.items.push(40)", "ledger.tax = 0.2"},
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p02-c2", `const newSub = ledger.items.reduce((a, b) => a + b, 0); const newTotal = Math.round(newSub * (1 + ledger.tax)); const delta = newTotal - summary.total; ({ newSub, newTotal, delta })`, nil),
					},
				},
				scripted.Step{
					Name: "p02-agent-report-edited",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusCompleted),
						ReceiptIsError:            evidence.BoolPtr(false),
						ReceiptContentContains:    []string{`"newSub":100`, `"newTotal":120`, `"delta":54`},
					},
					Text: "UPDATED_TOTAL=120 DELTA=54",
				},
			)

			win, err := window.New(window.Config{
				HumanActor: "user",
				Agent: &window.DoroConfig{
					Client: drv,
					Model:  "scripted-p02",
				},
			})
			if err != nil {
				t.Fatalf("window.New: %v", err)
			}
			defer win.Close()

			// Step 1: Human creates live data.
			if _, err := win.Submit(context.Background(), console.SubmitRequest{
				Actor: "user",
				Code:  `const ledger = { items: [10, 20, 30], tax: 0.1 }; ledger.items.length`,
			}, nil); err != nil {
				t.Fatalf("human create ledger: %v", err)
			}

			// Step 2: Agent processes human's data.
			var ask1Stream strings.Builder
			ask1Submit, err := win.Submit(context.Background(), console.SubmitRequest{
				Actor: "user",
				Code:  `// compute subtotal and total into summary`,
			}, func(ev console.WindowEvent) error {
				if ev.Type == console.EventTextDelta {
					ask1Stream.WriteString(ev.Text)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("agent process ledger: %v", err)
			}
			ask1Rec, ok := win.Record().Get(int64(ask1Submit.TurnIndex))
			if !ok || !ask1Rec.HasResult || ask1Rec.Result != "INITIAL_TOTAL=66" || ask1Stream.String() != "INITIAL_TOTAL=66" {
				t.Fatalf("ask1 reply = record:%#v stream:%q, want INITIAL_TOTAL=66", ask1Rec.Result, ask1Stream.String())
			}

			// Step 3: Human edits live value and inspects Agent's `summary`.
			var editRes any
			if _, err := win.Submit(context.Background(), console.SubmitRequest{
				Actor: "user",
				Code:  `ledger.items.push(40); ledger.tax = 0.2; ({ len: ledger.items.length, prevTotal: summary.total })`,
			}, func(ev console.WindowEvent) error {
				if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
					editRes = ev.ToolResult.Result
				}
				return nil
			}); err != nil {
				t.Fatalf("human edit ledger: %v", err)
			}
			editMap, ok := editRes.(map[string]any)
			if !ok || editMap["len"] != int64(4) || editMap["prevTotal"] != int64(66) {
				t.Fatalf("human edit result = %#v, want len=4 prevTotal=66", editRes)
			}

			// Step 4: Agent continues computing on the human-edited live value.
			var ask2Stream strings.Builder
			ask2Submit, err := win.Submit(context.Background(), console.SubmitRequest{
				Actor: "user",
				Code:  `// recompute on edited ledger and compute delta`,
			}, func(ev console.WindowEvent) error {
				if ev.Type == console.EventTextDelta {
					ask2Stream.WriteString(ev.Text)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("agent recompute: %v", err)
			}
			ask2Rec, ok := win.Record().Get(int64(ask2Submit.TurnIndex))
			if !ok || !ask2Rec.HasResult || ask2Rec.Result != "UPDATED_TOTAL=120 DELTA=54" || ask2Stream.String() != "UPDATED_TOTAL=120 DELTA=54" {
				t.Fatalf("ask2 reply = record:%#v stream:%q, want UPDATED_TOTAL=120 DELTA=54", ask2Rec.Result, ask2Stream.String())
			}

			// Step 5: Human reads Agent's newly bound variables directly in live VM.
			var finalCheck any
			if _, err := win.Submit(context.Background(), console.SubmitRequest{
				Actor: "user",
				Code:  `newTotal + delta`,
			}, func(ev console.WindowEvent) error {
				if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
					finalCheck = ev.ToolResult.Result
				}
				return nil
			}); err != nil {
				t.Fatalf("human final check: %v", err)
			}
			if finalCheck != int64(174) {
				t.Fatalf("newTotal + delta = %#v, want 174", finalCheck)
			}

			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("scripted driver check failed: %v", err)
			}

			pRecordL1("P02", run, "window", evidence.StatusPass,
				"human creates -> agent processes -> human edits -> agent continues on edited live VM state",
				"initial=66 edited=120 delta=54 finalCheck=174",
				drv.EvidenceReceipts(), nil, nil, nil)
		})

		t.Run(fmt.Sprintf("cli_window_collab_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P02", evidence.LayerL1, run, "cli-window", "CLI window collaboration preserves live state across human and agent turns")
			drv := scripted.NewDriver(
				scripted.Step{
					Name: "p02-cli-agent-double",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						LastUserContains:          []string{"nums = [2, 4]"},
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p02-cli-1", `const doubled = nums.map(n => n * 2); doubled`, nil),
					},
				},
				scripted.Step{
					Name: "p02-cli-agent-reply-1",
					Expect: scripted.RequestExpectation{
						ExpectPriorReceipt:     true,
						ReceiptStatus:          string(mode.StatusCompleted),
						ReceiptContentContains: []string{"[4,8]"},
					},
					Text: "DOUBLED_READY",
				},
				scripted.Step{
					Name: "p02-cli-agent-sum-edited",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						LastUserContains:          []string{"doubled.push(10)"},
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p02-cli-2", `const finalSum = doubled.reduce((a, b) => a + b, 0); finalSum`, nil),
					},
				},
				scripted.Step{
					Name: "p02-cli-agent-reply-2",
					Expect: scripted.RequestExpectation{
						ExpectPriorReceipt:     true,
						ReceiptStatus:          string(mode.StatusCompleted),
						ReceiptContentContains: []string{"22"},
					},
					Text: "CLI_FINAL_SUM=22",
				},
			)

			script := strings.Join([]string{
				`const nums = [2, 4]`,
				`// double nums into doubled`,
				`doubled.push(10); doubled.length`,
				`// sum doubled into finalSum`,
				`finalSum`,
				`exit(0)`,
			}, "\n") + "\n"

			app, stdout, stderr := pNewCLIApp(script, t.TempDir(), drv)
			if code := app.Run([]string{"--preset", "coding"}); code != cli.ExitOK {
				t.Fatalf("cli window collab exit = %d, stderr = %q", code, stderr.String())
			}
			out := stdout.String()
			for _, want := range []string{"DOUBLED_READY", "CLI_FINAL_SUM=22", "22"} {
				if !strings.Contains(out, want) {
					t.Fatalf("cli window stdout missing %q:\n%s", want, out)
				}
			}
			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("cli scripted driver failed: %v", err)
			}

			pRecordL1("P02", run, "cli-window", evidence.StatusPass,
				"CLI interactive window full collaborative loop",
				"DOUBLED_READY -> edited -> CLI_FINAL_SUM=22",
				drv.EvidenceReceipts(), nil, nil, nil)
		})
	}
}

// TestVerify_P03 verifies direct self-ask and indirect cyclic ask rejection,
// legitimate nested user -> doro -> user.ask completion, and max floor depth enforcement.
func TestVerify_P03(t *testing.T) {
	for run := 1; run <= pL1RepeatRuns; run++ {
		t.Run(fmt.Sprintf("cycles_and_nested_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P03", evidence.LayerL1, run, "window", "Nested user.ask reentrancy, cycle detection, and MaxFloorDepth enforcement")
			var askDepths []int
			replyQueue := []string{
				`// approved-comment`,
				`7 * 6`,
				`let indirectErr = ""; try { await doro.ask("cycle-back"); } catch (e) { indirectErr = e.message; } indirectErr`,
			}
			replyIdx := 0

			drv := scripted.NewDriver(
				// Step 1: Agent tests direct self-ask (doro -> doro.ask), legitimate nested user.ask (comment & expr),
				// and indirect cycle (user -> doro -> user.ask -> doro.ask).
				scripted.Step{
					Name: "p03-agent-nested-and-cycles",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p03-c1", `
							let doroSelfErr = "";
							try { await doro.ask("self-cycle"); } catch (e) { doroSelfErr = e.message; }
							const commentAns = await user.ask("comment?");
							const exprAns = await user.ask("expr?");
							const indirectCycleErr = await user.ask("trigger indirect cycle");
							({ doroSelfErr, commentAns, exprAns, exprType: typeof exprAns, indirectCycleErr })
						`, nil),
					},
				},
				scripted.Step{
					Name: "p03-agent-verify-receipt",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusCompleted),
						ReceiptIsError:            evidence.BoolPtr(false),
						ReceiptContentContains: []string{
							`"commentAns":"approved-comment"`,
							`"exprAns":42`,
							`"exprType":"number"`,
							mode.ErrAskCycle.Error(),
						},
					},
					Text: "P03_OK",
				},
			)

			win, err := window.New(window.Config{
				HumanActor: "user",
				UserAsker: window.TUIUserAsker(func(_ context.Context, floorDepth int, _ string, _ bool) (string, error) {
					askDepths = append(askDepths, floorDepth)
					ans := replyQueue[replyIdx]
					replyIdx++
					return ans, nil
				}),
				Agent: &window.DoroConfig{
					Client: drv,
					Model:  "scripted-p03",
				},
			})
			if err != nil {
				t.Fatalf("window.New: %v", err)
			}
			defer win.Close()

			// 1. Direct human self-ask (`user -> user.ask`) must be rejected with ErrAskCycle.
			var userSelfErr any
			if _, err := win.Submit(context.Background(), console.SubmitRequest{
				Actor: "user",
				Code:  `let errMsg = ""; try { await user.ask("self?"); } catch (e) { errMsg = e.message; } errMsg`,
			}, func(ev console.WindowEvent) error {
				if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
					userSelfErr = ev.ToolResult.Result
				}
				return nil
			}); err != nil {
				t.Fatalf("user self-ask turn: %v", err)
			}
			if s, _ := userSelfErr.(string); !strings.Contains(strings.ToLower(s), strings.ToLower(mode.ErrAskCycle.Error())) {
				t.Fatalf("user self-ask error = %q, want %q", s, mode.ErrAskCycle.Error())
			}

			// 2. Execute legitimate nested user -> doro -> user.ask plus direct doro self-ask & indirect cycle.
			var askStream strings.Builder
			askSubmit, err := win.Submit(context.Background(), console.SubmitRequest{
				Actor: "user",
				Code:  `// run nested ask and cycle checks`,
			}, func(ev console.WindowEvent) error {
				if ev.Type == console.EventTextDelta {
					askStream.WriteString(ev.Text)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("nested ask turn: %v", err)
			}
			askRec, ok := win.Record().Get(int64(askSubmit.TurnIndex))
			if !ok || !askRec.HasResult || askRec.Result != "P03_OK" || askStream.String() != "P03_OK" {
				t.Fatalf("askRes = record:%#v stream:%q, want P03_OK", askRec.Result, askStream.String())
			}
			if len(askDepths) != 3 || askDepths[0] != 2 || askDepths[1] != 2 || askDepths[2] != 2 {
				t.Fatalf("expected nested user.ask floor depths [2 2 2], got %v", askDepths)
			}

			// Also verify both doroSelfErr and indirectCycleErr carried ErrAskCycle in the tool receipt.
			receipts := drv.EvidenceReceipts()
			if len(receipts) != 1 || strings.Count(strings.ToLower(receipts[0].ResultBrief), strings.ToLower(mode.ErrAskCycle.Error())) < 2 {
				t.Fatalf("expected both doroSelfErr and indirectCycleErr to contain ErrAskCycle, receipt=%+v", receipts)
			}

			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("scripted driver check failed: %v", err)
			}

			// 3. Verify MaxFloorDepth limit rejects excessive nesting cleanly with ErrMaxFloorDepth.
			depthDrv := scripted.NewDriver(
				scripted.Step{
					Name: "p03-depth-limit-trigger",
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p03-depth-1", `let msg = ""; try { await user.ask("too deep?"); } catch (e) { msg = e.message; } msg`, nil),
					},
				},
				scripted.Step{
					Name: "p03-depth-limit-verify",
					Expect: scripted.RequestExpectation{
						ExpectPriorReceipt:     true,
						ReceiptStatus:          string(mode.StatusCompleted),
						ReceiptContentContains: []string{mode.ErrMaxFloorDepth.Error()},
					},
					Text: "DEPTH_LIMIT_OK",
				},
			)
			tightWin, err := window.New(window.Config{
				HumanActor:  "user",
				ModeOptions: mode.Options{MaxFloorDepth: 2}, // root user (1) + doro (2); nested user.ask would be depth 3 -> rejected
				UserAsker: window.TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
					return "should-not-run", nil
				}),
				Agent: &window.DoroConfig{
					Client: depthDrv,
					Model:  "scripted-p03-depth",
				},
			})
			if err != nil {
				t.Fatalf("tight window.New: %v", err)
			}
			defer tightWin.Close()

			if _, err := tightWin.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// trigger max depth"}, nil); err != nil {
				t.Fatalf("tight depth submit: %v", err)
			}
			if err := depthDrv.AssertAllConsumed(); err != nil {
				t.Fatalf("depth limit driver failed: %v", err)
			}

			pRecordL1("P03", run, "window", evidence.StatusPass,
				"direct/indirect ask cycles rejected with ErrAskCycle; nested user->doro->user.ask succeeds; MaxFloorDepth enforced",
				"user self-ask, doro self-ask, indirect cycle rejected; nested comment/expr succeeded at depth 2; MaxFloorDepth rejected depth 3",
				append(receipts, depthDrv.EvidenceReceipts()...), nil, nil, nil)
		})
	}
}

// TestVerify_P04 verifies that built-in Agent entrypoints (agent.Loop, window,
// -p, -p --json) expose strictly a single tool `run_code` with ONLY `code` &
// `inputs` (never `session` or subagent tools), and cleanly reject unknown
// tools or extra parameters like `session`.
func TestVerify_P04(t *testing.T) {
	for run := 1; run <= pL1RepeatRuns; run++ {
		// 1. Direct agent.Loop (including negative tests for unknown subagent tool & extra `session` arg).
		t.Run(fmt.Sprintf("agent_loop_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P04", evidence.LayerL1, run, "agent-loop", "Single run_code tool contract without subagent tool leakage")
			sess, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatalf("mode.New: %v", err)
			}
			defer sess.Close()

			drv := scripted.NewDriver(
				scripted.Step{
					Name: "p04-try-subagent-tool",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{{
						ID:        "p04-bad-tool",
						Name:      "spawn_subagent",
						Arguments: json.RawMessage(`{"prompt":"hi"}`),
					}},
				},
				scripted.Step{
					Name: "p04-try-forbidden-session-param",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             agent.StatusCapabilityMissing,
						ReceiptIsError:            evidence.BoolPtr(true),
						ReceiptErrorContains:      []string{"not available", "run_code"},
					},
					ToolCalls: []llm.ToolCall{{
						ID:        "p04-bad-args",
						Name:      agent.DefaultToolName,
						Arguments: json.RawMessage(`{"code":"1+1","session":"other"}`),
					}},
				},
				scripted.Step{
					Name: "p04-valid-run-code",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             agent.StatusInvalidArguments,
						ReceiptIsError:            evidence.BoolPtr(true),
						ReceiptErrorContains:      []string{"unknown field"},
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p04-ok", "inputs.a + inputs.b", map[string]any{"a": 17, "b": 25}),
					},
				},
				scripted.Step{
					Name: "p04-final",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusCompleted),
						ReceiptIsError:            evidence.BoolPtr(false),
						ReceiptContentContains:    []string{"42"},
					},
					Text: "P04_LOOP_OK=42",
				},
			)

			loop, err := agent.NewLoop(agent.Config{
				Client: drv,
				Runner: agent.NewSessionRunner(sess),
				Model:  "scripted-p04",
			})
			if err != nil {
				t.Fatalf("agent.NewLoop: %v", err)
			}
			if err := scripted.ValidateSingleRunCodeTools([]llm.ToolDef{loop.ToolDefinition()}); err != nil {
				t.Fatalf("Loop.ToolDefinition contract failed: %v", err)
			}
			res, err := loop.RunTurn(context.Background(), agent.TurnInput{UserMessage: "check tools"}, nil)
			if err != nil || res.StopReason != agent.StopCompleted || res.FinalText != "P04_LOOP_OK=42" {
				t.Fatalf("RunTurn: res=%+v err=%v", res, err)
			}
			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("driver failed: %v", err)
			}

			pRecordL1("P04", run, "agent-loop", evidence.StatusPass,
				"strictly single run_code tool with code/inputs only; unknown tool and extra session arg rejected",
				res.FinalText, drv.EvidenceReceipts(), nil, nil, nil)
		})

		// 2. Window (`doro.ask`).
		t.Run(fmt.Sprintf("window_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P04", evidence.LayerL1, run, "window", "Window doro.ask exposes strictly single run_code tool")
			drv := scripted.NewDriver(
				scripted.Step{
					Name: "p04-window-check",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					Text: "P04_WINDOW_OK",
				},
			)
			win, err := window.New(window.Config{
				Agent: &window.DoroConfig{Client: drv, Model: "scripted-p04"},
			})
			if err != nil {
				t.Fatalf("window.New: %v", err)
			}
			defer win.Close()

			if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// verify single tool"}, nil); err != nil {
				t.Fatalf("window submit: %v", err)
			}
			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("window driver failed: %v", err)
			}
			pRecordL1("P04", run, "window", evidence.StatusPass,
				"window doro.ask exposes strictly single run_code (code/inputs only)",
				"P04_WINDOW_OK", drv.EvidenceReceipts(), nil, nil, nil)
		})

		// 3. CLI `-p` and `-p --json`.
		for _, tc := range []struct {
			entry string
			args  []string
		}{
			{entry: "cli-p", args: []string{"-p", "verify single tool"}},
			{entry: "cli-p-json", args: []string{"-p", "verify single tool", "--json"}},
		} {
			t.Run(fmt.Sprintf("%s_run_%d", tc.entry, run), func(t *testing.T) {
				guardCanonicalEvidence(t, "P04", evidence.LayerL1, run, tc.entry, "CLI entrypoint exposes strictly single run_code tool")
				drv := scripted.NewDriver(
					scripted.Step{
						Name: "p04-cli-call",
						Expect: scripted.RequestExpectation{
							StrictlySingleRunCodeTool: true,
							RequireValidToolPairs:     true,
							SystemContains:            []string{"run_code({ code, inputs? })"},
						},
						ToolCalls: []llm.ToolCall{
							scripted.RunCodeToolCall("p04-cli-1", "21 * 2", nil),
						},
					},
					scripted.Step{
						Name: "p04-cli-done",
						Expect: scripted.RequestExpectation{
							StrictlySingleRunCodeTool: true,
							RequireValidToolPairs:     true,
							ExpectPriorReceipt:        true,
							ReceiptStatus:             string(mode.StatusCompleted),
							ReceiptContentContains:    []string{"42"},
						},
						Text: "P04_CLI_OK",
					},
				)
				app, _, stderr := pNewCLIApp("", t.TempDir(), drv)
				if code := app.Run(tc.args); code != cli.ExitOK {
					t.Fatalf("%s exit = %d, stderr = %q", tc.entry, code, stderr.String())
				}
				if err := drv.AssertAllConsumed(); err != nil {
					t.Fatalf("%s driver failed: %v", tc.entry, err)
				}
				pRecordL1("P04", run, tc.entry, evidence.StatusPass,
					"CLI built-in Agent exposes strictly single run_code (code/inputs only)",
					"P04_CLI_OK", drv.EvidenceReceipts(), nil, nil, nil)
			})
		}
	}

	// Self-verify scripted.Driver strictness: mismatched tool schema, mismatched receipt,
	// missing output schema, and sanitized request summary recording.
	t.Run("scripted_driver_strictness", func(t *testing.T) {
		badTools := []llm.ToolDef{{
			Name:       agent.DefaultToolName,
			Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"},"inputs":{"type":"object"},"session":{"type":"string"}},"required":["code"],"additionalProperties":false}`),
		}}
		if err := scripted.ValidateSingleRunCodeTools(badTools); err == nil {
			t.Fatalf("expected ValidateSingleRunCodeTools to reject schema exposing `session`")
		}

		drv := scripted.NewDriver(scripted.Step{
			Name: "expect-schema-and-receipt",
			Expect: scripted.RequestExpectation{
				ExpectOutputSchema:     true,
				ExpectPriorReceipt:     true,
				ReceiptContentContains: []string{"EXPECTED_TOKEN"},
			},
			Text: "unreachable",
		})
		_, err := drv.Stream(context.Background(), llm.Request{
			Model:    "m",
			Messages: []llm.Message{llm.TextMessage(llm.RoleUser, `check C:\Users\secret\file with sk-abcd12345678`)},
		}, nil)
		if err == nil {
			t.Fatalf("expected scripted.Driver to fail on missing OutputSchema/receipt")
		}
		if len(drv.Errors()) != 1 {
			t.Fatalf("expected 1 recorded driver error, got %d", len(drv.Errors()))
		}
		sums := drv.Summaries()
		if len(sums) != 1 || sums[0].AssertionError == "" {
			t.Fatalf("expected sanitized summary with AssertionError, got %+v", sums)
		}
		if strings.Contains(sums[0].LastUserBrief, `C:\Users\secret`) || strings.Contains(sums[0].LastUserBrief, "sk-abcd12345678") {
			t.Fatalf("RequestSummary leaked raw path or secret: %q", sums[0].LastUserBrief)
		}
	})
}

// TestVerify_P05 verifies model self-correction from a real window error/misuse
// hint AND verifies that doro.set({ model }), doro.compact(), and doro.forget()
// all preserve the live JS window & variables.
func TestVerify_P05(t *testing.T) {
	for run := 1; run <= pL1RepeatRuns; run++ {
		// 1. Self-correction from real fs.readFileSync misuse hint via `-p --preset coding`.
		t.Run(fmt.Sprintf("cli_p_self_correct_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P05", evidence.LayerL1, run, "cli-p", "Coding preset error hint guides recovery in -p")
			wsDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(wsDir, "sample.txt"), []byte("hello-p05-data\n"), 0o600); err != nil {
				t.Fatalf("write sample.txt: %v", err)
			}

			drv := scripted.NewDriver(
				scripted.Step{
					Name: "p05-misuse-fs-readFileSync",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p05-err-1", `const keptBeforeErr = 77; require("fs").readFileSync("sample.txt")`, nil),
					},
				},
				scripted.Step{
					Name: "p05-self-correct-after-hint",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusRuntimeError),
						ReceiptIsError:            evidence.BoolPtr(true),
						ReceiptErrorContains:      []string{"fs.readFileSync is not available", "await fs.read(path)"},
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p05-fix-2", `const txt = (await require("fs").read("sample.txt")).content.trim(); ({ txt, keptBeforeErr })`, nil),
					},
				},
				scripted.Step{
					Name: "p05-confirm-fixed",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusCompleted),
						ReceiptIsError:            evidence.BoolPtr(false),
						ReceiptContentContains:    []string{"hello-p05-data", `"keptBeforeErr":77`},
					},
					Text: "SELF_CORRECTED:hello-p05-data:77",
				},
			)

			app, stdout, stderr := pNewCLIApp("", wsDir, drv)
			if code := app.Run([]string{"-p", "read sample.txt", "--preset", preset.CodingPresetName}); code != cli.ExitOK {
				t.Fatalf("-p self-correct exit = %d, stderr = %q", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "SELF_CORRECTED:hello-p05-data:77") {
				t.Fatalf("unexpected stdout: %q", stdout.String())
			}
			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("driver failed: %v", err)
			}

			pRecordL1("P05", run, "cli-p", evidence.StatusPass,
				"model hits real fs.readFileSync misuse hint and self-corrects while partial VM state persists",
				strings.TrimSpace(stdout.String()), drv.EvidenceReceipts(), nil, nil, nil)
		})

		// 2. doro.set({ model }), doro.compact(), and doro.forget() preserve live JS window & variables.
		t.Run(fmt.Sprintf("window_lifecycle_preserves_vm_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P05", evidence.LayerL1, run, "window", "doro.set/compact/forget preserve live JS window and variables")
			drv := scripted.NewDriver(
				// Ask 1 on model-alpha: creates agentVar and produces 2 tool calls so history grows > 4 messages.
				scripted.Step{
					Name: "p05-ask1-step1",
					Expect: scripted.RequestExpectation{
						Model:                     "model-alpha",
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p05-m1", `const agentVar = keepMe.val * 2; agentVar`, nil),
					},
				},
				scripted.Step{
					Name: "p05-ask1-step2",
					Expect: scripted.RequestExpectation{
						Model:                  "model-alpha",
						ExpectPriorReceipt:     true,
						ReceiptStatus:          string(mode.StatusCompleted),
						ReceiptContentContains: []string{"246"},
					},
					Text: "ALPHA_1_OK",
				},
				// Ask 2 on model-beta (after doro.set({ model: "model-beta" })): proves model switched & live vars intact.
				scripted.Step{
					Name: "p05-ask2-after-set-model",
					Expect: scripted.RequestExpectation{
						Model:                     "model-beta",
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p05-m2", `keepMe.val + agentVar`, nil),
					},
				},
				scripted.Step{
					Name: "p05-ask2-done",
					Expect: scripted.RequestExpectation{
						Model:                  "model-beta",
						ExpectPriorReceipt:     true,
						ReceiptStatus:          string(mode.StatusCompleted),
						ReceiptContentContains: []string{"369"},
					},
					Text: "BETA_2_OK",
				},
				// Ask 3 after doro.compact(): history trimmed but pairs valid and live vars intact.
				scripted.Step{
					Name: "p05-ask3-after-compact",
					Expect: scripted.RequestExpectation{
						Model:                     "model-beta",
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p05-m3", `({ tag: keepMe.tag, agentVar })`, nil),
					},
				},
				scripted.Step{
					Name: "p05-ask3-done",
					Expect: scripted.RequestExpectation{
						Model:                  "model-beta",
						ExpectPriorReceipt:     true,
						ReceiptStatus:          string(mode.StatusCompleted),
						ReceiptContentContains: []string{`"tag":"alive"`, `"agentVar":246`},
					},
					Text: "COMPACT_3_OK",
				},
				// Ask 4 after doro.forget(): private history reset to fresh single user message, yet live VM vars STILL intact!
				scripted.Step{
					Name: "p05-ask4-after-forget",
					Expect: scripted.RequestExpectation{
						Model:                     "model-beta",
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						Assert: func(req llm.Request, _ *scripted.ToolReceipt) error {
							if len(req.Messages) != 1 || req.Messages[0].Role != llm.RoleUser {
								return fmt.Errorf("after doro.forget(), expected 1 fresh RoleUser message, got %d", len(req.Messages))
							}
							return nil
						},
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p05-m4", `keepMe.val === 123 && agentVar === 246`, nil),
					},
				},
				scripted.Step{
					Name: "p05-ask4-done",
					Expect: scripted.RequestExpectation{
						Model:                  "model-beta",
						ExpectPriorReceipt:     true,
						ReceiptStatus:          string(mode.StatusCompleted),
						ReceiptContentContains: []string{"true"},
					},
					Text: "FORGET_4_OK",
				},
			)

			win, err := window.New(window.Config{
				HumanActor: "user",
				Agent: &window.DoroConfig{
					Client:        drv,
					Model:         "model-alpha",
					AllowedModels: []string{"model-alpha", "model-beta"},
				},
			})
			if err != nil {
				t.Fatalf("window.New: %v", err)
			}
			defer win.Close()

			evalJS := func(code string) any {
				t.Helper()
				var (
					res      any
					hasRes   bool
					streamed strings.Builder
				)
				out, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: code}, func(ev console.WindowEvent) error {
					if ev.Type == console.EventToolCallResult && ev.Actor == "user" && ev.FloorDepth == 0 && ev.ToolResult != nil {
						res = ev.ToolResult.Result
						hasRes = true
					} else if ev.Type == console.EventTextDelta {
						streamed.WriteString(ev.Text)
					}
					return nil
				})
				if err != nil {
					t.Fatalf("Submit %q: %v", code, err)
				}
				if hasRes {
					return res
				}
				// Comment-only doro.ask turns stream via EventTextDelta and suppress
				// duplicate EventToolCallResult while preserving PublicRecord.
				if rec, ok := win.Record().Get(int64(out.TurnIndex)); ok && rec.HasResult {
					if s, ok := rec.Result.(string); ok && streamed.Len() > 0 && s != streamed.String() {
						t.Fatalf("Submit %q: record %q != streamed %q", code, s, streamed.String())
					}
					return rec.Result
				}
				return res
			}

			evalJS(`const keepMe = { tag: "alive", val: 123 }; keepMe.val`)
			if got := evalJS(`// ask 1 on alpha`); got != "ALPHA_1_OK" {
				t.Fatalf("ask 1 = %#v", got)
			}

			// Verify doro.set rejects non-allowlisted model and privilege escalation, and accepts allowlisted model.
			privCheck := evalJS(`(() => {
				const errs = [];
				for (const bad of [{ model: "evil-model" }, { api_key: "sk-x" }, { trust_mode: true }]) {
					try { doro.set(bad); errs.push("UNEXPECTED_OK"); } catch (e) { errs.push(e.message); }
				}
				const sw = doro.set({ model: "model-beta" });
				return { errs, switched: sw.model, keepVal: keepMe.val, agentVar };
			})()`)
			pm, ok := privCheck.(map[string]any)
			if !ok || pm["switched"] != "model-beta" || pm["keepVal"] != int64(123) || pm["agentVar"] != int64(246) {
				t.Fatalf("doro.set check failed: %#v", privCheck)
			}
			for _, e := range pm["errs"].([]any) {
				if e == "UNEXPECTED_OK" {
					t.Fatalf("doro.set failed to reject invalid/privileged option: %#v", pm["errs"])
				}
			}

			if got := evalJS(`// ask 2 on beta`); got != "BETA_2_OK" {
				t.Fatalf("ask 2 = %#v", got)
			}

			// Compact private context and verify live VM vars + valid tool pairs.
			compRes := evalJS(`(() => { const c = doro.compact(); return { before: c.before, after: c.after, keepVal: keepMe.val, agentVar }; })()`)
			cm, ok := compRes.(map[string]any)
			if !ok || cm["keepVal"] != int64(123) || cm["agentVar"] != int64(246) {
				t.Fatalf("doro.compact check failed: %#v", compRes)
			}
			if cm["before"].(int64) <= cm["after"].(int64) {
				t.Fatalf("expected doro.compact() to reduce history from >4 msgs, got %#v", cm)
			}
			if err := agent.ValidateMessagePairs(win.Doro().History()); err != nil {
				t.Fatalf("doro.compact() broke tool_use/tool_result pairing: %v", err)
			}

			if got := evalJS(`// ask 3 after compact`); got != "COMPACT_3_OK" {
				t.Fatalf("ask 3 = %#v", got)
			}

			// Forget private context and verify live VM vars survive.
			forgetRes := evalJS(`(() => { const f = doro.forget(); return { cleared: f.cleared_messages, keepVal: keepMe.val, agentVar }; })()`)
			fm, ok := forgetRes.(map[string]any)
			if !ok || fm["cleared"].(int64) <= 0 || fm["keepVal"] != int64(123) || fm["agentVar"] != int64(246) {
				t.Fatalf("doro.forget check failed: %#v", forgetRes)
			}
			if len(win.Doro().History()) != 0 {
				t.Fatalf("expected empty private history after doro.forget(), got %d", len(win.Doro().History()))
			}

			if got := evalJS(`// ask 4 after forget`); got != "FORGET_4_OK" {
				t.Fatalf("ask 4 = %#v", got)
			}

			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("driver failed: %v", err)
			}

			pRecordL1("P05", run, "window", evidence.StatusPass,
				"doro.set({ model }), doro.compact(), and doro.forget() all preserve live JS window & variables",
				"model switched alpha->beta, compact trimmed history with valid pairs, forget cleared history; keepMe & agentVar preserved throughout",
				drv.EvidenceReceipts(), nil, nil, nil)
		})
	}
}

// TestVerify_P06 verifies loop_guard warns once per repeated-call and
// repeated-error streak without terminating the turn, and does NOT false-positive
// on valid progressing polling.
func TestVerify_P06(t *testing.T) {
	for run := 1; run <= pL1RepeatRuns; run++ {
		t.Run(fmt.Sprintf("loop_guard_streaks_and_polling_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P06", evidence.LayerL1, run, "agent-loop+cli-p-json", "loop_guard warns once per repeated streak without false positives on polling")
			sess, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatalf("mode.New: %v", err)
			}
			defer sess.Close()

			// Scenario A: Repeated identical call (4x) -> warn ONCE on 3rd, no 2nd warn on 4th, does NOT terminate.
			callDrv := scripted.NewDriver(
				scripted.Step{
					Name:      "p06-repeat-call-1",
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("rc-1", "10 + 5", nil)},
				},
				scripted.Step{
					Name: "p06-repeat-call-2",
					Expect: scripted.RequestExpectation{
						ExpectPriorReceipt:       true,
						ReceiptStatus:            string(mode.StatusCompleted),
						ReceiptNoticeNotContains: []string{"Loop guard"},
					},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("rc-2", "  10 + 5\r\n", nil)},
				},
				scripted.Step{
					Name: "p06-repeat-call-3",
					Expect: scripted.RequestExpectation{
						ExpectPriorReceipt:       true,
						ReceiptNoticeNotContains: []string{"Loop guard"},
					},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("rc-3", "\t10 + 5\n", nil)},
				},
				scripted.Step{
					Name: "p06-repeat-call-4-after-warn",
					Expect: scripted.RequestExpectation{
						ExpectPriorReceipt:    true,
						ReceiptNoticeContains: []string{"Loop guard"},
					},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("rc-4", "10 + 5", nil)},
				},
				scripted.Step{
					Name: "p06-repeat-call-finish",
					Expect: scripted.RequestExpectation{
						ExpectPriorReceipt:       true,
						ReceiptNoticeNotContains: []string{"Loop guard"},
					},
					Text: "REPEATED_CALL_SURVIVED",
				},
			)
			loopA, err := agent.NewLoop(agent.Config{Client: callDrv, Runner: agent.NewSessionRunner(sess)})
			if err != nil {
				t.Fatalf("NewLoop A: %v", err)
			}
			var callGuards []agent.LoopGuardEvent
			resA, err := loopA.RunTurn(context.Background(), agent.TurnInput{UserMessage: "repeat call"}, func(ev agent.Event) error {
				if ev.Type == agent.EventLoopGuard && ev.LoopGuard != nil {
					callGuards = append(callGuards, *ev.LoopGuard)
				}
				return nil
			})
			if err != nil || resA.StopReason != agent.StopCompleted || resA.FinalText != "REPEATED_CALL_SURVIVED" {
				t.Fatalf("loopA RunTurn: res=%+v err=%v", resA, err)
			}
			if len(callGuards) != 1 || callGuards[0].Reason != agent.LoopGuardRepeatedCall || callGuards[0].Count != 3 {
				t.Fatalf("expected exactly 1 repeated_call loop_guard event, got %+v", callGuards)
			}
			if err := callDrv.AssertAllConsumed(); err != nil {
				t.Fatalf("callDrv failed: %v", err)
			}

			// Scenario B: Repeated identical error (4x) -> warn ONCE on 3rd, recover on 5th, does NOT terminate.
			errDrv := scripted.NewDriver(
				scripted.Step{Name: "p06-err-1", ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("re-1", "noSuchVar + 1", nil)}},
				scripted.Step{
					Name:      "p06-err-2",
					Expect:    scripted.RequestExpectation{ExpectPriorReceipt: true, ReceiptIsError: evidence.BoolPtr(true), ReceiptNoticeNotContains: []string{"Loop guard"}},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("re-2", "noSuchVar + 2", nil)},
				},
				scripted.Step{
					Name:      "p06-err-3",
					Expect:    scripted.RequestExpectation{ExpectPriorReceipt: true, ReceiptIsError: evidence.BoolPtr(true), ReceiptNoticeNotContains: []string{"Loop guard"}},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("re-3", "noSuchVar + 3", nil)},
				},
				scripted.Step{
					Name:      "p06-err-4",
					Expect:    scripted.RequestExpectation{ExpectPriorReceipt: true, ReceiptIsError: evidence.BoolPtr(true), ReceiptNoticeContains: []string{"Loop guard"}},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("re-4", "noSuchVar + 4", nil)},
				},
				scripted.Step{
					Name:      "p06-err-recover",
					Expect:    scripted.RequestExpectation{ExpectPriorReceipt: true, ReceiptIsError: evidence.BoolPtr(true), ReceiptNoticeNotContains: []string{"Loop guard"}},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("re-5", "const noSuchVar = 10; noSuchVar + 4", nil)},
				},
				scripted.Step{
					Name:   "p06-err-finish",
					Expect: scripted.RequestExpectation{ExpectPriorReceipt: true, ReceiptStatus: string(mode.StatusCompleted), ReceiptContentContains: []string{"14"}},
					Text:   "REPEATED_ERROR_RECOVERED=14",
				},
			)
			appErr, outErr, stderrErr := pNewCLIApp("", t.TempDir(), errDrv)
			if code := appErr.Run([]string{"-p", "repeat error", "--json"}); code != cli.ExitOK {
				t.Fatalf("-p --json repeat error exit = %d, stderr = %q", code, stderrErr.String())
			}
			var errGuards []agent.LoopGuardEvent
			for _, line := range strings.Split(strings.TrimSpace(outErr.String()), "\n") {
				var ev agent.Event
				if err := json.Unmarshal([]byte(line), &ev); err != nil {
					t.Fatalf("parse -p --json line: %v", err)
				}
				if ev.Type == agent.EventLoopGuard && ev.LoopGuard != nil {
					errGuards = append(errGuards, *ev.LoopGuard)
				}
			}
			if len(errGuards) != 1 || errGuards[0].Reason != agent.LoopGuardRepeatedError || errGuards[0].Count != 3 {
				t.Fatalf("expected 1 repeated_error loop_guard in -p --json, got %+v", errGuards)
			}
			if err := errDrv.AssertAllConsumed(); err != nil {
				t.Fatalf("errDrv failed: %v", err)
			}

			// Scenario C: Valid progressing polling (same code 5x with changing result) -> ZERO false positives!
			pollCode := `globalThis.__poll = (globalThis.__poll || 0) + 1; ({ tick: globalThis.__poll, done: globalThis.__poll >= 5 })`
			pollSteps := []scripted.Step{
				{Name: "p06-poll-1", ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("pl-1", pollCode, nil)}},
			}
			for i := 2; i <= 5; i++ {
				pollSteps = append(pollSteps, scripted.Step{
					Name: fmt.Sprintf("p06-poll-%d", i),
					Expect: scripted.RequestExpectation{
						ExpectPriorReceipt:       true,
						ReceiptStatus:            string(mode.StatusCompleted),
						ReceiptNoticeNotContains: []string{"Loop guard"},
						ReceiptContentContains:   []string{fmt.Sprintf(`"tick":%d`, i-1)},
					},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall(fmt.Sprintf("pl-%d", i), pollCode, nil)},
				})
			}
			pollSteps = append(pollSteps, scripted.Step{
				Name: "p06-poll-done",
				Expect: scripted.RequestExpectation{
					ExpectPriorReceipt:       true,
					ReceiptStatus:            string(mode.StatusCompleted),
					ReceiptNoticeNotContains: []string{"Loop guard"},
					ReceiptContentContains:   []string{`"tick":5`, `"done":true`},
				},
				Text: "POLLING_NO_FALSE_POSITIVE",
			})

			pollSess, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatalf("mode.New poll: %v", err)
			}
			defer pollSess.Close()

			pollDrv := scripted.NewDriver(pollSteps...)
			loopPoll, err := agent.NewLoop(agent.Config{Client: pollDrv, Runner: agent.NewSessionRunner(pollSess)})
			if err != nil {
				t.Fatalf("NewLoop poll: %v", err)
			}
			var pollGuards int
			resPoll, err := loopPoll.RunTurn(context.Background(), agent.TurnInput{UserMessage: "poll"}, func(ev agent.Event) error {
				if ev.Type == agent.EventLoopGuard {
					pollGuards++
				}
				return nil
			})
			if err != nil || resPoll.StopReason != agent.StopCompleted || resPoll.FinalText != "POLLING_NO_FALSE_POSITIVE" {
				t.Fatalf("poll RunTurn: res=%+v err=%v", resPoll, err)
			}
			if pollGuards != 0 {
				t.Fatalf("expected 0 loop_guard false positives on progressing polling, got %d", pollGuards)
			}
			if err := pollDrv.AssertAllConsumed(); err != nil {
				t.Fatalf("pollDrv failed: %v", err)
			}

			allReceipts := append(append(callDrv.EvidenceReceipts(), errDrv.EvidenceReceipts()...), pollDrv.EvidenceReceipts()...)
			pRecordL1("P06", run, "agent-loop+cli-p-json", evidence.StatusPass,
				"loop_guard warns once per repeated-call/repeated-error streak without terminating; progressing polling has 0 false positives",
				"callGuards=1 errGuards=1 pollGuards=0",
				allReceipts, nil, nil, nil)
		})
	}
}

// TestVerify_P07 verifies that WindowCompactor, ThinkingPruner (OpenAI &
// Anthropic), and doro.Compact NEVER split tool_use / tool_result pairs, and
// that agent.Loop rejects a broken compactor that orphans tool_result messages.
func TestVerify_P07(t *testing.T) {
	for run := 1; run <= pL1RepeatRuns; run++ {
		t.Run(fmt.Sprintf("compaction_and_pruner_pairs_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P07", evidence.LayerL1, run, "agent-loop", "Thinking pruner and compaction preserve valid tool_use/tool_result pairs")
			bigThought := strings.Repeat("historical-reasoning-block ", 80)
			tc1 := scripted.RunCodeToolCall("pair-c1", "const a = 10; a", nil)
			tc2 := scripted.RunCodeToolCall("pair-c2", "const b = 20; b", nil)
			tc3 := scripted.RunCodeToolCall("pair-c3", "a + b", nil)

			seedHistory := []llm.Message{
				llm.TextMessage(llm.RoleUser, "turn 1 prompt"),
				llm.BlocksMessage(llm.RoleAssistant,
					llm.ThinkingContentBlock(bigThought, "", llm.ProtocolOpenAI),
					llm.TextBlock("running step 1"),
					llm.ToolCallBlock(tc1),
					llm.ToolCallBlock(tc2),
				),
				llm.ToolResultMessage("pair-c1", agent.DefaultToolName, `{"status":"completed","has_result":true,"result":10}`, false),
				llm.ToolResultMessage("pair-c2", agent.DefaultToolName, `{"status":"completed","has_result":true,"result":20}`, false),
				llm.TextMessage(llm.RoleAssistant, "turn 1 done"),
				llm.TextMessage(llm.RoleUser, "turn 2 prompt"),
				llm.BlocksMessage(llm.RoleAssistant,
					llm.ThinkingContentBlock(bigThought, "", llm.ProtocolOpenAI),
					llm.ToolCallBlock(tc3),
				),
				llm.ToolResultMessage("pair-c3", agent.DefaultToolName, `{"status":"completed","has_result":true,"result":30}`, false),
				llm.TextMessage(llm.RoleAssistant, "turn 2 done"),
			}

			// 1. Sweep WindowCompactor across tight MaxMessages / MaxChars budgets.
			for maxMsgs := 1; maxMsgs <= len(seedHistory); maxMsgs++ {
				compacted, err := (agent.WindowCompactor{MaxMessages: maxMsgs}).Compact(context.Background(), seedHistory)
				if err != nil {
					t.Fatalf("WindowCompactor(MaxMessages=%d): %v", maxMsgs, err)
				}
				if err := agent.ValidateMessagePairs(compacted); err != nil {
					t.Fatalf("WindowCompactor(MaxMessages=%d) split tool_use/tool_result pairs: %v", maxMsgs, err)
				}
			}
			for _, maxChars := range []int{64, 256, 512, 1024} {
				compacted, err := (agent.WindowCompactor{MaxChars: maxChars}).Compact(context.Background(), seedHistory)
				if err != nil {
					t.Fatalf("WindowCompactor(MaxChars=%d): %v", maxChars, err)
				}
				if err := agent.ValidateMessagePairs(compacted); err != nil {
					t.Fatalf("WindowCompactor(MaxChars=%d) split tool_use/tool_result pairs: %v", maxChars, err)
				}
			}

			// 2. Run WindowCompactor inside agent.Loop with strict scripted.Driver validating pairs on every step.
			sessW, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatalf("mode.New: %v", err)
			}
			defer sessW.Close()

			wcDrv := scripted.NewDriver(
				scripted.Step{
					Name: "p07-wc-step1",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{scripted.RunCodeToolCall("wc-c1", "100 + 23", nil)},
				},
				scripted.Step{
					Name: "p07-wc-step2",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptContentContains:    []string{"123"},
					},
					Text: "WC_PAIRS_OK",
				},
			)
			wcLoop, err := agent.NewLoop(agent.Config{
				Client:         wcDrv,
				Runner:         agent.NewSessionRunner(sessW),
				Compactor:      agent.WindowCompactor{MaxMessages: 3},
				InitialHistory: seedHistory,
			})
			if err != nil {
				t.Fatalf("NewLoop wc: %v", err)
			}
			wcRes, err := wcLoop.RunTurn(context.Background(), agent.TurnInput{UserMessage: "turn 3"}, nil)
			if err != nil || wcRes.StopReason != agent.StopCompleted || wcRes.FinalText != "WC_PAIRS_OK" {
				t.Fatalf("wcLoop RunTurn: res=%+v err=%v", wcRes, err)
			}
			if err := agent.ValidateMessagePairs(wcLoop.History()); err != nil {
				t.Fatalf("wcLoop final history invalid pairs: %v", err)
			}
			if err := wcDrv.AssertAllConsumed(); err != nil {
				t.Fatalf("wcDrv failed: %v", err)
			}

			// 3. Run ThinkingPruner inside agent.Loop (triggering real batch pruning) and verify pairs + kept tool calls.
			sessP, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatalf("mode.New pruner: %v", err)
			}
			defer sessP.Close()

			tpDrv := scripted.NewDriverWithOptions(
				scripted.DriverOptions{
					Protocol:     llm.ProtocolOpenAI,
					Capabilities: llm.Capabilities{ContextWindow: 1200, MaxOutputTokens: 100},
				},
				scripted.Step{
					Name: "p07-pruner-step1",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						Assert: func(req llm.Request, _ *scripted.ToolReceipt) error {
							// Historical thinking blocks must have been pruned while all 3 tool calls & results remain intact.
							toolCallCount := 0
							toolResCount := 0
							for _, m := range req.Messages {
								if m.ThinkingContent() != "" {
									return fmt.Errorf("expected historical OpenAI thinking pruned, still present")
								}
								toolCallCount += len(m.ToolCalls())
								toolResCount += len(m.ToolResults())
							}
							if toolCallCount != 3 || toolResCount != 3 {
								return fmt.Errorf("tool pairs count = (%d calls, %d results), want (3, 3)", toolCallCount, toolResCount)
							}
							return nil
						},
					},
					Text: "PRUNER_PAIRS_OK",
				},
			)
			tpLoop, err := agent.NewLoop(agent.Config{
				Client:         tpDrv,
				Runner:         agent.NewSessionRunner(sessP),
				Model:          "gpt-test-p07",
				MaxTokens:      100,
				Compactor:      agent.NewThinkingPruner(agent.ThinkingPrunerConfig{}),
				InitialHistory: seedHistory,
			})
			if err != nil {
				t.Fatalf("NewLoop tp: %v", err)
			}
			var prunedCount int
			tpRes, err := tpLoop.RunTurn(context.Background(), agent.TurnInput{UserMessage: "turn 3 pruner"}, func(ev agent.Event) error {
				if ev.Type == agent.EventContextPruned && ev.ContextPruned != nil {
					prunedCount += ev.ContextPruned.RemovedBlocks
				}
				return nil
			})
			if err != nil || tpRes.StopReason != agent.StopCompleted || tpRes.FinalText != "PRUNER_PAIRS_OK" {
				t.Fatalf("tpLoop RunTurn: res=%+v err=%v", tpRes, err)
			}
			if prunedCount < 2 {
				t.Fatalf("expected ThinkingPruner to prune >=2 historical thinking blocks, got %d", prunedCount)
			}
			if err := agent.ValidateMessagePairs(tpLoop.History()); err != nil {
				t.Fatalf("tpLoop final history invalid pairs: %v", err)
			}
			if err := tpDrv.AssertAllConsumed(); err != nil {
				t.Fatalf("tpDrv failed: %v", err)
			}

			// 4. Negative check: agent.Loop actively rejects a broken Compactor that orphans a tool_result.
			brokenLoop, err := agent.NewLoop(agent.Config{
				Client: scripted.NewDriver(scripted.Step{Name: "unreachable", Text: "no"}),
				Compactor: agent.CompactorFunc(func(_ context.Context, msgs []llm.Message) ([]llm.Message, error) {
					// Intentionally drop the assistant tool_call while leaving its RoleTool result orphaned!
					return []llm.Message{msgs[0], msgs[2]}, nil
				}),
				InitialHistory: seedHistory[:4],
			})
			if err != nil {
				t.Fatalf("NewLoop broken: %v", err)
			}
			if _, err := brokenLoop.RunTurn(context.Background(), agent.TurnInput{UserMessage: "trigger"}, nil); err == nil || !strings.Contains(err.Error(), "pairing") {
				t.Fatalf("expected agent.Loop to reject broken compactor violating tool_use/tool_result pairing, got err=%v", err)
			}

			pRecordL1("P07", run, "agent-loop", evidence.StatusPass,
				"WindowCompactor and ThinkingPruner never split tool_use/tool_result pairs; broken compactor rejected",
				fmt.Sprintf("WindowCompactor sweep passed; ThinkingPruner removed %d thinking blocks with 3/3 pairs intact; broken compactor rejected", prunedCount),
				append(wcDrv.EvidenceReceipts(), tpDrv.EvidenceReceipts()...), nil, nil, nil)
		})
	}
}

// TestVerify_P08 verifies that unattended `user.ask()` throws a catchable error
// in `-p` and `run`, and that `-p --json` emits a structured `ask_prompt`
// WindowEvent before throwing the catchable error.
func TestVerify_P08(t *testing.T) {
	for run := 1; run <= pL1RepeatRuns; run++ {
		// 1. `doro -p` unattended `user.ask()` throws catchable ErrUnattended.
		t.Run(fmt.Sprintf("cli_p_unattended_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P08", evidence.LayerL1, run, "cli-p", "doro -p unattended user.ask() throws catchable ErrUnattended")
			drv := scripted.NewDriver(
				scripted.Step{
					Name: "p08-p-call-user-ask",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p08-p-1", `let caught = ""; const hasUser = typeof user === "object" && typeof user.ask === "function"; try { await user.ask("Approve release?"); } catch (e) { caught = e.message; } ({ hasUser, caught })`, nil),
					},
				},
				scripted.Step{
					Name: "p08-p-verify-caught",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusCompleted),
						ReceiptIsError:            evidence.BoolPtr(false),
						ReceiptContentContains:    []string{`"hasUser":true`, "unattended"},
					},
					Text: "P08_P_CAUGHT_OK",
				},
			)

			app, stdout, stderr := pNewCLIApp("", t.TempDir(), drv)
			if code := app.Run([]string{"-p", "ask user in unattended -p"}); code != cli.ExitOK {
				t.Fatalf("-p unattended exit = %d, stderr = %q", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "P08_P_CAUGHT_OK") {
				t.Fatalf("-p stdout = %q, want P08_P_CAUGHT_OK", stdout.String())
			}
			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("-p driver failed: %v", err)
			}

			pRecordL1("P08", run, "cli-p", evidence.StatusPass,
				"-p unattended user.ask() throws catchable ErrUnattended",
				"P08_P_CAUGHT_OK", drv.EvidenceReceipts(), nil, nil, nil)
		})

		// 2. `doro -p --json` emits structured `ask_prompt` WindowEvent BEFORE erroring.
		t.Run(fmt.Sprintf("cli_p_json_ask_prompt_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P08", evidence.LayerL1, run, "cli-p-json", "doro -p --json emits ask_prompt before ErrUnattended")
			drv := scripted.NewDriver(
				scripted.Step{
					Name: "p08-json-call-user-ask",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
					},
					ToolCalls: []llm.ToolCall{
						scripted.RunCodeToolCall("p08-json-1", `let caught = ""; try { await user.ask("Confirm migration?"); } catch (e) { caught = e.message; } caught`, nil),
					},
				},
				scripted.Step{
					Name: "p08-json-verify-caught",
					Expect: scripted.RequestExpectation{
						StrictlySingleRunCodeTool: true,
						RequireValidToolPairs:     true,
						ExpectPriorReceipt:        true,
						ReceiptStatus:             string(mode.StatusCompleted),
						ReceiptIsError:            evidence.BoolPtr(false),
						ReceiptContentContains:    []string{"unattended"},
					},
					Text: "P08_JSON_CAUGHT_OK",
				},
			)

			app, stdout, stderr := pNewCLIApp("", t.TempDir(), drv)
			if code := app.Run([]string{"-p", "ask user in json mode", "--json"}); code != cli.ExitOK {
				t.Fatalf("-p --json unattended exit = %d, stderr = %q", code, stderr.String())
			}

			askPromptIdx := -1
			toolResultIdx := -1
			var evSummaries []evidence.EventSummary
			for i, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
				var raw map[string]any
				if err := json.Unmarshal([]byte(line), &raw); err != nil {
					t.Fatalf("-p --json line %d invalid JSON %q: %v", i, line, err)
				}
				typ, _ := raw["type"].(string)
				evSummaries = append(evSummaries, evidence.EventSummary{Type: typ})
				if typ == string(console.EventAskPrompt) {
					askPromptIdx = i
					ts, _ := raw["timestamp"].(string)
					if ts == "" || strings.HasPrefix(ts, "0001-") {
						t.Fatalf("ask_prompt missing non-zero timestamp: %+v", raw)
					}
					if raw["actor"] != "doro" {
						t.Fatalf("ask_prompt actor = %v, want doro", raw["actor"])
					}
					ap, _ := raw["ask_prompt"].(map[string]any)
					if ap == nil || ap["question"] != "Confirm migration?" || ap["from_actor"] != "doro" {
						t.Fatalf("ask_prompt payload mismatch: %+v", raw)
					}
				}
				if typ == string(agent.EventToolCallResult) && toolResultIdx == -1 {
					toolResultIdx = i
				}
			}
			if askPromptIdx < 0 {
				t.Fatalf("expected ask_prompt WindowEvent in -p --json output:\n%s", stdout.String())
			}
			if toolResultIdx < 0 || askPromptIdx >= toolResultIdx {
				t.Fatalf("expected ask_prompt (line %d) to be emitted BEFORE tool_call_result (line %d)", askPromptIdx, toolResultIdx)
			}
			if err := drv.AssertAllConsumed(); err != nil {
				t.Fatalf("-p --json driver failed: %v", err)
			}

			pRecordL1("P08", run, "cli-p-json", evidence.StatusPass,
				"-p --json emits structured ask_prompt WindowEvent before throwing catchable ErrUnattended",
				fmt.Sprintf("ask_prompt emitted at line %d before tool_call_result at line %d", askPromptIdx, toolResultIdx),
				drv.EvidenceReceipts(), evSummaries, nil, nil)
		})

		// 3. `doro run` unattended `user.ask()` contract check (CLI.md:55 & API.md:153).
		// Product contract specifies `user.ask()` in `doro run` throws a catchable unattended error.
		t.Run(fmt.Sprintf("cli_run_unattended_run_%d", run), func(t *testing.T) {
			guardCanonicalEvidence(t, "P08", evidence.LayerL1, run, "cli-run", "doro run mounts user global and user.ask() throws catchable ErrUnattended")
			wsDir := t.TempDir()
			scriptPath := filepath.Join(wsDir, "ask_unattended.js")
			scriptBody := `
let caught = "";
const hasUser = typeof user === "object" && user !== null && typeof user.ask === "function";
try {
  await user.ask("Need confirmation in run?");
} catch (e) {
  caught = (e && e.name ? e.name + ": " : "") + (e && e.message ? e.message : String(e));
}
({ hasUser, caught })
`
			if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o600); err != nil {
				t.Fatalf("write script: %v", err)
			}

			app, stdout, stderr := pNewCLIApp("", wsDir, nil)
			code := app.Run([]string{"run", "--json", scriptPath})
			if code != cli.ExitOK {
				t.Fatalf("doro run exit = %d, stderr = %q", code, stderr.String())
			}
			var receipt mode.Result
			if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
				t.Fatalf("unmarshal run receipt: %v (raw=%q)", err, stdout.String())
			}
			valMap, _ := receipt.Value.(map[string]any)
			hasUser, _ := valMap["hasUser"].(bool)
			caught, _ := valMap["caught"].(string)

			if !hasUser || !strings.Contains(strings.ToLower(caught), "unattended") {
				attr := attribution.Analyze(attribution.ReplayInput{
					CaseID:              "P08",
					Layer:               evidence.LayerL1,
					Expected:            "doro run mounts window global user with UnattendedUserAsker so user.ask() throws catchable ErrUnattended (CLI.md:55, API.md:153)",
					Actual:              fmt.Sprintf("hasUser=%v caught=%q (doro run uses raw mode.New instead of window.New)", hasUser, caught),
					PublicFeedback:      []string{caught},
					ReferenceTrajectory: []string{"doro run -> mount user global -> await user.ask() -> ErrUnattended"},
					ReplayMatchedRef:    evidence.BoolPtr(false),
					ProductAreaHint:     "mechanism",
					ContextInspected:    true,
					FeedbackClear:       evidence.BoolPtr(false),
				})
				pRecordL1("P08", run, "cli-run", evidence.StatusFail,
					"doro run mounts user global and user.ask() throws catchable ErrUnattended (CLI.md:55, API.md:153)",
					fmt.Sprintf("hasUser=%v caught=%q", hasUser, caught),
					nil, nil, []string{caught}, &attr)
				t.Errorf("PRODUCT CONTRACT MISMATCH (CLI.md:55, API.md:153 vs internal/cli/run.go): doro run did not mount `user` with UnattendedUserAsker; got hasUser=%v, caught=%q (want hasUser=true and ErrUnattended)", hasUser, caught)
				return
			}

			pRecordL1("P08", run, "cli-run", evidence.StatusPass,
				"doro run unattended user.ask() throws catchable ErrUnattended",
				fmt.Sprintf("hasUser=%v caught=%q", hasUser, caught),
				nil, nil, []string{caught}, nil)
		})
	}
}

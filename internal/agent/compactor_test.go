package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
)

func makeToolTurn(callID, code, output, thinking string) []llm.Message {
	var blocks []llm.ContentBlock
	if thinking != "" {
		blocks = append(blocks, llm.ThinkingContentBlock(thinking, "", llm.ProtocolOpenAI))
	}
	blocks = append(blocks, llm.ContentBlock{
		Type: llm.BlockToolCall,
		ToolCall: &llm.ToolCall{
			ID:        callID,
			Name:      DefaultToolName,
			Arguments: json.RawMessage(fmt.Sprintf(`{"code":%q}`, code)),
		},
	})
	return []llm.Message{
		{Role: llm.RoleAssistant, Blocks: blocks},
		llm.ToolResultMessage(callID, DefaultToolName, output, false),
	}
}

func buildLongDevHistory(turns int, thinkingText string) []llm.Message {
	msgs := []llm.Message{
		llm.TextMessage(llm.RoleSystem, "System base instructions."),
		llm.TextMessage(llm.RoleUser, "Goal: Fix discount rounding bug in pkg/billing and keep USER_NOTES.md intact."),
	}
	for i := 1; i <= turns; i++ {
		msgs = append(msgs, makeToolTurn(
			fmt.Sprintf("call_%02d", i),
			fmt.Sprintf(`await fs.read("pkg/billing/file_%02d.go")`, i),
			fmt.Sprintf(`{"status":"completed","result":"chunk %02d: %s"}`, i, strings.Repeat("payload ", 25)),
			thinkingText,
		)...)
		if i%3 == 0 {
			msgs = append(msgs, llm.TextMessage(llm.RoleAssistant, fmt.Sprintf("Progress update at step %d.", i)))
			msgs = append(msgs, llm.TextMessage(llm.RoleUser, fmt.Sprintf("Continue step %d.", i)))
		}
	}
	return msgs
}

func TestDevCompactor_ThinkingPruneOnlyWhenBelowContentThreshold(t *testing.T) {
	// Long thinking text puts occupancy above ThinkingPruner's 0.75 threshold,
	// but after pruning thinking blocks occupancy drops well below DevCompactor's 0.80 threshold.
	hugeThinking := strings.Repeat("reasoning ", 300) // ~3000 chars (~750 tokens) per turn
	msgs := buildLongDevHistory(4, hugeThinking)
	if err := ValidateMessagePairs(msgs); err != nil {
		t.Fatalf("initial history invalid: %v", err)
	}

	comp := &DevCompactor{
		Thinking: NewThinkingPruner(ThinkingPrunerConfig{
			PruneThreshold:       0.50,
			WarnThreshold:        0.90,
			ContextWindow:        4000,
			ReservedOutputTokens: 500,
			Protocol:             llm.ProtocolOpenAI,
		}),
		CompactThreshold: 0.80,
		KeepRecent:       4,
		State: func() TaskStateSnapshot {
			return TaskStateSnapshot{ProjectRoot: "/repo/alpha"}
		},
	}

	out, err := comp.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := ValidateMessagePairs(out); err != nil {
		t.Fatalf("compacted pair violation: %v", err)
	}
	// Thinking blocks should have been pruned, but content messages should NOT be dropped
	// and no [Task State Checkpoint] should be inserted when post-prune ratio < 0.80.
	if len(out) != len(msgs) {
		t.Fatalf("expected thinking-only prune without dropping messages: got len=%d want %d", len(out), len(msgs))
	}
	for _, m := range out {
		if IsCheckpointMessage(m) {
			t.Fatalf("did not expect checkpoint message when below CompactThreshold: %+v", m)
		}
	}
	if countMessagesChars(out) >= countMessagesChars(msgs) {
		t.Fatalf("expected thinking pruning to shrink char count: before=%d after=%d", countMessagesChars(msgs), countMessagesChars(out))
	}
}

func TestDevCompactor_PreservesGoalRulesEditsFailuresTodosAndToolPairs(t *testing.T) {
	msgs := buildLongDevHistory(10, "")
	if err := ValidateMessagePairs(msgs); err != nil {
		t.Fatalf("initial history invalid: %v", err)
	}

	const synthSecret = "doro-synth-compactor-secret-12345"
	comp := &DevCompactor{
		MaxMessages: 10,
		KeepRecent:  5, // odd number intentionally lands mid-tool-pair to verify atomic unit expansion!
		Redact: func(s string) string {
			return strings.ReplaceAll(s, synthSecret, "***")
		},
		State: func() TaskStateSnapshot {
			return TaskStateSnapshot{
				ProjectRoot:       "/repo/project-alpha",
				RuleDigest:        "AGENTS.md: Prefix IDs with ALPHA-; use FormatMoney; never touch USER_NOTES.md",
				CompletedEdits:    []string{"M pkg/billing/calc.go (+4/-2)", "M pkg/billing/invoice.go (+2/-1)"},
				RecentFailures:    []string{"go test ./pkg/billing: TestInvoiceSummary failed (token=" + synthSecret + ")"},
				PendingTodos:      []string{"Add table-driven half-up rounding test", "Re-run go test -count=1 ./..."},
				UnknownSideEffect: true,
			}
		},
	}

	out, err := comp.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := ValidateMessagePairs(out); err != nil {
		t.Fatalf("ValidateMessagePairs failed after compaction: %v", err)
	}
	if len(out) >= len(msgs) {
		t.Fatalf("expected compacted history to be shorter than original: got %d vs %d", len(out), len(msgs))
	}

	// Leading system message and Turn 1 user goal MUST survive verbatim.
	if out[0].Role != llm.RoleSystem {
		t.Fatalf("expected system message at index 0, got %s", out[0].Role)
	}
	if out[1].Role != llm.RoleUser || !strings.Contains(out[1].TextContent(), "Fix discount rounding bug") {
		t.Fatalf("Turn 1 user goal lost at index 1: %+v", out[1])
	}

	// Checkpoint MUST appear at index 2 with goal/rules/edits/failures/todos/warning and ZERO secrets.
	if !IsCheckpointMessage(out[2]) {
		t.Fatalf("expected checkpoint message at index 2, got %+v", out[2])
	}
	cp := out[2].TextContent()
	for _, want := range []string{
		"[Task State Checkpoint]",
		"Omitted earlier messages:",
		"WARNING: Previous interrupted turn had an unknown write/command outcome",
		"/repo/project-alpha",
		"Prefix IDs with ALPHA-",
		"M pkg/billing/calc.go (+4/-2)",
		"TestInvoiceSummary failed",
		"Add table-driven half-up rounding test",
		"token=***",
	} {
		if !strings.Contains(cp, want) {
			t.Errorf("checkpoint missing %q:\n%s", want, cp)
		}
	}
	if strings.Contains(cp, synthSecret) {
		t.Fatalf("synthetic secret leaked into checkpoint:\n%s", cp)
	}

	// Last tool pair MUST still be intact at the tail.
	last := out[len(out)-1]
	if last.Role != llm.RoleTool || toolResultID(last) != "call_10" {
		t.Fatalf("expected trailing tool result call_10 preserved, got role=%s id=%q", last.Role, toolResultID(last))
	}
}

func TestDevCompactor_ProjectSwitchReplacesStaleRulesAndForcedCompaction(t *testing.T) {
	msgs := buildLongDevHistory(8, "")
	activeProject := "alpha"

	comp := &DevCompactor{
		MaxMessages: 10,
		KeepRecent:  4,
		State: func() TaskStateSnapshot {
			if activeProject == "alpha" {
				return TaskStateSnapshot{
					ProjectRoot: "/repo/project-alpha",
					RuleDigest:  "ALPHA_ONLY_RULE: Prefix IDs with ALPHA-",
				}
			}
			return TaskStateSnapshot{
				ProjectRoot: "/repo/project-beta",
				RuleDigest:  "BETA_ONLY_RULE: Prefix IDs with BETA-",
			}
		},
	}

	// First compaction under Project Alpha.
	outAlpha, err := comp.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact alpha: %v", err)
	}
	if err := ValidateMessagePairs(outAlpha); err != nil {
		t.Fatalf("alpha ValidateMessagePairs: %v", err)
	}
	if !strings.Contains(outAlpha[2].TextContent(), "ALPHA_ONLY_RULE") {
		t.Fatalf("expected Alpha rule in first checkpoint: %s", outAlpha[2].TextContent())
	}

	// Switch to Project Beta and invoke forced compaction (e.g. doro.compact()).
	activeProject = "beta"
	outBeta, err := comp.CompactForced(context.Background(), outAlpha)
	if err != nil {
		t.Fatalf("CompactForced beta: %v", err)
	}
	if err := ValidateMessagePairs(outBeta); err != nil {
		t.Fatalf("beta ValidateMessagePairs: %v", err)
	}

	// Verify there is ONLY ONE checkpoint and Project Alpha's stale rule is GONE!
	checkpoints := 0
	for _, m := range outBeta {
		if IsCheckpointMessage(m) {
			checkpoints++
			txt := m.TextContent()
			if strings.Contains(txt, "ALPHA_ONLY_RULE") || strings.Contains(txt, "/repo/project-alpha") {
				t.Fatalf("stale Project Alpha rule survived project switch:\n%s", txt)
			}
			if !strings.Contains(txt, "BETA_ONLY_RULE") || !strings.Contains(txt, "/repo/project-beta") {
				t.Fatalf("missing active Project Beta rule after switch:\n%s", txt)
			}
		}
	}
	if checkpoints != 1 {
		t.Fatalf("expected exactly 1 checkpoint after repeated compaction, got %d", checkpoints)
	}
}

func TestDevCompactor_CheckpointSizeBoundedAndUTF8Safe(t *testing.T) {
	msgs := buildLongDevHistory(8, "")
	comp := &DevCompactor{
		MaxMessages:        6,
		KeepRecent:         4,
		MaxCheckpointBytes: 256,
		State: func() TaskStateSnapshot {
			return TaskStateSnapshot{
				ProjectRoot: "/repo/中文项目",
				RuleDigest:  strings.Repeat("遵守中文规范并保持测试通过。", 40),
				PendingTodos: []string{
					strings.Repeat("待办事项", 40),
				},
			}
		},
	}

	out, err := comp.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := ValidateMessagePairs(out); err != nil {
		t.Fatalf("ValidateMessagePairs: %v", err)
	}
	cp := out[2].TextContent()
	if len(cp) > 256 {
		t.Fatalf("checkpoint exceeded MaxCheckpointBytes=256: got %d bytes", len(cp))
	}
	if !strings.HasSuffix(cp, "... [truncated]") {
		t.Fatalf("expected truncation suffix, got:\n%s", cp)
	}
	// Verify valid UTF-8 (no split multi-byte Chinese rune).
	for i, r := range cp {
		if r == '\uFFFD' {
			t.Fatalf("checkpoint contains invalid UTF-8 replacement rune at byte %d: %q", i, cp)
		}
	}
}

func TestDevCompactor_HugeRuleDigestDoesNotStarveLaterSections(t *testing.T) {
	msgs := buildLongDevHistory(8, "")
	comp := &DevCompactor{
		MaxMessages:        6,
		KeepRecent:         4,
		MaxCheckpointBytes: 1200,
		State: func() TaskStateSnapshot {
			return TaskStateSnapshot{
				ProjectRoot:    "/repo/balanced",
				RuleDigest:     strings.Repeat("rule-line ", 400), // 4000 bytes alone
				CompletedEdits: []string{"M internal/billing/calc.go (+3/-1)"},
				RecentFailures: []string{"go test ./internal/billing: TestRounding failed"},
				PendingTodos:   []string{"Verify edge case for 0.005"},
			}
		},
	}

	out, err := comp.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := ValidateMessagePairs(out); err != nil {
		t.Fatalf("ValidateMessagePairs: %v", err)
	}
	cp := out[2].TextContent()
	if len(cp) > 1200 {
		t.Fatalf("checkpoint exceeded MaxCheckpointBytes=1200: got %d", len(cp))
	}
	for _, want := range []string{
		"/repo/balanced",
		"M internal/billing/calc.go (+3/-1)",
		"TestRounding failed",
		"Verify edge case for 0.005",
	} {
		if !strings.Contains(cp, want) {
			t.Errorf("huge RuleDigest starved section containing %q:\n%s", want, cp)
		}
	}
}

func TestDevCompactor_SweepAllKeepRecentValuesPreservesPairs(t *testing.T) {
	msgs := buildLongDevHistory(6, "")
	for keep := 1; keep <= len(msgs)+2; keep++ {
		comp := &DevCompactor{
			KeepRecent: keep,
			State: func() TaskStateSnapshot {
				return TaskStateSnapshot{ProjectRoot: "/repo/sweep"}
			},
		}
		out, err := comp.CompactForced(context.Background(), msgs)
		if err != nil {
			t.Fatalf("KeepRecent=%d CompactForced: %v", keep, err)
		}
		if err := ValidateMessagePairs(out); err != nil {
			t.Fatalf("KeepRecent=%d split tool pair: %v", keep, err)
		}
	}
}

func TestDevCompactor_ValidationAndContextCancel(t *testing.T) {
	bad := &DevCompactor{CompactThreshold: 1.5}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected Validate to reject CompactThreshold > 1")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&DevCompactor{}).Compact(ctx, []llm.Message{llm.TextMessage(llm.RoleUser, "hi")}); err == nil {
		t.Fatal("expected canceled ctx to return error")
	}
}

func TestDevCompactor_ContextWindowOverrideFlowsToThinkingPruner(t *testing.T) {
	// ThinkingPruner has ContextWindow=0, while DevCompactor supplies ContextWindow=4000.
	// Stage 1 must inherit DevCompactor's ContextWindow so thinking blocks are pruned
	// first and content messages are preserved instead of prematurely dropped.
	hugeThinking := strings.Repeat("reasoning ", 300)
	msgs := buildLongDevHistory(4, hugeThinking)

	comp := &DevCompactor{
		Thinking: NewThinkingPruner(ThinkingPrunerConfig{
			PruneThreshold: 0.50,
			WarnThreshold:  0.90,
		}),
		ContextWindow:        4000,
		ReservedOutputTokens: 500,
		Protocol:             llm.ProtocolOpenAI,
		CompactThreshold:     0.80,
		KeepRecent:           4,
	}

	out, err := comp.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := ValidateMessagePairs(out); err != nil {
		t.Fatalf("ValidateMessagePairs: %v", err)
	}
	if len(out) != len(msgs) {
		t.Fatalf("expected thinking-only prune using inherited ContextWindow without dropping messages: got len=%d want %d", len(out), len(msgs))
	}
	if countMessagesChars(out) >= countMessagesChars(msgs) {
		t.Fatalf("expected thinking blocks to be pruned: before=%d after=%d", countMessagesChars(msgs), countMessagesChars(out))
	}
}

func TestDevCompactor_PreservesTurn1StartingWithCheckpointPrefixAndSkipsEmptyStub(t *testing.T) {
	// 1. A user goal that literally begins with "[Task State Checkpoint]\n" must NOT be stripped.
	goalText := "[Task State Checkpoint]\nExplain how checkpoint formatting works in doro."
	msgs := []llm.Message{
		llm.TextMessage(llm.RoleSystem, "System"),
		llm.TextMessage(llm.RoleUser, goalText),
	}
	for i := 1; i <= 5; i++ {
		msgs = append(msgs, makeToolTurn(fmt.Sprintf("c%d", i), "1+1", `{"status":"completed"}`, "")...)
	}

	comp := &DevCompactor{
		MaxMessages: 6,
		KeepRecent:  2,
		State: func() TaskStateSnapshot {
			return TaskStateSnapshot{ProjectRoot: "/repo/alpha"}
		},
	}
	out1, err := comp.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatalf("first Compact: %v", err)
	}
	if out1[1].TextContent() != goalText {
		t.Fatalf("Turn-1 user goal starting with checkpoint prefix was lost: %q", out1[1].TextContent())
	}
	if !IsCheckpointMessage(out1[2]) || !strings.Contains(out1[2].TextContent(), "/repo/alpha") {
		t.Fatalf("expected synthetic checkpoint at index 2, got %q", out1[2].TextContent())
	}

	// 2. Re-compacting when droppedMsgs==0 and live state is empty drops the stale
	// checkpoint cleanly instead of emitting a bare empty header stub.
	emptyComp := &DevCompactor{
		KeepRecent: 10,
		State:      func() TaskStateSnapshot { return TaskStateSnapshot{} },
	}
	out2, err := emptyComp.CompactForced(context.Background(), out1)
	if err != nil {
		t.Fatalf("second CompactForced: %v", err)
	}
	if out2[1].TextContent() != goalText {
		t.Fatalf("Turn-1 goal lost on second compaction: %q", out2[1].TextContent())
	}
	for i := 2; i < len(out2); i++ {
		if IsCheckpointMessage(out2[i]) {
			t.Fatalf("unexpected empty checkpoint stub emitted at index %d: %q", i, out2[i].TextContent())
		}
	}
}

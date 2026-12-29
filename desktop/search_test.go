package main

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/doro/internal/llm"
)

func buildSearchScalingWorkspace(tb testing.TB, numSheets, totalRows int) *workspace {
	tb.Helper()
	projDir := tb.TempDir()
	proj := &projectRecord{
		ID:        projectIDForDir(projDir),
		Dir:       projDir,
		Collapsed: ui.NewSignal(false),
	}
	a := &workspace{
		dir:             projDir,
		projects:        ui.NewSignalFunc([]*projectRecord{proj}, nil),
		selectedProject: ui.NewSignal(proj.ID),
		sheets:          ui.NewSignalFunc([]*sheet{}, nil),
		current:         ui.NewSignal(""),
		searchQuery:     ui.NewSignal(""),
		searchScope:     ui.NewSignal(searchScopeAll),
		searchRev:       ui.NewSignal(0),
	}

	redact := strings.NewReplacer("SUPER_SECRET_TOKEN_12345", "[REDACTED]").Replace
	rowsPerSheet := totalRows / numSheets
	sheets := make([]*sheet, 0, numSheets)
	for sIdx := range numSheets {
		sh := newSheetShell(fmt.Sprintf("win-%d", sIdx), proj, fmt.Sprintf("Session Window %d", sIdx), titleManual, stateHot)
		sh.ws = a
		sh.setRedact(redact)
		rows := make([]*row, 0, rowsPerSheet+1)
		for rIdx := range rowsPerSheet {
			id := sIdx*rowsPerSheet + rIdx + 1
			switch rIdx % 4 {
			case 0:
				rows = append(rows, &row{
					id:      id,
					kind:    "tool",
					caption: "doro",
					text:    fmt.Sprintf("const metric_%d = analyzeBatch(%d, { region: 'ap-east' }); metric_%d", id, id, id),
				})
			case 1:
				rows = append(rows, &row{
					id:      id,
					kind:    "markdown",
					caption: "doro",
					live:    ui.NewSignal(fmt.Sprintf("### 分析段落 %d\n\n- 指标 A: `value=%d`\n- 状态: normal", id, id)),
					done:    ui.NewSignal(true),
				})
			case 2:
				rows = append(rows, &row{
					id:      id,
					kind:    "log",
					caption: "日志",
					text:    fmt.Sprintf("\x1b[32m[INFO]\x1b[0m processed batch %d with token SUPER_SECRET_TOKEN_12345 ok", id),
				})
			default:
				rows = append(rows, &row{
					id:      id,
					kind:    "result",
					caption: fmt.Sprintf("_%d", id),
					text:    fmt.Sprintf("multiline-entry-%d\nline-b\nline-c", id),
				})
			}
		}
		rows = append(rows, &row{id: rowsPerSheet + 1, kind: "prompt"})
		sh.rows.Set(rows)
		sheets = append(sheets, sh)
	}
	a.sheets.Set(sheets)
	a.current.Set(sheets[0].id)
	return a
}

func BenchmarkSearchWindowsScaling(b *testing.B) {
	for _, totalRows := range []int{1000, 5000, 10000} {
		b.Run(fmt.Sprintf("rows_%d", totalRows), func(b *testing.B) {
			a := buildSearchScalingWorkspace(b, 5, totalRows)
			const query = "zzz-non-matching-query-needle"
			// Warm up once to measure steady-state scan cost.
			if hits := a.searchWindows(query, searchScopeAll); len(hits) != 0 {
				b.Fatalf("expected 0 hits, got %d", len(hits))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if hits := a.searchWindows(query, searchScopeAll); len(hits) != 0 {
					b.Fatalf("expected 0 hits, got %d", len(hits))
				}
			}
		})
	}
}

func TestSearchRowCacheLazyAndRedactInvalidation(t *testing.T) {
	var sanitizeCalls atomic.Int64
	origNormalize := normalizeSearchRowText
	normalizeSearchRowText = func(text string) string {
		sanitizeCalls.Add(1)
		return origNormalize(text)
	}
	t.Cleanup(func() {
		normalizeSearchRowText = origNormalize
	})

	projDir := t.TempDir()
	proj := &projectRecord{
		ID:        projectIDForDir(projDir),
		Dir:       projDir,
		Collapsed: ui.NewSignal(false),
	}
	a := &workspace{
		dir:             projDir,
		projects:        ui.NewSignalFunc([]*projectRecord{proj}, nil),
		selectedProject: ui.NewSignal(proj.ID),
		sheets:          ui.NewSignalFunc([]*sheet{}, nil),
		current:         ui.NewSignal(""),
		searchQuery:     ui.NewSignal(""),
		searchScope:     ui.NewSignal(searchScopeAll),
		searchRev:       ui.NewSignal(0),
	}
	sh := newSheetShell("win-cache", proj, "Cache Window", titleManual, stateHot)
	sh.ws = a

	var redactCalls atomic.Int64
	sh.setRedact(func(s string) string {
		redactCalls.Add(1)
		return strings.ReplaceAll(s, "OLD_SECRET_1", "[MASKED]")
	})

	rows := []*row{
		{id: 1, kind: "result", caption: "_1", text: "alpha OLD_SECRET_1 payload"},
		{id: 2, kind: "log", caption: "日志", text: "beta NEW_SECRET_2 payload"},
		{id: 3, kind: "tool", caption: "doro", text: "gamma steady text"},
		{id: 4, kind: "prompt"},
	}
	sh.rows.Set(rows)
	a.sheets.Set([]*sheet{sh})
	a.current.Set(sh.id)

	// Lazy population: nothing has been sanitized or redacted before first search.
	if redactCalls.Load() != 0 || sanitizeCalls.Load() != 0 {
		t.Fatalf("expected lazy cache before first search, got redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}

	// First non-matching search populates all 3 searchable rows exactly once.
	if hits := a.searchWindows("no-match-needle", searchScopeAll); len(hits) != 0 {
		t.Fatalf("expected 0 hits, got %+v", hits)
	}
	if redactCalls.Load() != 3 || sanitizeCalls.Load() != 3 {
		t.Fatalf("after first search want redact=3 sanitize=3, got redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}

	// Repeated searches over immutable rows must reuse the cache with zero extra calls.
	for _, q := range []string{"no-match-2", "alpha", "gamma", "OLD_SECRET_1", "NEW_SECRET_2"} {
		_ = a.searchWindows(q, searchScopeAll)
	}
	if redactCalls.Load() != 3 || sanitizeCalls.Load() != 3 {
		t.Fatalf("repeated searches unexpectedly recomputed cache: redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}

	// Before redactor update, NEW_SECRET_2 is visible; OLD_SECRET_1 is masked.
	if hits := a.searchWindows("OLD_SECRET_1", searchScopeAll); len(hits) != 0 {
		t.Fatalf("masked secret leaked: %+v", hits)
	}
	if hits := a.searchWindows("NEW_SECRET_2", searchScopeAll); len(hits) != 1 {
		t.Fatalf("expected NEW_SECRET_2 to match before redact update, got %+v", hits)
	}

	// Advance redactRev via setRedact: cache must invalidate and recompute once per row.
	sh.setRedact(func(s string) string {
		redactCalls.Add(1)
		s = strings.ReplaceAll(s, "OLD_SECRET_1", "[MASKED]")
		return strings.ReplaceAll(s, "NEW_SECRET_2", "[MASKED]")
	})
	if hits := a.searchWindows("NEW_SECRET_2", searchScopeAll); len(hits) != 0 {
		t.Fatalf("newly redacted secret leaked after setRedact: %+v", hits)
	}
	if redactCalls.Load() != 6 || sanitizeCalls.Load() != 6 {
		t.Fatalf("after redactRev change want redact=6 sanitize=6, got redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}

	// Subsequent searches at the new redactRev reuse the refreshed cache.
	if hits := a.searchWindows("beta", searchScopeAll); len(hits) != 1 || !strings.Contains(hits[0].Snippet, "[MASKED]") {
		t.Fatalf("expected masked snippet for beta, got %+v", hits)
	}
	if redactCalls.Load() != 6 || sanitizeCalls.Load() != 6 {
		t.Fatalf("post-invalidation search unexpectedly recomputed: redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}

	// Streaming row: refreshes only when live text changes, then freezes on endStream.
	streamRow := &row{
		id:      5,
		kind:    "markdown",
		caption: "doro",
		live:    ui.NewSignal("stream part one"),
		done:    ui.NewSignal(false),
	}
	sh.stream = streamRow
	sh.rows.Set(append(sh.rows.Peek(), streamRow))

	if hits := a.searchWindows("part one", searchScopeAll); len(hits) != 1 {
		t.Fatalf("expected streaming row match, got %+v", hits)
	}
	if redactCalls.Load() != 7 || sanitizeCalls.Load() != 7 {
		t.Fatalf("first streaming search want redact=7 sanitize=7, got redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}

	// Unchanged live text does not recompute.
	if hits := a.searchWindows("no-match-stream", searchScopeAll); len(hits) != 0 {
		t.Fatalf("expected 0 hits, got %+v", hits)
	}
	if redactCalls.Load() != 7 || sanitizeCalls.Load() != 7 {
		t.Fatalf("unchanged streaming row recomputed: redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}

	// Updating live text recomputes only the streaming row once.
	streamRow.live.Set("stream part one and final-token")
	if hits := a.searchWindows("final-token", searchScopeAll); len(hits) != 1 {
		t.Fatalf("expected updated streaming row match, got %+v", hits)
	}
	if redactCalls.Load() != 8 || sanitizeCalls.Load() != 8 {
		t.Fatalf("updated streaming row want redact=8 sanitize=8, got redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}

	// endStream freezes the cached text.
	sh.endStream()
	if !streamRow.done.Peek() || !streamRow.searchCache.frozen {
		t.Fatalf("expected streamRow to be done and frozen, got done=%v frozen=%v", streamRow.done.Peek(), streamRow.searchCache.frozen)
	}
	if hits := a.searchWindows("final-token", searchScopeAll); len(hits) != 1 {
		t.Fatalf("expected frozen streaming row match, got %+v", hits)
	}
	if redactCalls.Load() != 8 || sanitizeCalls.Load() != 8 {
		t.Fatalf("frozen streaming row recomputed: redact=%d sanitize=%d", redactCalls.Load(), sanitizeCalls.Load())
	}
}

func TestStreamingSearchThrottleAndFlush(t *testing.T) {
	startBurst := make(chan struct{})
	burstSent := make(chan struct{})
	releaseEnd := make(chan struct{})

	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			<-startBurst
			var full strings.Builder
			for i := range 50 {
				tok := fmt.Sprintf("tok%02d ", i)
				full.WriteString(tok)
				if err := emit(llm.Event{Type: llm.EventTextDelta, Text: tok}); err != nil {
					return llm.Response{}, err
				}
			}
			close(burstSent)
			<-releaseEnd
			finalTok := "FINAL_STREAM_NEEDLE_99"
			full.WriteString(finalTok)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: finalTok})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: full.String(), StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	a, tt := agentFixture(t, "mock-throttle", client)
	sh := a.active()

	// Open an active search query so streaming deltas trigger throttled searchRev updates.
	a.searchScope.Set(searchScopeAll)
	a.searchQuery.Set("FINAL_STREAM_NEEDLE_99")
	tt.Frame()

	sh.draft.Set("stream fifty tokens")
	a.submit(sh)
	// Drain the initial EventInput / setRedact callback before starting the 50-delta burst.
	time.Sleep(25 * time.Millisecond)
	tt.Frame()
	revBeforeBurst := a.searchRev.Peek()

	close(startBurst)
	select {
	case <-burstSent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for 50-token burst")
	}

	// Drain posted UI callbacks within a short window (< 150ms throttle interval).
	time.Sleep(25 * time.Millisecond)
	tt.Frame()
	revDuringBurst := a.searchRev.Peek()
	if delta := revDuringBurst - revBeforeBurst; delta > 1 {
		t.Fatalf("50 rapid EventTextDelta events incremented searchRev %d times within one 150ms throttle window (want <= 1)", delta)
	}

	// After the 150ms throttle window elapses, exactly one coalesced refresh should fire.
	time.Sleep(180 * time.Millisecond)
	tt.Frame()
	revAfterWindow := a.searchRev.Peek()
	if delta := revAfterWindow - revBeforeBurst; delta != 1 {
		t.Fatalf("expected exactly 1 coalesced searchRev increment after 150ms window, got %d (before=%d after=%d)", delta, revBeforeBurst, revAfterWindow)
	}

	// Release final token + EventTurnEnd and verify immediate flush makes FINAL_STREAM_NEEDLE_99 searchable.
	close(releaseEnd)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if sh.run.Peek() == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sh.run.Peek() != nil {
		t.Fatal("timed out waiting for streaming turn completion")
	}
	if a.searchRev.Peek() <= revAfterWindow {
		t.Fatalf("expected final flush to increment searchRev on turn completion: before=%d after=%d", revAfterWindow, a.searchRev.Peek())
	}
	hits := a.searchWindows("FINAL_STREAM_NEEDLE_99", searchScopeAll)
	if len(hits) != 1 || hits[0].WindowID != sh.id || !strings.Contains(hits[0].Snippet, "FINAL_STREAM_NEEDLE_99") {
		t.Fatalf("expected flushed final streamed text in search hits, got %+v", hits)
	}

	// Non-streaming row mutation increments searchRev when searchQuery is non-empty,
	// and does not increment when searchQuery is empty.
	revBeforeAppend := a.searchRev.Peek()
	sh.append("note", "提示", "non-streaming-row-check")
	if a.searchRev.Peek() != revBeforeAppend+1 {
		t.Fatalf("non-streaming append with active search did not increment searchRev: before=%d after=%d", revBeforeAppend, a.searchRev.Peek())
	}
	a.searchQuery.Set("")
	revWhenEmpty := a.searchRev.Peek()
	sh.append("note", "提示", "ignored-when-no-search")
	if a.searchRev.Peek() != revWhenEmpty {
		t.Fatalf("append with empty searchQuery should not increment searchRev: before=%d after=%d", revWhenEmpty, a.searchRev.Peek())
	}
}

func TestSearchThrottleHeadlessAndShutdownSafety(t *testing.T) {
	// Headless workspace (a.c == nil) must never panic when scheduling or flushing.
	a := &workspace{
		searchQuery: ui.NewSignal("needle"),
		searchRev:   ui.NewSignal(0),
	}
	a.scheduleSearchRefresh()
	a.flushSearchRefresh(false)
	if a.searchRev.Peek() != 1 {
		t.Fatalf("expected headless flush to bump searchRev once, got %d", a.searchRev.Peek())
	}

	// Cancelling on close stops pending timers cleanly without panicking.
	a.searchThrottleInterval = 20 * time.Millisecond
	a.scheduleSearchRefresh()
	a.closed.Store(true)
	a.cancelSearchRefresh()
	time.Sleep(40 * time.Millisecond)
	if a.searchRev.Peek() != 1 {
		t.Fatalf("closed workspace must not increment searchRev, got %d", a.searchRev.Peek())
	}
}

// referenceMatchSnippet mirrors the original uncached snippet algorithm for
// exact equivalence testing across Unicode, ANSI, and redaction inputs.
func referenceMatchSnippet(text, needle string) string {
	if text == "" || needle == "" {
		return ""
	}
	clean := sanitizeTitle(text, 0)
	if clean == "" {
		return ""
	}
	cleanRunes := []rune(clean)
	lowerRunes := make([]rune, 0, len(cleanRunes))
	origIdx := make([]int, 0, len(cleanRunes))
	for i, r := range cleanRunes {
		for _, lr := range strings.ToLower(string(r)) {
			lowerRunes = append(lowerRunes, lr)
			origIdx = append(origIdx, i)
		}
	}
	pos := indexRunes(lowerRunes, []rune(needle))
	if pos < 0 {
		return ""
	}
	startRune := max(0, origIdx[pos]-12)
	snippet := string(cleanRunes[startRune:])
	if startRune > 0 {
		snippet = "…" + snippet
	}
	return truncateTitleUTF8(snippet, 72)
}

func TestSearchUnicodeAndRedactionEquivalence(t *testing.T) {
	redact := strings.NewReplacer("TOP_SECRET_999", "[REDACTED]").Replace

	cases := []struct {
		name  string
		text  string
		query string
	}{
		{
			name:  "ascii mixed case",
			text:  "Processing Pipeline Completed for OrderID-4281 successfully",
			query: "orderid-4281",
		},
		{
			name:  "cjk with long prefix truncation",
			text:  "这是一段很长的中文前置描述信息用于测试截断逻辑和搜索匹配摘要生成目标关键词在这里出现并且后面还有更多文本内容",
			query: "目标关键词",
		},
		{
			name:  "turkish dotted I case-fold expansion",
			text:  strings.Repeat("İ", 30) + "targetValue-suffix",
			query: "targetvalue",
		},
		{
			name:  "kelvin sign and byte-expanding case fold",
			text:  strings.Repeat("K", 20) + strings.Repeat("Ⱥ", 15) + "KelvinMatch",
			query: "kelvinmatch",
		},
		{
			name:  "ansi osc and bidi control sequences",
			text:  "\x1b]0;hidden-osc\x07\x1b[31mError:\x1b[0m \u202eSanitizedNeedle\u200b detected",
			query: "sanitizedneedle",
		},
		{
			name:  "redacted secret never matches",
			text:  "Authorization: Bearer TOP_SECRET_999 in request header",
			query: "top_secret_999",
		},
		{
			name:  "surrounding text around redacted secret matches",
			text:  "Authorization: Bearer TOP_SECRET_999 in RequestHeader",
			query: "requestheader",
		},
	}

	projDir := t.TempDir()
	proj := &projectRecord{
		ID:        projectIDForDir(projDir),
		Dir:       projDir,
		Collapsed: ui.NewSignal(false),
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &workspace{
				dir:             projDir,
				projects:        ui.NewSignalFunc([]*projectRecord{proj}, nil),
				selectedProject: ui.NewSignal(proj.ID),
				sheets:          ui.NewSignalFunc([]*sheet{}, nil),
				current:         ui.NewSignal(""),
				searchQuery:     ui.NewSignal(""),
				searchScope:     ui.NewSignal(searchScopeAll),
				searchRev:       ui.NewSignal(0),
			}
			sh := newSheetShell("win-eq", proj, "Equivalence", titleManual, stateHot)
			sh.ws = a
			sh.setRedact(redact)
			sh.rows.Set([]*row{
				{id: 1, kind: "result", caption: "_1", text: tc.text},
			})
			a.sheets.Set([]*sheet{sh})
			a.current.Set(sh.id)

			needle := strings.ToLower(strings.TrimSpace(tc.query))
			wantSnippet := referenceMatchSnippet(redact(tc.text), needle)

			// Verify both cold-cache and warm-cache calls produce identical hits.
			for pass := range 2 {
				hits := a.searchWindows(tc.query, searchScopeAll)
				if wantSnippet == "" {
					if len(hits) != 0 {
						t.Fatalf("pass %d: expected no hits, got %+v", pass, hits)
					}
					continue
				}
				if len(hits) != 1 {
					t.Fatalf("pass %d: expected 1 hit, got %+v", pass, hits)
				}
				if hits[0].Snippet != wantSnippet {
					t.Fatalf("pass %d: snippet mismatch\n got: %q\nwant: %q", pass, hits[0].Snippet, wantSnippet)
				}
				if hits[0].Score != 65 || hits[0].MatchField != "内容" {
					t.Fatalf("pass %d: unexpected score/field: %+v", pass, hits[0])
				}
			}

			// Verify closed and boundary-mismatched windows never expose prior rows.
			sh.boundaryChanged.Set(true)
			if hits := a.searchWindows(tc.query, searchScopeAll); len(hits) != 0 {
				t.Fatalf("boundaryChanged window leaked hits: %+v", hits)
			}
			sh.boundaryChanged.Set(false)
			sh.state.Set(stateClosed)
			if hits := a.searchWindows(tc.query, searchScopeAll); len(hits) != 0 {
				t.Fatalf("closed window leaked hits: %+v", hits)
			}
		})
	}
}

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/preview"
)

func waitPreviewDirLoaded(t *testing.T, tt *ui.Tester, a *workspace, p *sheet) {
	t.Helper()
	tt.Frame()
	st := a.previewState(p)
	deadline := time.Now().Add(5 * time.Second)
	for st != nil && st.dirLoading && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(time.Millisecond)
	}
	tt.Frame()
	if st != nil && st.dirLoading {
		t.Fatal("preview directory listing still loading")
	}
}

func TestReadOnlyPreviewTableStaticHTMLRefreshPinAndFocus(t *testing.T) {
	base := t.TempDir()
	workDir := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	csvPath := filepath.Join(workDir, "metrics.csv")
	if err := os.WriteFile(csvPath, []byte("城市,访问量,备注\n北京,120,核心\n上海,95,增长\n深圳,88,稳定\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "page.html"), []byte("<html><body><script>alert('xss')</script><h1>Static</h1></body></html>"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "huge.txt"), make([]byte, preview.MaxPreviewBytes+16), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("do-not-read"), 0644); err != nil {
		t.Fatal(err)
	}

	layoutPath := filepath.Join(t.TempDir(), "doro", "layout.json")
	a, err := newWorkspace(workDir, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1140, 760)
	t.Cleanup(tt.Close)
	tt.Advance(350 * time.Millisecond)

	p := a.active()
	// Populate center document and scroll away from end to verify preview never steals scroll position.
	rows := make([]*row, 80, 81)
	for i := range rows {
		rows[i] = &row{id: i + 2, kind: "result", caption: fmt.Sprint(i), text: "line\nline\nline"}
	}
	p.rows.Set(append(rows, p.rows.Peek()[0]))
	p.number = 81
	tt.Frame()
	p.list.ScrollBy(-600)
	tt.Frame()
	if p.list.AtEnd() {
		t.Fatal("expected center document scrolled away from end before opening preview")
	}

	// 1. Open Preview panel and click metrics.csv from workspace file browser.
	if err := tt.Click("预览"); err != nil {
		t.Fatalf("open preview panel: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	waitPreviewDirLoaded(t, tt, a, p)
	if err := tt.Click("预览文件 metrics.csv"); err != nil {
		t.Fatalf("click metrics.csv: %v texts=%.600s", err, strings.Join(tt.Texts(), " | "))
	}
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("metrics.csv") || !tt.HasText("共 3 行 · 3 列") {
		t.Fatalf("missing CSV table preview: %.800s", strings.Join(tt.Texts(), " | "))
	}
	if p.list.AtEnd() {
		t.Fatal("opening preview moved central document scroll position")
	}
	capture(t, tt, "readonly-preview-csv")

	// 2. Pin metrics.csv to top navigation bar without moving center scroll position.
	basePanels := len(a.panels.Peek())
	if err := tt.Click("固定预览到顶栏"); err != nil {
		t.Fatalf("pin preview: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if len(a.panels.Peek()) != basePanels+1 {
		t.Fatalf("expected pinned preview panel, count=%d", len(a.panels.Peek()))
	}
	if p.list.AtEnd() {
		t.Fatal("pinning preview moved central document scroll position")
	}

	// 3. Modify metrics.csv on disk -> freshness check detects change -> refresh loads updated data.
	if err := os.WriteFile(csvPath, []byte("城市,访问量,备注\n北京,120,核心\n上海,95,增长\n深圳,88,稳定\n杭州,76,新增\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(csvPath, time.Now().Add(3*time.Second), time.Now().Add(3*time.Second))
	a.checkActiveFreshness(p)
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("源文件已在磁盘修改") {
		t.Fatalf("disk change not detected: %.800s", strings.Join(tt.Texts(), " | "))
	}
	if err := tt.Click("立即刷新预览"); err != nil {
		t.Fatalf("refresh preview: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("共 4 行 · 3 列") {
		t.Fatalf("refresh did not reload updated CSV: %.800s", strings.Join(tt.Texts(), " | "))
	}

	// 4. Open static HTML -> verified read-only source with v0.1 safety boundary banner (zero script execution).
	a.openPreviewPath(p, "page.html")
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("只读源码") || !tt.HasText("不执行 HTML/SVG 脚本") {
		t.Fatalf("missing static HTML boundary banner: %.800s", strings.Join(tt.Texts(), " | "))
	}

	// 5. Out-of-scope path and oversized file show human-readable feedback.
	a.openPreviewPath(p, "../outside/secret.txt")
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("无权访问该路径") || tt.HasText("do-not-read") {
		t.Fatalf("unauthorized path feedback wrong: %.800s", strings.Join(tt.Texts(), " | "))
	}
	a.openPreviewPath(p, "huge.txt")
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("超过首版只读预览上限") {
		t.Fatalf("oversized feedback wrong: %.800s", strings.Join(tt.Texts(), " | "))
	}

	// 6. Scroll back to active prompt, reopen and close preview -> verifies focus returns to inline prompt.
	a.bottom()
	tt.Advance(200 * time.Millisecond)
	if err := tt.Click("关闭详情"); err != nil {
		t.Fatalf("close right pane: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if a.right.Peek() {
		t.Fatal("right pane remained open")
	}
	tt.Type("focus_back")
	if p.draft.String() != "focus_back" {
		t.Fatalf("focus not restored after closing preview, draft=%q", p.draft.String())
	}

	// 7. Close app with pinned preview active on wide layout: cleans up pinned panel & preserves layout.Right.
	a.openPanel(a.preview.pinned)
	tt.Advance(200 * time.Millisecond)
	a.close()
	if len(a.panels.Peek()) != basePanels {
		t.Fatalf("close did not tear down pinned preview panel: %d", len(a.panels.Peek()))
	}
	if saved := loadLayout(layoutPath); !saved.Right {
		t.Fatalf("layout.Right lost on close with preview open: %+v", saved)
	}
}

func TestPreviewErrorToAIDraftAndVMResetCleanup(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()

	// Seed JS draft and ensure preview error writes ONLY to AI draft without auto-sending or touching JS draft.
	switchMode(t, tt, p, false)
	tt.Type("const untouched = 1")

	if err := os.WriteFile(filepath.Join(p.cwd.Peek(), "broken.json"), []byte(`{"bad":`), 0644); err != nil {
		t.Fatal(err)
	}
	a.openPreview()
	a.openPreviewPath(p, "broken.json")
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("JSON 解析失败") {
		t.Fatalf("expected JSON parse error: %.800s", strings.Join(tt.Texts(), " | "))
	}

	// Guard against IME composition.
	tt.Compose("zhongwen", 8)
	if err := a.sendPreviewErrorToDraft(p, "broken.json", "parse err"); err == nil {
		t.Fatal("expected IME composing guard to block draft write")
	}
	tt.Compose("", 0)
	tt.Frame()

	if err := tt.Click("将解析错误填入草稿"); err != nil {
		t.Fatalf("click error-to-draft: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if !p.ai.Peek() || !strings.Contains(p.draft.String(), "broken.json") || p.alternate.String() != "const untouched = 1" || p.run.Peek() != nil {
		t.Fatalf("unexpected draft state: ai=%v draft=%q alt=%q run=%v", p.ai.Peek(), p.draft.String(), p.alternate.String(), p.run.Peek())
	}

	// Pin an execution result and verify VM reset marks/clears stale result cleanly.
	switchMode(t, tt, p, false)
	p.draft.Set("")
	runLine(t, tt, p, "40 + 2")
	snap := p.snapshot.Peek()
	if snap == nil || len(snap.Results) == 0 {
		t.Fatal("missing result snapshot")
	}
	a.openPreviewResult(p, snap.Results[0].Name, snap.Results[0].Description, snap.VM.Generation, snap.Results[0].Turn)
	a.pinActivePreview(p)
	a.openPanel(a.preview.pinned)
	tt.Advance(200 * time.Millisecond)

	runLine(t, tt, p, "session.reset()")
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("已过期") {
		t.Fatalf("expected stale notice on pinned result after VM reset: %.800s", strings.Join(tt.Texts(), " | "))
	}
}

func TestPreviewBreadcrumbsBrowserRedactionProjectRootAndLiveResults(t *testing.T) {
	base := t.TempDir()
	workDir := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(workDir, "sub", "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "sub", "nested", "hello.txt"), []byte("nested-ok"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "secret-token-file.txt"), []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "escape.txt"), []byte("escaped"), 0644); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(workDir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1140, 760)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	p := a.active()
	p.redact = strings.NewReplacer("secret-token", "[MASKED]").Replace

	// 1. Open Preview panel: browser filenames must be redacted.
	a.openPreview()
	tt.Advance(250 * time.Millisecond)
	waitPreviewDirLoaded(t, tt, a, p)
	joined := strings.Join(tt.Texts(), " | ")
	if strings.Contains(joined, "secret-token") || !strings.Contains(joined, "[MASKED]-file.txt") {
		t.Fatalf("browser leaked unredacted filename: %.800s", joined)
	}

	// 2. Navigate into nested directory and use breadcrumb PathBar to return to root.
	if err := tt.Click("进入目录 sub"); err != nil {
		t.Fatalf("enter sub: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	waitPreviewDirLoaded(t, tt, a, p)
	if err := tt.Click("进入目录 sub/nested"); err != nil {
		t.Fatalf("enter nested: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	waitPreviewDirLoaded(t, tt, a, p)
	if !tt.HasText("hello.txt") {
		t.Fatalf("did not stay in nested directory: %.600s", strings.Join(tt.Texts(), " | "))
	}
	if err := tt.Click("工作区"); err != nil {
		t.Fatalf("click root breadcrumb: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	waitPreviewDirLoaded(t, tt, a, p)
	if !tt.HasText("[MASKED]-file.txt") {
		t.Fatalf("breadcrumb did not navigate back to root: %.600s", strings.Join(tt.Texts(), " | "))
	}

	// 3. Mutating p.cwd outside p.project must NOT widen preview access.
	p.cwd.Set(outside)
	a.openPreviewPath(p, filepath.Join(outside, "escape.txt"))
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("无权访问该路径") || tt.HasText("escaped") {
		t.Fatalf("mutable cwd widened preview containment: %.600s", strings.Join(tt.Texts(), " | "))
	}

	// 4. Running new JS while preview panel is open updates recent results list live;
	// HardInterrupt immediately invalidates pinned result even without generation increment.
	a.previewState(p).errText = ""
	a.preview.bump()
	if err := tt.Click("关闭详情"); err != nil {
		t.Fatalf("click close preview detail: %v", err)
	}
	tt.Advance(150 * time.Millisecond)
	a.openPreview()
	tt.Advance(150 * time.Millisecond)
	a.focus()
	runLine(t, tt, p, "21 * 2")
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("预览结果 _1") {
		t.Fatalf("recent results list did not update live: %.800s", strings.Join(tt.Texts(), " | "))
	}
	if err := tt.Click("预览结果 _1"); err != nil {
		t.Fatalf("click live result: %v", err)
	}
	tt.Advance(150 * time.Millisecond)
	a.pinActivePreview(p)
	a.openPanel(a.preview.pinned)
	tt.Advance(150 * time.Millisecond)
	if err := p.win.HardInterrupt(); err != nil {
		t.Fatal(err)
	}
	p.refreshStatus()
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("已过期") {
		t.Fatalf("HardInterrupt did not revoke pinned result: %.800s", strings.Join(tt.Texts(), " | "))
	}
}

func TestPreviewAsyncListDirDiscardsStaleResponses(t *testing.T) {
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "root_old.txt"), []byte("root"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "sub", "sub_new.txt"), []byte("sub"), 0644); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(workDir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)

	// 1. Synchronous fallback when a.c == nil (headless workspace without UI host).
	p := a.active()
	st := a.previewState(p)
	syncListing, syncErr, syncLoading := a.loadDirCached(p, st)
	if syncErr != nil || syncLoading || syncListing == nil || len(syncListing.Entries) == 0 {
		t.Fatalf("expected synchronous fallback when a.c == nil: listing=%+v err=%v loading=%v", syncListing, syncErr, syncLoading)
	}
	st.invalidateDirCache()

	// 2. Async load: change relDir while first request is in flight -> stale response discarded.
	tt := ui.NewTester(a.view, 1140, 760)
	t.Cleanup(tt.Close)
	tt.Advance(200 * time.Millisecond)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstFinished := make(chan struct{})
	secondDone := make(chan struct{})

	refreshStaleStarted := make(chan struct{})
	releaseRefreshStale := make(chan struct{})
	refreshStaleFinished := make(chan struct{})
	refreshFreshDone := make(chan struct{})

	var callCount atomic.Int32
	a.preview.listDir = func(rootDir, relDir string) (*preview.DirListing, error) {
		n := callCount.Add(1)
		switch n {
		case 1:
			close(firstStarted)
			<-releaseFirst
			defer close(firstFinished)
			return &preview.DirListing{
				RelDir: relDir,
				Entries: []preview.DirEntry{
					{Name: "stale_root_marker.txt", RelPath: "stale_root_marker.txt", Size: 5},
				},
			}, nil
		case 2:
			listing, err := preview.ListDir(rootDir, relDir)
			close(secondDone)
			return listing, err
		case 3:
			close(refreshStaleStarted)
			<-releaseRefreshStale
			defer close(refreshStaleFinished)
			return &preview.DirListing{
				RelDir: relDir,
				Entries: []preview.DirEntry{
					{Name: "stale_refresh_marker.txt", RelPath: "sub/stale_refresh_marker.txt", Size: 5},
				},
			}, nil
		case 4:
			listing, err := preview.ListDir(rootDir, relDir)
			close(refreshFreshDone)
			return listing, err
		default:
			return preview.ListDir(rootDir, relDir)
		}
	}

	waitCh := func(ch <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", label)
		}
	}

	a.openPreview()
	tt.Frame()
	waitCh(firstStarted, "first ListDir start")
	if !tt.HasText("正在加载目录…") {
		t.Fatalf("expected loading indicator while ListDir is in flight: %.600s", strings.Join(tt.Texts(), " | "))
	}

	// Navigate to "sub" while root listing is still in flight.
	st.relDir = "sub"
	st.invalidateDirCache()
	a.preview.bump()
	tt.Frame()
	waitCh(secondDone, "second ListDir completion")
	waitPreviewDirLoaded(t, tt, a, p)
	if !tt.HasText("sub_new.txt") {
		t.Fatalf("expected fresh sub directory listing: %.600s", strings.Join(tt.Texts(), " | "))
	}

	// Release stale root response and verify it does NOT overwrite sub listing.
	close(releaseFirst)
	waitCh(firstFinished, "first stale ListDir exit")
	tt.Advance(100 * time.Millisecond)
	if !tt.HasText("sub_new.txt") || tt.HasText("stale_root_marker.txt") {
		t.Fatalf("stale root listing overwrote current directory: %.600s", strings.Join(tt.Texts(), " | "))
	}

	// 3. Invalidate cache on the same relDir while refresh is in flight -> stale refresh discarded.
	st.invalidateDirCache()
	a.preview.bump()
	tt.Frame()
	waitCh(refreshStaleStarted, "stale refresh start")

	st.invalidateDirCache()
	a.preview.bump()
	tt.Frame()
	waitCh(refreshFreshDone, "fresh refresh completion")
	waitPreviewDirLoaded(t, tt, a, p)

	close(releaseRefreshStale)
	waitCh(refreshStaleFinished, "stale refresh exit")
	tt.Advance(100 * time.Millisecond)
	if !tt.HasText("sub_new.txt") || tt.HasText("stale_refresh_marker.txt") {
		t.Fatalf("stale refresh response overwrote fresh listing: %.600s", strings.Join(tt.Texts(), " | "))
	}
}

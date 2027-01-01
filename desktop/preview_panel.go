package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/code"
	"github.com/ELY-Open-Source/CrychicUI/data"
	"github.com/ELY-Open-Source/CrychicUI/files"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/preview"
)

type sheetPreview struct {
	tab         *ui.Signal[string]
	relDir      string
	inputPath   *ui.Signal[string]
	doc         *preview.Document
	lastRoot    string
	lastRawPath string
	errText     string
	errPath     string
	freshness   preview.Freshness
	showRaw     *ui.Signal[bool]
	notice      string

	// Cached directory listing so unrelated preview state updates (pin, error, notice)
	// do not repeatedly re-scan the filesystem.
	dirCacheRoot string
	dirCacheRel  string
	dirListing   *preview.DirListing
	dirErr       error
	dirLoaded    bool
	dirLoading   bool
	dirReqSeq    uint64
}

type previewHost struct {
	panel        *panel
	revision     *ui.Signal[int]
	states       map[string]*sheetPreview // sheet.id -> preview state
	listDir      func(rootDir, relDir string) (*preview.DirListing, error)
	pinned       *panel
	pinnedRemove func()
	pinnedOwner  string // sheet.id that owns pinned doc
	pinnedDoc    *preview.Document
	pinnedErr    string
}

type previewRenderKey struct {
	rev        int
	generation int
	live       bool
	root       string
}

type pinnedRenderKey struct {
	sheetID    string
	generation int
	live       bool
	rev        int
}

func (a *workspace) initPreview() {
	host := &previewHost{
		revision: ui.NewSignal(0),
		states:   map[string]*sheetPreview{},
	}
	host.panel = &panel{
		id:     "doro.preview",
		title:  "预览",
		glyph:  "file-text",
		render: a.previewPanelView,
	}
	a.preview = host
}

func (a *workspace) closePreview() {
	if a.preview == nil {
		return
	}
	a.unpinPreview()
	for _, st := range a.preview.states {
		st.invalidateDirCache()
	}
	clear(a.preview.states)
}

func (h *previewHost) bump() {
	h.revision.Update(func(n int) int { return n + 1 })
}

// previewRoot returns the authorized project workspace root for sheet p, never widening
// access if JS code temporarily calls cd("..") to change p.cwd.
func (a *workspace) previewRoot(p *sheet) string {
	if p != nil && strings.TrimSpace(p.project) != "" {
		return p.project
	}
	return a.dir
}

func redactPreviewText(p *sheet, text string) string {
	if p != nil && p.redact != nil {
		return p.redact(text)
	}
	return text
}

func (a *workspace) previewState(p *sheet) *sheetPreview {
	if a.preview == nil || p == nil {
		return nil
	}
	st := a.preview.states[p.id]
	if st == nil {
		st = &sheetPreview{
			tab:       ui.NewSignal(previewTabFile),
			relDir:    ".",
			inputPath: ui.NewSignal(""),
			showRaw:   ui.NewSignal(false),
		}
		a.preview.states[p.id] = st
	}
	return st
}

func (st *sheetPreview) invalidateDirCache() {
	st.dirLoaded = false
	st.dirLoading = false
	st.dirReqSeq++
	st.dirListing = nil
	st.dirErr = nil
}

func (a *workspace) loadDirCached(p *sheet, st *sheetPreview) (*preview.DirListing, error, bool) {
	root := a.previewRoot(p)
	relDir := st.relDir
	if st.dirLoaded && st.dirCacheRoot == root && st.dirCacheRel == relDir {
		return st.dirListing, st.dirErr, false
	}
	if st.dirLoading && st.dirCacheRoot == root && st.dirCacheRel == relDir {
		return nil, nil, true
	}

	listFn := preview.ListDir
	if a.preview != nil && a.preview.listDir != nil {
		listFn = a.preview.listDir
	}

	var post func(func())
	if a.c != nil {
		post = a.c.Post
	}
	if post == nil {
		listing, err := listFn(root, relDir)
		st.dirCacheRoot = root
		st.dirCacheRel = relDir
		st.dirListing = listing
		st.dirErr = err
		st.dirLoaded = true
		st.dirLoading = false
		return listing, err, false
	}

	st.dirReqSeq++
	seq := st.dirReqSeq
	st.dirCacheRoot = root
	st.dirCacheRel = relDir
	st.dirListing = nil
	st.dirErr = nil
	st.dirLoaded = false
	st.dirLoading = true

	go func() {
		listing, err := listFn(root, relDir)
		if a.closed.Load() {
			return
		}
		post(func() {
			if a.closed.Load() || st.dirReqSeq != seq || st.dirCacheRoot != root || st.dirCacheRel != relDir || st.relDir != relDir || a.previewRoot(p) != root {
				return
			}
			st.dirListing = listing
			st.dirErr = err
			st.dirLoaded = true
			st.dirLoading = false
			if a.preview != nil {
				a.preview.bump()
			}
		})
	}()
	return nil, nil, true
}

func (a *workspace) openPreview() {
	if a.preview == nil || a.preview.panel == nil {
		return
	}
	if a.panel.Peek() == a.preview.panel {
		a.toggleRight()
		return
	}
	if st := a.previewState(a.active()); st != nil {
		st.invalidateDirCache()
	}
	a.openPanel(a.preview.panel)
}

// openPreviewPath loads a workspace-bounded read-only preview for target on sheet p
// without changing the central document's scroll position.
func (a *workspace) openPreviewPath(p *sheet, target string) {
	st := a.previewState(p)
	if st == nil {
		return
	}
	st.notice = ""
	st.showRaw.Set(false)
	root := a.previewRoot(p)
	doc, err := preview.LoadFile(root, target, p.redact)
	if err != nil {
		st.doc = nil
		st.freshness = preview.Fresh
		st.errPath = redactPreviewText(p, target)
		st.errText = redactPreviewText(p, preview.HumanMessage(err))
		a.preview.bump()
		return
	}
	st.doc = doc
	st.lastRoot = doc.RootDir
	st.lastRawPath = doc.RawRelPath
	st.errText = ""
	st.errPath = ""
	st.freshness = preview.Fresh
	st.inputPath.Set(doc.RelPath)
	if a.preview.pinnedOwner == p.id && a.preview.pinnedDoc != nil && a.preview.pinnedDoc.ID == doc.ID {
		a.preview.pinnedDoc = doc
		a.preview.pinnedErr = ""
	}
	a.preview.bump()
}

// openPreviewResult pins a recent execution result (_n) into the right preview pane
// without scrolling the central document.
func (a *workspace) openPreviewResult(p *sheet, name, text string, generation int, turn int64) {
	st := a.previewState(p)
	if st == nil {
		return
	}
	st.doc = preview.FromResult(name, text, generation, turn, p.redact)
	st.errText = ""
	st.errPath = ""
	st.notice = ""
	st.freshness = preview.Fresh
	st.showRaw.Set(false)
	a.preview.bump()
}

func (a *workspace) refreshPreview(p *sheet) {
	st := a.previewState(p)
	if st == nil {
		return
	}
	st.invalidateDirCache()
	if st.doc == nil {
		if st.lastRawPath != "" {
			root := st.lastRoot
			if root == "" {
				root = a.previewRoot(p)
			}
			doc, err := preview.LoadFile(root, st.lastRawPath, p.redact)
			if err != nil {
				st.errPath = redactPreviewText(p, st.lastRawPath)
				st.errText = redactPreviewText(p, preview.HumanMessage(err))
				a.preview.bump()
				return
			}
			st.doc = doc
			st.errText = ""
			st.errPath = ""
			st.freshness = preview.Fresh
			st.notice = "已从磁盘重新加载最新内容"
			a.preview.bump()
			return
		}
		if target := strings.TrimSpace(st.inputPath.Peek()); target != "" {
			a.openPreviewPath(p, target)
			return
		}
		st.notice = "已刷新目录列表"
		a.preview.bump()
		return
	}
	if st.doc.Kind == preview.KindResult {
		if !p.live.Peek() || p.generation.Peek() != st.doc.Generation {
			st.notice = "执行环境已重置，已清理过期的固定结果预览。"
			st.doc = nil
		}
		a.preview.bump()
		return
	}
	// Refresh using the exact root and raw path bound when the document was originally loaded.
	root := st.doc.RootDir
	if root == "" {
		root = a.previewRoot(p)
	}
	target := st.doc.RawRelPath
	if target == "" {
		target = st.doc.FullPath
	}
	oldID := st.doc.ID
	doc, err := preview.LoadFile(root, target, p.redact)
	if err != nil {
		errMsg := redactPreviewText(p, preview.HumanMessage(err))
		st.doc = nil
		st.freshness = preview.Fresh
		st.errPath = redactPreviewText(p, target)
		st.errText = errMsg
		if a.preview.pinnedOwner == p.id && a.preview.pinnedDoc != nil && a.preview.pinnedDoc.ID == oldID {
			a.preview.pinnedErr = errMsg
		}
		a.preview.bump()
		return
	}
	st.doc = doc
	st.lastRoot = doc.RootDir
	st.lastRawPath = doc.RawRelPath
	st.errText = ""
	st.errPath = ""
	st.freshness = preview.Fresh
	st.notice = "已从磁盘重新加载最新内容"
	if a.preview.pinnedOwner == p.id && a.preview.pinnedDoc != nil && (a.preview.pinnedDoc.ID == doc.ID || a.preview.pinnedDoc.ID == oldID) {
		a.preview.pinnedDoc = doc
		a.preview.pinnedErr = ""
	}
	a.preview.bump()
}

func (a *workspace) clearPreview(p *sheet) {
	st := a.previewState(p)
	if st == nil {
		return
	}
	st.doc = nil
	st.lastRoot = ""
	st.lastRawPath = ""
	st.errText = ""
	st.errPath = ""
	st.notice = ""
	st.freshness = preview.Fresh
	st.showRaw.Set(false)
	if a.preview.pinnedOwner == p.id {
		a.unpinPreview()
	}
	a.preview.bump()
}

func (a *workspace) pinActivePreview(p *sheet) {
	st := a.previewState(p)
	if st == nil || st.doc == nil {
		return
	}
	if st.doc.Kind == preview.KindResult && (!p.live.Peek() || p.generation.Peek() != st.doc.Generation) {
		st.notice = "该执行结果已过期，无法固定。"
		st.freshness = preview.Changed
		a.preview.bump()
		return
	}
	// Replace any existing pinned preview cleanly without leaving stale callbacks.
	a.unpinPreview()
	doc := st.doc
	ownerID := p.id
	title := "固定预览"
	if doc.Title != "" {
		title = "固定: " + doc.Title
	}
	pinnedPanel := &panel{
		id:    "doro.preview.pinned",
		title: title,
		glyph: "pin",
		render: func() {
			a.pinnedPreviewView(ownerID)
		},
	}
	remove, err := a.registerPanel(pinnedPanel)
	if err != nil {
		st.notice = "无法固定预览：" + err.Error()
		a.preview.bump()
		return
	}
	a.preview.pinned = pinnedPanel
	a.preview.pinnedRemove = remove
	a.preview.pinnedOwner = ownerID
	a.preview.pinnedDoc = doc
	a.preview.pinnedErr = ""
	st.notice = "已固定到顶栏，中央执行位置保持不变"
	a.preview.bump()
}

func (a *workspace) unpinPreview() {
	if a.preview == nil {
		return
	}
	cur := a.panel.Peek()
	if cur != nil && cur == a.preview.pinned {
		if a.closed.Load() {
			a.panel.Set(nil)
		} else {
			a.closePanel(cur)
		}
	}
	if a.preview.pinnedRemove != nil {
		fn := a.preview.pinnedRemove
		a.preview.pinnedRemove = nil
		fn()
	}
	a.preview.pinned = nil
	a.preview.pinnedOwner = ""
	a.preview.pinnedDoc = nil
	a.preview.pinnedErr = ""
}

// sendPreviewErrorToDraft writes preview error context into the active AI draft WITHOUT
// auto-submitting, WITHOUT touching JS draft, and guarded against IME composition.
// Only on explicit user error-to-draft invocation does it scroll the active prompt into view.
func (a *workspace) sendPreviewErrorToDraft(p *sheet, targetPath, errMsg string) error {
	if a.closed.Load() || p == nil || a.active() != p || p.run.Peek() != nil || p.ended.Peek() {
		return errors.New("当前窗口不可编辑草稿")
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return errors.New("正在输入法组合中，未写入草稿")
	}
	if p.win == nil || p.win.Doro() == nil {
		return errors.New("当前窗口未配置 AI 模型，未修改 JS 草稿")
	}
	if !p.ai.Peek() {
		p.toggleMode()
	}
	if !p.ai.Peek() {
		return errors.New("无法切换到 AI 模式，未修改草稿")
	}
	snippet := preview.FormatErrorDraft(targetPath, errMsg, p.redact)
	cur := p.draft.String()
	if p.pos < len(p.history) && cur == p.history[p.pos] {
		cur = p.saved
	}
	if cur != "" && !strings.HasSuffix(cur, "\n") {
		cur += "\n"
	}
	p.draft.Set(cur + snippet)
	if st := p.editors[p.draft]; st != nil {
		st.Select(p.draft.Len(), p.draft.Len())
	}
	p.pos = len(p.history)
	a.inspector.Set(false)
	if a.c != nil {
		a.bottom()
	}
	return nil
}

func (a *workspace) checkActiveFreshness(p *sheet) {
	st := a.previewState(p)
	if st == nil || st.doc == nil {
		return
	}
	if st.doc.Kind == preview.KindResult {
		next := preview.Fresh
		if !p.live.Peek() || p.generation.Peek() != st.doc.Generation {
			next = preview.Changed
		}
		if next != st.freshness {
			st.freshness = next
			a.preview.bump()
		}
		return
	}
	next := preview.CheckFreshness(a.previewRoot(p), st.doc)
	if next != st.freshness {
		st.freshness = next
		a.preview.bump()
	}
}

func (a *workspace) previewPanelView() {
	host := a.preview
	if host == nil {
		return
	}
	// Cleanly check file modification while mounted, stopping the timer on unmount/close.
	var stop func()
	var tick func()
	tick = func() {
		if a.closed.Load() {
			return
		}
		a.checkActiveFreshness(a.active())
		stop = a.c.After(1500*time.Millisecond, tick)
	}
	stop = a.c.After(1500*time.Millisecond, tick)
	ui.OnCleanup(func() {
		if stop != nil {
			stop()
		}
	})

	ui.DynamicOn(a.current.Get, func(_ string) {
		p := ui.Untrack(a.active)
		st := a.previewState(p)
		ui.ScrollView().Style(flex, s.Padding(12), s.Gap(10)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				navigation.PillTabs("预览视图切换", []string{previewTabFile, previewTabDiff}, st.tab)
				ui.Show(func() bool { return len(p.fileDiffs.Get()) > 0 }, func() {
					kit.Chip(func() string { return fmt.Sprintf("%d", len(p.fileDiffs.Get())) }, pink)
				})
				ui.Spacer()
				ui.Show(func() bool { return st.tab.Get() == previewTabFile }, func() {
					action("refresh-cw", "刷新预览", "刷新", func() { a.refreshPreview(p) })
				})
			})
			ui.DynamicOn(st.tab.Get, func(activeTab string) {
				if activeTab == previewTabDiff {
					a.diffPanelView(p)
					return
				}
				ui.Text("只读工作区预览 · 严格限制在已授权工作区内；v0.1 不启用 WebView2 或执行 HTML/SVG 脚本。").Style(muted, s.FontSize(11))

				// Direct path input for inspecting any workspace path or testing permission boundaries.
				ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
					ui.TextInput(st.inputPath).Placeholder("输入工作区相对路径，如 data.csv").Label("预览路径").Style(s.Grow(1), s.MinWidth(0))
					action("eye", "打开预览路径", "打开", func() {
						a.openPreviewPath(p, strings.TrimSpace(st.inputPath.Peek()))
					})
				})

				ui.DynamicOn(func() previewRenderKey {
					return previewRenderKey{
						rev:        host.revision.Get(),
						generation: p.generation.Get(),
						live:       p.live.Get(),
						root:       a.previewRoot(p),
					}
				}, func(_ previewRenderKey) {
					if st.notice != "" {
						ui.Text(st.notice).Style(s.FontSize(12), s.TextColor(ink), s.Background(surface), s.Radius(6), s.Padding(8))
					}

					if st.errText != "" {
						a.previewErrorCard(p, st.errPath, st.errText)
					}

					if st.doc != nil {
						a.previewDocumentCard(p, st, st.doc, true)
					}

					ui.Divider()
					a.previewBrowserSection(p, st)
				})
				// Subscribe directly to p.snapshot so newly executed results appear live while panel is open.
				a.previewRecentResultsSection(p)
			})
		})
	})
}

func (a *workspace) pinnedPreviewView(ownerID string) {
	ui.ScrollView().Style(flex, s.Padding(12), s.Gap(10)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			action("arrow-left", "返回预览面板", "文件预览", a.openPreview)
			ui.Spacer()
			action("pin-off", "取消固定预览", "取消固定", func() {
				a.unpinPreview()
				a.preview.bump()
			})
		})
		ui.DynamicOn(func() pinnedRenderKey {
			cur := a.active()
			return pinnedRenderKey{
				sheetID:    cur.id,
				generation: cur.generation.Get(),
				live:       cur.live.Get(),
				rev:        a.preview.revision.Get(),
			}
		}, func(_ pinnedRenderKey) {
			cur := a.active()
			if cur.id != ownerID {
				kit.Card().Style(s.Width(s.Fill), s.Padding(10), s.Gap(4)).Children(func() {
					ui.Text("该固定预览属于其他窗口，切换回原窗口或取消固定以清理。").Style(muted, s.FontSize(12))
				})
				return
			}
			doc := a.preview.pinnedDoc
			if doc == nil {
				ui.Text("当前没有固定的预览内容。").Style(muted, s.FontSize(12))
				return
			}
			if a.preview.pinnedErr != "" {
				a.previewErrorCard(cur, doc.RelPath, a.preview.pinnedErr)
				return
			}
			if doc.Kind == preview.KindResult && (!cur.live.Peek() || cur.generation.Peek() != doc.Generation) {
				kit.Card().Style(s.Width(s.Fill), s.Padding(10), s.Gap(6)).Children(func() {
					ui.Text("执行环境已关闭或重置，该固定结果快照已过期。").Style(s.FontSize(12), s.TextColor(ink))
					action("trash-2", "清理过期固定预览", "清理", func() {
						a.unpinPreview()
						a.preview.bump()
					})
				})
				return
			}
			st := a.previewState(cur)
			a.previewDocumentCard(cur, st, doc, false)
		})
	})
}

func (a *workspace) previewErrorCard(p *sheet, targetPath, errMsg string) {
	kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(8)).Children(func() {
		kit.CardHead("circle-alert", "无法预览", nil)
		ui.Text(errMsg).Style(s.FontSize(12), s.TextColor(s.Palette.Danger)).Selectable()
		ui.Row().Style(s.Gap(6), s.Wrap(true)).Children(func() {
			action("sparkles", "将预览错误填入草稿", "将错误填入草稿", func() {
				st := a.previewState(p)
				if err := a.sendPreviewErrorToDraft(p, targetPath, errMsg); err != nil {
					st.notice = err.Error()
				} else {
					st.notice = "已将错误上下文填入 AI 草稿（未自动发送）"
				}
				a.preview.bump()
			}).KeepFocus()
		})
	})
}

func (a *workspace) previewDocumentCard(p *sheet, st *sheetPreview, doc *preview.Document, showPin bool) {
	resultExpired := doc.Kind == preview.KindResult && (!p.live.Peek() || p.generation.Peek() != doc.Generation)

	kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(8)).Children(func() {
		kit.CardHead("file-text", doc.Title, func() {
			kit.Chip(previewKindLabel(doc.Kind), quiet)
		})
		metaLine := doc.RelPath
		if doc.Kind != preview.KindResult {
			metaLine += " · " + preview.FormatBytes(doc.Size)
		} else {
			metaLine = fmt.Sprintf("VM %d · %s", doc.Generation, doc.RelPath)
		}
		kit.Muted(metaLine).Style(s.FontSize(11))

		// Action toolbar: pin (disabled if result expired), refresh/raw toggle, clear.
		ui.Row().Style(s.Gap(6), s.Wrap(true)).Children(func() {
			if showPin && !resultExpired {
				if a.preview.pinnedDoc != nil && a.preview.pinnedDoc.ID == doc.ID && a.preview.pinnedOwner == p.id {
					action("pin-off", "取消固定预览", "取消固定", func() {
						a.unpinPreview()
						a.preview.bump()
					})
				} else {
					action("pin", "固定预览到顶栏", "固定预览", func() { a.pinActivePreview(p) })
				}
			}
			if doc.Kind == preview.KindTable && doc.Table != nil {
				ui.DynamicOn(st.showRaw.Get, func(raw bool) {
					lbl := "查看源码"
					if raw {
						lbl = "查看表格"
					}
					action("code", lbl, lbl, func() { flip(st.showRaw) }).KeepFocus()
				})
			}
			action("trash-2", "清空预览", "清空", func() { a.clearPreview(p) })
		})

		// Disk modification / VM reset staleness notice (only for matching active document).
		if resultExpired {
			ui.Text("执行环境已关闭或重置，该结果快照已过期，请清空或重新执行。").Style(s.FontSize(12), s.TextColor(ink), s.Background(surface), s.Radius(6), s.Padding(8))
		} else if doc.Kind != preview.KindResult && st.doc != nil && st.doc.ID == doc.ID {
			switch st.freshness {
			case preview.Changed:
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Background(surface), s.Radius(6), s.Padding(8)).Children(func() {
					ui.Text("源文件已在磁盘修改").Style(s.FontSize(12), s.TextColor(ink), s.Grow(1), s.MinWidth(0))
					action("refresh-cw", "立即刷新预览", "立即刷新", func() { a.refreshPreview(p) })
				})
			case preview.Deleted:
				ui.Text("源文件已从磁盘删除。").Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
			case preview.PermissionDenied:
				ui.Text("无权再读取该源文件（权限已变更）。").Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
			case preview.Unauthorized:
				ui.Text("源文件不再位于已授权工作区内。").Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
			case preview.Unreadable:
				ui.Text("暂时无法检查源文件状态。").Style(s.FontSize(12), muted)
			}
		}

		if doc.Notice != "" {
			ui.Text(doc.Notice).Style(s.FontSize(12), s.TextColor(ink), s.Background(surface), s.Radius(6), s.Padding(8)).Selectable()
		}

		if doc.ParseError != "" {
			ui.Column().Style(s.Width(s.Fill), s.Background(surface), s.Radius(6), s.Padding(8), s.Gap(6)).Children(func() {
				ui.Text(doc.ParseError).Style(s.FontSize(12), s.TextColor(s.Palette.Danger)).Selectable()
				action("sparkles", "将解析错误填入草稿", "将错误填入草稿", func() {
					if err := a.sendPreviewErrorToDraft(p, doc.RelPath, doc.ParseError); err != nil {
						st.notice = err.Error()
					} else {
						st.notice = "已将解析错误填入 AI 草稿（未自动发送）"
					}
					a.preview.bump()
				}).KeepFocus()
			})
		}

		ui.Show(func() bool {
			return doc.TruncatedText && (doc.Kind != preview.KindTable || doc.Table == nil || st.showRaw.Get())
		}, func() {
			kit.Muted(fmt.Sprintf("为保持界面流畅，已展示前 %d 行 / %s（共 %d 行）。", preview.MaxRenderLines, preview.FormatBytes(preview.MaxRenderBytes), doc.TotalLines)).Style(s.FontSize(11))
		})

		if !resultExpired {
			a.renderPreviewBody(doc, st)
		}
	})
}

func (a *workspace) renderPreviewBody(doc *preview.Document, st *sheetPreview) {
	switch doc.Kind {
	case preview.KindBinary:
		if doc.Binary != nil {
			pairs := []data.Pair{
				{Key: "文件大小", Value: preview.FormatBytes(doc.Size)},
				{Key: "检测类型", Value: doc.Binary.MIME},
				{Key: "SHA-256 前缀", Value: doc.Binary.SHA256Head},
				{Key: "起始字节", Value: doc.Binary.HexPrefix},
			}
			data.KVTable("二进制文件信息", pairs, data.KVTableOptions{Copy: "复制 %s"}).Style(s.Width(s.Fill))
		}
	case preview.KindTable:
		if doc.Table != nil {
			ui.DynamicOn(st.showRaw.Get, func(raw bool) {
				if raw {
					renderSafeCodeBlock(doc.Title, doc.Language, doc.Text)
					return
				}
				tbl := doc.Table
				cols := make([]ui.TableColumn, len(tbl.Columns))
				for j, c := range tbl.Columns {
					cols[j] = ui.TableColumn{ID: fmt.Sprintf("col%d", j), Title: c, MinWidth: 84}
				}
				indices := make([]int, len(tbl.Rows))
				for i := range indices {
					indices[i] = i
				}
				data.DataTable(doc.Title+" 表格", func() []int { return indices }, func(i int) int { return i }, cols, func(i, j int) {
					ui.Text(tbl.Rows[i][j]).Style(s.FontSize(12), s.MinWidth(0), s.NoWrap(true))
				}, data.DataTableOptions[int]{
					Height: float32(48 + min(8, len(tbl.Rows))*34),
					Empty:  "没有数据行",
				}).Style(s.Width(s.Fill))
				summary := fmt.Sprintf("共 %d 行 · %d 列", tbl.TotalRows, len(tbl.Columns))
				if tbl.TruncatedRows || tbl.TruncatedCols {
					summary += "（已按安全上限截断展示）"
				}
				kit.Muted(summary).Style(s.FontSize(11))
			})
			return
		}
		renderSafeCodeBlock(doc.Title, doc.Language, doc.Text)
	case preview.KindCode, preview.KindStaticWeb:
		renderSafeCodeBlock(doc.Title, doc.Language, doc.Text)
	case preview.KindMarkdown, preview.KindText:
		// Force a .txt display suffix for CrychicUI FilePreview so every text/markdown/env/no-ext
		// file enters previewLines reliably and never takes the image or metadata-only branch.
		displayName := doc.Title
		if !strings.HasSuffix(strings.ToLower(displayName), ".txt") && !strings.HasSuffix(strings.ToLower(displayName), ".md") {
			displayName += ".txt"
		}
		item := files.FileItem{
			ID:       doc.ID,
			Name:     displayName,
			Size:     doc.Size,
			Modified: doc.ModTime,
		}
		files.FilePreview(doc.Title+" 预览", item, doc.Text, nil, files.FilePreviewOptions{
			Height:   220,
			Empty:    "文件为空",
			FileType: "%s 文件",
		}).Style(s.Width(s.Fill))
	case preview.KindResult:
		renderSafeCodeBlock(doc.Title, "text", doc.Text)
	}
}

func renderSafeCodeBlock(title, lang, body string) {
	if strings.TrimSpace(body) == "" {
		ui.Text("（内容为空）").Style(muted, s.FontSize(12), s.Padding(8))
		return
	}
	if lang == "" {
		lang = "text"
	}
	if title == "" {
		title = lang
	}
	code.CodeBlock(lang, body, code.CodeBlockOptions{
		Title: title,
		Copy:  "复制",
	}).Style(s.Width(s.Fill))
}

func (a *workspace) previewBrowserSection(p *sheet, st *sheetPreview) {
	ui.Text("工作区文件").Style(s.FontWeight(s.Semibold), s.FontSize(13))
	rawParts := []string{"工作区"}
	displayParts := []string{"工作区"}
	if st.relDir != "" && st.relDir != "." {
		segs := strings.Split(st.relDir, "/")
		rawParts = append(rawParts, segs...)
		for _, seg := range segs {
			displayParts = append(displayParts, redactPreviewText(p, seg))
		}
	}
	at := ui.NewSignal(len(rawParts) - 1)
	ui.Watch(at.Get, func(idx, _ int) {
		nextDir := "."
		if idx > 0 && idx < len(rawParts) {
			nextDir = strings.Join(rawParts[1:idx+1], "/")
		}
		if nextDir != st.relDir {
			st.relDir = nextDir
			st.invalidateDirCache()
			a.preview.bump()
		}
	})
	files.PathBar("工作区路径", displayParts, at).Style(s.Width(s.Fill))

	listing, err, loading := a.loadDirCached(p, st)
	if loading {
		ui.Text("正在加载目录…").Style(muted, s.FontSize(12))
		return
	}
	if err != nil {
		ui.Text(redactPreviewText(p, preview.HumanMessage(err))).Style(muted, s.FontSize(12))
		return
	}
	if listing == nil || len(listing.Entries) == 0 {
		if listing != nil && listing.ScanTruncated {
			ui.Text("当前目录条目过多，首轮扫描窗口内未找到可预览文件，请直接在上方输入相对路径打开。").Style(muted, s.FontSize(12))
		} else {
			ui.Text("当前目录没有可预览的文件。").Style(muted, s.FontSize(12))
		}
		return
	}
	ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
		for _, entry := range listing.Entries {
			item := entry
			safeName := redactPreviewText(p, item.Name)
			safeRel := redactPreviewText(p, item.RelPath)
			glyph := "file-text"
			label := "预览文件 " + safeRel
			if item.Dir {
				glyph = "folder"
				label = "进入目录 " + safeRel
			}
			b := kit.Press(ui.ButtonBase().Label(label).Tooltip(safeRel).OnClick(func() {
				if item.Dir {
					st.relDir = item.RelPath
					st.invalidateDirCache()
					a.preview.bump()
					return
				}
				a.openPreviewPath(p, item.RelPath)
			}).Style(
				s.Width(s.Fill), s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(8),
				s.Radius(6), s.Padding(6, 8), s.Background(surface),
				s.Hover(s.Background(s.Palette.SurfaceHover))))
			b.Children(func() {
				ui.Icon(icon.Must(glyph)).Style(s.Width(14), s.Height(14), muted)
				ui.Text(safeName).Style(s.FontSize(12), s.Grow(1), s.MinWidth(0), s.NoWrap(true))
				if !item.Dir {
					kit.Muted(preview.FormatBytes(item.Size)).Style(s.FontSize(11), s.NoWrap(true))
				}
			})
		}
		if listing.Truncated {
			kit.Muted(fmt.Sprintf("仅展示前 %d 项，其他文件可在上方输入路径打开。", preview.MaxDirEntries)).Style(s.FontSize(11))
		} else if listing.ScanTruncated {
			kit.Muted(fmt.Sprintf("目录较大，已扫描前 %d 项，其他文件可在上方输入路径打开。", preview.MaxDirScanWindow)).Style(s.FontSize(11))
		}
	})
}

func (a *workspace) previewRecentResultsSection(p *sheet) {
	ui.DynamicOn(p.snapshot.Get, func(snap *snapshot) {
		if snap == nil || len(snap.Results) == 0 {
			return
		}
		ui.Divider()
		ui.Text("固定最近结果").Style(s.FontWeight(s.Semibold), s.FontSize(13))
		for _, res := range snap.Results[:min(len(snap.Results), 8)] {
			item := res
			desc := redactPreviewText(p, item.Description)
			b := kit.Press(ui.ButtonBase().KeepFocus().Label("预览结果 "+item.Name).Disabled(func() bool {
				return p.run.Get() != nil || p.ended.Get() || !p.live.Get()
			}).OnClick(func() {
				if a.closed.Load() || a.active() != p || !p.live.Peek() || !p.matches(snap) {
					return
				}
				a.openPreviewResult(p, item.Name, desc, snap.VM.Generation, item.Turn)
			}).Style(
				s.Width(s.Fill), s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(8),
				s.Radius(6), s.Padding(6, 8), s.Background(surface),
				s.Hover(s.Background(s.Palette.SurfaceHover))))
			b.Children(func() {
				ui.Text(item.Name).Style(s.TextColor(pink), s.Font(mono), s.FontSize(12))
				ui.Text(desc).Style(s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.FontSize(12))
			})
		}
	})
}

func previewKindLabel(k preview.Kind) string {
	switch k {
	case preview.KindTable:
		return "表格"
	case preview.KindCode:
		return "代码"
	case preview.KindMarkdown:
		return "Markdown"
	case preview.KindStaticWeb:
		return "只读源码"
	case preview.KindBinary:
		return "二进制"
	case preview.KindResult:
		return "执行结果"
	default:
		return "文本"
	}
}

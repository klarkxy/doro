package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/mode"
)

const (
	previewTabFile = "文件预览"
	previewTabDiff = "本次变更"

	maxDiffRenderLines = 400
)

type diffTargetInfo struct {
	absPath   string
	relToRoot string
	root      string
	normKey   string
	ambiguous bool
}

type cumulativeDiffBackend interface {
	ListFileDiffs() []filediff.FileDiff
	ListFileDiffMetadata() []filediff.FileDiff
	DiffAbsPath(id string) (string, bool)
}

func diffStableKey(d filediff.FileDiff) string {
	if id := strings.TrimSpace(d.ID); id != "" {
		return id
	}
	return d.Path
}

func computeFileVersion(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "v1:" + hex.EncodeToString(sum[:8]) + ":" + strconv.Itoa(len(raw))
}

func previewRelPathForTarget(root, absPath string) (string, bool) {
	root = strings.TrimSpace(root)
	absPath = strings.TrimSpace(absPath)
	if root == "" || absPath == "" {
		return "", false
	}
	resolvedRoot := evalPathResolvingParent(root)
	resolvedTarget := evalPathResolvingParent(absPath)
	rel, err := filepath.Rel(resolvedRoot, resolvedTarget)
	if err != nil || rel == "" || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func normalizeAbsPathKey(p string) string {
	clean := evalPathResolvingParent(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func (s *sheet) diffPreviewRoot() string {
	if s == nil {
		return ""
	}
	if s.ws != nil {
		if r := s.ws.previewRoot(s); r != "" {
			return r
		}
	}
	if s.boundary.PrimaryWorkDir != "" {
		return s.boundary.PrimaryWorkDir
	}
	return s.project
}

func (s *sheet) diffCandidateBaseDirs() (dirs []string, liveCWD string, cwdChanged bool) {
	if s == nil {
		return nil, "", false
	}
	if s.win != nil {
		liveCWD = strings.TrimSpace(s.win.WorkDir())
	}
	if liveCWD == "" && s.cwd != nil {
		liveCWD = strings.TrimSpace(s.cwd.Peek())
	}
	startCWD := strings.TrimSpace(s.turnStartCWD)
	if startCWD != "" && liveCWD != "" && normalizeAbsPathKey(startCWD) != normalizeAbsPathKey(liveCWD) {
		cwdChanged = true
	}
	seen := make(map[string]bool)
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		k := normalizeAbsPathKey(d)
		if seen[k] {
			return
		}
		seen[k] = true
		dirs = append(dirs, filepath.Clean(d))
	}
	add(liveCWD)
	add(startCWD)
	if s.cwd != nil {
		add(s.cwd.Peek())
	}
	add(s.diffPreviewRoot())
	add(s.project)
	add(s.boundary.PrimaryWorkDir)
	for _, wd := range s.boundary.WorkDirs {
		add(wd)
	}
	return dirs, liveCWD, cwdChanged
}

func (s *sheet) resolveDiffTarget(d filediff.FileDiff, claimed map[string]bool) diffTargetInfo {
	key := diffStableKey(d)
	root := s.diffPreviewRoot()
	if s.diffTargets != nil {
		if prev, ok := s.diffTargets[key]; ok && prev.absPath != "" && !prev.ambiguous {
			if prev.root == root && prev.normKey != "" {
				return prev
			}
			rel, _ := previewRelPathForTarget(root, prev.absPath)
			normKey := prev.normKey
			if normKey == "" {
				normKey = normalizeAbsPathKey(prev.absPath)
			}
			return diffTargetInfo{
				absPath:   prev.absPath,
				relToRoot: rel,
				root:      root,
				normKey:   normKey,
			}
		}
	}

	rawPath := strings.TrimSpace(d.Path)
	if rawPath == "" {
		return diffTargetInfo{ambiguous: true}
	}

	dirs, liveCWD, cwdChanged := s.diffCandidateBaseDirs()
	var candidates []string
	seenCand := make(map[string]bool)
	addCand := func(p string) {
		clean := filepath.Clean(p)
		if abs, err := filepath.Abs(clean); err == nil {
			clean = abs
		}
		k := normalizeAbsPathKey(clean)
		if seenCand[k] {
			return
		}
		seenCand[k] = true
		candidates = append(candidates, clean)
	}
	if filepath.IsAbs(rawPath) {
		addCand(rawPath)
	} else {
		for _, base := range dirs {
			addCand(filepath.Join(base, filepath.FromSlash(rawPath)))
		}
	}
	if len(candidates) == 0 {
		return diffTargetInfo{ambiguous: true}
	}

	pick := func(chosen string) diffTargetInfo {
		rel, _ := previewRelPathForTarget(root, chosen)
		return diffTargetInfo{
			absPath:   chosen,
			relToRoot: rel,
			root:      root,
			normKey:   normalizeAbsPathKey(chosen),
		}
	}

	if strings.EqualFold(strings.TrimSpace(d.ChangeType), "deleted") {
		var missing []string
		for _, cand := range candidates {
			if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
				if _, ok := previewRelPathForTarget(root, cand); ok || root == "" {
					missing = append(missing, cand)
				}
			}
		}
		unclaimed := filterUnclaimedPaths(missing, claimed)
		if len(unclaimed) == 1 {
			return pick(unclaimed[0])
		}
		if !cwdChanged && liveCWD != "" && !filepath.IsAbs(rawPath) {
			direct := filepath.Clean(filepath.Join(liveCWD, filepath.FromSlash(rawPath)))
			if _, err := os.Lstat(direct); errors.Is(err, os.ErrNotExist) && !claimed[normalizeAbsPathKey(direct)] {
				return pick(direct)
			}
		}
		if len(candidates) == 1 {
			return pick(candidates[0])
		}
		return diffTargetInfo{ambiguous: true}
	}

	if d.NewVersion != "" {
		var verMatches []string
		for _, cand := range candidates {
			lfi, err := os.Lstat(cand)
			if err != nil || !lfi.Mode().IsRegular() {
				continue
			}
			raw, err := os.ReadFile(cand)
			if err != nil {
				continue
			}
			if computeFileVersion(raw) == d.NewVersion {
				verMatches = append(verMatches, cand)
			}
		}
		if len(verMatches) == 1 {
			return pick(verMatches[0])
		}
		if len(verMatches) > 1 {
			unclaimed := filterUnclaimedPaths(verMatches, claimed)
			if len(unclaimed) == 1 {
				return pick(unclaimed[0])
			}
			return diffTargetInfo{ambiguous: true}
		}
	}

	// Fallback when disk file was already modified externally or NewVersion is empty.
	if !cwdChanged && liveCWD != "" && !filepath.IsAbs(rawPath) {
		direct := filepath.Clean(filepath.Join(liveCWD, filepath.FromSlash(rawPath)))
		if lfi, err := os.Lstat(direct); err == nil && lfi.Mode().IsRegular() && !claimed[normalizeAbsPathKey(direct)] {
			return pick(direct)
		}
	}
	var existing []string
	for _, cand := range candidates {
		if lfi, err := os.Lstat(cand); err == nil && lfi.Mode().IsRegular() {
			existing = append(existing, cand)
		}
	}
	unclaimed := filterUnclaimedPaths(existing, claimed)
	if len(unclaimed) == 1 {
		return pick(unclaimed[0])
	}
	return diffTargetInfo{ambiguous: true}
}

func filterUnclaimedPaths(paths []string, claimed map[string]bool) []string {
	if len(claimed) == 0 {
		return paths
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if !claimed[normalizeAbsPathKey(p)] {
			out = append(out, p)
		}
	}
	return out
}

func (s *sheet) diffDisplayPath(d filediff.FileDiff) string {
	if s != nil && s.diffTargets != nil {
		if info, ok := s.diffTargets[diffStableKey(d)]; ok && info.relToRoot != "" {
			return info.relToRoot
		}
	}
	return d.Path
}

func (s *sheet) bumpDiffRev() {
	if s != nil && s.diffRev != nil {
		s.diffRev.Update(func(n int) int { return n + 1 })
	}
}

func (s *sheet) clearFileDiffs() {
	if s == nil {
		return
	}
	if s.fileDiffs != nil {
		s.fileDiffs.Set(nil)
	}
	if s.diffTargets != nil {
		clear(s.diffTargets)
	}
	if s.diffSelectedPath != nil {
		s.diffSelectedPath.Set("")
	}
	s.bumpDiffRev()
}

// syncFileDiffsFromTracker refreshes the sheet's task-level diff panel directly
// from the authoritative cumulative Tracker.ListChanges() snapshot so displayed
// change types, unified patches, and external-drift flags always match the
// exact baseline restored by session.undo(). Returns false when the backend
// does not expose a live diff tracker (e.g. standalone/mock test backends).
func (s *sheet) syncFileDiffsFromTracker() bool {
	return s.syncFileDiffsFromTrackerMode(true)
}

// syncFileDiffsMetadataFromTracker refreshes the sheet's task-level diff panel
// from the zero-I/O Tracker.ListChangesMetadata() snapshot during streaming
// edits without stalling the UI thread on per-file disk reads.
func (s *sheet) syncFileDiffsMetadataFromTracker() bool {
	return s.syncFileDiffsFromTrackerMode(false)
}

func (s *sheet) syncFileDiffsFromTrackerMode(liveDrift bool) bool {
	if s == nil || s.fileDiffs == nil || s.backend == nil {
		return false
	}
	db, ok := s.backend.(cumulativeDiffBackend)
	if !ok {
		return false
	}
	var changes []filediff.FileDiff
	if liveDrift {
		changes = db.ListFileDiffs()
	} else {
		changes = db.ListFileDiffMetadata()
	}
	root := s.diffPreviewRoot()
	nextTargets := make(map[string]diffTargetInfo, len(changes))
	claimed := make(map[string]bool, len(changes))
	for _, d := range changes {
		k := diffStableKey(d)
		if absPath, found := db.DiffAbsPath(d.ID); found && strings.TrimSpace(absPath) != "" {
			clean := filepath.Clean(absPath)
			var info diffTargetInfo
			if prev, cached := s.diffTargets[k]; cached && !prev.ambiguous && prev.absPath == clean && prev.root == root && prev.normKey != "" {
				info = prev
			} else {
				rel, _ := previewRelPathForTarget(root, clean)
				info = diffTargetInfo{
					absPath:   clean,
					relToRoot: rel,
					root:      root,
					normKey:   normalizeAbsPathKey(clean),
				}
			}
			nextTargets[k] = info
			claimed[info.normKey] = true
			continue
		}
		info := s.resolveDiffTarget(d, claimed)
		nextTargets[k] = info
		if info.absPath != "" && !info.ambiguous {
			nk := info.normKey
			if nk == "" {
				nk = normalizeAbsPathKey(info.absPath)
			}
			claimed[nk] = true
		}
	}
	s.diffTargets = nextTargets
	s.fileDiffs.Set(changes)
	if s.diffSelectedPath != nil {
		sel := s.diffSelectedPath.Peek()
		stillPresent := false
		if sel != "" {
			for _, d := range changes {
				if diffStableKey(d) == sel {
					stillPresent = true
					break
				}
			}
		}
		if !stillPresent {
			if len(changes) > 0 {
				s.diffSelectedPath.Set(diffStableKey(changes[0]))
			} else {
				s.diffSelectedPath.Set("")
			}
		}
	}
	s.bumpDiffRev()
	return true
}

func (s *sheet) mergeFileDiffs(incoming []filediff.FileDiff) {
	if s == nil || len(incoming) == 0 || s.fileDiffs == nil {
		return
	}
	if s.diffTargets == nil {
		s.diffTargets = make(map[string]diffTargetInfo)
	}
	cur := slices.Clone(s.fileDiffs.Peek())
	byKey := make(map[string]int, len(cur))
	claimed := make(map[string]bool, len(cur))
	for i, d := range cur {
		k := diffStableKey(d)
		byKey[k] = i
		if info, ok := s.diffTargets[k]; ok && info.absPath != "" && !info.ambiguous {
			claimed[normalizeAbsPathKey(info.absPath)] = true
		}
	}
	for _, d := range incoming {
		if d.Path == "" && d.ID == "" {
			continue
		}
		k := diffStableKey(d)
		info := s.resolveDiffTarget(d, claimed)
		s.diffTargets[k] = info
		if info.absPath != "" && !info.ambiguous {
			claimed[normalizeAbsPathKey(info.absPath)] = true
		}
		if idx, ok := byKey[k]; ok {
			cur[idx] = d
		} else {
			byKey[k] = len(cur)
			cur = append(cur, d)
		}
	}
	s.fileDiffs.Set(cur)
	if s.diffSelectedPath != nil && s.diffSelectedPath.Peek() == "" && len(cur) > 0 {
		s.diffSelectedPath.Set(diffStableKey(cur[0]))
	}
	s.bumpDiffRev()
}

func (s *sheet) removeFileDiff(targetKey string) {
	if s == nil || s.fileDiffs == nil {
		return
	}
	cur := s.fileDiffs.Peek()
	next := make([]filediff.FileDiff, 0, len(cur))
	for _, d := range cur {
		if diffStableKey(d) == targetKey {
			continue
		}
		next = append(next, d)
	}
	if s.diffTargets != nil {
		delete(s.diffTargets, targetKey)
	}
	s.fileDiffs.Set(next)
	if s.diffSelectedPath != nil && s.diffSelectedPath.Peek() == targetKey {
		if len(next) > 0 {
			s.diffSelectedPath.Set(diffStableKey(next[0]))
		} else {
			s.diffSelectedPath.Set("")
		}
	}
	s.bumpDiffRev()
}

func (s *sheet) markDiffExternalDrift(targetKey string) {
	if s == nil || s.fileDiffs == nil {
		return
	}
	cur := slices.Clone(s.fileDiffs.Peek())
	changed := false
	for i := range cur {
		if diffStableKey(cur[i]) == targetKey {
			cur[i].ExternalDrift = true
			changed = true
		}
	}
	if changed {
		s.fileDiffs.Set(cur)
		s.bumpDiffRev()
	}
}

func (s *sheet) findTrackedDiff(keyOrPath string) (filediff.FileDiff, string, bool) {
	if s == nil || s.fileDiffs == nil {
		return filediff.FileDiff{}, "", false
	}
	diffs := s.fileDiffs.Peek()
	for _, d := range diffs {
		k := diffStableKey(d)
		if k == keyOrPath {
			return d, k, true
		}
	}
	// Fallback match by project-root-relative path or display path ONLY when unique.
	matchIdx := -1
	for i, d := range diffs {
		if s.diffDisplayPath(d) == keyOrPath || d.Path == keyOrPath {
			if matchIdx >= 0 {
				return filediff.FileDiff{}, "", false
			}
			matchIdx = i
		}
	}
	if matchIdx >= 0 {
		return diffs[matchIdx], diffStableKey(diffs[matchIdx]), true
	}
	return filediff.FileDiff{}, "", false
}

// openDiffPanel opens the right-hand preview pane directly on the "本次变更"
// (per-file diff & conflict-checked undo) tab without modifying the active
// prompt draft or scrolling the central document.
func (a *workspace) openDiffPanel(p *sheet, selectPath string) {
	if a.preview == nil || a.preview.panel == nil || p == nil {
		return
	}
	p.syncFileDiffsFromTracker()
	st := a.previewState(p)
	if st != nil && st.tab != nil {
		st.tab.Set(previewTabDiff)
	}
	if selectPath != "" && p.diffSelectedPath != nil {
		if _, k, ok := p.findTrackedDiff(selectPath); ok {
			p.diffSelectedPath.Set(k)
		} else {
			p.diffSelectedPath.Set(selectPath)
		}
	}
	a.openPanel(a.preview.panel)
}

// openTraceDiffPanel jumps from a trace summary or step receipt badge straight
// into the "本次变更" diff panel for selectPath without altering user drafts
// or active editor focus. When the backend has no live diff tracker (e.g.
// restored/standalone sheets), fallbackDiffs populate the view read-only.
func (a *workspace) openTraceDiffPanel(p *sheet, fallbackDiffs []filediff.FileDiff, selectPath string) {
	if a.preview == nil || a.preview.panel == nil || p == nil {
		return
	}
	p.syncFileDiffsFromTracker()
	if len(p.fileDiffs.Peek()) == 0 && len(fallbackDiffs) > 0 {
		p.mergeFileDiffs(fallbackDiffs)
	}
	st := a.previewState(p)
	if st != nil && st.tab != nil {
		st.tab.Set(previewTabDiff)
	}
	if selectPath != "" && p.diffSelectedPath != nil {
		if _, k, ok := p.findTrackedDiff(selectPath); ok {
			p.diffSelectedPath.Set(k)
		} else {
			p.diffSelectedPath.Set(selectPath)
		}
	}
	a.openPanel(a.preview.panel)
}

func diffChangeTag(changeType string) (string, s.Color) {
	switch strings.ToLower(strings.TrimSpace(changeType)) {
	case "created":
		return "A", s.Palette.Success
	case "deleted":
		return "D", s.Palette.Danger
	default:
		return "M", pink
	}
}

func preTaskGitLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "clean":
		return "git 干净"
	case "unstaged":
		return "原有未暂存变更"
	case "staged":
		return "原有已暂存变更"
	case "staged_and_unstaged":
		return "原有暂存+未暂存变更"
	case "untracked":
		return "原未跟踪"
	case "non_git":
		return "非 Git 目录"
	default:
		return ""
	}
}

// undoTrackedFile invokes `await session.undo(<canonicalAbsPath>)` against the
// active window WITHOUT touching user drafts (`p.draft`/`p.alternate`) or mode
// (`p.ai`). Resolving by stable tracker ID prevents `cd()` from undoing a
// same-named file in another directory, while keeping approval.Engine and
// ErrUndoConflict protection intact.
func (a *workspace) undoTrackedFile(p *sheet, targetKey string) {
	if a.closed.Load() || p == nil || p.state.Peek() != stateHot || p.ended.Peek() || p.backend == nil || p.win == nil {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		p.diffUndoErr.Set("正在输入法组合中，请完成后再撤销。")
		return
	}
	if p.run.Peek() != nil || p.diffUndoing.Peek() {
		p.diffUndoErr.Set("当前窗口正在执行任务，请等待完成后再撤销。")
		return
	}
	entry, resolvedKey, ok := p.findTrackedDiff(targetKey)
	if !ok {
		p.diffUndoErr.Set("未找到唯一匹配的变更记录，已拒绝撤销。")
		return
	}
	var target diffTargetInfo
	if p.diffTargets != nil {
		target = p.diffTargets[resolvedKey]
	}
	if target.ambiguous || strings.TrimSpace(target.absPath) == "" || strings.TrimSpace(entry.ID) == "" {
		p.diffUndoErr.Set("无法唯一确定该变更文件的实际路径或跟踪身份，已拒绝撤销以避免误改其他文件。")
		return
	}
	displayLabel := p.diffDisplayPath(entry)
	encodedPath, err := json.Marshal(target.absPath)
	if err != nil {
		p.diffUndoErr.Set("文件路径编码失败。")
		return
	}
	encodedID, err := json.Marshal(entry.ID)
	if err != nil {
		p.diffUndoErr.Set("变更标识编码失败。")
		return
	}
	safePath := redactPreviewText(p, displayLabel)
	p.diffUndoErr.Set("")
	p.diffUndoStatus.Set("正在撤销 " + safePath + "…")
	p.diffUndoing.Set(true)

	code := fmt.Sprintf("await session.undo(%s, %s)", string(encodedPath), string(encodedID))
	a.runNoDraftJS(p, "撤销变更", code, func(errMsg string) {
		p.diffUndoing.Set(false)
		if errMsg == "" {
			if !p.syncFileDiffsFromTracker() {
				p.removeFileDiff(resolvedKey)
			}
			p.diffUndoErr.Set("")
			p.diffUndoStatus.Set("已撤销对 " + safePath + " 的本次修改。")
			if st := a.previewState(p); st != nil && st.doc != nil && st.doc.RootDir != "" && st.doc.RelPath != "" {
				openAbs := filepath.Join(st.doc.RootDir, filepath.FromSlash(st.doc.RelPath))
				if normalizeAbsPathKey(openAbs) == normalizeAbsPathKey(target.absPath) {
					a.refreshPreview(p)
				}
			}
			return
		}
		p.diffUndoStatus.Set("")
		lower := strings.ToLower(errMsg)
		switch {
		case strings.Contains(lower, "conflict") || strings.Contains(lower, "modified externally") || strings.Contains(lower, "external") || strings.Contains(lower, "redirect") || strings.Contains(lower, "symbolic link") || strings.Contains(lower, "symlink") || strings.Contains(lower, "different tracked file"):
			if !p.syncFileDiffsFromTracker() {
				p.markDiffExternalDrift(resolvedKey)
			}
			p.diffUndoErr.Set(fmt.Sprintf("撤销受阻（外部冲突/路径重定向）：%s 在 doro 修改后被外部修改或替换，已拒绝撤销并刷新列表。", safePath))
		case strings.Contains(lower, "not modified") || strings.Contains(lower, "not tracked"):
			_ = p.syncFileDiffsFromTracker()
			p.diffUndoErr.Set(fmt.Sprintf("撤销受阻：%s 已不在当前任务的变更跟踪记录中，已刷新变更列表。", safePath))
		case strings.Contains(lower, "too large") || strings.Contains(lower, "snapshot"):
			p.diffUndoErr.Set(fmt.Sprintf("无法撤销 %s：原始文件快照超出大小上限。", safePath))
		case strings.Contains(lower, "denied") || strings.Contains(lower, "拒绝") || strings.Contains(lower, "cancel"):
			p.diffUndoErr.Set("已取消撤销 " + safePath + "。")
		default:
			p.diffUndoErr.Set("撤销失败：" + p.safeErrorMessage(errMsg))
		}
	})
}

func (a *workspace) previewTrackedDiff(p *sheet, targetKey string) {
	if a.closed.Load() || p == nil {
		return
	}
	_, resolvedKey, ok := p.findTrackedDiff(targetKey)
	if !ok {
		p.diffUndoErr.Set("未找到唯一匹配的变更记录，已拒绝预览。")
		return
	}
	var target diffTargetInfo
	if p.diffTargets != nil {
		target = p.diffTargets[resolvedKey]
	}
	if target.ambiguous || strings.TrimSpace(target.absPath) == "" {
		p.diffUndoErr.Set("无法唯一确定该变更文件的实际路径，已拒绝全文预览以避免打开错误的同名文件。")
		return
	}
	relPath, inRoot := previewRelPathForTarget(a.previewRoot(p), target.absPath)
	if !inRoot {
		p.diffUndoErr.Set("该文件不在当前授权项目根目录内，已拒绝全文预览。")
		return
	}
	p.diffUndoErr.Set("")
	if st := a.previewState(p); st != nil && st.tab != nil {
		st.tab.Set(previewTabFile)
	}
	a.openPreviewPath(p, relPath)
}

// runNoDraftJS executes a host-initiated JS command (such as per-file Undo)
// through the active sheet backend without modifying p.draft, p.alternate,
// p.ai, p.history, or p.title.
func (a *workspace) runNoDraftJS(s *sheet, caption, code string, onDone func(errMsg string)) {
	if a.closed.Load() || s.state.Peek() != stateHot || s.backend == nil || s.run.Peek() != nil || s.ended.Peek() {
		if onDone != nil {
			onDone("当前窗口不可执行撤销")
		}
		return
	}
	a.ownedWindows[s.id] = true
	s.lastActiveAt = time.Now()
	s.turnStartCWD = s.cwd.Peek()
	s.streamUnread = false
	s.lastEnd = nil
	s.suppressPromptAutoFocus = true
	s.comment = false
	s.answerDisplayed = false

	s.popTailKind("prompt")
	s.number++
	r := &row{
		id:        s.number,
		kind:      "input",
		caption:   caption,
		text:      code,
		eventID:   fmt.Sprintf("exec:%d", s.number),
		status:    traceStatusRunning,
		startedAt: time.Now(),
	}
	s.activeHumanExec = r
	s.appendRow(r)
	s.append("busy", "", "")

	ctx, cancel := context.WithCancel(context.Background())
	e := &execution{cancel: cancel, done: make(chan struct{}), stopping: ui.NewSignal(false), escalate: make(chan struct{}, 1)}
	s.run.Set(e)
	post := a.c.Post

	go func() {
		defer close(e.done)
		var target atomic.Pointer[mode.Session]
		var resolved atomic.Bool
		var interrupts sync.WaitGroup
		interrupts.Add(1)
		finished := make(chan struct{})
		go func() {
			defer interrupts.Done()
			select {
			case <-finished:
				return
			case <-ctx.Done():
			}
			timer := time.NewTimer(mode.DefaultInterruptGrace)
			defer timer.Stop()
			select {
			case <-finished:
				return
			case <-timer.C:
			case <-e.escalate:
			}
			if original := target.Load(); original != nil && resolved.CompareAndSwap(false, true) {
				_ = original.Close()
			}
		}()

		var toolErrMu sync.Mutex
		var toolErrMsg string
		emit := func(ev console.WindowEvent) error {
			if a.closed.Load() {
				return context.Canceled
			}
			if ev.Type == console.EventInput && ev.FloorDepth == 0 {
				target.Store(s.win.Session())
				return nil
			}
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.ToolResult.Error != nil {
				toolErrMu.Lock()
				toolErrMsg = ev.ToolResult.Error.Message
				toolErrMu.Unlock()
			}
			post(func() {
				if !a.closed.Load() && s.state.Peek() == stateHot && s.run.Peek() == e {
					s.consume(ev)
				}
			})
			return nil
		}

		out, err := s.backend.Submit(ctx, console.SubmitRequest{
			Code:           code,
			Classification: console.ClassifyInput(code),
		}, emit)
		resolved.Store(true)
		close(finished)
		interrupts.Wait()

		var captured *snapshot
		if !out.SessionClosed && !out.ResetPending && !out.Exit && !a.closed.Load() && ctx.Err() == nil {
			captured = takeSnapshot(ctx, s.win)
		}
		cancel()
		if a.closed.Load() {
			return
		}
		toolErrMu.Lock()
		finalErr := toolErrMsg
		toolErrMu.Unlock()
		if finalErr == "" && err != nil {
			if errors.Is(err, context.Canceled) {
				finalErr = "canceled"
			} else {
				finalErr = err.Error()
			}
		}

		post(func() {
			if a.closed.Load() {
				return
			}
			if s.state.Peek() != stateHot || s.run.Peek() != e {
				if onDone != nil {
					if finalErr != "" {
						onDone(finalErr)
					} else {
						onDone("canceled")
					}
				}
				return
			}
			s.snapshot.Set(captured)
			s.finish(out, err)
			if onDone != nil {
				onDone(finalErr)
			}
			a.persistState()
		})
	}()
}

type diffPanelKey struct {
	rev        int
	count      int
	selected   string
	status     string
	errText    string
	undoing    bool
	driftCount int
}

func (a *workspace) diffPanelView(p *sheet) {
	ui.DynamicOn(func() diffPanelKey {
		rev := 0
		if p.diffRev != nil {
			rev = p.diffRev.Get()
		}
		diffs := p.fileDiffs.Get()
		drift := 0
		for _, d := range diffs {
			if d.ExternalDrift {
				drift++
			}
		}
		return diffPanelKey{
			rev:        rev,
			count:      len(diffs),
			selected:   p.diffSelectedPath.Get(),
			status:     p.diffUndoStatus.Get(),
			errText:    p.diffUndoErr.Get(),
			undoing:    p.diffUndoing.Get(),
			driftCount: drift,
		}
	}, func(_ diffPanelKey) {
		diffs := p.fileDiffs.Peek()
		var totalAdd, totalDel int
		for _, d := range diffs {
			totalAdd += d.Additions
			totalDel += d.Deletions
		}

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(fmt.Sprintf("本次变更（%d 个文件）", len(diffs))).Style(s.FontWeight(s.Semibold), s.FontSize(13), s.Grow(1), s.MinWidth(0))
			if len(diffs) > 0 {
				ui.Text(fmt.Sprintf("+%d", totalAdd)).Style(s.Font(mono), s.FontSize(12), s.TextColor(s.Palette.Success), s.NoWrap(true))
				ui.Text(fmt.Sprintf("-%d", totalDel)).Style(s.Font(mono), s.FontSize(12), s.TextColor(s.Palette.Danger), s.NoWrap(true))
			}
		})
		ui.Text("展示当前任务内由 doro 修改的文件差异；撤销前执行冲突检查，绝不覆盖你在外部编辑的内容。").Style(muted, s.FontSize(11))

		if msg := p.diffUndoStatus.Peek(); msg != "" {
			ui.Row().Style(s.Width(s.Fill), s.Padding(8, 10), s.Radius(6), s.Background(s.Palette.Success.Alpha(0.10)), s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Icon(icon.Must("check-circle-2")).Style(s.Width(14), s.Height(14), s.TextColor(s.Palette.Success), s.Shrink(0))
				ui.Text(msg).Style(s.FontSize(12), s.TextColor(s.Palette.Success), s.Grow(1), s.MinWidth(0))
			})
		}
		if errMsg := p.diffUndoErr.Peek(); errMsg != "" {
			ui.Row().Style(s.Width(s.Fill), s.Padding(8, 10), s.Radius(6), s.Background(s.Palette.Danger.Alpha(0.10)), s.BorderWidth(1), s.BorderColor(s.Palette.Danger.Alpha(0.35)), s.Align(s.Start), s.Gap(6)).Children(func() {
				ui.Icon(icon.Must("alert-triangle")).Style(s.Width(14), s.Height(14), s.TextColor(s.Palette.Danger), s.Shrink(0))
				ui.Text(errMsg).Style(s.FontSize(12), s.TextColor(s.Palette.Danger), s.Grow(1), s.MinWidth(0))
			})
		}

		if len(diffs) == 0 {
			kit.Card().Style(s.Width(s.Fill), s.Padding(12), s.Gap(6)).Children(func() {
				ui.Text("当前任务尚无文件变更").Style(s.FontWeight(s.Semibold), s.FontSize(13))
				ui.Text("当 AI 或 JS 执行 fs.write、fs.edit 或 fs.remove 后，将在此列出每个变更文件、统一差异（Unified Diff）与逐文件撤销按钮。").Style(muted, s.FontSize(12))
			})
			return
		}

		selectedKey := p.diffSelectedPath.Peek()
		var selected *filediff.FileDiff
		for i := range diffs {
			if diffStableKey(diffs[i]) == selectedKey {
				selected = &diffs[i]
				break
			}
		}
		if selected == nil {
			selected = &diffs[0]
			selectedKey = diffStableKey(*selected)
		}

		// Changed file list.
		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			for _, item := range diffs {
				d := item
				itemKey := diffStableKey(d)
				tag, tagColor := diffChangeTag(d.ChangeType)
				safePath := redactPreviewText(p, p.diffDisplayPath(d))
				isSel := itemKey == selectedKey
				rowBtn := kit.Press(ui.ButtonBase().KeepFocus().Label("查看变更 "+safePath).Tooltip(safePath).OnClick(func() {
					p.diffSelectedPath.Set(itemKey)
					p.diffUndoErr.Set("")
				}).Style(
					s.Width(s.Fill), s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(6),
					s.Radius(6), s.Padding(6, 8),
					s.Background(surface),
					s.BorderWidth(1), s.BorderColor(func() s.Color {
						if isSel {
							return pink
						}
						return s.Palette.Border
					}),
					s.Hover(s.Background(s.Palette.SurfaceHover)),
				))
				rowBtn.Children(func() {
					ui.Text(tag).Style(s.Font(mono), s.FontSize(11), s.FontWeight(s.Semibold), s.TextColor(tagColor), s.NoWrap(true))
					ui.Text(safePath).Style(s.Font(mono), s.FontSize(12), s.Grow(1), s.MinWidth(0), s.SingleLine(true), s.Overflow(s.Clip))
					if d.ExternalDrift {
						kit.Chip("外部改动", s.Palette.Warning)
					}
					ui.Text(fmt.Sprintf("+%d/-%d", d.Additions, d.Deletions)).Style(s.Font(mono), s.FontSize(11), muted, s.NoWrap(true))
				})
			}
		})

		ui.Divider()

		// Selected file detail + unified diff + per-file Undo button.
		sel := *selected
		selKey := diffStableKey(sel)
		safeSelPath := redactPreviewText(p, p.diffDisplayPath(sel))
		kit.Card().Style(s.Width(s.Fill), s.Padding(10), s.Gap(8)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				tag, tagColor := diffChangeTag(sel.ChangeType)
				kit.Chip(tag, tagColor)
				ui.Text(safeSelPath).Style(s.Font(mono), s.FontWeight(s.Semibold), s.FontSize(12), s.Grow(1), s.MinWidth(0)).Selectable()
			})

			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(6)).Children(func() {
				ui.Text(fmt.Sprintf("+%d / -%d", sel.Additions, sel.Deletions)).Style(s.Font(mono), s.FontSize(11), muted)
				if gitLbl := preTaskGitLabel(string(sel.PreTaskGit)); gitLbl != "" {
					kit.Chip(gitLbl, quiet)
				}
				if sel.ExternalDrift {
					kit.Chip("外部已修改 · 撤销将受阻", s.Palette.Warning)
				}
			})
			if !sel.CanUndo && strings.TrimSpace(sel.UndoBlockedWhy) != "" {
				ui.Text("撤销受限："+redactPreviewText(p, sel.UndoBlockedWhy)).Style(s.FontSize(11), s.TextColor(s.Palette.Warning))
			}

			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Button(func() string {
					if p.diffUndoing.Get() {
						return "正在撤销…"
					}
					return "撤销此文件更改"
				}).KeepFocus().Disabled(func() bool {
					return p.run.Get() != nil || p.diffUndoing.Get() || p.ended.Get() || p.state.Get() != stateHot
				}).OnClick(func() {
					a.undoTrackedFile(p, selKey)
				}).Style(s.FontSize(12), s.Padding(4, 10))
				if sel.ChangeType != "deleted" {
					ui.Button("查看全文").KeepFocus().OnClick(func() {
						a.previewTrackedDiff(p, selKey)
					}).Style(s.FontSize(12), s.Padding(4, 10))
				}
			})

			if sel.Binary {
				ui.Text("二进制文件差异（不展开原始字节）。").Style(muted, s.FontSize(12), s.Padding(6, 0))
				return
			}

			rawDiff := redactPreviewText(p, strings.ReplaceAll(sel.Unified, "\x1b", "\\x1b"))
			if strings.TrimSpace(rawDiff) == "" {
				ui.Text("（无文本行差异）").Style(muted, s.FontSize(12))
				return
			}
			lines := strings.Split(strings.TrimRight(rawDiff, "\n"), "\n")
			clipped := false
			if len(lines) > maxDiffRenderLines {
				lines = lines[:maxDiffRenderLines]
				clipped = true
			}
			ui.Column().Style(s.Width(s.Fill), s.Background(surface), s.Radius(6), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Padding(6, 8), s.Gap(1)).Children(func() {
				for _, ln := range lines {
					lineText := ln
					lineStyle := []s.Attr{s.Width(s.Fill), s.Font(mono), s.FontSize(11), s.LineHeight(1.45), s.Padding(0, 4)}
					switch {
					case strings.HasPrefix(lineText, "+++") || strings.HasPrefix(lineText, "---"):
						lineStyle = append(lineStyle, muted, s.FontWeight(s.Semibold))
					case strings.HasPrefix(lineText, "@@"):
						lineStyle = append(lineStyle, s.TextColor(ink), s.Background(side), s.Radius(3))
					case strings.HasPrefix(lineText, "+"):
						lineStyle = append(lineStyle, s.TextColor(s.Palette.Success), s.Background(s.Palette.Success.Alpha(0.10)))
					case strings.HasPrefix(lineText, "-"):
						lineStyle = append(lineStyle, s.TextColor(s.Palette.Danger), s.Background(s.Palette.Danger.Alpha(0.10)))
					}
					ui.Text(lineText).Style(lineStyle...).Selectable()
				}
			})
			if sel.Truncated || clipped {
				kit.Muted("差异已按安全上限截断展示。").Style(s.FontSize(11))
			}
		})
	})
}

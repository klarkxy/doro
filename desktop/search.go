package main

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/desktop/internal/plugins"
)

type appSearchHit struct {
	PluginID    string
	Title       string
	Subtitle    string
	Glyph       string
	OpenManager bool
	Plugin      *plugins.Plugin
	View        *plugins.ViewSpec
}

func matchManagedApp(m *plugins.ManagedPlugin, needle string) bool {
	matched, _ := matchManagedAppView(m, needle)
	return matched
}

func matchManagedAppView(m *plugins.ManagedPlugin, needle string) (bool, *plugins.ViewSpec) {
	if m == nil || m.Plugin == nil || needle == "" {
		return false, nil
	}
	pl := m.Plugin
	if pl.Manifest.Doro != nil {
		for i := range pl.Manifest.Doro.SidebarViews {
			v := pl.Manifest.Doro.SidebarViews[i]
			if strings.Contains(strings.ToLower(v.Title), needle) ||
				strings.Contains(strings.ToLower(v.Summary), needle) {
				return true, &v
			}
		}
	}
	if strings.Contains(strings.ToLower(pl.ID), needle) ||
		strings.Contains(strings.ToLower(pl.Manifest.Name), needle) ||
		strings.Contains(strings.ToLower(pl.Manifest.Title()), needle) ||
		strings.Contains(strings.ToLower(pl.Manifest.Description), needle) {
		return true, nil
	}
	return false, nil
}

func isAppManagerQuery(needle string) bool {
	switch needle {
	case "app", "apps", "app 管理", "app管理", "管理 app", "管理app", "插件", "插件管理", "插件 管理":
		return true
	}
	return strings.HasPrefix(needle, "app ") || strings.HasPrefix(needle, "插件")
}

// searchApps returns matching APP manager / extension entries for the sidebar search box.
// It never mutates plugin state, never exposes invalid/isolated diagnostics, and preserves
// searchWindows semantics separately.
func (a *workspace) searchApps(query string) []appSearchHit {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" || a.plugins == nil || a.plugins.manager == nil {
		return nil
	}
	var hits []appSearchHit
	// Support both "APP" and legacy "插件" search terms for smooth discoverability.
	if isAppManagerQuery(needle) {
		hits = append(hits, appSearchHit{
			PluginID:    "doro.plugins",
			Title:       "APP",
			Subtitle:    "管理已识别与已卸载的 APP",
			Glyph:       "blocks",
			OpenManager: true,
		})
	}
	for _, m := range a.plugins.manager.Managed() {
		if m == nil || m.Plugin == nil {
			continue
		}
		matched, matchedView := matchManagedAppView(m, needle)
		if !matched {
			continue
		}
		pl := m.Plugin
		glyph := "blocks"
		var view *plugins.ViewSpec
		if m.Enabled && !m.Unloaded && pl.HasSidebarViews() {
			if matchedView != nil {
				v := *matchedView
				view = &v
			} else {
				v := pl.Manifest.Doro.SidebarViews[0]
				view = &v
			}
			if view.Icon != "" && plugins.AllowedIcons[view.Icon] {
				glyph = view.Icon
			}
		}
		subtitle := "已启用"
		switch {
		case m.Unloaded:
			subtitle = "已卸载"
		case !m.Enabled:
			subtitle = "已停用"
		case view != nil:
			subtitle = "侧栏: " + view.Title
		}
		hits = append(hits, appSearchHit{
			PluginID: pl.ID,
			Title:    pl.Manifest.Title(),
			Subtitle: subtitle,
			Glyph:    glyph,
			Plugin:   pl,
			View:     view,
		})
	}
	return hits
}

const (
	searchScopeProject = "当前项目"
	searchScopeAll     = "全部项目"
)

type searchHit struct {
	WindowID     string
	ProjectID    string
	ProjectLabel string
	Title        string
	State        windowState
	MatchField   string
	Snippet      string
	Score        int
	LastActiveAt time.Time
	Running      bool
	Waiting      bool
	Unread       int
}

// searchWindows searches windows within either the active project or all
// authorized projects. It never reads or returns sessions outside the
// workspace's authorized project registry, and binds every result to the
// window's stable ID along with its disambiguated project source label.
func (a *workspace) searchWindows(query, scope string) []searchHit {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return nil
	}
	authorized := a.authorizedProjectSet()
	labels := disambiguateProjectLabels(a.projects.Peek())
	activeProj := a.selectedProject.Peek()
	if activeProj == "" {
		if cur := a.activeOrNil(); cur != nil {
			activeProj = cur.projectID
		}
	}

	var hits []searchHit
	for _, s := range a.sheets.Peek() {
		if _, ok := authorized[s.projectID]; !ok {
			continue
		}
		if scope != searchScopeAll && activeProj != "" && s.projectID != activeProj {
			continue
		}
		projLabel := labels[s.projectID]
		if projLabel == "" {
			projLabel = s.project
		}
		title := s.title.Peek()
		score, field, snippet := matchSheet(s, title, projLabel, needle)
		if score == 0 {
			continue
		}
		if s.projectID == activeProj {
			score += 5
		}
		hits = append(hits, searchHit{
			WindowID:     s.id,
			ProjectID:    s.projectID,
			ProjectLabel: projLabel,
			Title:        title,
			State:        s.state.Peek(),
			MatchField:   field,
			Snippet:      snippet,
			Score:        score,
			LastActiveAt: s.lastActiveAt,
			Running:      s.run.Peek() != nil,
			Waiting:      s.waiting.Peek() != nil,
			Unread:       s.unread.Peek(),
		})
	}

	slices.SortFunc(hits, func(x, y searchHit) int {
		if c := cmp.Compare(y.Score, x.Score); c != 0 {
			return c
		}
		if !x.LastActiveAt.Equal(y.LastActiveAt) {
			if x.LastActiveAt.After(y.LastActiveAt) {
				return -1
			}
			return 1
		}
		return cmp.Compare(x.WindowID, y.WindowID)
	})
	return hits
}

var normalizeSearchRowText = func(text string) string {
	return sanitizeTitle(text, 0)
}

func (s *sheet) rowSearchText(r *row) (clean, lower string) {
	if r == nil {
		return "", ""
	}
	rev := s.redactRev
	if r.live == nil {
		if r.searchCache.valid && r.searchCache.redactRev == rev {
			return r.searchCache.clean, r.searchCache.lower
		}
		text := r.text
		if s.redact != nil {
			text = s.redact(text)
		}
		clean = normalizeSearchRowText(text)
		lower = strings.ToLower(clean)
		r.searchCache = rowSearchCache{
			valid:     true,
			frozen:    true,
			redactRev: rev,
			clean:     clean,
			lower:     lower,
		}
		return clean, lower
	}

	if r.searchCache.valid && r.searchCache.redactRev == rev && r.searchCache.frozen {
		return r.searchCache.clean, r.searchCache.lower
	}

	raw := r.live.Peek()
	if r.searchCache.valid && r.searchCache.redactRev == rev && raw == r.searchCache.liveSnap {
		if r.done != nil && r.done.Peek() {
			r.searchCache.frozen = true
		}
		return r.searchCache.clean, r.searchCache.lower
	}

	text := raw
	if s.redact != nil {
		text = s.redact(text)
	}
	clean = normalizeSearchRowText(text)
	lower = strings.ToLower(clean)
	r.searchCache = rowSearchCache{
		valid:     true,
		frozen:    r.done != nil && r.done.Peek(),
		redactRev: rev,
		liveSnap:  raw,
		clean:     clean,
		lower:     lower,
	}
	return clean, lower
}

func matchSheet(s *sheet, title, projLabel, needle string) (score int, field, snippet string) {
	lowerTitle := strings.ToLower(strings.TrimSpace(title))
	switch {
	case lowerTitle == needle:
		return 120, "标题", title
	case strings.HasPrefix(lowerTitle, needle):
		return 100, "标题", title
	case strings.Contains(lowerTitle, needle):
		return 85, "标题", title
	}

	// Search live rows ONLY for HOT windows with valid boundaries (redacted so
	// sensitive values never leak into snippets). Closed and boundary-mismatched
	// windows must not expose prior content in search results.
	if s.state.Peek() == stateHot && !s.boundaryChanged.Peek() {
		rows := s.rows.Peek()
		for i := len(rows) - 1; i >= 0; i-- {
			r := rows[i]
			if r == nil || r.kind == "prompt" || r.kind == "busy" {
				continue
			}
			clean, lower := s.rowSearchText(r)
			if sn := matchNormalizedSnippet(clean, lower, needle); sn != "" {
				return 60, "内容", sn
			}
		}
	}

	// For compatible archived windows, search redacted archived result summaries,
	// safe history metadata (participant/status), and sanitized binding names.
	// Raw unredacted code is excluded so inline secrets never leak before reopen.
	if s.state.Peek() == stateArchived && !s.boundaryChanged.Peek() {
		for i := len(s.archivedHistory) - 1; i >= 0; i-- {
			rec := s.archivedHistory[i]
			if sn := matchSnippet(rec.ResultSummary, needle); sn != "" {
				return 52, "历史", sn
			}
			meta := strings.TrimSpace(rec.Participant + " " + string(rec.Status))
			if sn := matchSnippet(meta, needle); sn != "" {
				return 48, "历史", sn
			}
		}
		for _, b := range s.archivedBindings {
			if strings.Contains(strings.ToLower(b.Name), needle) {
				return 45, "绑定", b.Name + " (" + b.Type + ")"
			}
		}
	}

	// Search project label / directory.
	if strings.Contains(strings.ToLower(projLabel), needle) || strings.Contains(strings.ToLower(s.project), needle) {
		return 30, "项目", projLabel
	}
	return 0, "", ""
}

func matchSnippet(text, needle string) string {
	if text == "" || needle == "" {
		return ""
	}
	clean := normalizeSearchRowText(text)
	if clean == "" {
		return ""
	}
	return matchNormalizedSnippet(clean, strings.ToLower(clean), needle)
}

func matchNormalizedSnippet(clean, lowerClean, needle string) string {
	if clean == "" || lowerClean == "" || needle == "" {
		return ""
	}
	if !strings.Contains(lowerClean, needle) {
		return ""
	}
	// Map each rune index in clean to its lowercased expansion so case folding
	// that changes UTF-8 byte length (e.g. 'İ', 'K') never indexes out of bounds.
	cleanRunes := []rune(clean)
	lowerRunes := make([]rune, 0, len(cleanRunes))
	origIdx := make([]int, 0, len(cleanRunes))
	for i, r := range cleanRunes {
		for _, lr := range strings.ToLower(string(r)) {
			lowerRunes = append(lowerRunes, lr)
			origIdx = append(origIdx, i)
		}
	}
	needleRunes := []rune(needle)
	pos := indexRunes(lowerRunes, needleRunes)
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

func indexRunes(haystack, needle []rune) int {
	if len(needle) == 0 {
		return 0
	}
	if len(needle) > len(haystack) {
		return -1
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		if slices.Equal(haystack[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

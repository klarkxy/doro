package main

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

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

	// Search live rows (redacted so sensitive values never leak into snippets).
	rows := s.rows.Peek()
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		if r == nil || r.kind == "prompt" || r.kind == "busy" {
			continue
		}
		text := r.text
		if r.live != nil {
			text = r.live.Peek()
		}
		if s.redact != nil {
			text = s.redact(text)
		}
		if sn := matchSnippet(text, needle); sn != "" {
			return 60, "内容", sn
		}
	}

	// Never search archived history or bindings belonging to a mismatched
	// capability boundary.
	if !s.boundaryChanged.Peek() {
		// Search archived history (code & result summaries).
		for i := len(s.archivedHistory) - 1; i >= 0; i-- {
			rec := s.archivedHistory[i]
			if sn := matchSnippet(rec.Code, needle); sn != "" {
				return 55, "历史", sn
			}
			if sn := matchSnippet(rec.ResultSummary, needle); sn != "" {
				return 50, "历史", sn
			}
		}

		// Search archived binding names.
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
	if text == "" {
		return ""
	}
	clean := sanitizeTitle(text, 0)
	lower := strings.ToLower(clean)
	idx := strings.Index(lower, needle)
	if idx < 0 {
		return ""
	}
	start := max(0, idx-18)
	for start > 0 && (clean[start]&0xc0) == 0x80 {
		start--
	}
	snippet := clean[start:]
	if start > 0 {
		snippet = "…" + snippet
	}
	return truncateTitleUTF8(snippet, 72)
}

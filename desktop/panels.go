package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/egoist/mygo/ui"
)

// Only trusted desktop code supplies a render function. A plugin will
// contribute a validated description, never an executable Go callback.
type panel struct {
	id, title, glyph string
	render           func()
}

// Register and remove on the UI thread. Switching panels disposes the old
// subtree through DynamicOn. An old remover can't remove a new registration.
func (a *workspace) registerPanel(p *panel) (func(), error) {
	if p == nil || strings.TrimSpace(p.id) == "" || strings.TrimSpace(p.title) == "" || p.render == nil || !slices.Contains(icon.Names(), p.glyph) {
		return nil, fmt.Errorf("invalid panel")
	}
	for _, v := range a.panels.Peek() {
		if v.id == p.id {
			return nil, fmt.Errorf("duplicate view %s", p.id)
		}
	}
	a.panels.Set(append(slices.Clone(a.panels.Peek()), p))
	removed := false
	return func() {
		if removed {
			return
		}
		removed = true
		if a.panel.Peek() == p {
			a.panel.Set(nil)
		}
		// Disposing the old view can itself unregister more views.
		list := a.panels.Peek()
		i := slices.Index(list, p)
		if i < 0 {
			return
		}
		a.panels.Set(slices.Delete(slices.Clone(list), i, i+1))
	}, nil
}

func (a *workspace) openPanel(p *panel) {
	a.panel.Set(p)
	if a.narrow() {
		a.drawer.Set(false)
		a.inspector.Set(true)
	} else {
		a.right.Set(true)
	}
}

func (a *workspace) closePanel(p *panel) {
	if a.panel.Peek() != p {
		return
	}
	a.panel.Set(nil)
	if a.narrow() {
		a.inspector.Set(false)
	} else {
		a.right.Set(false)
	}
	if a.c != nil && !a.closed.Load() {
		a.c.Post(a.focus)
	}
}

func (a *workspace) panelButtons() {
	ui.For(a.panels, func(p *panel) string { return p.id }, func(p *panel) {
		action(p.glyph, p.title, "", func() {
			if a.panel.Peek() == p {
				a.toggleRight()
				return
			}
			a.openPanel(p)
		})
	})
	if a.preview != nil && a.preview.panel != nil {
		action(a.preview.panel.glyph, a.preview.panel.title, "", a.openPreview)
	}
	if sp := a.subagentPanel(); sp != nil {
		action(sp.glyph, sp.title, "", a.openSubagentsPanel).Tooltip("独立子任务视图")
	}
	if a.plugins != nil && a.plugins.panel != nil {
		action(a.plugins.panel.glyph, a.plugins.panel.title, "", a.openPlugins).Tooltip("APP（Ctrl + Shift + X）")
	}
}

func (a *workspace) showDetails() {
	if a.panel.Peek() != nil {
		a.panel.Set(nil)
		if a.narrow() {
			a.drawer.Set(false)
			a.inspector.Set(true)
		} else {
			a.right.Set(true)
		}
		return
	}
	a.toggleRight()
}

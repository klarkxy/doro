package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"

	"github.com/klarkxy/doro/assets/brand"
)

const mono = "Cascadia Mono, Consolas, monospace"

var (
	full       = s.Of(s.Width(s.Fill), s.Height(s.Fill))
	flex       = s.Of(s.Grow(1), s.MinHeight(0), s.MinWidth(0))
	muted      = s.TextColor(s.Palette.TextMuted)
	side       = s.LightDark(s.Hex("#F7F5F7"), s.Hex("#211E24"))
	ink        = s.LightDark(s.Hex("#691040"), s.Hex("#FE93BC"))
	quiet      = s.LightDark(s.Hex("#735C6C"), s.Hex("#BEAFBA"))
	pink       = s.LightDark(s.Hex("#AF235C"), s.Hex("#FE93BC"))
	surface    = s.LightDark(s.Hex("#FFFFFF"), s.Hex("#19171C"))
	whaleLight = ui.MustParseSVG(brand.Light)
	whaleDark  = ui.MustParseSVG(brand.Dark)
)

func action(glyph, label, text string, click func()) ui.Element {
	b := kit.Press(ui.ButtonBase().Label(label).Tooltip(label).OnClick(click).Style(
		s.Direction(s.Horizontal), s.Align(s.Center), s.Justify(s.Center),
		s.Radius(7), s.Gap(7), s.Padding(6, 8), s.MinHeight(30),
		s.Hover(s.Background(s.Palette.SurfaceHover)),
		s.Pressed(s.Background(s.Palette.SurfacePressed))))
	b.Children(func() {
		ui.Icon(icon.Must(glyph)).Style(s.Width(16), s.Height(16))
		if text != "" {
			ui.Text(text).Style(s.FontSize(13), s.NoWrap(true))
		}
	})
	return b
}

func (a *workspace) narrow() bool {
	return a.c.Size().Get().Width < 840
}
func (a *workspace) isSearchFocused() bool {
	return (a.searchFieldWide.Valid() && a.searchFieldWide.Focused()) ||
		(a.searchFieldNarrow.Valid() && a.searchFieldNarrow.Focused())
}

func (a *workspace) focus() {
	page := a.activeOrNil()
	if page == nil || a.closed.Load() || a.picker.Peek() || a.drawer.Peek() || a.inspector.Peek() || a.addProjectOpen.Peek() || a.renameOpen.Peek() || a.onboardingOpen.Peek() || a.isSearchFocused() {
		return
	}
	if page.state.Peek() != stateHot {
		return
	}
	if v := page.waiting.Peek(); v != nil && (v.question != nil || v.secretPrompt != nil || v.viewPrompt != nil) && v.field.Valid() {
		v.field.Focus(ui.FocusOptions{PreventScroll: true})
		return
	}
	if page.field.Valid() {
		page.field.Focus(ui.FocusOptions{PreventScroll: true})
	}
}
func flip(x *ui.Signal[bool]) { x.Set(!x.Peek()) }
func (a *workspace) toggleLeft() {
	if a.narrow() {
		a.inspector.Set(false)
		flip(a.drawer)
	} else {
		flip(a.left)
	}
	if !a.drawer.Peek() {
		a.focus()
	}
}
func (a *workspace) toggleRight() {
	if a.narrow() {
		a.drawer.Set(false)
		flip(a.inspector)
	} else {
		flip(a.right)
	}
	if !a.inspector.Peek() {
		a.focus()
	}
}
func (a *workspace) openWindow() {
	if err := a.addSheet(); err != nil {
		a.errorText.Set(err.Error())
		return
	}
	a.errorText.Set("")
}
func (a *workspace) view() {
	a.c = ui.Current()
	a.c.SetThemes(ui.LightTheme().WithAccent(pink), ui.DarkTheme().WithAccent(pink))
	ui.Effect(func() { a.c.SetZoom(a.zoom.Get()) })
	ui.Watch(a.narrow, func(_, _ bool) { a.drawer.Set(false); a.inspector.Set(false) })
	ui.Watch(a.current.Get, func(id, _ string) {
		a.drawer.Set(false)
		a.picker.Set(false)
		if cur := a.sheetByID(id); cur != nil {
			cur.unread.Set(0)
			cur.streamUnread = false
			if cur.projectID != "" {
				a.selectedProject.Set(cur.projectID)
			}
			cur.refreshStatus()
		}
		a.c.Post(a.focus)
	})
	// Timers in an idle VM may change cwd or the model between submissions.
	// Sample only the visible sheet. No JS evaluation, no background worker.
	var stop func()
	var refresh func()
	refresh = func() {
		if a.closed.Load() {
			return
		}
		a.active().refreshStatus()
		stop = a.c.After(500*time.Millisecond, refresh)
	}
	stop = a.c.After(500*time.Millisecond, refresh)
	ui.OnCleanup(func() { stop() })
	once := func(key ui.Key, fn func()) {
		ui.Shortcut(ui.Cmd, key, func() {
			if !a.c.ShortcutRepeated() {
				fn()
			}
		})
	}
	once(ui.KeyB, a.toggleLeft)
	once(ui.KeyN, a.openWindow)
	once(ui.KeyK, a.focusSearch)
	once(ui.KeyI, a.showDetails)
	once(ui.KeyJ, a.openInspector)
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyX, func() {
		if !a.c.ShortcutRepeated() {
			a.openPlugins()
		}
	})
	once(ui.KeyE, func() { a.jumpToFailedStep(a.active(), "") })
	ui.Shortcut(ui.Cmd, ui.KeyEnd, a.bottom)
	once(ui.KeyC, func() {
		if cur := a.activeOrNil(); cur != nil {
			cur.stop()
		}
	})
	ui.Shortcut(0, ui.KeyEscape, func() {
		a.drawer.Set(false)
		a.inspector.Set(false)
		a.focus()
	})
	ui.Column().Style(full, s.Background(surface)).Children(func() {
		outer := ui.Split(a.leftWidth, func() { a.sidebar(false) }, func() {
			ui.Split(a.rightWidth, a.mainPane, func() { a.rightPane(false) }).Second().Reset(304).Limits(ui.SplitLimits{FirstMin: 300, SecondMin: 200, SecondMax: 500}).
				Collapsed(func() bool { return a.narrow() || !a.right.Get() }).Style(full)
		}).Reset(244).Collapsed(func() bool { return a.narrow() || !a.left.Get() })
		outer.Style(full)
		ui.Effect(func() {
			remaining := float32(300)
			if a.right.Get() {
				remaining += 201
			}
			outer.Limits(ui.SplitLimits{FirstMin: 168, FirstMax: 420, SecondMin: remaining})
		})
	})
	// MyGo's mobile drawer reads the layout direction once at mount.
	ui.Untrack(func() struct{} {
		mobile.Drawer(a.drawer, mobile.DrawerOptions{Width: 266}, func() { a.restoreDrawerFocus(); a.sidebar(true) })
		mobile.Drawer(a.inspector, mobile.DrawerOptions{Width: 300, End: true}, func() { a.restoreDrawerFocus(); a.rightPane(true) })
		return struct{}{}
	})
	a.dialogs()
	if a.autoOfferOnboarding && !a.onboardingDismissed && !a.onboardingOpen.Peek() {
		if cur := a.activeOrNil(); cur != nil && cur.state.Peek() == stateHot && cur.model.Peek() == "" && cur.modelState.Peek() == modelStateMissing {
			a.c.Post(func() {
				if !a.closed.Load() && !a.onboardingDismissed && !a.onboardingOpen.Peek() {
					a.openOnboardingDialog()
				}
			})
		}
	}
}

func (a *workspace) focusSearch() {
	if a.narrow() {
		a.inspector.Set(false)
		a.drawer.Set(true)
	} else {
		a.left.Set(true)
	}
	a.c.Post(func() {
		if a.closed.Load() {
			return
		}
		target := a.searchFieldWide
		if a.narrow() {
			target = a.searchFieldNarrow
		}
		if target.Valid() {
			target.Focus(ui.FocusOptions{PreventScroll: true})
		}
	})
}

func (a *workspace) restoreDrawerFocus() {
	ui.OnCleanup(func() {
		if a.closed.Load() {
			return
		}
		a.c.Post(func() {
			if !a.closed.Load() && !a.drawer.Peek() && !a.inspector.Peek() {
				a.focus()
			}
		})
	})
}

func (a *workspace) mainPane() {
	ui.Column().Style(full, s.Background(surface)).Children(func() {
		ui.Row().Style(s.Height(54), s.Padding(0, 14), s.Gap(7), s.Align(s.Center)).Children(func() {
			action("panel-left", "项目导航", "", a.toggleLeft)
			ui.Text(func() string { return a.active().title.Get() }).Style(s.FontWeight(s.Semibold), s.FontSize(14), s.SingleLine(true), s.Overflow(s.Clip), s.MinWidth(0), s.MaxWidth(240))
			ui.DynamicOn(func() windowState { return a.active().state.Get() }, func(st windowState) {
				switch st {
				case stateArchived:
					kit.Chip("已归档", ink)
				case stateClosed:
					kit.Chip("已关闭", quiet)
				}
			})
			action("pencil", "重命名窗口", "", func() { a.openRenameDialog(a.active().id) })
			ui.Spacer()
			ui.Show(func() bool { return a.active().run.Get() != nil }, func() {
				action("circle-stop", "停止执行", "停止", func() { a.active().stop() }).Style(s.TextColor(s.Palette.Danger))
			})
			ui.Show(func() bool {
				cur := a.active()
				return cur.state.Get() == stateHot && a.failedCount(cur) > 0
			}, func() {
				action("alert-circle", "定位失败步骤", "失败步骤", func() {
					a.jumpToFailedStep(a.active(), "")
				}).KeepFocus().Style(s.TextColor(s.Palette.Danger))
			})
			ui.Show(func() bool {
				cur := a.active()
				return cur.state.Get() == stateHot && cur.run.Get() == nil && !cur.ended.Get()
			}, func() {
				action("archive", "归档窗口", "", func() {
					if err := a.archiveSheet(a.active().id); err != nil {
						a.errorText.Set(err.Error())
						return
					}
					a.errorText.Set("")
				})
			})
			ui.Show(func() bool { return a.active().state.Get() != stateClosed }, func() {
				action("archive-x", "关闭窗口", "", func() {
					if err := a.closeSheet(a.active().id); err != nil {
						a.errorText.Set(err.Error())
						return
					}
					a.errorText.Set("")
				})
			})
			ui.Show(func() bool {
				cur := a.active()
				return cur.state.Get() == stateHot && len(cur.fileDiffs.Get()) > 0
			}, func() {
				action("git-compare", "查看本次变更", "变更", func() {
					a.openDiffPanel(a.active(), "")
				}).KeepFocus().Style(s.TextColor(pink))
			})
			a.modelButton()
			action("arrow-down-to-line", "返回末尾", "", a.bottom)
			a.panelButtons()
			action("panel-right", "窗口详情", "", a.showDetails)
		})
		// Compact project context, AGENTS.md status, and effective HostCaps/approval strip.
		ui.Row().Unselectable().Style(s.Padding(4, 14), s.Align(s.Center), s.Gap(10), s.Background(side)).Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
				ui.Icon(icon.Must("folder")).Style(s.Width(12), s.Height(12), muted)
				ui.Text(func() string {
					cur := a.active()
					return a.projectLabelReactive(cur.projectID)
				}).Tooltip(func() string { return a.active().cwd.Get() }).Style(s.FontSize(11), s.FontWeight(s.Semibold), s.NoWrap(true))
			})
			ui.Text("·").Style(muted, s.FontSize(11))
			ui.Text(func() string {
				if sum := a.active().projectCtxSummary.Get(); sum != "" {
					return sum
				}
				return "无 AGENTS.md"
			}).Style(muted, s.FontSize(11), s.NoWrap(true))
			ui.Text("·").Style(muted, s.FontSize(11))
			ui.Text(func() string {
				cur := a.active()
				summary := cur.boundary.summary()
				if appr := cur.approvalSummary.Get(); appr != "" && !strings.Contains(summary, appr) {
					summary += " · " + appr
				}
				return summary
			}).Style(muted, s.FontSize(11), s.Grow(1), s.MinWidth(0), s.SingleLine(true), s.Overflow(s.Clip))
		})
		ui.Divider()
		a.onboardingBanner()
		a.modelErrorBanner()
		ui.Show(func() bool { return a.errorText.Get() != "" }, func() {
			ui.Row().Style(s.Padding(6, 14), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text(a.errorText).Style(s.TextColor(s.Palette.Danger), s.Grow(1), s.MinWidth(0))
				action("x", "关闭错误提示", "", func() { a.errorText.Set("") })
			})
		})
		// Keep each virtual list mounted while HOT. Hiding a sheet preserves its
		// exact pixel offset, even in the middle of a long log entry.
		ui.For(a.sheets, func(p *sheet) string { return p.id }, func(p *sheet) {
			ui.DynamicOn(p.state.Get, func(st windowState) {
				switch st {
				case stateArchived:
					a.archivedView(p)
				case stateClosed:
					a.closedView(p)
				default:
					a.document(p)
				}
			})
		})
	})
}
func (a *workspace) bottom() {
	page := a.active()
	if page.list != nil {
		page.list.ScrollToEnd()
	}
	a.c.Post(func() {
		if a.closed.Load() {
			return
		}
		if page.state.Peek() != stateHot || a.picker.Peek() || a.drawer.Peek() || a.inspector.Peek() || a.addProjectOpen.Peek() || a.renameOpen.Peek() || a.onboardingOpen.Peek() {
			return
		}
		if v := page.waiting.Peek(); v != nil && (v.question != nil || v.secretPrompt != nil || v.viewPrompt != nil) && v.field.Valid() {
			v.field.Focus(ui.FocusOptions{PreventScroll: true})
			return
		}
		if page.field.Valid() {
			page.field.Focus(ui.FocusOptions{PreventScroll: true})
		}
	})
}

func (a *workspace) rightPane(drawer bool) {
	ui.Column().Style(full, s.Background(side)).Children(func() {
		ui.Row().Style(s.Height(54), s.Padding(0, 15)).Children(func() {
			ui.Text(func() string {
				if p := a.panel.Get(); p != nil {
					return p.title
				}
				return "窗口详情"
			}).Style(s.FontWeight(s.Semibold))
			ui.Spacer()
			action("x", "关闭详情", "", a.toggleRight)
		})
		ui.Divider()
		ui.DynamicOn(a.panel.Get, func(p *panel) {
			if p != nil {
				ui.Show(func() bool {
					if drawer {
						return a.narrow() && a.inspector.Get()
					}
					return !a.narrow() && a.right.Get()
				}, p.render)
				return
			}
			a.details()
		})
	})
}

func (a *workspace) details() {
	ui.ScrollView().Style(flex, s.Padding(16), s.Gap(14)).Children(func() {
		ui.Text("工作目录").Style(muted, s.FontSize(12))
		ui.Text(func() string { return a.active().cwd.Get() }).Selectable()
		ui.Text(func() string {
			page := a.active()
			page.rows.Get()
			return fmt.Sprintf("状态 %s · VM %d · 已提交 %d 次", windowStateLabel(page.state.Get()), page.generation.Get(), page.turnCount())
		}).Style(muted)
		ui.Text(func() string { return "能力边界：" + a.active().boundary.summary() }).Style(muted, s.FontSize(12))
		ui.Text(func() string {
			cur := a.active()
			ctxSum := cur.projectCtxSummary.Get()
			if ctxSum == "" {
				ctxSum = "无 AGENTS.md"
			}
			appr := cur.approvalSummary.Get()
			if appr == "" {
				appr = "标准模式"
			}
			return fmt.Sprintf("项目规则：%s · 审批策略：%s", ctxSum, appr)
		}).Style(muted, s.FontSize(12))
		ui.Row().Style(s.Gap(8)).Children(func() {
			ui.Button("模型与提供商设置…").OnClick(a.openOnboardingDialog).Style(s.FontSize(12), s.Padding(4, 10))
			ui.Show(func() bool { return len(a.active().fileDiffs.Get()) > 0 }, func() {
				ui.Button(func() string { return fmt.Sprintf("本次变更 (%d)", len(a.active().fileDiffs.Get())) }).OnClick(func() {
					a.openDiffPanel(a.active(), "")
				}).Style(s.FontSize(12), s.Padding(4, 10))
			})
		})
		ui.Divider()
		stepper := func(label string, value func() string, update func(int)) {
			ui.Row().Style(s.Gap(6)).Children(func() {
				ui.Text(label)
				ui.Spacer()
				action("minus", "减小"+label, "", func() { update(-1) })
				ui.Text(value).Style(s.Font(mono), s.FontSize(13))
				action("plus", "增大"+label, "", func() { update(1) })
			})
		}
		stepper("界面缩放", func() string { return fmt.Sprintf("%.0f%%", a.zoom.Get()*100) }, func(delta int) {
			a.zoom.Set(min(1.4, max(.8, a.zoom.Peek()+.1*float32(delta))))
		})
		stepper("代码字号", func() string { return fmt.Sprint(a.font.Get()) }, func(delta int) {
			a.font.Set(min(24, max(12, a.font.Peek()+delta)))
		})
		action("rotate-ccw", "恢复默认布局", "恢复默认布局", func() {
			a.leftWidth.Set(244)
			a.rightWidth.Set(304)
			a.zoom.Set(1)
			a.font.Set(15)
			a.left.Set(true)
			a.right.Set(false)
			a.inspector.Set(false)
			a.drawer.Set(false)
			a.focus()
		})
		ui.Divider()
		ui.Text("快捷键").Style(muted, s.FontSize(12))
		for _, pair := range [][2]string{{"运行", "Ctrl + Enter"}, {"换行", "Shift + Enter"}, {"切换 AI / JS", "Ctrl + /"}, {"停止", "Ctrl + C"}, {"历史", "↑  ↓"}, {"新建窗口", "Ctrl + N"}, {"搜索窗口", "Ctrl + K"}, {"项目导航", "Ctrl + B"}, {"窗口详情", "Ctrl + I"}, {"变量与结果", "Ctrl + J"}, {"APP", "Ctrl + Shift + X"}} {
			ui.Row().Children(func() { ui.Text(pair[0]); ui.Spacer(); ui.Text(pair[1]).Style(muted, s.Font(mono), s.FontSize(12)) })
		}
	})
}

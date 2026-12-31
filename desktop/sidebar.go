package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/filedialog"
)

// The sidebar composes CrychicUI navigation/kit primitives with keyed MyGo
// lists bound strictly to stable project and window IDs. CrychicUI's
// desktop.SourceList panics on duplicate window/group titles and whenever a
// search filter hides the active window, so the row list itself is keyed here.
func (a *workspace) sidebar(narrow bool) {
	ui.Column().Style(full, s.Background(side), s.Padding(12, 10), s.Gap(8)).Children(func() {
		ui.Row().Style(s.Padding(4, 6, 8, 6), s.Align(s.Center)).Children(func() {
			ui.DynamicOn(func() bool { return a.c.Theme().Dark }, func(dark bool) {
				logo := whaleLight
				if dark {
					logo = whaleDark
				}
				ui.Image(logo).Style(s.Width(92), s.Height(27))
			})
			ui.Spacer()
			action("folder-plus", "添加项目", "", a.openAddProjectDialog)
			ui.Show(a.narrow, func() { action("x", "关闭导航", "", a.toggleLeft) })
		})

		action("plus", "新建窗口", "新建窗口", a.openWindow).Style(s.Background(surface), s.Width(s.Fill), s.Justify(s.Start), s.Padding(8, 12))

		if a.plugins != nil && a.plugins.panel != nil {
			a.sidebarAppButton()
		}

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(4)).Children(func() {
			searchBox := ui.TextInput(a.searchQuery).Placeholder("搜索窗口 / APP…").Label("搜索窗口或 APP")
			if narrow {
				a.searchFieldNarrow = searchBox
				ui.OnCleanup(func() { a.searchFieldNarrow = ui.Element{} })
			} else {
				a.searchFieldWide = searchBox
				ui.OnCleanup(func() { a.searchFieldWide = ui.Element{} })
			}
			searchBox.Style(s.Grow(1), s.MinWidth(0))
			ui.Show(func() bool { return a.searchQuery.Get() != "" }, func() {
				action("x", "清空搜索", "", func() { a.searchQuery.Set("") })
			})
		})

		navigation.PillTabs("搜索范围", []string{searchScopeProject, searchScopeAll}, a.searchScope).Style(s.Width(s.Fill))

		ui.ScrollView().Style(flex).Children(func() {
			ui.DynamicOn(func() bool { return strings.TrimSpace(a.searchQuery.Get()) != "" }, func(searching bool) {
				if searching {
					a.searchResultList()
					return
				}
				a.projectTreeList()
			})
		})

		ui.Divider()
		ui.Row().Style(s.Padding(4, 6), s.Gap(6), s.Align(s.Center)).Children(func() {
			ui.Icon(icon.Must("folder")).Style(s.Width(14), s.Height(14), muted)
			ui.Text(func() string {
				if cur := a.active(); cur != nil {
					return cur.cwd.Get()
				}
				return a.dir
			}).Style(muted, s.FontSize(12), s.NoWrap(true), s.Grow(1), s.MinWidth(0))
		})
	})
}

func (a *workspace) sidebarAppButton() {
	isOpen := func() bool {
		if a.plugins == nil || a.plugins.panel == nil || a.panel.Get() != a.plugins.panel {
			return false
		}
		if a.narrow() {
			return a.inspector.Get()
		}
		return a.right.Get()
	}
	b := kit.Press(ui.ButtonBase().
		Label("APP").
		Tooltip("打开 APP（Ctrl + Shift + X）").
		Checked(isOpen).
		OnClick(a.openPlugins).
		Style(
			s.Width(s.Fill), s.Direction(s.Horizontal), s.Align(s.Center), s.Justify(s.Start),
			s.Radius(7), s.Gap(7), s.Padding(6, 12), s.MinHeight(30),
			s.Hover(s.Background(s.Palette.SurfaceHover)),
			s.Pressed(s.Background(s.Palette.SurfacePressed)),
			s.Checked(s.Background(s.Palette.Accent.Alpha(0.16))),
		))
	b.Children(func() {
		ui.Icon(icon.Must(a.plugins.panel.glyph)).Style(s.Width(16), s.Height(16), muted, s.When(isOpen, s.TextColor(s.Palette.Accent)))
		ui.Text("APP").Style(s.FontSize(13), s.NoWrap(true))
	})
}

func (a *workspace) searchResultList() {
	type searchSnap struct {
		list    []searchHit
		byID    map[string]searchHit
		appHits []appSearchHit
	}
	computed := ui.NewMemo(func() *searchSnap {
		a.projects.Get()
		a.selectedProject.Get()
		a.searchRev.Get()
		if a.plugins != nil && a.plugins.revision != nil {
			a.plugins.revision.Get()
		}
		for _, sh := range a.sheets.Get() {
			sh.title.Get()
			sh.state.Get()
			sh.run.Get()
			sh.waiting.Get()
			sh.unread.Get()
			sh.boundaryChanged.Get()
			sh.recovery.Get()
		}
		query := a.searchQuery.Get()
		list := a.searchWindows(query, a.searchScope.Get())
		byID := make(map[string]searchHit, len(list))
		for _, h := range list {
			byID[h.WindowID] = h
		}
		appHits := a.searchApps(query)
		return &searchSnap{list: list, byID: byID, appHits: appHits}
	})
	hits := func() []searchHit {
		return computed.Get().list
	}
	appHits := func() []appSearchHit {
		return computed.Get().appHits
	}
	ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Role(ui.RoleList).Children(func() {
		ui.Show(func() bool { return len(hits()) == 0 && len(appHits()) == 0 }, func() {
			ui.Text("没有匹配的窗口或 APP").Style(muted, s.FontSize(12), s.Padding(10, 8))
		})
		ui.For(hits, func(h searchHit) string { return h.WindowID }, func(h searchHit) {
			sh := a.sheetByID(h.WindowID)
			if sh == nil {
				return
			}
			a.sidebarWindowRow(sh, func() (string, string, string) {
				if cur, ok := computed.Get().byID[h.WindowID]; ok {
					return cur.ProjectLabel, cur.MatchField, cur.Snippet
				}
				return h.ProjectLabel, h.MatchField, h.Snippet
			})
		})
		ui.Show(func() bool { return len(appHits()) > 0 }, func() {
			ui.Text("APP").Style(muted, s.FontSize(11), s.FontWeight(s.Semibold), s.Padding(8, 8, 2, 8))
			ui.For(appHits, func(h appSearchHit) string {
				if h.OpenManager {
					return "manager:" + h.PluginID
				}
				if h.View != nil {
					return "app:" + h.PluginID + ":" + h.View.ID
				}
				return "app:" + h.PluginID
			}, func(h appSearchHit) {
				row := kit.Press(ui.ButtonBase().
					Label("APP: "+h.Title).
					Tooltip(h.Subtitle).
					Role(ui.RoleListItem).
					OnClick(func() {
						if !h.OpenManager && h.Plugin != nil && h.View != nil {
							a.openPluginView(h.Plugin, *h.View)
							return
						}
						if a.plugins != nil && a.plugins.panel != nil {
							a.openPanel(a.plugins.panel)
						}
					}).
					Style(
						s.Width(s.Fill), s.Direction(s.Vertical), s.Align(s.Stretch), s.Gap(2),
						s.Padding(6, 8), s.Radius(7),
						s.Hover(s.Background(s.Palette.SurfaceHover)),
					))
				row.Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
						ui.Icon(icon.Must(h.Glyph)).Style(s.Width(14), s.Height(14), muted)
						ui.Text(h.Title).Style(s.FontSize(13), s.NoWrap(true), s.Grow(1), s.MinWidth(0))
						kit.Chip("APP", quiet)
					})
					if h.Subtitle != "" {
						kit.Muted(h.Subtitle).Style(s.FontSize(11), s.NoWrap(true), s.Padding(0, 0, 0, 20))
					}
				})
			})
		})
	})
}

func (a *workspace) projectTreeList() {
	ui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
		ui.For(a.projects, func(p *projectRecord) string { return p.ID }, func(proj *projectRecord) {
			ui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
				label := func() string { return a.projectLabelReactive(proj.ID) }
				selectedProj := func() bool { return a.selectedProject.Get() == proj.ID }
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(4), s.Padding(2, 4), s.Radius(6),
					s.When(selectedProj, s.Background(s.Palette.SurfaceHover))).Children(func() {
					ui.ButtonBase().Label(func() string { return "选择项目 " + label() }).Tooltip(filepath.ToSlash(proj.Dir)).
						OnClick(func() {
							a.selectProject(proj.ID)
							flip(proj.Collapsed)
						}).Style(s.Grow(1), s.MinWidth(0), s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(5), s.Padding(4, 4)).Children(func() {
						ui.DynamicOn(proj.Collapsed.Get, func(collapsed bool) {
							g := "chevron-down"
							if collapsed {
								g = "chevron-right"
							}
							ui.Icon(icon.Must(g)).Style(s.Width(13), s.Height(13), muted)
						})
						ui.Icon(icon.Must("folder")).Style(s.Width(13), s.Height(13), muted)
						ui.Text(label).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.NoWrap(true), s.Grow(1), s.MinWidth(0),
							s.When(selectedProj, s.TextColor(ink)))
					})
					actionDyn("plus", func() string { return "在 " + label() + " 新建窗口" }, func() {
						if err := a.addSheetInProject(proj.ID); err != nil {
							a.errorText.Set(err.Error())
							return
						}
						a.errorText.Set("")
					}).Style(s.MinHeight(24), s.Padding(3, 5))
					ui.Show(func() bool { return len(a.projects.Get()) > 1 }, func() {
						actionDyn("trash-2", func() string { return "移除项目 " + label() }, func() {
							if err := a.removeProject(proj.ID); err != nil {
								a.errorText.Set(err.Error())
								return
							}
							a.errorText.Set("")
						}).Style(s.MinHeight(24), s.Padding(3, 5))
					})
				})

				ui.Show(func() bool { return !proj.Collapsed.Get() }, func() {
					ui.For(func() []*sheet {
						var list []*sheet
						for _, sh := range a.sheets.Get() {
							if sh.projectID == proj.ID {
								list = append(list, sh)
							}
						}
						return list
					}, func(sh *sheet) string { return sh.id }, func(sh *sheet) {
						a.sidebarWindowRow(sh, nil)
					})
				})
			})
		})
	})
}

func actionDyn(glyph string, label func() string, click func()) ui.Element {
	b := kit.Press(ui.ButtonBase().Label(label).Tooltip(label).OnClick(click).Style(
		s.Direction(s.Horizontal), s.Align(s.Center), s.Justify(s.Center),
		s.Radius(7), s.Gap(7), s.Padding(6, 8), s.MinHeight(30),
		s.Hover(s.Background(s.Palette.SurfaceHover)),
		s.Pressed(s.Background(s.Palette.SurfacePressed))))
	b.Children(func() {
		ui.Icon(icon.Must(glyph)).Style(s.Width(16), s.Height(16))
	})
	return b
}

func (a *workspace) sidebarWindowRow(sh *sheet, meta func() (sourceLabel, matchField, snippet string)) {
	id := sh.id
	isCurrent := func() bool { return a.current.Get() == id }
	row := kit.Press(ui.ButtonBase().
		Label(func() string { return sh.title.Get() }).
		Role(ui.RoleListItem).
		Checked(isCurrent).
		OnClick(func() { a.selectWindow(id) }).
		ContextMenu(func(m *ui.Menu) {
			m.Item("重命名窗口").OnClick(func() { a.openRenameDialog(id) })
			switch sh.state.Peek() {
			case stateHot:
				m.Item("归档窗口").OnClick(func() {
					if err := a.archiveSheet(id); err != nil {
						a.errorText.Set(err.Error())
						return
					}
					a.errorText.Set("")
				})
				m.Item("关闭窗口").Danger().OnClick(func() {
					if err := a.closeSheet(id); err != nil {
						a.errorText.Set(err.Error())
						return
					}
					a.errorText.Set("")
				})
			case stateArchived:
				m.Item("查看归档恢复").OnClick(func() { a.selectWindow(id) })
				m.Item("永久关闭窗口").Danger().OnClick(func() {
					if err := a.closeSheet(id); err != nil {
						a.errorText.Set(err.Error())
						return
					}
					a.errorText.Set("")
				})
			case stateClosed:
				m.Item("在同项目新建窗口").OnClick(func() {
					if err := a.reopenClosedAsNew(id); err != nil {
						a.errorText.Set(err.Error())
						return
					}
					a.errorText.Set("")
				})
			}
		}).
		Style(
			s.Width(s.Fill), s.Direction(s.Vertical), s.Align(s.Stretch), s.Gap(3),
			s.Padding(6, 8), s.Radius(7),
			s.Hover(s.Background(s.Palette.SurfaceHover)),
			s.Checked(s.Background(s.Palette.Accent.Alpha(0.16))),
		))

	row.Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			ui.DynamicOn(func() string {
				if sh.waiting.Get() != nil {
					return "circle-help"
				}
				if sh.run.Get() != nil {
					return "clock"
				}
				switch sh.state.Get() {
				case stateArchived:
					return "archive"
				case stateClosed:
					return "archive-x"
				default:
					return "terminal"
				}
			}, func(glyph string) {
				ui.Icon(icon.Must(glyph)).Style(s.Width(14), s.Height(14), muted, s.When(isCurrent, s.TextColor(s.Palette.Accent)))
			})
			ui.Text(func() string { return sh.title.Get() }).Style(s.FontSize(13), s.NoWrap(true), s.Grow(1), s.MinWidth(0))
			ui.Show(func() bool { return sh.waiting.Get() != nil }, func() {
				kit.Chip("待答", pink)
			})
			ui.Show(func() bool { return sh.waiting.Get() == nil && sh.run.Get() != nil }, func() {
				kit.Chip("运行中", ink)
			})
			ui.Show(func() bool { return sh.unread.Get() > 0 }, func() {
				kit.Chip(func() string { return fmt.Sprintf("未读 %d", sh.unread.Get()) }, pink)
			})
			ui.Show(func() bool {
				total, _ := a.subagentTaskCountsReactive(sh)
				return total > 0
			}, func() {
				kit.Chip(func() string {
					total, running := a.subagentTaskCountsReactive(sh)
					if running > 0 {
						return fmt.Sprintf("子任务 %d/%d", running, total)
					}
					return fmt.Sprintf("子任务 %d", total)
				}, quiet)
			})
			ui.Show(func() bool { return sh.state.Get() == stateArchived }, func() {
				kit.Muted("已归档").Style(s.FontSize(11), s.NoWrap(true))
			})
			ui.Show(func() bool { return sh.state.Get() == stateClosed }, func() {
				kit.Muted("已关闭").Style(s.FontSize(11), s.NoWrap(true))
			})
		})
		if meta != nil {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Padding(0, 0, 0, 20)).Children(func() {
				kit.Muted(func() string {
					src, _, _ := meta()
					if src == "" {
						return ""
					}
					return "来源:" + src
				}).Style(s.FontSize(11), s.NoWrap(true))
				ui.Show(func() bool {
					_, field, sn := meta()
					return sn != "" && field != "标题" && field != "项目"
				}, func() {
					kit.Muted(func() string {
						_, field, sn := meta()
						return field + ": " + sn
					}).Style(s.FontSize(11), s.NoWrap(true), s.Grow(1), s.MinWidth(0))
				})
			})
		}
	})
}

func (a *workspace) openAddProjectDialog() {
	a.addProjectInput.Set("")
	a.addProjectErr.Set("")
	a.addProjectOpen.Set(true)
}

func (a *workspace) openRenameDialog(windowID string) {
	sh := a.sheetByID(windowID)
	if sh == nil {
		return
	}
	a.renameTargetID = sh.id
	a.renameInput.Set(sh.title.Peek())
	a.renameErr.Set("")
	a.renameOpen.Set(true)
}

func (a *workspace) browseProjectFolder() {
	if a.pickingFolder.Peek() {
		return
	}
	if !filedialog.Supported() {
		a.addProjectErr.Set("当前系统暂不支持原生文件夹选择器，请直接输入目录路径。")
		return
	}
	initialDir := strings.TrimSpace(a.addProjectInput.Peek())
	if initialDir == "" {
		initialDir = a.dir
	}
	a.pickingFolder.Set(true)
	a.addProjectErr.Set("")
	pickCtx := a.closeCtx
	if pickCtx == nil {
		pickCtx = context.Background()
	}
	post := a.c.Post
	go func() {
		picked, cancelled, err := filedialog.PickFolder(pickCtx, filedialog.Options{
			Title:      "选择要授权的项目目录",
			InitialDir: initialDir,
		})
		if a.closed.Load() || post == nil {
			return
		}
		post(func() {
			if a.closed.Load() {
				return
			}
			a.pickingFolder.Set(false)
			if cancelled {
				return
			}
			if err != nil {
				if errors.Is(err, filedialog.ErrUnsupported) {
					a.addProjectErr.Set("当前环境暂不支持原生文件夹选择器，请直接输入目录路径。")
					return
				}
				a.addProjectErr.Set("打开系统文件夹选择器失败，请手动输入路径。")
				return
			}
			if trimmed := strings.TrimSpace(picked); trimmed != "" {
				a.addProjectInput.Set(trimmed)
				a.addProjectErr.Set("")
			}
		})
	}()
}

func (a *workspace) dialogs() {
	ui.Dialog(a.addProjectOpen, func(panel ui.Element) {
		panel.Style(s.Width(460), s.Padding(18), s.Gap(12), s.Background(surface), s.Radius(10))
		submit := func() {
			if _, err := a.addProject(a.addProjectInput.Peek()); err != nil {
				a.addProjectErr.Set(err.Error())
				return
			}
			a.addProjectErr.Set("")
			a.addProjectOpen.Set(false)
			a.c.Post(a.focus)
		}
		ui.Text("添加授权项目").Style(s.FontWeight(s.Semibold), s.FontSize(16))
		ui.Text("选择或输入本地项目目录路径。跨项目搜索仅限已添加的授权项目范围。").Style(muted, s.FontSize(12))
		ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
			ui.TextInput(a.addProjectInput).Placeholder("例如 H:\\Code\\my-project").OnSubmit(submit).Label("项目目录路径").AutoFocus().Style(s.Grow(1), s.MinWidth(0))
			if filedialog.Supported() {
				ui.Button(func() string {
					if a.pickingFolder.Get() {
						return "选择中…"
					}
					return "浏览文件夹…"
				}).Disabled(a.pickingFolder.Get).OnClick(a.browseProjectFolder)
			}
		})
		if !filedialog.Supported() {
			ui.Text("当前平台无原生文件夹对话框，请直接输入目录路径。").Style(muted, s.FontSize(11))
		}
		ui.Show(func() bool { return a.addProjectErr.Get() != "" }, func() {
			ui.Text(a.addProjectErr).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
		})
		ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
			ui.Button("取消").OnClick(func() { a.addProjectOpen.Set(false); a.c.Post(a.focus) })
			ui.PrimaryButton("添加项目").OnClick(submit)
		})
	})

	a.onboardingDialog()

	ui.Dialog(a.renameOpen, func(panel ui.Element) {
		panel.Style(s.Width(400), s.Padding(18), s.Gap(12), s.Background(surface), s.Radius(10))
		submit := func() {
			if err := a.renameSheet(a.renameTargetID, a.renameInput.Peek()); err != nil {
				a.renameErr.Set(err.Error())
				return
			}
			a.renameErr.Set("")
			a.renameOpen.Set(false)
			a.c.Post(a.focus)
		}
		ui.Text("重命名窗口").Style(s.FontWeight(s.Semibold), s.FontSize(16))
		ui.Text("手动改名后将永久锁定，后续自动标题不会覆盖。").Style(muted, s.FontSize(12))
		ui.TextInput(a.renameInput).Placeholder("输入新窗口标题").OnSubmit(submit).Label("新窗口标题").AutoFocus()
		ui.Show(func() bool { return a.renameErr.Get() != "" }, func() {
			ui.Text(a.renameErr).Style(s.TextColor(s.Palette.Danger), s.FontSize(12))
		})
		ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
			ui.Button("取消").OnClick(func() { a.renameOpen.Set(false); a.c.Post(a.focus) })
			ui.PrimaryButton("保存标题").OnClick(submit)
		})
	})
}

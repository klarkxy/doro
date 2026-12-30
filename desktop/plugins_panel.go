package main

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/data"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/plugins"
)

type pluginHost struct {
	manager    *plugins.Manager
	panel      *panel
	revision   *ui.Signal[int]
	notice     *ui.Signal[string]
	query      *ui.Signal[string]
	viewPanels map[string]*panel // key: pluginID + ":" + viewID
	viewOwners map[*panel]string // panel pointer -> pluginID
}

type pluginViewContext struct {
	sheetID    string
	title      string
	generation int
	ai         bool
	model      string
	cwd        string
	sheets     int
}

func (a *workspace) pluginStatePath() string {
	if a.path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(a.path), "plugins.json")
}

func (a *workspace) pluginRoots() []plugins.SourceRoot {
	var roots []plugins.SourceRoot
	if a.dir != "" {
		roots = append(roots, plugins.SourceRoot{
			Label: "workspace",
			Dir:   filepath.Join(a.dir, ".doro", "plugins"),
		})
	}
	if a.path != "" {
		roots = append(roots, plugins.SourceRoot{
			Label: "user",
			Dir:   filepath.Join(filepath.Dir(a.path), "plugins"),
		})
	}
	return roots
}

func (a *workspace) initPlugins() {
	host := &pluginHost{
		revision:   ui.NewSignal(0),
		notice:     ui.NewSignal(""),
		query:      ui.NewSignal(""),
		viewPanels: map[string]*panel{},
		viewOwners: map[*panel]string{},
	}
	host.panel = &panel{
		id:     "doro.plugins",
		title:  "APP",
		glyph:  "blocks",
		render: a.pluginsManagerView,
	}
	a.plugins = host

	hooks := plugins.HostHooks{
		RegisterView: func(pl *plugins.Plugin, view plugins.ViewSpec) (func(), error) {
			p := host.panelForView(a, pl, view)
			return a.registerPanel(p)
		},
		ClosePluginViews: func(pluginID string) {
			cur := a.panel.Peek()
			if cur != nil && host.viewOwners[cur] == pluginID {
				if a.closed.Load() {
					a.panel.Set(nil)
				} else {
					a.closePanel(cur)
				}
			}
			host.clearPluginPanels(pluginID)
		},
		DispatchCommand: func(pl *plugins.Plugin, cmd plugins.CommandSpec) error {
			return a.dispatchPluginCommand(pl, cmd)
		},
	}

	res := plugins.Discover([]*plugins.Plugin{plugins.BundledSample()}, a.pluginRoots()...)
	host.manager = plugins.NewManager(a.pluginStatePath(), res, hooks)
}

func (a *workspace) closePlugins() {
	if a.plugins == nil || a.plugins.manager == nil {
		return
	}
	if err := a.plugins.manager.Close(); err != nil {
		log.Printf("save plugin state: %v", err)
	}
}

func (a *workspace) rescanPlugins() {
	if a.plugins == nil || a.plugins.manager == nil {
		return
	}
	res := plugins.Discover([]*plugins.Plugin{plugins.BundledSample()}, a.pluginRoots()...)
	a.plugins.manager.Reconcile(res)
	a.plugins.notice.Set("已完成 APP 目录扫描")
	a.plugins.bump()
}

func (h *pluginHost) bump() {
	h.revision.Update(func(n int) int { return n + 1 })
}

func (h *pluginHost) clearPluginPanels(pluginID string) {
	prefix := pluginID + ":"
	for k, p := range h.viewPanels {
		if strings.HasPrefix(k, prefix) {
			delete(h.viewPanels, k)
			delete(h.viewOwners, p)
		}
	}
	for p, owner := range h.viewOwners {
		if owner == pluginID {
			delete(h.viewOwners, p)
		}
	}
}

func (h *pluginHost) panelForView(a *workspace, pl *plugins.Plugin, view plugins.ViewSpec) *panel {
	key := pl.ID + ":" + view.ID
	if existing := h.viewPanels[key]; existing != nil {
		return existing
	}
	glyph := view.Icon
	if glyph == "" || !plugins.AllowedIcons[glyph] {
		glyph = "blocks"
	}
	p := &panel{
		id:    "plugin:" + key,
		title: view.Title,
		glyph: glyph,
		render: func() {
			a.renderDeclarativeView(pl, view)
		},
	}
	h.viewPanels[key] = p
	h.viewOwners[p] = pl.ID
	return p
}

func (a *workspace) openPlugins() {
	if a.plugins == nil || a.plugins.panel == nil {
		return
	}
	if a.panel.Peek() == a.plugins.panel {
		a.toggleRight()
		return
	}
	a.openPanel(a.plugins.panel)
}

func (a *workspace) openPluginView(pl *plugins.Plugin, view plugins.ViewSpec) {
	if a.plugins == nil || pl == nil {
		return
	}
	p := a.plugins.panelForView(a, pl, view)
	a.openPanel(p)
}

func (a *workspace) pluginsManagerView() {
	host := a.plugins
	if host == nil || host.manager == nil {
		ui.Text("APP 子系统未初始化").Style(muted, s.Padding(16))
		return
	}
	if host.query == nil {
		host.query = ui.NewSignal("")
	}
	ui.ScrollView().Style(flex, s.Padding(12), s.Gap(12)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			ui.Text("Agent Plugins 1.1.0").Style(s.FontWeight(s.Semibold), s.FontSize(13), s.Grow(1), s.MinWidth(0))
			action("refresh-cw", "重新扫描 APP", "扫描", a.rescanPlugins)
		})
		ui.Text("仅只读解析清单，不执行脚本、不启动 MCP 或 Hooks。自定义侧栏归属 doro 私有扩展。").Style(muted, s.FontSize(12))
		kit.Muted("发现目录：.doro/plugins 或配置目录 plugins/（快捷键 Ctrl + Shift + X）").Style(s.FontSize(11))

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(4)).Children(func() {
			ui.TextInput(host.query).Placeholder("筛选 APP…").Label("筛选 APP").Style(s.Grow(1), s.MinWidth(0))
			ui.Show(func() bool { return host.query.Get() != "" }, func() {
				action("x", "清空 APP 筛选", "", func() { host.query.Set("") })
			})
		})

		ui.Show(func() bool { return host.notice.Get() != "" }, func() {
			ui.Text(host.notice).Style(s.FontSize(12), s.TextColor(ink), s.Background(surface), s.Radius(6), s.Padding(8))
		})

		type filterState struct {
			rev   int
			query string
		}
		ui.DynamicOn(func() filterState {
			return filterState{rev: host.revision.Get(), query: strings.TrimSpace(host.query.Get())}
		}, func(fs filterState) {
			managed := host.manager.Managed()
			needle := strings.ToLower(fs.query)
			var activeList, unloadedList, shownActive, shownUnloaded []*plugins.ManagedPlugin
			for _, m := range managed {
				matched := needle == "" || matchManagedApp(m, needle)
				if m.Unloaded {
					unloadedList = append(unloadedList, m)
					if matched {
						shownUnloaded = append(shownUnloaded, m)
					}
				} else {
					activeList = append(activeList, m)
					if matched {
						shownActive = append(shownActive, m)
					}
				}
			}

			activeTitle := fmt.Sprintf("已识别 APP（%d）", len(activeList))
			if needle != "" {
				activeTitle = fmt.Sprintf("已识别 APP（%d/%d）", len(shownActive), len(activeList))
			}
			ui.Text(activeTitle).Style(s.FontWeight(s.Semibold), s.FontSize(13))
			if len(activeList) == 0 {
				ui.Text("当前没有已加载的 APP。可将包含 plugin.json 的目录放入 .doro/plugins 或配置目录 plugins/ 后点击「扫描」。").Style(muted, s.FontSize(12))
			} else if len(shownActive) == 0 && len(shownUnloaded) == 0 {
				ui.Text("没有匹配的 APP。").Style(muted, s.FontSize(12))
			}
			for _, item := range shownActive {
				a.pluginCard(item)
			}

			if len(shownUnloaded) > 0 {
				ui.Divider()
				unloadedTitle := fmt.Sprintf("已卸载 APP（%d）", len(unloadedList))
				if needle != "" {
					unloadedTitle = fmt.Sprintf("已卸载 APP（%d/%d）", len(shownUnloaded), len(unloadedList))
				}
				ui.Text(unloadedTitle).Style(muted, s.FontWeight(s.Semibold), s.FontSize(12))
				for _, item := range shownUnloaded {
					m := item
					kit.Card().Style(s.Width(s.Fill), s.Padding(10), s.Gap(6)).Children(func() {
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
							ui.Text(m.Plugin.Manifest.Title()).Style(muted, s.FontSize(13), s.Grow(1), s.MinWidth(0))
							action("power", "重新启用 "+m.Plugin.ID, "重新加载", func() {
								if err := host.manager.Enable(m.Plugin.ID); err != nil {
									host.notice.Set("当前会话已更新，但保存失败：" + err.Error())
								} else {
									host.notice.Set("已重新加载 APP " + m.Plugin.Manifest.Title())
								}
								host.bump()
							})
						})
					})
				}
			}

			if invalid := host.manager.Invalid(); len(invalid) > 0 {
				ui.Divider()
				ui.Text(fmt.Sprintf("校验失败（已隔离 %d）", len(invalid))).Style(s.FontWeight(s.Semibold), s.FontSize(13), s.TextColor(s.Palette.Danger))
				for _, bad := range invalid {
					p := bad
					kit.Card().Style(s.Width(s.Fill), s.Padding(10), s.Gap(4)).Children(func() {
						title := p.ID
						if title == "" {
							title = filepath.Base(p.Source)
						}
						ui.Text(title).Style(s.FontWeight(s.Semibold), s.FontSize(13))
						for _, d := range p.Diagnostics {
							if d.Severity == plugins.SeverityError {
								ui.Text(fmt.Sprintf("[%s] %s", d.Code, d.Message)).Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
							}
						}
					})
				}
			}

			ui.Divider()
			a.supportMatrixCard()
		})
	})
}

func formatCapabilityCount(label string, valid, bad int) string {
	if bad > 0 {
		return fmt.Sprintf("%s %d (异常 %d)", label, valid, bad)
	}
	return fmt.Sprintf("%s %d", label, valid)
}

func (a *workspace) pluginCard(m *plugins.ManagedPlugin) {
	host := a.plugins
	pl := m.Plugin
	kit.Card().Style(s.Width(s.Fill), s.Padding(12), s.Gap(8)).Children(func() {
		title := pl.Manifest.Title()
		if pl.Manifest.Version != "" {
			title += " v" + pl.Manifest.Version
		}
		kit.CardHead("blocks", title, func() {
			status := "已停用"
			col := quiet
			if m.Enabled {
				status = "已启用"
				col = pink
			}
			kit.Chip(status, col)
		})
		if pl.Manifest.Description != "" {
			ui.Text(pl.Manifest.Description).Style(muted, s.FontSize(12))
		}

		// Standard vs private extension badges.
		ui.Row().Style(s.Gap(6), s.Wrap(true)).Children(func() {
			kit.Chip("Spec "+pl.Manifest.SpecVersion, quiet)
			if pl.Bundled {
				kit.Chip("内置样例", ink)
			}
			if pl.Manifest.Doro != nil {
				kit.Chip("doro 私有扩展", pink)
			} else {
				kit.Chip("标准清单", quiet)
			}
		})

		// Capability counters split by valid vs failed components (read-only metadata in v0.1).
		var skOK, skBad, mcpOK, mcpBad, hookOK, hookBad int
		for _, sk := range pl.Capabilities.Skills {
			if sk.Valid {
				skOK++
			} else {
				skBad++
			}
		}
		for _, srv := range pl.Capabilities.MCP {
			if srv.Valid {
				mcpOK++
			} else {
				mcpBad++
			}
		}
		for _, hk := range pl.Capabilities.Hooks {
			if hk.Valid {
				hookOK++
			} else {
				hookBad++
			}
		}
		capLine := strings.Join([]string{
			formatCapabilityCount("Skills", skOK, skBad),
			formatCapabilityCount("MCP", mcpOK, mcpBad),
			formatCapabilityCount("Hooks", hookOK, hookBad),
		}, " · ")
		if pl.Manifest.Doro != nil {
			capLine += fmt.Sprintf(" · 视图 %d · 命令 %d", len(pl.Manifest.Doro.SidebarViews), len(pl.Manifest.Doro.Commands))
		}
		kit.Muted(capLine).Style(s.FontSize(11))

		if len(pl.Manifest.UnknownTopLevel) > 0 {
			kit.Muted("已忽略未知顶层字段: " + strings.Join(pl.Manifest.UnknownTopLevel, ", ")).Style(s.FontSize(11))
		}
		if len(pl.Manifest.UnknownExtensions) > 0 {
			kit.Muted("已保留其他客户端扩展: " + strings.Join(pl.Manifest.UnknownExtensions, ", ")).Style(s.FontSize(11))
		}
		for _, d := range pl.Diagnostics {
			if d.Severity == plugins.SeverityWarning && d.Code != "unknown_top_level_property" {
				ui.Text(fmt.Sprintf("告警 [%s] %s", d.Code, d.Message)).Style(s.FontSize(11), s.TextColor(ink))
			}
		}

		// Lifecycle controls.
		ui.Row().Style(s.Gap(6), s.Wrap(true)).Children(func() {
			if m.Enabled {
				action("power", "停用 "+pl.ID, "停用", func() {
					if err := host.manager.Disable(pl.ID); err != nil {
						host.notice.Set("停用失败或状态未保存：" + err.Error())
					} else {
						host.notice.Set("已停用 " + pl.Manifest.Title())
					}
					host.bump()
				})
				if pl.HasSidebarViews() {
					v := pl.Manifest.Doro.SidebarViews[0]
					action("eye", "打开 APP 侧栏 "+pl.ID, "打开侧栏", func() {
						a.openPluginView(pl, v)
					})
					if m.Pinned {
						action("pin-off", "取消固定 "+pl.ID, "取消固定", func() {
							if err := host.manager.Unpin(pl.ID); err != nil {
								host.notice.Set("取消固定失败或状态未保存：" + err.Error())
							} else {
								host.notice.Set("已取消固定 " + v.Title)
							}
							host.bump()
						})
					} else {
						action("pin", "固定导航 "+pl.ID, "固定导航", func() {
							if err := host.manager.Pin(pl.ID); err != nil {
								host.notice.Set("固定失败或状态未保存：" + err.Error())
							} else {
								host.notice.Set("已固定到顶栏: " + v.Title)
							}
							host.bump()
						})
					}
				}
			} else {
				action("play", "启用 "+pl.ID, "启用", func() {
					if err := host.manager.Enable(pl.ID); err != nil {
						host.notice.Set("启用失败或状态未保存：" + err.Error())
					} else {
						host.notice.Set("已启用 " + pl.Manifest.Title())
					}
					host.bump()
				})
			}
			action("trash-2", "卸载 "+pl.ID, "卸载", func() {
				if err := host.manager.Unload(pl.ID); err != nil {
					host.notice.Set("卸载状态未保存：" + err.Error())
				} else {
					host.notice.Set("已卸载 " + pl.Manifest.Title() + " 并清理注册项")
				}
				host.bump()
			})
		})
	})
}

func (a *workspace) supportMatrixCard() {
	ui.Text("能力支持矩阵（v0.1）").Style(s.FontWeight(s.Semibold), s.FontSize(13))
	for _, row := range plugins.SupportMatrix() {
		item := row
		kit.Card().Style(s.Width(s.Fill), s.Padding(10), s.Gap(4)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Text(item.Capability).Style(s.FontWeight(s.Semibold), s.FontSize(12), s.Grow(1), s.MinWidth(0))
				kit.Chip(item.Status, quiet)
			})
			kit.Muted(item.Origin + " · " + item.FollowUp).Style(s.FontSize(11))
			ui.Text(item.Security).Style(muted, s.FontSize(11))
		})
	}
}

func (a *workspace) renderDeclarativeView(pl *plugins.Plugin, view plugins.ViewSpec) {
	ui.ScrollView().Style(flex, s.Padding(12), s.Gap(12)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			action("arrow-left", "返回 APP 管理", "APP 管理", a.openPlugins)
			ui.Spacer()
			kit.Chip("doro 私有扩展", pink)
		})
		if view.Summary != "" {
			ui.Text(view.Summary).Style(muted, s.FontSize(12))
		}
		// React to every template dependency: active sheet, title, generation, mode, model, cwd, and sheet count.
		ui.DynamicOn(func() pluginViewContext {
			p := a.active()
			return pluginViewContext{
				sheetID:    p.id,
				title:      p.title.Get(),
				generation: p.generation.Get(),
				ai:         p.ai.Get(),
				model:      p.model.Get(),
				cwd:        p.cwd.Get(),
				sheets:     len(a.sheets.Get()),
			}
		}, func(_ pluginViewContext) {
			for i := range view.Sections {
				a.renderDeclarativeSection(pl, view.Sections[i])
			}
		})
	})
}

func (a *workspace) renderDeclarativeSection(pl *plugins.Plugin, sec plugins.SectionSpec) {
	switch sec.Kind {
	case plugins.SectionCallout:
		kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(6), s.Background(surface)).Children(func() {
			if sec.Title != "" {
				kit.CardHead("info", sec.Title, nil)
			}
			ui.Text(a.interpolatePluginText(pl, sec.Body)).Style(s.FontSize(12), s.TextColor(ink)).Selectable()
		})
	case plugins.SectionText:
		kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(6)).Children(func() {
			if sec.Title != "" {
				ui.Text(sec.Title).Style(s.FontWeight(s.Semibold), s.FontSize(13))
			}
			ui.Text(a.interpolatePluginText(pl, sec.Body)).Style(s.FontSize(12)).Selectable()
		})
	case plugins.SectionKV:
		kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(8)).Children(func() {
			if sec.Title != "" {
				ui.Text(sec.Title).Style(s.FontWeight(s.Semibold), s.FontSize(13))
			}
			pairs := make([]data.Pair, 0, len(sec.Items))
			seen := map[string]bool{}
			for _, it := range sec.Items {
				if strings.TrimSpace(it.Label) == "" || seen[it.Label] {
					continue
				}
				seen[it.Label] = true
				pairs = append(pairs, data.Pair{Key: it.Label, Value: a.interpolatePluginText(pl, it.Value)})
			}
			if len(pairs) == 0 {
				return
			}
			label := sec.Title
			if label == "" {
				label = pl.ID + " 属性"
			}
			data.KVTable(label, pairs, data.KVTableOptions{Copy: "复制 %s"}).Style(s.Width(s.Fill))
		})
	case plugins.SectionMetrics:
		kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(8)).Children(func() {
			if sec.Title != "" {
				ui.Text(sec.Title).Style(s.FontWeight(s.Semibold), s.FontSize(13))
			}
			ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
				for _, it := range sec.Items {
					val := a.interpolatePluginText(pl, it.Value)
					ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Background(surface), s.Radius(7), s.Padding(10), s.Gap(3)).Children(func() {
						kit.Muted(it.Label).Style(s.FontSize(11))
						ui.Row().Style(s.Gap(4), s.Align(s.Center)).Children(func() {
							ui.Text(val).Style(s.FontSize(20), s.FontWeight(s.Bold), s.TextColor(ink)).Selectable()
							if it.Unit != "" {
								kit.Muted(it.Unit).Style(s.FontSize(11))
							}
						})
					})
				}
			})
		})
	case plugins.SectionActions:
		kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(8)).Children(func() {
			if sec.Title != "" {
				ui.Text(sec.Title).Style(s.FontWeight(s.Semibold), s.FontSize(13))
			}
			ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				for _, act := range sec.Actions {
					item := act
					glyph := item.Icon
					if glyph == "" || !plugins.AllowedIcons[glyph] {
						glyph = "sparkles"
					}
					fullID := plugins.FullCommandID(pl.ID, item.Command)
					b := kit.Press(ui.ButtonBase().KeepFocus().Label(item.Label).Tooltip(item.Label).OnClick(func() {
						if err := a.plugins.manager.Commands().Execute(fullID); err != nil {
							a.plugins.notice.Set(err.Error())
						}
					}).Style(
						s.Width(s.Fill), s.Direction(s.Horizontal), s.Align(s.Center), s.Justify(s.Start),
						s.Radius(7), s.Gap(8), s.Padding(8, 10), s.Background(surface),
						s.Hover(s.Background(s.Palette.SurfaceHover)),
						s.Pressed(s.Background(s.Palette.SurfacePressed))))
					b.Children(func() {
						ui.Icon(icon.Must(glyph)).Style(s.Width(15), s.Height(15), s.TextColor(pink))
						ui.Text(item.Label).Style(s.FontSize(13), s.NoWrap(true))
					})
				}
			})
		})
	case plugins.SectionTable:
		kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(8)).Children(func() {
			if sec.Title != "" {
				ui.Text(sec.Title).Style(s.FontWeight(s.Semibold), s.FontSize(13))
			}
			cols := make([]ui.TableColumn, 0, len(sec.Columns))
			for j, col := range sec.Columns {
				title := strings.TrimSpace(col)
				if title == "" {
					title = fmt.Sprintf("列 %d", j+1)
				}
				cols = append(cols, ui.TableColumn{ID: fmt.Sprintf("c%d", j), Title: title, MinWidth: 88})
			}
			if len(cols) == 0 {
				return
			}
			rows := make([]int, len(sec.Rows))
			for i := range rows {
				rows[i] = i
			}
			label := sec.Title
			if label == "" {
				label = pl.ID + " 表格"
			}
			data.DataTable(label, func() []int { return rows }, func(i int) int { return i }, cols, func(i, j int) {
				ui.Text(a.interpolatePluginText(pl, sec.Rows[i][j])).Style(s.FontSize(12), s.MinWidth(0), s.NoWrap(true))
			}, data.DataTableOptions[int]{
				Height: float32(46 + min(6, len(sec.Rows))*34),
				Empty:  "没有数据",
			}).Style(s.Width(s.Fill))
		})
	case plugins.SectionList:
		kit.Card().Style(s.Width(s.Fill), s.Padding(11), s.Gap(6)).Children(func() {
			if sec.Title != "" {
				ui.Text(sec.Title).Style(s.FontWeight(s.Semibold), s.FontSize(13))
			}
			for _, line := range sec.List {
				ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Start)).Children(func() {
					ui.Text("•").Style(s.TextColor(pink), s.FontSize(12))
					ui.Text(a.interpolatePluginText(pl, line)).Style(muted, s.FontSize(12), s.Grow(1), s.MinWidth(0))
				})
			}
		})
	}
}

func (a *workspace) interpolatePluginText(pl *plugins.Plugin, text string) string {
	if !strings.Contains(text, "{{") {
		return a.redactPluginText(text)
	}
	p := a.active()
	mode := "JS"
	if p.ai.Peek() {
		mode = "AI"
	}
	repl := strings.NewReplacer(
		"{{workspace.cwd}}", p.cwd.Peek(),
		"{{workspace.sheets}}", fmt.Sprint(len(a.sheets.Peek())),
		"{{sheet.title}}", p.title.Peek(),
		"{{sheet.mode}}", mode,
		"{{sheet.model}}", p.model.Peek(),
		"{{sheet.generation}}", fmt.Sprint(p.generation.Peek()),
		"{{plugin.name}}", pl.Manifest.Name,
		"{{plugin.version}}", pl.Manifest.Version,
	)
	return a.redactPluginText(repl.Replace(text))
}

func (a *workspace) redactPluginText(text string) string {
	p := a.active()
	if p != nil && p.redact != nil {
		return p.redact(text)
	}
	return text
}

func (a *workspace) dispatchPluginCommand(pl *plugins.Plugin, cmd plugins.CommandSpec) error {
	if a.closed.Load() {
		return nil
	}
	switch cmd.Action {
	case plugins.ActionDraftInsert:
		return a.insertPluginDraft(cmd.Target, a.interpolatePluginText(pl, cmd.Text))
	case plugins.ActionClipboardCopy:
		if a.c != nil {
			a.c.WriteClipboard(a.interpolatePluginText(pl, cmd.Text))
		}
		return nil
	case plugins.ActionOpenInspector:
		a.openInspector()
		return nil
	case plugins.ActionOpenDetails:
		a.showDetails()
		return nil
	case plugins.ActionOpenPlugins:
		a.openPlugins()
		return nil
	default:
		return fmt.Errorf("unsupported plugin action %q", cmd.Action)
	}
}

// insertPluginDraft appends a safe template into the active sheet's draft without ever submitting it.
func (a *workspace) insertPluginDraft(target, snippet string) error {
	p := a.activeOrNil()
	if a.closed.Load() || p == nil || p.run.Peek() != nil || p.ended.Peek() {
		return nil
	}
	if p.state.Peek() != stateHot || p.win == nil {
		return errors.New("当前窗口已归档，请先重新打开窗口后再插入草稿")
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return nil
	}
	switch target {
	case "js":
		if p.ai.Peek() {
			p.toggleMode()
		}
		if p.ai.Peek() {
			return errors.New("无法切换到 JS 模式，未修改草稿")
		}
	case "ai":
		if p.win.Doro() == nil {
			return errors.New("当前窗口未配置模型，无法插入到 AI 草稿")
		}
		if !p.ai.Peek() {
			p.toggleMode()
		}
		if !p.ai.Peek() {
			return errors.New("无法切换到 AI 模式，未修改草稿")
		}
	}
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

package main

import (
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var baudOptions = []string{"9600", "19200", "38400", "57600", "115200", "230400", "460800", "921600"}
var dataOptions = []string{"7", "8"}
var stopOptions = []string{"1", "2"}
var parityOptions = []string{"N", "O", "E"}
var termThemeOptions = []string{"dark", "light", "blue", "green"}

// draftFor returns a port row's editable draft, creating it from
// the reported config on first sight.
func (a *nativeApp) draftFor(id string, info PortInfo) *portDraft {
	a.mu.Lock()
	defer a.mu.Unlock()
	if d, ok := a.drafts[id]; ok {
		return d
	}
	d := draftFromInfo(info)
	a.drafts[id] = d
	return d
}

// submitAddPort handles the add-port modal. Unlike the WebUI modal
// (which only adds the port to its local list), this really creates
// the port server-side via add_port, then switches to it. The
// server prefixes "/dev/" itself, so a typed "/dev/ttyUSB0" is
// stripped first.
func (a *nativeApp) submitAddPort() {
	a.mu.Lock()
	client := a.client
	ports := a.ports
	a.mu.Unlock()
	path, alias := strings.TrimSpace(peekSig(a.addPathSig)), strings.TrimSpace(peekSig(a.addAliasSig))
	if path == "" {
		a.setStatus("请输入端口名称或路径")
		return
	}
	id := strings.TrimPrefix(path, "/dev/")
	if _, exists := ports[id]; exists {
		if alias != "" && client != nil {
			_ = client.SetPortAlias(id, alias)
		}
		setSig(a.addOpenSig, false)
		a.selectPort(id)
		return
	}
	if client == nil {
		a.setStatus("服务还没连上，无法添加端口")
		return
	}
	if err := client.AddPort(id, alias); err != nil {
		a.setStatus("添加端口失败: %v", err)
		return
	}
	setSig(a.addOpenSig, false)
	a.selectPort(id)
	a.setStatus("正在添加端口 %s…", id)
}

// portsTab renders the settings panel's ports section: one
// two-line row per port — line 1 is the alias (title size,
// bright) + dot, line 2 is the detail (small, muted: path ·
// baud frame · vendor) with the row's buttons at its right.
// Clicking a port's name switches the current terminal to it;
// the panel stays open (side-panel semantics — the terminal sits
// beside it). Config/alias expand inline, one row at a time. All
// buttons are flat and borderless; the top button row and the
// config selects wrap instead of clipping at the panel edge.
//
// The rows come from a ui.For over portListSig, keyed by port
// id: a port whose info changes re-runs its row, and a row's
// alias input (bound to the per-port draft signal) survives the
// rebuild of the other rows, so typing an alias is not disturbed
// by a status broadcast. The expand state (config / alias open)
// is a signal per panel, read through ui.Show branches.
func (a *nativeApp) portsTab() {
	ui.Column().Style(s.Gap(16)).Children(func() {
		ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
			flatButton("ports-refresh", "刷新设备").OnClick(func() {
				a.mu.Lock()
				client := a.client
				a.mu.Unlock()
				if client != nil {
					_ = client.GetPorts()
				}
			})
			flatButton("ports-add", "添加端口").OnClick(func() {
				setSig(a.addPathSig, "")
				setSig(a.addAliasSig, "")
				setSig(a.addOpenSig, true)
			})
			flatButton("ports-reconnect", "重连服务").OnClick(func() {
				go a.reconnect()
			})
		})
		ui.Show(func() bool { return len(a.portListSig.Get()) == 0 }, func() {
			ui.Column().Style(s.Gap(8)).Children(func() {
				ui.Text("未发现可用串行端口").Style(s.FontSize(15), s.FontWeight(s.Bold))
				ui.Text("请插入 USB 转串口设备，或手动添加自定义端口路径").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
				flatButton("ports-empty-add", "添加自定义端口").OnClick(func() {
					setSig(a.addPathSig, "")
					setSig(a.addAliasSig, "")
					setSig(a.addOpenSig, true)
				})
			})
		})
		ui.For(a.portListSig, func(info PortInfo) string { return info.ID }, func(info PortInfo) {
			pid := info.ID
			draft := a.draftFor(pid, info)
			ui.Column().Style(s.Gap(8)).Children(func() {
				// Line 1: dot + alias (title). No status text
				// on the row, the dot is the state.
				ui.Row().Style(s.Gap(8)).Children(func() {
					dotIcon(statusColor(info))
					quietButton("port-row:"+pid, displayName(info), s.Palette.Text).OnClick(func() {
						a.selectPort(pid)
					})
				})
				// Line 2: detail (wraps) + buttons at the right.
				// The detail Text takes the remaining width, so
				// a long vendor name wraps instead of pushing
				// the buttons out of the panel.
				ui.Row().Style(s.Gap(8)).Children(func() {
					sub := portDetailLabel(info)
					if info.Description != "" {
						sub += " · " + info.Description
					}
					ui.Text(sub).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Grow(1))
					flatButton("port-cfg:"+pid, "配置").Style(s.NoShrink(true)).OnClick(func() {
						if peekSig(a.portConfigOpenSig) == pid {
							setSig(a.portConfigOpenSig, "")
						} else {
							setSig(a.portConfigOpenSig, pid)
						}
						a.invalidate()
					})
					flatButton("port-alias:"+pid, "别名").Style(s.NoShrink(true)).OnClick(func() {
						if peekSig(a.portAliasOpenSig) == pid {
							setSig(a.portAliasOpenSig, "")
						} else {
							setSig(a.portAliasOpenSig, pid)
						}
						a.invalidate()
					})
					if info.Connected {
						flatButton("port-disconnect:"+pid, "断开").Style(s.NoShrink(true)).OnClick(func() {
							a.disconnectPort(pid)
						})
					} else {
						flatButton("port-connect:"+pid, "连接").Style(s.NoShrink(true)).OnClick(func() {
							a.connectPort(pid)
						})
					}
				})
				ui.Show(func() bool { return a.portAliasOpenSig.Get() == pid }, func() {
					ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
						ui.Text("设备别名").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
						// Grow, not Fill: Fill is 100%x100%, and in
						// this wrapping row the 100% height stretched
						// the input to a ~112px tall box. Grow only
						// takes the remaining width on its line.
						ui.TextInput(draft.alias).Style(s.Grow(1))
						flatButton("port-alias-save:"+pid, "保存别名").OnClick(func() {
							a.saveCardAlias(pid)
						})
					})
				})
				ui.Show(func() bool { return a.portConfigOpenSig.Get() == pid }, func() {
					ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
						ui.Column().Style(s.Gap(2)).Children(func() {
							ui.Text("波特率").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
							ui.Select(draft.baud, baudOptions)
						})
						ui.Column().Style(s.Gap(2)).Children(func() {
							ui.Text("数据位").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
							ui.Select(draft.databits, dataOptions)
						})
						ui.Column().Style(s.Gap(2)).Children(func() {
							ui.Text("停止位").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
							ui.Select(draft.stopbit, stopOptions)
						})
						ui.Column().Style(s.Gap(2)).Children(func() {
							ui.Text("校验位").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
							ui.Select(draft.parity, parityOptions)
						})
					})
					ui.Row().Style(s.Gap(8)).Children(func() {
						flatButton("port-cfg-save:"+pid, "保存").OnClick(func() {
							a.saveCardConfig(pid)
						})
					})
				})
			})
			// Hairline between rows: explicit 1px height +
			// cross-axis stretch. Fill() must NOT be used
			// here (same defect as the history divider:
			// Fill sets height to percent(100), which
			// resolves to 0 against this auto-height
			// Column, so the old line never painted).
			ui.Row().Style(s.Height(1), s.AlignSelf(s.Stretch), s.NoShrink(true), s.Background(s.Palette.Border))
		})
	})
}

// historyTab renders the settings panel's history section: search
// filter, per-item send/edit/delete, export/import, two-step
// clear. Send goes straight to the selected port's serial line
// (no detour through the command bar); Edit turns the row into
// a multi-line inline editor (Enter inserts a newline, the 保存
// button saves, Esc cancels); Delete is immediate. Each row is
// vertical: the monospace command text, wrapped at the full
// width, on top, and its buttons (发送 / 编辑 / 删除) on a row
// below, left-aligned; a 1px hairline separates rows.
// histEditLinesMax caps the inline history editor's height: it
// grows with its wrapped text up to this many lines, then
// scrolls (mygo paints the scroll thumb on hover/drag).
const histEditLinesMax = 6

func (a *nativeApp) historyTab() {
	ui.Column().Style(s.Gap(16)).Children(func() {
		ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
			flatButton("hist-export", "导出 JSON").OnClick(func() {
				a.exportHistory()
			})
			flatButton("hist-import-merge", "导入 JSON（合并）").OnClick(func() {
				a.importHistory(true)
			})
			flatButton("hist-import-replace", "导入 JSON（替换）").OnClick(func() {
				a.importHistory(false)
			})
			// The clear button's label follows the armed
			// state: a Dynamic on clearArmedSig rebuilds
			// just this button when it flips.
			ui.Dynamic(func() {
				clearLbl := "清空历史"
				if a.clearArmedSig.Get() {
					clearLbl = "确认清空？"
				}
				flatButton("hist-clear", clearLbl).OnClick(func() {
					if peekSig(a.clearArmedSig) {
						a.clearHistory()
					} else {
						setSig(a.clearArmedSig, true)
						a.invalidate()
					}
				})
			})
		})
		ui.TextInput(a.histFilterSig).Style(s.Width(s.Fill))
		// The list filters on the search text and rebuilds on
		// history or edit-state changes: a Dynamic on
		// histFilterSig + historySig + histEditIDSig.
		ui.Dynamic(func() {
			// The font family is read here, in the Dynamic
			// body, so a font change rebuilds the list with
			// it; reading it down in the row closures would be
			// a one-time read mygo vet flags (and a font change
			// would not update the rows).
			fam := a.settingsSig.Get().FontFamily
			filter := strings.ToLower(strings.TrimSpace(a.histFilterSig.Get()))
			var items []HistoryEntry
			for _, e := range a.historySig.Get() {
				if filter == "" || strings.Contains(strings.ToLower(e.Command), filter) {
					items = append(items, e)
				}
			}
			if len(items) == 0 {
				if len(a.historySig.Get()) == 0 {
					ui.Text("暂无历史发送命令").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
				} else {
					ui.Text("没有匹配搜索条件的命令").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
				}
				return
			}
			for i, e := range items {
				entry := e
				if a.histEditIDSig.Get() == entry.ID {
					ui.Column().Style(s.Gap(8), s.Padding(10, 0)).Children(func() {
						// Multi-line editor: a history command can
						// itself contain newlines, which the old
						// single-line input could not edit. TextArea
						// grows with its wrapped text up to
						// histEditLinesMax lines, then scrolls; its
						// scroll thumb paints on hover/drag (mygo
						// has no always-visible scrollbar API, and
						// none is faked here). AutoFocus once on
						// appearance, so Esc in the editor cancels
						// the edit in place (render's panel-Esc
						// yields while an edit is active).
						in := ui.TextArea(a.histEditTextSig).Lines(1, histEditLinesMax).Key("hist-edit-input").Style(s.Width(s.Fill), s.Height(s.Fill)).AutoFocus()
						// Enter inserts a newline in a TextArea
						// (the editor takes it), so it no longer
						// saves: save is the 保存 button below.
						// Esc is NOT taken by the editor, so the
						// element-level shortcut still cancels.
						in.OnShortcut(0, ui.KeyEscape, func() {
							a.cancelInlineHistoryEdit()
						})
						ui.Row().Style(s.Gap(8)).Children(func() {
							flatButton("hist-edit-save:"+entry.ID, "保存").OnClick(func() {
								a.saveInlineHistoryEdit()
							})
							flatButton("hist-edit-cancel:"+entry.ID, "取消").OnClick(func() {
								a.cancelInlineHistoryEdit()
							})
						})
					})
				} else {
					ui.Column().Style(s.Gap(8), s.Padding(10, 0)).Children(func() {
						// Commands render in the configured terminal
						// font (a monospace family in practice) and
						// wrap at the column's full width; the
						// buttons sit on their own row below,
						// left-aligned, so a long wrapped command
						// no longer shares a row with them.
						txt := ui.Text(entry.Command).Style(s.Width(s.Fill), s.Height(s.Fill))
						if fam != "" {
							txt = txt.Style(s.Font(fam))
						}
						ui.Row().Style(s.Gap(8)).Children(func() {
							flatButton("hist-send:"+entry.ID, "发送").OnClick(func() {
								a.sendHistoryDirect(entry.Command)
							})
							flatButton("hist-edit:"+entry.ID, "编辑").OnClick(func() {
								a.startInlineHistoryEdit(entry.ID, entry.Command)
							})
							flatButton("hist-del:"+entry.ID, "删除").OnClick(func() {
								a.deleteHistory(entry.ID)
							})
						})
					})
				}
				if i < len(items)-1 {
					// Hairline: explicit 1px height + cross-axis
					// stretch. Fill() must NOT be used here: it
					// sets width AND height to percent(100),
					// overwriting Height(1), and a percentage
					// height against this auto-height Column
					// resolves to 0 — which is why the old line
					// never painted (see the divider test).
					ui.Row().Style(s.Height(1), s.AlignSelf(s.Stretch), s.NoShrink(true), s.Background(s.Palette.Border))
				}
			}
		})
	})
}

// syncTab renders the settings panel's sync section: the WebDAV
// config form. The server never returns the password, only whether
// one is set: an empty password field on save keeps the stored one
// (server semantics), matching the WebUI. The remote backup list
// is not implemented (it needs a PROPFIND listing + restore flow);
// the button says so.
func (a *nativeApp) syncTab() {
	// Fetch the backup list once per sync-tab entry: a Watch on
	// the list state, whose apply runs at once and whenever the
	// state changes. The "idle" branch is the only one that
	// fetches, and the fetch sets loading under mu first, so a
	// failed fetch (err branch) never retriggers — only the 刷新
	// button (which clears the error back to idle) refetches.
	// The Watch is made while this section builds, so it lives
	// and dies with the section.
	ui.Watch(func() string {
		if a.wdListLoadedSig.Get() {
			return "loaded"
		}
		if a.wdListErrSig.Get() != "" {
			return "err"
		}
		if a.wdListLoadingSig.Get() {
			return "loading"
		}
		return "idle"
	}, func(state, _ string) {
		if state != "idle" {
			return
		}
		a.mu.Lock()
		if !a.wdListLoaded && !a.wdListLoading && a.wdListErr == "" {
			a.wdListLoading = true
			go a.fetchWebDAVBackups()
		}
		a.mu.Unlock()
	})
	ui.Column().Style(s.Gap(16)).Children(func() {
		ui.Column().Style(s.Background(s.Palette.Surface), s.Radius(14), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Padding(12), s.Gap(8)).Children(func() {
			ui.Text("WebDAV 服务器设置").Style(s.FontSize(14), s.FontWeight(s.Bold))
			ui.Text("服务器 URL").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			ui.TextInput(a.wdURLSig).Style(s.Width(s.Fill))
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.Column().Style(s.Gap(2)).Children(func() {
					ui.Text("用户名").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					ui.TextInput(a.wdUserSig).Style(s.Width(s.Fill))
				})
				ui.Column().Style(s.Gap(2)).Children(func() {
					ui.Text("密码 / Token").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					pw := ui.TextInput(a.webdavPassSig).Password(true)
					pw.Style(s.Width(s.Fill))
					ui.Show(a.wdPassSetSig, func() {
						ui.Text("已保存密码（留空则保持）").Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
					})
				})
			})
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.Column().Style(s.Gap(2)).Children(func() {
					ui.Text("自动备份周期（分钟）").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					ui.NumberInput(a.webdavIntFSig, 5, 10080, 1)
				})
				ui.Column().Style(s.Gap(2)).Children(func() {
					ui.Text("保留备份版本数").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					ui.NumberInput(a.webdavMaxFSig, 1, 50, 1)
				})
			})
			ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
				flatButton("webdav-save", "保存配置").OnClick(func() {
					a.saveWebDAV()
				})
				flatButton("webdav-test", "测试连接").OnClick(func() {
					a.testWebDAV()
				})
				flatButton("webdav-backup-now", "立即备份").OnClick(func() {
					a.backupWebDAVNow()
				})
				flatButton("webdav-clear-pw", "清除已保存密码").OnClick(func() {
					a.clearWebDAVPassword()
				})
			})
		})
		// Cloud backup list: the server's /api/webdav/* proxy
		// endpoints, same as the WebUI's list (history_backup_
		// prefix). Rows are vertical like the history rows:
		// filename on top, date · size below, actions below
		// that. Import (merge) respects deletion tombstones
		// (ids preserved); import (replace) restores the file
		// exactly and clears the restored ids' tombstones.
		// Delete is two-step (arm, then execute) and touches
		// only the cloud copy. All failures land on the status
		// line; the list area never goes silently blank.
		ui.Column().Style(s.Background(s.Palette.Surface), s.Radius(14), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Padding(12), s.Gap(8)).Children(func() {
			ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
				ui.Text("云端备份").Style(s.FontSize(14), s.FontWeight(s.Bold))
				flatButton("webdav-backups-refresh", "刷新").OnClick(func() {
					a.refreshWebDAVBackupList()
				})
			})
			ui.Dynamic(func() {
				// The armed delete is read here, in the Dynamic
				// body, so arming rebuilds the list with the
				// "确认删除？" label; reading it down in the row
				// closures would be a one-time read mygo vet
				// flags (and the label would not flip on arm).
				delArmed := a.wdDelArmedSig.Get()
				switch {
				case a.wdListLoadingSig.Get():
					ui.Text("正在加载备份列表…").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				case a.wdListErrSig.Get() != "":
					ui.Text("加载失败，请重试").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				case len(a.wdBackupsSig.Get()) == 0:
					ui.Text("暂无云端备份").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				default:
					backups := a.wdBackupsSig.Get()
					ui.Column().Style(s.Gap(12)).Children(func() {
						for i, f := range backups {
							file := f
							ui.Column().Style(s.Gap(4)).Children(func() {
								ui.Text(file.Name).Style(s.FontSize(13))
								ui.Text(file.Mod+" · "+file.Size).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
								ui.Row().Style(s.Gap(6), s.Wrap(true)).Children(func() {
									flatButton("webdav-backup-import-merge:"+file.Name, "导入（合并）").OnClick(func() {
										a.importWebDAVBackup(file.Name, true)
									})
									flatButton("webdav-backup-import-replace:"+file.Name, "导入（替换）").OnClick(func() {
										a.importWebDAVBackup(file.Name, false)
									})
									delLbl := "删除"
									if delArmed == file.Name {
										delLbl = "确认删除？"
									}
									flatButton("webdav-backup-del:"+file.Name, delLbl).OnClick(func() {
										// Two-step delete, mirroring
										// the history clear's armed
										// pattern.
										if peekSig(a.wdDelArmedSig) == file.Name {
											setSig(a.wdDelArmedSig, "")
											a.deleteWebDAVBackupFile(file.Name)
										} else {
											setSig(a.wdDelArmedSig, file.Name)
											a.invalidate()
										}
									})
								})
							})
							if i < len(backups)-1 {
								ui.Row().Style(s.Height(1), s.AlignSelf(s.Stretch), s.NoShrink(true), s.Background(s.Palette.Border))
							}
						}
					})
				}
			})
		})
	})
}

// appearanceTab renders the settings panel's appearance section
// as TWO card groups: "外观" (app chrome theme toggle — saves
// immediately — plus terminal theme, system font, size) and
// "终端行为" (scrollback only, with this
// section's own Save button). The old standalone terminal
// section is gone; its items live here, minus the deleted
// line-ending setting. Font: when fc-list yields system families
// they are the only choices (Jemy's settled direction, flat list,
// no presets); otherwise a free text field.
func (a *nativeApp) appearanceTab() {
	ui.Column().Style(s.Gap(16)).Children(func() {
		ui.Column().Style(s.Background(s.Palette.Surface), s.Radius(14), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Padding(12), s.Gap(8)).Children(func() {
			ui.Text("外观").Style(s.FontSize(14), s.FontWeight(s.Bold))
			// Icon shows the TARGET theme: sun in dark mode, moon in light
			// mode, with the matching tooltip. A Dynamic on
			// settingsSig swaps the icon and tip when the theme flips.
			ui.Dynamic(func() {
				themeIcon := iconNight
				themeTip := "切换到深色"
				if a.settingsSig.Get().Dark {
					themeIcon = iconDay
					themeTip = "切换到浅色"
				}
				ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
					ui.Text("界面主题").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					flatIconButton("appearance-theme", themeIcon).Tooltip(themeTip).OnClick(func() {
						a.toggleAppTheme()
					})
				})
			})
			ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
				ui.Column().Style(s.Gap(2)).Children(func() {
					ui.Text("终端配色").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					ui.Select(a.setTermThemeSig, termThemeOptions)
				})
				ui.Column().Style(s.Gap(2)).Children(func() {
					ui.Text("代码字体").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					// The family list comes from fc-list at startup;
					// a test-built app has none, so it gets a free
					// text field instead. The Select's options are
					// a func: the current family is prepended when
					// it is not in the list, and the list follows
					// both signals live.
					ui.Dynamic(func() {
						if len(a.fontFamsSig.Get()) > 0 {
							ui.Select(a.setFontFamilySig, func() []string {
								fontOpts := a.fontFamsSig.Get()
								if cur := a.setFontFamilySig.Get(); cur != "" {
									found := false
									for _, f := range fontOpts {
										if f == cur {
											found = true
											break
										}
									}
									if !found {
										fontOpts = append([]string{cur}, fontOpts...)
									}
								}
								return fontOpts
							})
						} else {
							ui.TextInput(a.setFontFamilySig).Style(s.Width(s.Fill))
						}
					})
				})
			})
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.Column().Style(s.Gap(2)).Children(func() {
					ui.Text("字号大小").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					ui.NumberInput(a.setFontSizeFSig, 11, 22, 1)
				})
			})
		})
		ui.Column().Style(s.Background(s.Palette.Surface), s.Radius(14), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Padding(12), s.Gap(8)).Children(func() {
			ui.Text("终端行为").Style(s.FontSize(14), s.FontWeight(s.Bold))
			ui.Column().Style(s.Gap(2)).Children(func() {
				ui.Text("最大回滚行数 (Scrollback)").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				ui.NumberInput(a.setScrollFSig, 1000, 100000, 1000)
			})
			// No auto-scroll checkbox: the old AutoScroll switch
			// vetoed wheel and Shift+PageUp/Down in the terminal
			// callbacks, which froze the viewport while it
			// defaulted ON — and the plugin exposes no
			// scroll-to-bottom call, so "force back to bottom on
			// new data" cannot be implemented honestly. Scrolling
			// is the plugin's native behavior now (wheel and
			// Shift+PageUp/Down scroll the scrollback, stay when
			// scrolled up, follow at the bottom); see README.
			// Copy-on-select: the v0.7.4 plugin copies a mouse
			// selection to the clipboard as it ends (and Select
			// All too) when CopyOnSelect is on; the switch below
			// saves with this section and applies to existing
			// terminals at once via SetCopyOnSelect.
			ui.Column().Style(s.Gap(2)).Children(func() {
				ui.Checkbox(a.setCopyOnSelectSig, "选中即复制")
				ui.Text("松开鼠标即把选中文字复制到剪贴板").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
			// Local terminal multiplexer: tmux attach-or-create
			// (default) or a raw login shell. The session name
			// only applies in tmux mode; both only affect a NEW
			// local terminal, like scrollback. No live apply to
			// a running shell: it already has its session.
			ui.Column().Style(s.Gap(2)).Children(func() {
				ui.Text("本地终端复用器").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				ui.Select(a.setMultiplexerSig, multiplexerOptions)
				ui.Text("tmux：新建本地终端时 attach 或创建会话；无：直接跑登录 shell").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
			ui.Column().Style(s.Gap(2)).Children(func() {
				ui.Text("tmux 会话名").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				ui.TextInput(a.setTmuxSessionSig).Style(s.Width(s.Fill)).Disabled(func() bool { return a.setMultiplexerSig.Get() != multiplexerTmux })
			})
			ui.Row().Style(s.Gap(8)).Children(func() {
				flatButton("appearance-save", "保存").OnClick(func() {
					a.applyAppearanceSettings()
				})
			})
		})
	})
}

// repoURL is the project's home: the About section links here,
// and the version links to its commit page.
const repoURL = "https://github.com/jemyzhang/go-serial-over-socket"

// aboutTab renders the About section: version, links, copyright
// and the framework it is built with. The version links to its
// commit on GitHub when the commit is known, so a branch build
// is identifiable at a glance.
func (a *nativeApp) aboutTab() {
	// No card around this: the section is a few plain lines
	// and links, kept flat on purpose (2026-12-09). No title
	// of its own either: the section header already says it,
	// so a third "关于" here would stack the word three times.
	ui.Column().Style(s.Gap(8)).Children(func() {
		ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
			ui.Text("版本").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			if commit := displayCommit(); commit != "" {
				ui.Link(versionString(), repoURL+"/commit/"+commit)
			} else {
				ui.Text(versionString())
			}
		})
		ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
			ui.Text("GitHub").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			ui.Link("github.com/jemyzhang/go-serial-over-socket", repoURL)
		})
		ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
			ui.Text("版权").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			ui.Text("MIT License，Copyright 2026 Jemy Zhang")
		})
		ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
			ui.Text("MyGo").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			ui.Text("Built with MyGo " + guiMyGoVersion)
			ui.Link("mygo.run", "https://mygo.run")
		})
		ui.Row().Style(s.Gap(8), s.Wrap(true)).Children(func() {
			ui.Text("更新").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			ui.Button("检查更新").Key("about-check-update").OnClick(func() {
				go a.checkUpdateManual()
			})
		})
	})
}

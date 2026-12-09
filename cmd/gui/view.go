package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo/plugins/terminal"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// snapshot is the view's read-only copy of app state. It used to be
// taken once per frame so the view never read the live map (mutated
// by WS callbacks) directly; in the retained mode the view reads
// signals instead, and snapshot survives only as a test/inspection
// helper (localterm_test.go reads app.snapshot().localTerm) — the
// view no longer uses it.
type snapshot struct {
	p        palette
	ports    map[string]PortInfo
	portIDs  []string
	selected string
	terms    map[string]*termSession
	// localTerm is the open split-pane local terminal, if any
	// (copied under mu like terms).
	localTerm *localTerminal
	localMode bool
	settings  Settings
	fontFams  []string
	wsConn    bool
	history   []HistoryEntry
	wdPassSet bool
	logState  map[string]portLogState
	breath    float32 // toolbar dot flash target, stepped (see startBreathing)
	// Cloud backup list state (sync tab), copied under mu like
	// the rest: the fetch goroutine writes the app fields, the
	// render thread must only read this snapshot, never the
	// fields directly (or -race catches the pair).
	wdBackups     []webdavBackupFile
	wdListLoading bool
	wdListLoaded  bool
	wdListErr     string
	wdDelArmed    string
}

func (a *nativeApp) snapshot() snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	ports := make(map[string]PortInfo, len(a.ports))
	for id, info := range a.ports {
		ports[id] = info
	}
	terms := make(map[string]*termSession, len(a.terms))
	for id, sess := range a.terms {
		terms[id] = sess
	}
	snap := snapshot{
		ports:         ports,
		portIDs:       append([]string(nil), a.portIDs...),
		selected:      a.selected,
		terms:         terms,
		localTerm:     a.localTerm,
		localMode:     a.embedded != nil,
		settings:      a.settings,
		fontFams:      a.fontFams,
		wdPassSet:     a.wdPassSet,
		wsConn:        a.wsConnected,
		history:       append([]HistoryEntry(nil), a.history...),
		breath:        a.breathTarget,
		wdBackups:     append([]webdavBackupFile(nil), a.wdBackups...),
		wdListLoading: a.wdListLoading,
		wdListLoaded:  a.wdListLoaded,
		wdListErr:     a.wdListErr,
		wdDelArmed:    peekSig(a.wdDelArmedSig),
	}
	// Recording indicators come from local files, not the
	// server. snapshot holds the app mutex here, so this is
	// the one place that nests app mutex -> recMu; no path
	// takes them in the reverse order (see recording.go).
	a.recMu.Lock()
	if len(a.recordings) > 0 {
		snap.logState = make(map[string]portLogState, len(a.recordings))
		for id, rec := range a.recordings {
			snap.logState[id] = portLogState{filename: rec.path, size: rec.size}
		}
	}
	a.recMu.Unlock()
	return snap
}

func formatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

// closeIfHelpOpen closes the help overlay if it is open and
// reports whether it did: window shortcuts offer every key to
// the overlay first, so a key pressed to dismiss help never
// reaches its action.
func (a *nativeApp) closeIfHelpOpen() bool {
	if peekSig(a.helpOpenSig) {
		a.closeHelp()
		return true
	}
	return false
}

// cmdDropdownOpen reports whether the command bar's history
// dropdown is showing: a non-empty match list, non-blank input,
// and not hidden by Esc or a send. The window-level Esc handler
// and the input's own Esc handler both read it.
func (a *nativeApp) cmdDropdownOpen() bool {
	return len(peekSig(a.cmdListSig)) > 0 && strings.TrimSpace(peekSig(a.cmdInputSig)) != "" && !peekSig(a.cmdHistHideSig)
}

// render builds the Tern-style layout once: a Row with the main
// column (slim toolbar + terminal + command bar) taking the
// remaining width and, when open, the fixed 400px settings panel
// docked on the right — the terminal narrows instead of being
// covered, and the panel's size never changes with its content.
// Add-port is the only modal left; history editing is inline.
// The view runs once at mount; everything that used to be
// re-read per frame now lives in signals, bindings (style funcs,
// ui.Text funcs), ui.Show / ui.For / ui.Dynamic branches, and
// ui.Watch effects below. Nothing in a view body writes a signal.
func (a *nativeApp) render() {
	// Create-only: the mirrors were synced by newNativeApp
	// before the window existed (tests sync with
	// ensureSignals), and invalidate syncs them afterwards.
	// A sync here would write signals in the view body, which
	// the retained mode reports as OwnedWrites.
	a.ensureSignalStructs()
	c := ui.Current()
	a.setCtx(c)
	// Toasts show below the toolbar, centered (see toast.go): the status
	// line is gone, so this is where operational messages go.
	// ToastViewportBase is called in the view, before any toast
	// shows; the framework re-pushes the layer each frame.
	ui.ToastViewportBase(toastViewport, toastRow)
	// The widget theme defaults to the OS appearance, but the app
	// chrome follows settings.Dark — on a dark desktop with the
	// app in light mode, default-styled widgets (plain Text,
	// Button, TextInput, Select, NumberInput) would render
	// dark-theme colors on light backgrounds. A Watch on Dark
	// applies the theme at mount (apply runs at once) and on
	// every change; widgetTheme also sets the tooltip inverse
	// colors (see theme.go). SetThemes is not used: it follows
	// the system appearance, not settings.Dark.
	ui.Watch(func() bool { return a.settingsSig.Get().Dark }, func(dark, _ bool) {
		c.SetTheme(widgetTheme(dark))
	})
	// The window-wide shortcuts (see shortcuts.go): the terminal
	// plugin's OnKey runs before these and returns false for
	// these keys, so they still fire with a terminal focused;
	// Ctrl+S / Ctrl+, / Ctrl+Shift+Left/Right are claimed there
	// instead (see terminalKeyHandled), so the two levels never
	// both fire. While the help overlay is open, every one of
	// them only closes the overlay (the overlay's own OnKey
	// catches the rest).
	ui.Shortcut(ui.Ctrl, ui.KeyComma, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.toggleSettings()
	})
	// Ctrl+Shift+Left/Right switches the visible terminal to the
	// adjacent port wherever the focus is, unless a focused
	// element handled the key first; the terminal's OnKey covers
	// the terminal-focused case (see terminalKeyHandled).
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyLeft, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.selectAdjacentPort(-1)
	})
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyRight, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.selectAdjacentPort(1)
	})
	// Ctrl+Shift+F opens the find bar on the focused terminal
	// pane (Ghostty's Linux find key; Ctrl+F would steal the
	// serial ^F and the shell's forward-char). The Shortcut
	// claims the key window-wide, so the terminal never sees it:
	// the plugin binds no find key, and an unclaimed key would
	// reach the serial line or the shell as text.
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyF, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.openFindBar()
	})
	// Ctrl+Shift+Enter toggles the local terminal (open on
	// the saved split layout, close when open).
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyEnter, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.toggleLocalTerminal()
	})
	// Ctrl+Shift+L grows the focused terminal pane to the
	// full terminal area, and back.
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyL, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.toggleZoom()
	})
	// Ctrl+Shift+K clears the focused terminal pane's screen.
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyK, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.clearFocusedPane()
	})
	// Ctrl+Shift+? opens the shortcut help overlay.
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeySlash, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.openHelp()
	})
	// Ctrl+Shift+[ / ] moves the focus to the first /
	// second terminal pane: left / right side by side,
	// above / below stacked.
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyBracketLeft, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.focusPane(findPaneSerial)
	})
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyBracketRight, func() {
		if a.closeIfHelpOpen() {
			return
		}
		a.focusPane(findPaneLocal)
	})
	// Esc closes the settings panel — EXCEPT when the command
	// bar's dropdown is open (then Esc closes only the dropdown)
	// or an inline history edit is active (then Esc cancels the
	// edit): the element handlers run before window shortcuts
	// and consume the key in those cases, so this only fires
	// when neither applies — the conditions below are a second
	// guard for the case where the focus is elsewhere.
	ui.Shortcut(0, ui.KeyEscape, func() {
		if a.closeIfHelpOpen() {
			return
		}
		if !peekSig(a.settingsOpenSig) || a.cmdDropdownOpen() || peekSig(a.histEditIDSig) != "" {
			return
		}
		a.cancelSettings()
	})
	// Edit tracker for the command bar (was the per-frame
	// cmdInput != prevCmdInput check): a typed edit rebuilds the
	// dropdown list, drops any stale selection, and re-shows
	// the dropdown. A navigation fill syncs prevCmdInput itself,
	// so it never reaches here. A Watch, not an Effect: its
	// apply may write signals.
	ui.Watch(func() string { return a.cmdInputSig.Get() }, func(v, _ string) {
		if v == a.prevCmdInput {
			return
		}
		a.prevCmdInput = v
		setSig(a.cmdHistHideSig, false)
		setSig(a.cmdHistIdxSig, -1)
		setSig(a.cmdListSig, historyMatches(v, peekSig(a.historySig)))
	})
	// Caret-to-end after a history fill (was the per-frame
	// cmdCaretEnd consumption in cmdBarView): the Watch runs
	// after the text binding applied the filled text, so the
	// selection lands on the new text, not the old. Handlers
	// run batched, so a direct SetTextSelection in a fill
	// handler would run before the binding applied the text.
	ui.Watch(func() bool { return a.cmdCaretEndSig.Get() }, func(v, _ bool) {
		if !v {
			return
		}
		setSig(a.cmdCaretEndSig, false)
		if el := a.cmdInputEl; el != nil {
			n := len([]rune(peekSig(a.cmdInputSig)))
			el.SetTextSelection(n, n)
		}
	})
	// Focus requests are consumed at build time in the pane
	// views (see serialPaneView / localPaneView): a pending
	// flag, or a terminal built for a different port than the
	// last focused one, mounts its element focused. The
	// earlier focus Watches are gone — they ran before the
	// Dynamic rebuild and focused the stale element, which
	// the rebuild then retired (focus lost).
	// Panel close drops un-saved staging edits across all
	// sections (was the wasOpen && !settingsOpen check at the
	// end of render).
	ui.Watch(func() bool { return a.settingsOpenSig.Get() }, func(open, prev bool) {
		if prev && !open {
			a.reloadPanelStaging()
		}
	})
	// The find bar belongs to the terminal it was opened on: when
	// the serial pane's terminal changes (a port switch) or the
	// local terminal is replaced, hide the bar (it keeps its
	// query for the next open). Was the per-frame st.term != term
	// check in findBarOverlay; a Watch, not a write in the view
	// body. hideFindBar no-ops when the bar is already hidden,
	// so the first run (prev "") is harmless.
	ui.Watch(func() string { return a.selectedSig.Get() }, func(v, prev string) {
		if v != prev {
			a.hideFindBar(findPaneSerial)
		}
	})
	ui.Watch(func() *localTerminal { return a.localTermSig.Get() }, func(v, prev *localTerminal) {
		if v != prev {
			a.hideFindBar(findPaneLocal)
		}
	})
	// The focused pane follows the visible panes: when the serial
	// pane disappears (last port gone, selection cleared) while
	// a local terminal is open, the local pane becomes the
	// focused one — otherwise the find bar would open on a pane
	// that no longer exists, and Ctrl+Shift+F would be a no-op
	// with only a local terminal. Was the per-frame findPane
	// update in 0.7.4's pane views. Only the disappearing
	// direction needs it: closing the local terminal already
	// focuses the serial pane via localFocusPending, and the
	// flag below moves the actual keyboard focus there too
	// (the OnFocus then records it, as usual).
	ui.Watch(func() bool {
		sel := a.selectedSig.Get()
		_, ok := a.termsSig.Get()[sel]
		return sel != "" && ok
	}, func(visible, prev bool) {
		if prev && !visible && peekSig(a.localTermSig) != nil {
			setSig(a.findPaneSig, findPaneLocal)
			a.localFocusPending = true
		}
	})

	ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(colorTermBg)).Children(func() {
		// MinWidth(0) is the CSS min-width: 0 fix, and it is
		// load-bearing here: the horizontal Split sizes its
		// panes with a fixed Width + NoShrink from the room at
		// the last layout, so the column's min-content width is
		// the stale split width (full window while the local
		// terminal was alone). Without this the Row cannot
		// shrink the column below that when the settings panel
		// opens, and the panel is laid out off the right edge
		// of the window instead of beside the terminals.
		ui.Column().Style(s.Grow(1), s.Shrink(1), s.MinWidth(0), s.Height(s.Fill)).Children(func() {
			a.toolbarView()
			a.terminalView()
		})
		ui.Show(a.settingsOpenSig, func() {
			a.settingsPanel()
		})
	})

	// The add-port modal overlays the window (ui.Dialog dismisses
	// on outside click / Escape, mirroring the WebUI modal-overlay
	// behavior). History editing is inline in its row now, so this
	// is the only modal left.
	ui.Dialog(a.addOpenSig, func(panel ui.Element) {
		ui.Column().Style(s.Padding(16), s.Gap(8)).Children(func() {
			ui.Text("添加串口设备").Style(s.FontSize(15), s.FontWeight(s.Bold))
			ui.Text("端口路径 / 名称").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			ui.TextInput(a.addPathSig).Style(s.Width(s.Fill))
			ui.Text("别名（可选）").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			ui.TextInput(a.addAliasSig).Style(s.Width(s.Fill))
			ui.Row().Style(s.Gap(8)).Children(func() {
				flatButton("add-cancel", "取消").OnClick(func() {
					setSig(a.addOpenSig, false)
				})
				flatButton("add-confirm", "确认添加").OnClick(func() {
					a.submitAddPort()
				})
			})
		})
	})
	// The shortcut help overlay (Ctrl+Shift+?): a dimmed window
	// with the shortcut list on a centered card, above the rest
	// of the UI. Any key closes it; clicks do not.
	a.helpOverlay()
}

// quietButton is a plain-text toolbar button: muted text on a
// transparent background, with the hover background only while
// the pointer is over it. Borderless: the theme button's outline
// is killed explicitly, or every toolbar button would still draw
// its box.
func quietButton(key, label string, color s.Color) ui.Element {
	return ui.Button(label).Key(key).Style(
		s.Background(s.RGBA(0, 0, 0, 0)),
		s.BorderWidth(0), s.BorderColor(s.RGBA(0, 0, 0, 0)),
		s.TextColor(color),
		s.Hover(s.Background(s.Palette.SurfaceHover)),
	)
}

// pillButtonHeight is the explicit height, in DIPs, of all three pill
// buttons. mygo's Row() defaults its cross-axis alignment to Center
// (not Stretch), so without it each button keeps its own natural
// height — the old ⏻ text glyph's fallback-font line box was ~28
// DIPs tall while the dot's was ~20, which is why hovering ⏻
// showed a taller fill box than hovering the dot. 20 matches the
// natural height (14px theme font line ~16-17 plus 2px/2px padding)
// within a DIP; the buttonRow centers all three, so equal height
// means coincident boxes, not just equal size. The ⏻ is an SVG
// now, so the tall-box cause is gone; the explicit height stays —
// it is what keeps the three hover fills coincident.
const pillButtonHeight = 20

// connectIconButton builds the pill's power button: the SVG power
// icon (see icons.go) on the same plain button iconButton builds —
// transparent background, no border, theme-radius hover fill, pill
// Padding(2, 4) and pillButtonHeight. The old ⏻ text glyph needed
// ButtonBase plus a powerGlyphNudgeY Translate because its
// fallback-font ink rode high and its line box was taller than
// the dot's; the SVG's ink is centered in its own box, so
// iconButton (ui.Button) does the job and the nudge went away
// with the glyph.
func connectIconButton(key string, color s.Color, tip string) ui.Element {
	return iconButton(key, iconPower, color).Style(s.Padding(2, 4), s.Height(pillButtonHeight)).Tooltip(tip)
}

// flatButton is the app-wide panel/modal button: flat fill, no
// border, darker on hover (the theme button's styleFn bails out
// once the background is overridden, so the hover fill here is
// the only hover effect). Native dialogs and system menus are
// exempt — they are not app buttons.
func flatButton(key, label string) ui.Element {
	return ui.Button(label).Key(key).Style(
		s.Background(s.Palette.SurfaceHover),
		s.BorderWidth(0), s.BorderColor(s.RGBA(0, 0, 0, 0)),
		s.Hover(s.Background(s.Palette.Border)),
	)
}

// portInfo returns the current PortInfo for id from the port-list
// mirror (the view's source of truth for port state). Bindings
// read it through Get so they re-evaluate when the list changes.
func (a *nativeApp) portInfo(id string) (PortInfo, bool) {
	for _, info := range a.portListSig.Get() {
		if info.ID == id {
			return info, true
		}
	}
	return PortInfo{}, false
}

// toolbarView renders the single slim (46px) toolbar: every port
// as one pill tab on the left, icon actions on the right. The
// pills are NOT buttons: a pill is a plain Row (small 10px
// radius, no border, no boxy fill) whose OnClick comes from the
// generic Element API — the previous flat-button strip
// with its visible scrollbar was rejected for looking like a
// row of buttons. Each pill holds, in order, the lamp dot +
// the name (alias when set, else the port id) + the short
// config (baudrate only) + a thin divider + three small icon
// buttons (scheme A): power connect/disconnect, record,
// settings icon. A click on a button performs only that button's
// action, never switches the terminal; a click on the pill
// body switches it. There is no right-click menu on pills —
// its items moved into the buttons. The full detail (path ·
// baud frame · vendor) lives in the pill's native hover
// tooltip, and each button has its own tip. The lamp's
// color IS the state (green = connected and still, amber =
// connecting, red = disconnected or error); flashing means
// recording and nothing else — a connected port that records
// flashes green on the ticker-flipped snapshot target (see
// startBreathing), every other lamp is static.
// The selected pill gets bright text on a light fill, the rest
// stay muted plain text.
// There is deliberately NO scroll container here, so no
// scrollbar can ever appear: mygo v0.4.8 has no
// hide-scrollbar API, so many ports compress instead — the
// strip and each pill shrink, and both texts are SingleLine
// with an ellipsis, so the row always fits one line.
//
// The pills come from a ui.For over portListSig, keyed by port
// id: a port whose info changes (connect, alias) re-runs its row,
// a port added or removed adds or drops a row, and a reorder
// moves rows. What a For row does NOT track is state that lives
// outside PortInfo — the selection, the recording set, the breath
// ticker — so those read through bindings: the pill background
// and name color are style funcs on selectedSig, the lamp dot is
// a color func on portListSig + logStateSig + breathSig, and the
// record button sits in a ui.Dynamic on logStateSig.
// toolbarHeight is the toolbar's fixed height (see toolbarView):
// the toast viewport sits one gap below it, so the two stay in
// sync instead of a magic offset.
const toolbarHeight = 46

func (a *nativeApp) toolbarView() {
	ui.Column().Children(func() {
		ui.Row().Style(s.Height(toolbarHeight), s.Padding(0, 18), s.Gap(10), s.Background(colorTermBg)).Children(func() {
			ui.Show(func() bool { return len(a.portListSig.Get()) > 0 }, func() {
				strip := ui.Row().Style(s.Gap(4), s.Shrink(1), s.MinWidth(0)).Children(func() {
					ui.For(a.portListSig, func(info PortInfo) string { return info.ID }, func(info PortInfo) {
						pid := info.ID
						// The pill element, kept by Ref so the
						// drop handler below can read its live
						// center at drop time. Refs are plain
						// element values (not signals), and a
						// dead pill reports an empty Bounds,
						// so stale entries are skipped by the
						// W > 0 check.
						var pillEl ui.Element
						pill := ui.Row().Key("toolbar-pill:"+pid).Ref(&pillEl).Style(
							s.Radius(10), s.Padding(4, 8), s.Gap(6), s.Shrink(1),
							// Selected and hover fills in one
							// Dynamic: Hover's attributes must be
							// constants, so a func inside Hover
							// panics — the Dynamic re-evaluates
							// on selection change and yields
							// constant attrs each time. Selected
							// keeps its fill on hover; the rest
							// take the hover fill.
							s.Dynamic(func() s.Attr {
								if a.selectedSig.Get() == pid {
									return s.Of(s.Background(s.Palette.Surface), s.Hover(s.Background(s.Palette.Surface)))
								}
								return s.Of(s.Background(s.RGBA(0, 0, 0, 0)), s.Hover(s.Background(s.Palette.SurfaceHover)))
							}),
						).Children(func() {
							// Lamp: color is the state, flash
							// means recording only. A
							// recording port's lamp takes
							// the ticker-flipped target (1.0
							// or 0.45) directly — a step flash
							// on a 1.8s cycle, not a smooth
							// animation (a smooth Animate
							// interpolation used to live here,
							// but its duration matched the
							// ticker period, so the animation
							// never settled and mygo kept
							// redrawing the whole window at
							// display refresh rate, driving
							// CPU up with window size; the
							// stepped version redraws once
							// per 900ms tick instead). Every
							// other lamp is static at full
							// opacity. The func reads the
							// list itself: the For row only
							// re-runs when this port's info
							// changes, and the flash must
							// move on the ticker alone.
							dotIcon(func() s.Color {
								info, _ := a.portInfo(pid)
								_, recording := a.logStateSig.Get()[pid]
								return lampDotColor(info, recording, a.breathSig.Get())
							})
							texts := portPillTexts(info)
							for i, txt := range texts {
								if i == 0 {
									ui.Text(func() string {
										info, _ := a.portInfo(pid)
										return portPillTexts(info)[0]
									}).Style(s.FontSize(12), s.TextColor(func() s.Color {
										if a.selectedSig.Get() == pid {
											return s.Palette.Text
										}
										return s.Palette.TextMuted
									}), s.SingleLine(true), s.Ellipsis("…"))
								} else {
									ui.Text(func() string {
										info, _ := a.portInfo(pid)
										return portPillTexts(info)[1]
									}).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), s.SingleLine(true), s.Ellipsis("…"))
								}
								_ = txt
							}
							// Scheme A button zone, after a thin
							// divider: power connect/disconnect,
							// dot record, settings icon. Each is
							// its own clickable element, so a
							// click on a button performs only
							// that button's action: mygo
							// delivers a click to the deepest
							// interactive element, so the
							// pill's OnClick below stays silent
							// for button clicks (the proven
							// record-dot pattern). Disabled
							// states are action-gated, not
							// native-Disabled — see
							// pillConnectButton. Each button
							// has its own tip, which wins
							// over the pill's tip (innermost
							// tip shows).
							ui.Row().Style(s.Width(1), s.Height(18), s.Background(s.Palette.Border))
							// Tight button group: the three icon
							// buttons sit in their own Row at
							// Gap 2 with 2px/4px padding, so the
							// icons sit ~10px apart instead of
							// ~22px, and all three share the
							// explicit pillButtonHeight (mygo
							// Rows center their children across
							// the axis, so natural heights would
							// leave the hover fills uneven).
							// The pill info zone keeps
							// its Gap 6, and quietButton itself
							// is untouched (other quietButtons
							// keep the theme default padding).
							ui.Row().Style(s.Gap(2)).Children(func() {
								connColor, connTip, connAction, connDisabled := pillConnectButton(info)
								connectIconButton("toolbar-connect:"+pid, connColor, connTip).OnClick(func() {
									if connDisabled {
										return
									}
									switch connAction {
									case "disconnect":
										a.disconnectPort(pid)
									case "connect":
										a.connectPort(pid)
									}
								})
								// The record button's color and
								// tip follow the recording set,
								// which the For row does not
								// track: a Dynamic on logStateSig
								// rebuilds just this button when
								// a recording starts or stops.
								ui.Dynamic(func() {
									_, recording := a.logStateSig.Get()[pid]
									recColor, recTip, recDisabled := pillRecordButton(info, recording)
									iconButton("toolbar-record:"+pid, iconRecord, recColor).Style(s.Padding(2, 4), s.Height(pillButtonHeight)).Tooltip(recTip).OnClick(func() {
										if !recDisabled {
											a.toggleLoggingFor(pid)
										}
									})
								})
								iconButton("toolbar-settings:"+pid, iconSettings, s.Palette.Text).Style(s.Padding(2, 4), s.Height(pillButtonHeight)).Tooltip("设置").OnClick(func() {
									a.openPortSettings(pid)
								})
								// A retained (hardware-gone) pill
								// carries its own close button:
								// the window stays until the user
								// closes it here — the only
								// close entry; the banner in the
								// terminal pane is only a sign.
								if info.Gone {
									iconButton("toolbar-close:"+pid, iconClose, s.Palette.TextMuted).Style(s.Padding(2, 4), s.Height(pillButtonHeight)).Tooltip("关闭窗口").Label("关闭窗口").OnClick(func() {
										a.closeRetainedPort(pid)
									})
								}
							})
						})
						pill = pill.Tooltip(func() string {
							info, _ := a.portInfo(pid)
							return portTooltip(info)
						})
						// Drag: the pill is a drag source for
						// its port id. A press that does not
						// move is still a click (the pill
						// switches); a press that moves drags
						// the pill and is no click, per the
						// Drag contract.
						pill = pill.Drag(pid)
						// No right-click menu on pills anymore:
						// its connect/disconnect and settings
						// items moved into the button zone
						// above. Switching is the left click
						// on the pill body (and the panel's
						// port rows). The terminal view's own
						// native right-click menu is untouched
						// — only the pill menu is gone.
						pill.OnClick(func() {
							a.selectPort(pid)
							// Focus the newly shown terminal:
							// its AutoFocus fires on appearance
							// only, and a pill switch does not
							// reliably re-trigger it, so ask
							// explicitly (consumed by the
							// focus Watch in render). Hide the
							// command dropdown too, or the
							// input's per-frame Focus would yank
							// focus right back while it is open;
							// it reappears on the next input
							// edit. Pill buttons never reach
							// here (a button click leaves the
							// pill's OnClick silent), so the
							// settings button keeps the panel's
							// focus rules.
							a.termFocusPending = true
							setSig(a.cmdHistHideSig, true)
						})
						// Keep the element for the drop index
						// below: the map is plain (UI thread
						// only — builders and the drop handler
						// run there), and a stale entry reports
						// an empty Bounds.
						if a.pillEls == nil {
							a.pillEls = map[string]ui.Element{}
						}
						a.pillEls[pid] = pillEl
					})
				})
				// Drop to reorder: the strip is the single drop
				// target — the pills themselves take no drops,
				// so the innermost-target rule never splits a
				// drop between a pill and the strip. The dragged
				// port lands where the pointer released: before
				// the first pill whose center is right of it,
				// else at the end. OnDrop's point is in the
				// window, as are Bounds; if the pointer is off
				// the strip the centers still decide, and a
				// drop with no live centers is left alone
				// rather than guessed.
				strip.OnDrop(func(dropped string, at ui.Point) {
					ids := make([]string, 0, len(a.portListSig.Peek()))
					for _, info := range a.portListSig.Peek() {
						ids = append(ids, info.ID)
					}
					centers := make([]float32, 0, len(ids))
					centerIDs := make([]string, 0, len(ids))
					for _, id := range ids {
						if el, ok := a.pillEls[id]; ok {
							if b := el.Bounds(); b.W > 0 {
								centers = append(centers, b.X+b.W/2)
								centerIDs = append(centerIDs, id)
							}
						}
					}
					if len(centerIDs) == 0 {
						return
					}
					idx := 0
					for i, cx := range centers {
						if centerIDs[i] == dropped {
							continue
						}
						if cx < at.X {
							idx++
						}
					}
					a.movePortTo(dropped, idx)
				})
			})
			ui.Show(func() bool { return len(a.portListSig.Get()) == 0 }, func() {
				dotIcon(s.Palette.TextMuted)
				quietButton("toolbar-port", "未选择串口", s.Palette.TextMuted).OnClick(func() {
					a.openSettingsSection(settingsTabPorts)
				})
			})
			// "+" opens the single global local terminal beside
			// the selected serial terminal (browser-tab style).
			// It lives in the toolbar row itself, not in the
			// pill row, so it is always there — including with
			// no serial ports at all. Greyed while the split
			// is open — v1 allows one; openLocalTerminal is a
			// no-op in that case too.
			iconButton("toolbar-local-term", iconPlus, s.Palette.TextMuted).Style(s.Padding(2, 4), s.Height(pillButtonHeight)).Disabled(func() bool { return a.localTermSig.Get() != nil }).Tooltip("新建本地终端").OnClick(func() {
				a.openLocalTerminal(false)
			})
			ui.Spacer()
			// Toolbar actions, final set: save output /
			// gear, icon-only with native hover tooltips
			// (like the Web UI's icon buttons). Recording
			// no longer lives here: each pill carries its
			// own record button, so ports record independently.
			// No clear button (the terminal's native
			// right-click menu already clears), no
			// connect/disconnect button (each pill's power
			// button and the panel's port rows own that).
			// The icons are Jemy's SVGs (see icons.go),
			// drawn in the text color.
			iconButton("toolbar-find", iconSearch, s.Palette.TextMuted).Tooltip("查找").OnClick(func() {
				a.openFindBar()
			})
			iconButton("save-output", iconDownload, s.Palette.TextMuted).Tooltip("保存输出").OnClick(func() {
				a.saveOutputFor(peekSig(a.selectedSig))
			})
			iconButton("open-settings", iconSettings, s.Palette.TextMuted).Tooltip("设置").OnClick(func() {
				a.openSettings()
			})
		})
		ui.Row().Style(s.Height(1), s.Width(s.Fill), s.Background(s.Palette.Border))
	})
}

// settingsPanel renders the Tern-style settings side panel: fixed
// 400px wide, full height, docked right of the terminal. Its size
// never changes with its content — the body scrolls internally,
// the header/search/icons stay fixed. There is NO footer save
// bar: every section saves where it lives (its own Save button,
// or immediately), and closing the panel or switching categories
// reloads un-saved staging away. Category icons filter the
// sections (click the active one again to show all); the search
// box filters by section number, label, title, and description.
// Section numbers are fixed per category, so filtering never
// renumbers them.
func (a *nativeApp) settingsPanel() {
	ui.Column().Style(s.Width(400), s.Height(s.Fill), s.Background(colorTermBg)).Children(func() {
		ui.Row().Style(s.Height(52), s.Padding(0, 20), s.Gap(10)).Children(func() {
			ui.Row().Style(s.Gap(6)).Children(func() {
				ui.Icon(iconSettings).Style(s.FontSize(15))
				ui.Text("Settings").Style(s.FontSize(15), s.FontWeight(s.Bold))
			})
			ui.Spacer()
			iconButton("panel-close", iconClose, s.Palette.TextMuted).OnClick(func() {
				a.cancelSettings()
			})
		})
		ui.Row().Style(s.Padding(0, 20)).Children(func() {
			ui.TextInput(a.panelSearchSig).Style(s.Width(s.Fill), s.Radius(10), s.Background(s.Palette.SurfaceHover))
		})
		// The category tabs read panelSectionSig, so they live
		// in a Dynamic: it rebuilds the row when the active
		// category changes, and plain values inside stay fresh.
		ui.Dynamic(func() {
			active := a.panelSectionSig.Get()
			ui.Row().Style(s.Padding(14, 20, 0, 20), s.Gap(4)).Children(func() {
				for _, sec := range settingsSections {
					sec := sec
					btn := iconButton("panel-section:"+sec.id, sec.icon, s.Palette.TextMuted)
					if active == sec.id {
						btn = btn.Style(s.Background(s.Palette.SurfaceHover), s.TextColor(s.Palette.Text))
					}
					btn.OnClick(func() {
						a.mu.Lock()
						if peekSig(a.panelSectionSig) == sec.id {
							setSig(a.panelSectionSig, "")
						} else {
							setSig(a.panelSectionSig, sec.id)
						}
						a.mu.Unlock()
						// Switching categories drops un-saved edits
						// in the section left behind.
						a.reloadPanelStaging()
						a.invalidate()
					})
				}
			})
		})
		ui.ScrollView().Style(s.Grow(1)).Children(func() {
			// The section list filters on the search text and
			// the active category: a Dynamic on both signals
			// rebuilds it when either changes.
			ui.Dynamic(func() {
				sections := visiblePanelSections(a.panelSearchSig.Get(), a.panelSectionSig.Get())
				ui.Column().Style(s.Gap(20), s.Padding(18, 20, 20, 20)).Children(func() {
					if len(sections) == 0 {
						ui.Text("没有匹配的设置").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
						return
					}
					for _, sec := range sections {
						a.settingsSection(sec)
					}
				})
			})
		})
	})
}

// settingsSection renders one numbered panel section: the fixed
// number + label, the big title, then the section's content
// renderer (ports/history/sync/appearance/about). The one-line
// description is not shown anymore (2026-12-09): desc still
// carries the searchable terms for the panel search, it just
// isn't displayed. When title == label (About) the eyebrow shows
// only the number, so the word appears once, in the title.
func (a *nativeApp) settingsSection(sec sectionDef) {
	ui.Column().Style(s.Gap(6)).Children(func() {
		eyebrow := sec.num + " · " + sec.label
		if sec.title == sec.label {
			eyebrow = sec.num
		}
		ui.Text(eyebrow).Style(s.FontSize(12), s.TextColor(colorSection))
		ui.Text(sec.title).Style(s.FontSize(20), s.FontWeight(s.Bold))
		switch sec.id {
		case settingsTabHistory:
			a.historyTab()
		case settingsTabSync:
			a.syncTab()
		case settingsTabAppearance:
			a.appearanceTab()
		case settingsTabAbout:
			a.aboutTab()
		default:
			a.portsTab()
		}
	})
}

// terminalView renders the selected port's resident terminal
// and the command bar footer. Operational messages show as
// toasts below the toolbar, centered (see toast.go) — there is no
// status line anymore.
func (a *nativeApp) terminalView() {
	ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(colorTermBg)).Children(func() {
		// The pane area rebuilds when the split, the zoom, the
		// selection, or the terminal set changes: a Dynamic on
		// those signals, with plain values inside staying fresh.
		// viewGenSig is read here too: pokeTerminalView bumps
		// it to force one rebuild when the plugin view needs a
		// refresh (a find search starting).
		ui.Dynamic(func() {
			// NOTE (mygo 1.0.0-beta.8): a rebuild that makes
			// the terminal view again used to leave its redraw
			// hook dead — the old root's cleanup nilled it
			// after the new View stored it — and the pane
			// re-armed it with a blank-frame dance. beta.8
			// fixed it upstream (the cleanup only clears the
			// hook it stored, via CompareAndSwap), so the
			// dance is gone and a rebuild is one build again.
			_ = a.viewGenSig.Get()
			lt := a.localTermSig.Get()
			terms := a.termsSig.Get()
			sel := a.selectedSig.Get()
			if lt != nil {
				// Split open: the global local terminal is
				// independent of the serial ports, so it stays
				// visible even when the selected port is gone
				// (unplugged) — full-width then, split otherwise.
				if sess, ok := terms[sel]; ok && sel != "" {
					// Zoomed (Ctrl+Shift+L): only the zoomed pane
					// shows, at the full terminal area; the other
					// pane is not built, so its terminal keeps its
					// size and the focused pane's growth reports
					// through the normal resize path.
					if a.paneZoomedSig.Get() {
						if a.zoomedPaneSig.Get() == findPaneLocal {
							a.localPaneView(lt, false)
						} else {
							a.serialPaneView(sel, sess)
						}
					} else {
						// Split: serial first, local second, on the
						// framework's draggable Split (SplitPercent
						// side by side, SplitVerticalPercent stacked).
						// The divider is the framework's own 1 DIP
						// line: drag it to resize, or focus it and use
						// the arrow keys. splitPercentSig is bound live,
						// so dragging writes here directly. A zero
						// value (e.g. a test-built app) is clamped to
						// the default in ensureSignals.
						first := func() { a.serialPaneView(sel, sess) }
						second := func() { a.localPaneView(lt, true) }
						if a.splitLayoutSig.Get() == splitLayoutBelow {
							ui.SplitVerticalPercent(a.splitPercentSig, first, second).Style(s.Width(s.Fill), s.Height(s.Fill))
						} else {
							ui.SplitPercent(a.splitPercentSig, first, second).Style(s.Width(s.Fill), s.Height(s.Fill))
						}
					}
				} else {
					a.localPaneView(lt, false)
				}
			} else if len(a.portListSig.Get()) == 0 {
				ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Gap(8)).Children(func() {
					ui.Text("暂无可用的终端端口").Style(s.FontSize(14))
					ui.Button("前往端口管理连接串口").Key("empty-goto-ports").OnClick(func() {
						a.openSettingsSection(settingsTabPorts)
					})
				})
			} else if sess, ok := terms[sel]; ok && sel != "" {
				a.serialPaneView(sel, sess)
			} else {
				ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
					ui.Text("未选择串口")
				})
			}
		})
		// Command bar: status dot + port label + input + send, with the
		// history dropdown above the input (WebUI historyDropdown).
		a.cmdBarView()
	})
}

// serialPaneView renders the serial half of a terminal view: the
// recording strip (selected port only) above the terminal. It
// renders into the current column, so single-pane mode keeps its
// exact layout and split mode reuses it as the left half.
func (a *nativeApp) serialPaneView(id string, sess *termSession) {
	// Recording strip for the SELECTED port only (other ports'
	// recordings stay visible as amber buttons in their pills).
	// Amber, matching the pill record button — recording's color
	// everywhere, not green.
	ui.Show(func() bool {
		_, ok := a.logStateSig.Get()[a.selectedSig.Get()]
		return ok
	}, func() {
		ui.Row().Style(s.Padding(2, 12), s.Gap(6)).Children(func() {
			dotIcon(s.Palette.Warning).Style(s.FontSize(12))
			ui.Text(func() string {
				st := a.logStateSig.Get()[a.selectedSig.Get()]
				return "录制中 " + st.filename + " (" + formatBytes(st.size) + ")"
			}).Style(s.FontSize(12), s.TextColor(s.Palette.Warning))
		})
	})
	// Disconnected banner for a retained port (see onPorts):
	// the hardware is gone but the window stays, history kept.
	// The banner is only a sign: the pill's × is the only way
	// the window goes away — the user closes it, never the app.
	// Red, the existing disconnected/error color, not a new
	// state vocabulary.
	ui.Show(func() bool {
		info, ok := a.portInfo(a.selectedSig.Get())
		return ok && info.Gone
	}, func() {
		ui.Row().Style(s.Padding(2, 12), s.Gap(6)).Children(func() {
			dotIcon(s.Palette.Danger).Style(s.FontSize(12))
			ui.Text("已断开 · 硬件已拔出，历史保留").Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
		})
	})
	// The terminal widget's backing is its own theme's
	// Background, not the app palette's termBg: in light app mode
	// termBg is white, which leaves a dark terminal theme's light
	// glyphs invisible. Applied settings only — staging
	// (setTermThemeSig) does not count until saved, same as
	// creation and apply (see app.go).
	//
	// Focus is mount-time only, and only on request or on
	// preservation: a pending flag (pill click, port switch,
	// Enter in the command bar, find-bar close, a shortcut),
	// a terminal built for a different port than the last
	// focused one (startup auto-select, a panel port click,
	// a reselect), or a rebuild of the terminal that already
	// held the focus (termHadFocus — the remade element
	// takes the focus its predecessor had, so a broadcast
	// or a recording-size update never drops the focus).
	// A rebuild of the same terminal while the focus is
	// elsewhere mounts unfocused, so an invalidate, a
	// broadcast, or a breath tick never steals the focus
	// from the command bar, the panel, or the find input.
	// This is 0.7.4's design: there the element carried an
	// unconditional AutoFocus, which mounted a fresh terminal
	// focused, and the flag only nudged an already-mounted
	// one; in retained mode the element is remade on every
	// Dynamic rebuild, so the AutoFocus must be conditional
	// or every rebuild yanks the focus.
	//
	// The flag, lastTermID and termHadFocus are NOT consumed
	// here: the Dynamic rebuilds more than once per frame,
	// and a build whose element the next rebuild discards
	// would swallow the request (the flag cleared, the
	// surviving element unfocused). They are recorded in
	// the Focused Watch below, when the focus actually lands
	// on the surviving element — a request whose element never
	// gains the focus simply stays pending and retries on
	// the next build.
	tv := terminal.View(sess.term).Style(
		s.Width(s.Fill), s.Height(s.Fill),
		s.Background(func() s.Color {
			return terminalTheme(a.settingsSig.Get().TermTheme).Background
		}),
	)
	if a.termFocusPending || a.lastTermID != id || a.termHadFocus {
		tv = tv.AutoFocus()
	}
	tv.Ref(&a.serialTermEl)
	// Focus tracking for the find bar: a click or the view
	// holding the keyboard focus says this pane is the focused
	// one. Gaining the focus also settles a pending request:
	// the flag clears and this port becomes the last focused
	// terminal (see above). When the focus is elsewhere
	// (command bar, panel) nothing here fires, so the last
	// pane stands.
	// A Watch on Focused(), NOT OnFocus: the element's onFocus
	// slot holds one handler, and the terminal plugin already
	// owns it (root.OnFocus(v.focus) drives the view's focused
	// state — the solid cursor, the blink timer). Registering
	// the app's own OnFocus here would replace the plugin's,
	// so the view never learns it is focused: the cursor stays
	// hollow and the blink never drives a refresh — the
	// 2026-12-08 device report (hollow cursor, lagging and
	// incomplete serial output). Focused() is the tracked read
	// of the same state, so the Watch fires on the same
	// transitions without touching the slot.
	// The Watch fires once at creation with the element's
	// current state — always unfocused, since the focus only
	// lands at layout — and that first false must NOT clear
	// the predecessor's termHadFocus: the Dynamic can run
	// several builds before the next layout, and the build
	// that finally survives reads termHadFocus to decide its
	// AutoFocus. A real loss of focus is a later transition,
	// which fires and clears as usual.
	tv.OnClick(func() {
		setSig(a.findPaneSig, findPaneSerial)
	})
	serialFirst := true
	ui.Watch(func() bool { return tv.Focused() }, func(in, _ bool) {
		if serialFirst {
			serialFirst = false
			if !in {
				return
			}
		}
		a.termHadFocus = in
		if in {
			a.termFocusPending = false
			a.lastTermID = id
			setSig(a.findPaneSig, findPaneSerial)
		}
	})
	a.findBarOverlay(findPaneSerial, sess.term, tv)
}

// localPaneView renders the local terminal half of a split: a VS
// Code-style header (>_ + name + live directory, layout switch,
// × to close) above the terminal. The directory is the plugin's
// OSC 7 report (live, via localDirSig, refreshed on every
// invalidate); the starting directory is the fallback when the
// shell has not reported one yet. split says the pane
// is beside a serial pane (false when it is full-width with no
// serial port): only then do the layout icons show. The local
// terminal has no OnKey, so no serial interception lives here:
// Ctrl+S reaches the shell.
func (a *nativeApp) localPaneView(lt *localTerminal, split bool) {
	ui.Row().Style(s.Height(32), s.Padding(0, 12), s.Gap(8), s.Background(colorElevated)).Children(func() {
		ui.Text(">_").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		ui.Text(lt.name).Style(s.FontSize(12), s.FontWeight(s.Bold))
		ui.Text(func() string {
			dir := a.localDirSig.Get()
			if dir == "" {
				dir = lt.dir
			}
			return shortenHome(dir)
		}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		ui.Spacer()
		if split {
			// Layout switch: Jemy's split SVGs (see
			// icons.go) — split-right side by side,
			// split-below stacked. The active one takes
			// the text color, the other stays muted.
			rightColor, belowColor := s.Palette.TextMuted, s.Palette.TextMuted
			if peekSig(a.splitLayoutSig) == splitLayoutBelow {
				belowColor = s.Palette.Text
			} else {
				rightColor = s.Palette.Text
			}
			iconButton("local-layout-right", iconSplitRight, rightColor).Tooltip("左右排布").OnClick(func() {
				a.setSplitLayout(splitLayoutRight)
			})
			iconButton("local-layout-below", iconSplitBelow, belowColor).Tooltip("上下排布").OnClick(func() {
				a.setSplitLayout(splitLayoutBelow)
			})
		}
		iconButton("local-close", iconClose, s.Palette.TextMuted).Tooltip("关闭本地终端").OnClick(func() {
			a.closeLocalTerminal()
		})
	})
	ui.Row().Style(s.Height(1), s.Width(s.Fill), s.Background(s.Palette.Border))
	// The local terminal is a single global pane, so it has
	// no identity change to focus on: only a pending flag
	// (open, a shortcut, a zoom restore) or a rebuild of the
	// terminal that already held the focus (localHadFocus —
	// the remade element takes the focus its predecessor
	// had) mounts it focused. A rebuild mounts unfocused
	// when the focus is elsewhere, so an invalidate never
	// steals the focus from the serial pane or the command
	// bar — same rule as the serial pane. The flag clears
	// in the Focused Watch when the focus lands, not at build
	// time: a build whose element the next rebuild discards must
	// not swallow the request.
	lv := terminal.View(lt.term).Style(
		s.Width(s.Fill), s.Height(s.Fill),
		s.Background(func() s.Color {
			return terminalTheme(a.settingsSig.Get().TermTheme).Background
		}),
	)
	if a.localFocusPending || a.localHadFocus {
		lv = lv.AutoFocus()
	}
	lv.Ref(&a.localTermEl)
	// Focus tracking for the find bar, mirroring the serial
	// pane — a Watch on Focused(), for the same reason (see
	// there): OnFocus would replace the plugin's own handler.
	// The creation-time false is ignored for the same reason
	// (the Dynamic can run several builds before layout).
	lv.OnClick(func() {
		setSig(a.findPaneSig, findPaneLocal)
	})
	localFirst := true
	ui.Watch(func() bool { return lv.Focused() }, func(in, _ bool) {
		if localFirst {
			localFirst = false
			if !in {
				return
			}
		}
		a.localHadFocus = in
		if in {
			a.localFocusPending = false
			setSig(a.findPaneSig, findPaneLocal)
		}
	})
	a.findBarOverlay(findPaneLocal, lt.term, lv)
}

// cmdDropdownLine is the one line a dropdown row shows for a
// history command: the first line only, with " …" when the
// command runs on to more lines. An overlong first line is cut
// by the row's SingleLine with its own ellipsis at the row
// width; a short first line of a multi-line command still gets
// the marker, so a row never looks like the whole command.
func cmdDropdownLine(cmd string) string {
	if i := strings.Index(cmd, "\n"); i >= 0 {
		return strings.TrimSuffix(cmd[:i], "\r") + " …"
	}
	return strings.TrimSuffix(cmd, "\r")
}

func (a *nativeApp) cmdBarView() {
	// The dropdown hides on Esc (and on an Enter send) and stays
	// hidden until the input text changes again. The input is a
	// multi-line TextArea: a probe (temporary test, since
	// deleted) verified that OnTextKey — not Shortcut or
	// Submitted, which the editor swallows for Enter/Up/Down —
	// intercepts Enter/Up/Down before the editor acts, so every
	// keyboard rule below lives in cmdBarKey. The area grows
	// from 1 line to 5, then scrolls — but Lines(1, 5) alone
	// does not get there: the theme gives every TextArea a
	// MinHeight of 80 DIPs, so an empty bar would sit ~4 lines
	// tall, and the Lines cap counts the text system's line,
	// which runs taller than the lines as rendered on some
	// fonts, so a 6th line's glyphs could still show below the
	// fold. MinHeight(0) drops the floor to the 1-line height,
	// and FixedLineHeight(20) pins the rendered pitch to the
	// line the cap counts, so the box is exactly 1..5 rendered
	// lines (probe-verified, headless: 32/52/72/92/112 for
	// 0..5 lines, 112 past that). Radius 10, like the panel
	// search box: the old 999 made a tall bar a stadium.

	// Both the column and the input's row are keyed: an unkeyed
	// element's id mixes in its sibling index, so the row's id
	// (and with it the keyed input's id, which mixes in the row's
	// id) would flip whenever the dropdown column appears or
	// disappears above it — and focus, which points at an id,
	// would be lost with the old id. Keying both breaks that
	// chain: the input keeps one id whether the list is open or
	// not. (Keying only the input is NOT enough — that was the
	// first attempt, and the probes proved focus still dropped.)
	ui.Column().Key("cmd-bar").Style(s.Gap(2), s.Padding(14, 16), s.Background(colorElevated)).Children(func() {
		// The dropdown's Show predicate reads the signals with
		// Get, not through cmdDropdownOpen (which Peeks for the
		// Esc handlers): a Peek here would never subscribe, and
		// the branch would never re-run after typing.
		ui.Show(func() bool {
			return len(a.cmdListSig.Get()) > 0 && strings.TrimSpace(a.cmdInputSig.Get()) != "" && !a.cmdHistHideSig.Get()
		}, func() {
			// KeepFocus: while the dropdown (or its rows) are
			// pressed, focus stays where it is — the combobox
			// pattern this API is documented for. The rows
			// come from a Dynamic on cmdListSig (not a For:
			// two identical history commands would collide
			// on a string key, and the row needs its index
			// for the selection highlight and the key).
			ui.Column().Style(s.Gap(2)).KeepFocus().Children(func() {
				ui.Dynamic(func() {
					list := a.cmdListSig.Get()
					sel := a.cmdHistIdxSig.Get()
					for i, m := range list {
						idx := i
						// A Button with an empty label + Children is
						// the documented way to get a clickable row:
						// plain button labels are forced SingleLine
						// and would truncate long commands. Each row
						// shows one line only (see cmdDropdownLine):
						// the text itself is SingleLine, so an
						// overlong first line is cut with its own
						// ellipsis instead of wrapping. The row is
						// as wide as the input (same column, same
						// padding), so it never exceeds the input
						// width.
						btn := ui.Button("").Key("hist-sug:"+strconv.Itoa(i)).Style(
							s.BorderWidth(0), s.BorderColor(s.RGBA(0, 0, 0, 0)),
							s.Background(s.RGBA(0, 0, 0, 0)), s.Padding(4, 8),
						)
						if i == sel {
							btn = btn.Style(s.Background(s.Palette.SurfaceHover))
						}
						btn.Children(func() {
							ui.Text(cmdDropdownLine(m)).Style(s.Grow(1), s.SingleLine(true))
						})
						// A click only fills the input: a click is
						// easy to land by accident while aiming at
						// the input, and direct-send on click could
						// fire a dangerous command at the device.
						// Enter on a selection sends what the
						// input holds (see navigateDropdown). The
						// caret goes to the end of the filled
						// text, as the keyboard navigation fill
						// and the WebUI's selectHistoryItem do:
						// the area then reveal-scrolls to the end,
						// so a fill longer than 5 lines shows its
						// last 5, never a 6th line peeking below.
						btn.OnClick(func() {
							setSig(a.cmdInputSig, a.cmdListSig.Peek()[idx])
							setSig(a.cmdHistIdxSig, -1)
							setSig(a.cmdHistHideSig, true)
							setSig(a.cmdCaretEndSig, true)
						})
					}
				})
			})
		})
		ui.Row().Key("cmd-row").Style(s.Gap(8)).Children(func() {
			dotIcon(func() s.Color {
				info, ok := a.portInfo(a.selectedSig.Get())
				if !ok {
					return s.Palette.TextMuted
				}
				return statusColor(info)
			})
			ui.Text(func() string {
				info, ok := a.portInfo(a.selectedSig.Get())
				if !ok {
					return "None"
				}
				return displayName(info)
			}).Style(s.FontSize(12), s.FontWeight(s.Bold))
			// Type-specific methods come before Style: Style
			// returns a plain ui.Element, which has no OnTextKey.
			in := ui.TextArea(a.cmdInputSig).Lines(1, 5)
			in.Key("cmd-input").Style(
				s.Width(s.Fill), s.Height(s.Fill),
				s.FixedLineHeight(20), s.MinHeight(0),
				s.Radius(10), s.Background(s.Palette.SurfaceHover),
			)
			// Kept so the caret-to-end Watch in render can reach
			// the live element, and cmdBarKey can read the live
			// caret. Set once at mount: the bar is outside every
			// Dynamic branch, so it is never remade.
			a.cmdInputEl = in
			// Enter/Up/Down are intercepted in OnTextKey, not
			// via Shortcut or Submitted: the editor wants them
			// (Enter inserts a newline, ↑/↓ move the caret),
			// so no Shortcut for them ever fires. Esc is the
			// exception — the editor does not want it, so the
			// OnKey below still works, as before.
			in.OnTextKey(func(k ui.TextKey) bool {
				return a.cmdBarKey(k)
			})
			in.OnKey(func(ev ui.KeyEvent) bool {
				if ev.Key != ui.KeyEscape || ev.Mods != 0 {
					return false
				}
				// Close ONLY the dropdown; the input keeps its
				// focus (it is keyed, so its identity survives
				// the dropdown's disappearance) and stays in
				// editing state. Yield (return false) when the
				// dropdown is closed, so the window-level Esc
				// can close the settings panel instead.
				if !a.cmdDropdownOpen() {
					return false
				}
				setSig(a.cmdHistIdxSig, -1)
				setSig(a.cmdHistHideSig, true)
				return true
			})
			ui.Button("发送").Key("cmd-send").Disabled(func() bool { return a.selectedSig.Get() == "" }).Style(
				s.Radius(999), s.Background(s.Palette.SurfacePressed),
				s.BorderWidth(0), s.BorderColor(s.RGBA(0, 0, 0, 0)),
			).OnClick(func() {
				a.sendCommandBar()
			})
		})
	})
}

// navigateDropdown moves the dropdown selection one step in dir
// (+1 down, -1 up) and fills the input live with the selected
// match, so the user can edit it before sending. The input
// stays in sync: cmdHistIdx only ever points at a match the
// input already holds, so Enter can send the input and reach
// the same bytes the old direct-send reached. prevCmdInput is
// synced too, so the fill does not look like an edit to
// the edit tracker and the frozen cmdList does not move under the
// selection. With no selection yet, Down takes the first match
// and Up the last, as before. It returns the match ("" when
// there is no list); the caller sets the caret to the end via
// cmdCaretEndSig. UI thread only.
func (a *nativeApp) navigateDropdown(dir int) string {
	list := peekSig(a.cmdListSig)
	if len(list) == 0 {
		return ""
	}
	idx := peekSig(a.cmdHistIdxSig)
	if idx < 0 {
		if dir > 0 {
			idx = 0
		} else {
			idx = len(list) - 1
		}
	} else {
		idx = (idx + dir + len(list)) % len(list)
	}
	setSig(a.cmdHistIdxSig, idx)
	sel := list[idx]
	setSig(a.cmdInputSig, sel)
	a.prevCmdInput = sel
	return sel
}

// navigateCmdHistory walks the full history with ↑/↓ when no
// dropdown is open: Up toward older entries, Down back toward
// newer ones, and past the newest back to a blank input. It
// returns the fill text and whether the input changes at all:
// Down with no history position, or Up already at the oldest
// entry, changes nothing — and must not blank the draft. The
// fill deliberately does not sync prevCmdInput, so the edit
// tracker rebuilds the dropdown for the filled text, as before.
// The history itself is read plain (under mu): it is the
// freshest copy, and this runs on the UI thread. UI thread only.
func (a *nativeApp) navigateCmdHistory(dir int) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	setSig(a.cmdHistHideSig, false)
	if n := len(a.history); n > 0 {
		if dir < 0 { // up: older
			if a.histNavIdx < n-1 {
				a.histNavIdx++
			} else {
				return "", false
			}
		} else if a.histNavIdx > 0 { // down: newer
			a.histNavIdx--
		} else if a.histNavIdx == 0 {
			a.histNavIdx = -1
		} else {
			return "", false
		}
	} else {
		return "", false
	}
	var fill string
	if a.histNavIdx >= 0 {
		fill = a.history[a.histNavIdx].Command
	}
	setSig(a.cmdInputSig, fill)
	return fill, true
}

// cmdBarKey handles the command bar's keys in the TextArea's
// OnTextKey. It runs between frames, on the main thread. The
// caret is read live from the stored input element — in 1.0 the
// signal is the editor's value, so there is no binding lag to
// work around with k.Text()/k.SetText(): the signal carries the
// text, and the caret-to-end Watch in render applies the caret
// after the binding lands. The one residual risk from 0.7.4 (a
// frame lagging under load making a single ↑/↓ take the wrong
// path) is gone with the frame-stashed caret: the caret here is
// the editor's own, read at the moment of the key.
//
// The key's own text is no longer used: the signal holds the
// editor's text as the key comes (every keystroke writes it),
// so a fast type-then-Enter cannot drop the last characters.
func (a *nativeApp) cmdBarKey(k ui.TextKey) bool {
	switch k.Key {
	case ui.KeyEnter:
		if k.Mods != 0 {
			// Shift+Enter (and the rest): let the editor
			// insert the newline.
			return false
		}
		text := peekSig(a.cmdInputSig)
		if strings.TrimSpace(text) == "" {
			// Enter on a blank bar: swallow it (an empty
			// newline would only grow the bar) and stay.
			return true
		}
		// Plain Enter sends the input — which, after a
		// dropdown navigation, already holds the selected
		// match (see navigateDropdown), so this one path
		// covers both the old direct-send and the plain
		// send. Then the focus leaves the input for the
		// serial terminal: the next terminal render takes
		// it via termFocusPending.
		a.deliverCommand(a.selectedID(), text)
		setSig(a.cmdInputSig, "")
		setSig(a.cmdHistIdxSig, -1)
		a.histNavIdx = -1
		setSig(a.cmdHistHideSig, true)
		a.prevCmdInput = ""
		setSig(a.cmdListSig, nil)
		// The fill's caret request is moot now: the input is
		// empty and the focus leaves it.
		setSig(a.cmdCaretEndSig, false)
		a.termFocusPending = true
		a.invalidate()
		return true
	case ui.KeyUp, ui.KeyDown:
		if k.Mods != 0 {
			// e.g. Ctrl+Shift+↑/↓: the editor's word
			// selection, as before.
			return false
		}
		dir := 1
		if k.Key == ui.KeyUp {
			dir = -1
		}
		if a.cmdDropdownOpen() {
			// The fill goes through the signal: the binding
			// carries it into the editor at the flush, and
			// the caret Watch puts the caret at the end, as
			// the WebUI does.
			a.navigateDropdown(dir)
			setSig(a.cmdCaretEndSig, true)
			a.invalidate()
			return true
		}
		// No dropdown: navigate the full history only when
		// the caret sits at the edge the key points at —
		// the WebUI rule (its textarea does the same split
		// on selectionStart/selectionEnd). Otherwise the
		// caret moves inside the multi-line text.
		var caretStart, caretEnd int
		if el := a.cmdInputEl; el != nil {
			caretStart, caretEnd = el.TextSelection()
		}
		if caretStart != caretEnd {
			return false
		}
		text := peekSig(a.cmdInputSig)
		if dir < 0 && caretStart == 0 || dir > 0 && caretStart == len([]rune(text)) {
			if fill, ok := a.navigateCmdHistory(dir); ok {
				if fill != "" {
					setSig(a.cmdCaretEndSig, true)
				}
				a.invalidate()
			}
			return true
		}
		return false
	default:
		return false
	}
}

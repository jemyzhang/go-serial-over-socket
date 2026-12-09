package main

import (
	"fmt"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// The find bar (Ghostty-style) floats at the top-right inside a
// terminal pane: a rounded pill with a search icon, an input, a
// "Selected of Total" count, ↑/↓ chevrons and a close button.
// The magnifier and close are Jemy's SVGs (see icons.go); the
// ↑/↓ chevrons stay text glyphs.
// Each pane (serial, local) has its own bar: visible, query and
// search status are stored separately, so the panes do not
// affect each other. The bar is not persisted.

// findPane identifies which terminal pane a find bar belongs to.
const (
	findPaneSerial = iota
	findPaneLocal
)

// findState is one pane's find bar. term is the terminal the bar
// belongs to: when the pane shows another terminal (port switch,
// local terminal replaced), the bar closes (see findBarOverlay).
// visible, query, status and focusIn are signals: the view runs
// once and follows them. searched is plain: only the search
// driver (a Watch in findBarOverlay) reads and writes it, on the
// UI thread. term is plain for the same reason.
type findState struct {
	visible  *ui.Signal[bool]
	query    *ui.Signal[string]
	searched string // query last passed to term.Search ("": none)
	status   *ui.Signal[terminal.SearchStatus]
	term     *terminal.Terminal
	focusIn  *ui.Signal[bool] // focus the input (again) on the next frame
}

// newFindState makes a find bar's state, signals included. The
// signals are made here, not in the view, so the bar's state
// survives the view being made once.
func newFindState() findState {
	return findState{
		visible: ui.NewSignal(false),
		query:   ui.NewSignal(""),
		status:  ui.NewSignal(terminal.SearchStatus{}),
		focusIn: ui.NewSignal(false),
	}
}

func (a *nativeApp) findStateFor(pane int) *findState {
	var st *findState
	if pane == findPaneLocal {
		st = &a.findLocal
	} else {
		st = &a.findSerial
	}
	// A nativeApp made as a literal (tests do this) has no
	// signals yet: make them on first use rather than panicking
	// on a nil signal. A live app's init uses newFindState.
	if st.query == nil {
		*st = newFindState()
	}
	return st
}

func findPaneName(pane int) string {
	if pane == findPaneLocal {
		return "local"
	}
	return "serial"
}

// findBarTop is the bar's distance from the pane container's
// top edge (see findBarOverlay: the bar attaches to the pane
// container's top-right corner). 8px into the terminal for the
// serial pane; the local pane's header (32px) and divider (1px)
// sit above its terminal, so its bar clears them to land 8px
// into the terminal, as the old anchor to the terminal view did.
func findBarTop(pane int) float32 {
	if pane == findPaneLocal {
		return 8 + 32 + 1
	}
	return 8
}

// findTerm returns the terminal a pane currently shows, or nil.
// It copies the pointer under mu; the caller must not hold mu
// while using it.
func (a *nativeApp) findTerm(pane int) *terminal.Terminal {
	a.mu.Lock()
	defer a.mu.Unlock()
	if pane == findPaneLocal {
		if a.localTerm == nil {
			return nil
		}
		return a.localTerm.term
	}
	if sel := peekSig(a.selectedSig); sel != "" {
		if sess, ok := a.terms[sel]; ok {
			return sess.term
		}
	}
	return nil
}

// openFindBar opens the find bar on the focused pane (the last
// pane to have the keyboard focus; the other pane when the
// focused one has no terminal). Opening an already-open bar
// only focuses its input. The query is kept across closes, and
// the search re-runs on the next frame (searched is cleared).
// UI thread only: called from the frame Shortcut and the
// toolbar button.
func (a *nativeApp) openFindBar() {
	pane := peekSig(a.findPaneSig)
	term := a.findTerm(pane)
	if term == nil {
		pane = 1 - pane
		term = a.findTerm(pane)
		if term == nil {
			return
		}
	}
	st := a.findStateFor(pane)
	st.visible.Set(true)
	st.term = term
	st.focusIn.Set(true)
	st.searched = ""
	a.invalidate()
}

// hideFindBar ends the pane's search and hides its bar, keeping
// the query for the next open. It does not move the focus; see
// closeFindBar. UI thread only.
func (a *nativeApp) hideFindBar(pane int) {
	st := a.findStateFor(pane)
	if !st.visible.Peek() {
		return
	}
	if st.term != nil {
		st.term.EndSearch()
	}
	st.visible.Set(false)
	st.searched = ""
	a.invalidate()
}

// closeFindBar hides the pane's bar and returns the focus to its
// terminal. UI thread only: called from the bar's × button and
// its input's Escape.
func (a *nativeApp) closeFindBar(pane int) {
	if !a.findStateFor(pane).visible.Peek() {
		return
	}
	a.hideFindBar(pane)
	if pane == findPaneLocal {
		a.localFocusPending = true
	} else {
		a.termFocusPending = true
	}
}

// findEnter moves the selection: Enter toward older output,
// Shift+Enter toward newer. It is the OnTextKey adapter's
// target, so tests can drive it without simulating keys.
func (a *nativeApp) findEnter(pane int, shift bool) {
	st := a.findStateFor(pane)
	if st.term == nil {
		return
	}
	if shift {
		st.term.SearchPrevious()
	} else {
		st.term.SearchNext()
	}
}

// recordFindStatus stores a search status for the pane's bar,
// ignoring it when the bar is hidden or the status belongs to a
// query the bar no longer shows. Called from OnSearch, which
// runs on the main thread.
func (a *nativeApp) recordFindStatus(pane int, s terminal.SearchStatus) {
	st := a.findStateFor(pane)
	if !st.visible.Peek() || (s.Text != "" && s.Text != st.query.Peek()) {
		return
	}
	st.status.Set(s)
	a.invalidate()
}

// findBarOverlay builds the pane's find bar, floating at the
// top-right inside the terminal pane. It is called from the pane
// views right after the terminal view is built. The bar is a
// child of the pane container (not an overlay layer): it attaches
// to the container's top-right corner with s.Attach, 8px in from
// the top and right edges — the same spot the old AttachTo put
// it, without the flip the old code guarded against.
//
// Why not ui.AttachTo: it only places a panel beside its anchor
// (ui.AttachTo, ui/overlay.go:114; ui.Placement, ui/layer.go:129:
// Side/Align/Offset/EdgeMargin, with the flip in layoutLayer,
// ui/layer.go:385-465), never overlapping inside it, so no
// Placement reproduces the old panel-top-right-on-anchor-top-right
// geometry. s.Attach (style/attrs.go:708; docs/ui/layout.md:
// the point lands on the parent's padding box, moved by the
// insets — ui/layout.go:495-505) does exactly that, against the
// pane container. The anchor parameter stays for the caller's
// signature; the bar no longer uses it. The one difference from
// the anchor: when the serial pane shows a recording strip or a
// disconnected banner above its terminal, the bar sits 8px from
// the pane's top, over the strip/banner's right end, instead of
// 8px from the terminal's top — the strip text is left-aligned,
// so only a very long filename reaches under it. The local
// pane's header is cleared exactly (see findBarTop).
//
// The bar's branch is made unconditionally under a ui.Show on
// st.visible, so opening the bar later mounts it; the search is
// driven by a Watch on the query, and the count by a binding on
// the status — the view body itself reads no signal.
func (a *nativeApp) findBarOverlay(pane int, term *terminal.Terminal, anchor ui.Element) {
	st := a.findStateFor(pane)
	ui.Show(st.visible, func() {
		// The pane showing another terminal is handled by the
		// Watches in render (selectedSig / localTermSig hide
		// the bar when the terminal changes): a write in this
		// branch builder would be a signal write in a view
		// body, which the retained mode forbids.
		// Drive the search from the input: a changed query searches
		// (empty ends it); a terminal that lost its search (it was
		// recreated after the port came back) runs it again. A
		// Watch, not an Effect: its apply may write st.searched,
		// and it runs now as the branch builds, so reopening with
		// a kept query searches at once.
		ui.Watch(st.query.Get, func(q, _ string) {
			if q != st.searched {
				// Whether the search is already driving, read
				// before Search/EndSearch changes it: a driving
				// search keeps refreshing on its own timer, so
				// a later query change rides along without a
				// poke; a fresh search (or clearing one, whose
				// highlights need a refresh to go away) needs
				// one, or its first refresh never comes — see
				// pokeTerminalView.
				driving := term.SearchStatus().Searching
				if q == "" {
					term.EndSearch()
				} else {
					term.Search(q)
				}
				st.searched = q
				if q == "" || !driving {
					a.pokeTerminalView()
				}
				// Search/EndSearch asks the terminal view for
				// a frame (redraw), but the view only drives
				// the search when it refreshes, and the refresh
				// is what reports OnSearch. The query change
				// does not rebuild the terminal element itself,
				// so make the view refresh explicitly: without
				// this the new search can sit un-driven
				// (Searching forever) and the bar's count never
				// updates.
				a.invalidate()
			} else if q != "" && term.SearchStatus().Text == "" {
				term.Search(q)
				a.pokeTerminalView()
				a.invalidate()
			}
		})
		ui.Row().Key("find-bar-"+findPaneName(pane)).Style(style.Attach(style.AnchorTopRight, style.AnchorTopRight), style.Top(findBarTop(pane)), style.Right(8), style.Gap(6), style.Padding(4, 10), style.Radius(16), style.Background(style.LightDark(style.Hex("#fcfcfdf7"), style.Hex("#26262af7"))), style.BorderWidth(1), style.BorderColor(style.Palette.Border)).Children(func() {
			ui.Icon(iconSearch).Style(style.FontSize(12), style.TextColor(style.Palette.TextMuted))
			// The type's own methods come before Style: Style
			// returns a plain ui.Element, which has no OnTextKey.
			// Enter moves the selection (Shift+Enter the other
			// way). OnTextKey is the only way to tell them
			// apart: Submitted() reports Enter but not its
			// modifiers (there is no public accessor for them),
			// and Shortcut(0, KeyEnter) never fires (the
			// editor consumes Enter).
			in := ui.TextInput(st.query).Placeholder("Find in scrollback").OnTextKey(func(k ui.TextKey) bool {
				if k.Key != ui.KeyEnter || (k.Mods != 0 && k.Mods != ui.Shift) {
					return false
				}
				a.findEnter(pane, k.Mods == ui.Shift)
				return true
			}).OnKey(func(ev ui.KeyEvent) bool {
				// Escape closes the bar and returns the focus to
				// the terminal — unless the settings panel is
				// open and the command dropdown is closed and
				// no inline history edit is active: then the
				// key is yielded to the window-level Escape,
				// which closes the panel (the old priority:
				// the frame-level settings-Esc ran first).
				// OnKey runs before the element's own handling
				// (ui/engine.go:1734), and before window
				// shortcuts, so returning false lets the
				// window handler see it.
				if ev.Key != ui.KeyEscape || ev.Mods != 0 {
					return false
				}
				if peekSig(a.settingsOpenSig) && !a.cmdDropdownOpen() && peekSig(a.histEditIDSig) == "" {
					return false
				}
				a.closeFindBar(pane)
				return true
			}).AutoFocus().Key("find-input-" + findPaneName(pane)).Style(style.Width(180))
			// Re-focus the input when the bar is opened while
			// already visible: openFindBar sets focusIn, and the
			// first mount is covered by AutoFocus above.
			ui.Watch(st.focusIn.Get, func(v, _ bool) {
				if v {
					in.Focus()
					st.focusIn.Set(false)
				}
			})
			ui.Show(func() bool { return st.query.Get() != "" }, func() {
				ui.Text(func() string {
					s := st.status.Get()
					if s.Total == 0 {
						return "No matches"
					}
					return fmt.Sprintf("%d of %d", s.Selected, s.Total)
				}).Style(style.FontSize(12), style.TextColor(style.Palette.TextMuted))
			})
			// ↑ goes toward older output (up, into the
			// scrollback), ↓ toward newer output: the plugin's
			// SearchNext / SearchPrevious, not the other way.
			quietButton("find-prev-"+findPaneName(pane), "↑", style.Palette.TextMuted).Tooltip("上一个匹配").OnClick(func() {
				term.SearchNext()
			})
			quietButton("find-next-"+findPaneName(pane), "↓", style.Palette.TextMuted).Tooltip("下一个匹配").OnClick(func() {
				term.SearchPrevious()
			})
			iconButton("find-close-"+findPaneName(pane), iconClose, style.Palette.TextMuted).Tooltip("关闭查找").OnClick(func() {
				a.closeFindBar(pane)
			})
		})
	})
}

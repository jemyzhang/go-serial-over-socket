package main

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

// Settings panel vs terminal stacking (2026-12-09, real-device
// report): with the local (shell) terminal open first, opening
// Settings left the panel off the right edge of the window —
// unclickable — while opening Settings first was fine.
//
// Root cause: the horizontal Split sizes its panes with a fixed
// Width + NoShrink from the room at the last layout, so the
// terminal column's min-content width is the stale full-window
// split width; the Row then cannot shrink the column below it
// when the 400px panel opens. The fix is MinWidth(0) on the
// main column in render (the CSS min-width: 0 fix), so the
// column shrinks and the split re-lays out at the new room.
// These tests pin both orders: the panel must land inside the
// window and take clicks either way.

// settingsCoverApp opens the app at 1200x750 with a resident
// serial terminal and a stubbed local-terminal constructor,
// ready to render.
func settingsCoverApp(t *testing.T) (*nativeApp, *termSession, *ui.Tester) {
	t.Helper()
	srv := &loopbackServer{}
	app, sess := splitShortcutApp(t, srv)
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	colsFull, _ := sess.term.Size()
	_, rowsFull := sess.term.Size()
	waitReadySize(t, srv, rowsFull, colsFull)
	return app, sess, tt
}

// assertSettingsClickable checks the panel is inside the window
// and takes clicks: the header text and a section title must
// both be clickable, and the panel-close button (right edge of
// the 400px panel, header row middle) must close the panel.
func assertSettingsClickable(t *testing.T, tt *ui.Tester, app *nativeApp) {
	t.Helper()
	r, ok := tt.Find("Settings")
	if !ok {
		t.Fatal("Settings header missing")
	}
	if r.X+r.W > 1200 {
		t.Errorf("settings panel off the right edge: header at %+v in a 1200px window", r)
	}
	if err := tt.Click("Settings"); err != nil {
		t.Errorf("settings header not clickable: %v", err)
	}
	if err := tt.Click("端口与连接"); err != nil {
		t.Errorf("settings section title not clickable: %v", err)
	}
	tt.ClickAt(ui.Point{X: 1170, Y: 26})
	tt.Frame()
	if peekSig(app.settingsOpenSig) {
		t.Error("panel-close button did not close the settings panel")
	}
}

func TestSettingsAboveLocalTerminalBothOrders(t *testing.T) {
	for _, order := range []string{"terminal-first", "settings-first"} {
		t.Run(order, func(t *testing.T) {
			app, sess, tt := settingsCoverApp(t)
			defer sess.term.Close()
			colsFull, _ := sess.term.Size()

			openLocal := func() {
				tt.Key(ui.Ctrl|ui.Shift, ui.KeyEnter)
				tt.Frame()
				if app.localTerm == nil {
					t.Fatal("local terminal must open")
				}
			}
			openSettings := func() {
				app.openSettings()
				tt.Frame()
				if !peekSig(app.settingsOpenSig) {
					t.Fatal("settings must open")
				}
			}
			if order == "terminal-first" {
				openLocal()
				openSettings()
			} else {
				openSettings()
				openLocal()
			}
			tt.Frame()

			// The split must have reflowed to the shrunken
			// room, not kept its full-window width.
			if r, ok := tt.Find("Terminal"); !ok || r.W > 450 {
				t.Errorf("serial terminal rect %+v, want width <= 450 (reflowed for the panel)", r)
			}
			if cols, _ := sess.term.Size(); cols >= colsFull {
				t.Errorf("serial terminal did not narrow: cols %d, full %d", cols, colsFull)
			}
			assertSettingsClickable(t, tt, app)
		})
	}
}

func TestSettingsAboveTerminalSerialOnlyAndBelow(t *testing.T) {
	t.Run("serial-only", func(t *testing.T) {
		app, sess, tt := settingsCoverApp(t)
		defer sess.term.Close()
		app.openSettings()
		tt.Frame()
		assertSettingsClickable(t, tt, app)
	})
	t.Run("terminal-first-below", func(t *testing.T) {
		app, sess, tt := settingsCoverApp(t)
		defer sess.term.Close()
		setSig(app.splitLayoutSig, splitLayoutBelow)
		tt.Key(ui.Ctrl|ui.Shift, ui.KeyEnter)
		tt.Frame()
		if app.localTerm == nil {
			t.Fatal("local terminal must open")
		}
		app.openSettings()
		tt.Frame()
		assertSettingsClickable(t, tt, app)
	})
}

// The help overlay is a framework layer (ui.Overlay), so it must
// sit above both the terminal and the settings panel whichever
// order they opened in. The find bar is an anchored layer and
// the toasts are a layerTop layer, same story by construction.
func TestHelpOverlayAboveTerminalAndSettings(t *testing.T) {
	app, sess, tt := settingsCoverApp(t)
	defer sess.term.Close()
	tt.Key(ui.Ctrl|ui.Shift, ui.KeyEnter)
	tt.Frame()
	if app.localTerm == nil {
		t.Fatal("local terminal must open")
	}
	app.openSettings()
	tt.Frame()
	tt.Key(ui.Ctrl|ui.Shift, ui.KeySlash)
	tt.Frame()
	if !peekSig(app.helpOpenSig) {
		t.Fatal("help overlay must open")
	}
	if err := tt.Click("快捷键"); err != nil {
		t.Errorf("help overlay title not clickable over terminal + settings: %v", err)
	}
}

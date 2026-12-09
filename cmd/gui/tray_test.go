package main

import (
	"testing"

	"github.com/egoist/mygo"
)

func TestTrayStatusLine(t *testing.T) {
	cases := []struct {
		local bool
		base  string
		want  string
	}{
		{true, "http://127.0.0.1:2025", "本地模式 · 127.0.0.1:2025"},
		{true, "http://127.0.0.1:2026/", "本地模式 · 127.0.0.1:2026"},
		{true, "", "本地模式"},
		{false, "http://192.168.1.10:2025", "远程模式 · http://192.168.1.10:2025"},
		{false, "", "远程模式 · "},
	}
	for _, c := range cases {
		if got := trayStatusLine(c.local, c.base); got != c.want {
			t.Errorf("trayStatusLine(%v, %q) = %q, want %q", c.local, c.base, got, c.want)
		}
	}
}

func TestTrayEnabled(t *testing.T) {
	t.Setenv("SOS_GUI_NO_TRAY", "1")
	if trayEnabled() {
		t.Errorf("trayEnabled() with SOS_GUI_NO_TRAY=1 = true, want false")
	}
	t.Setenv("SOS_GUI_NO_TRAY", "0")
	if !trayEnabled() {
		t.Errorf("trayEnabled() with SOS_GUI_NO_TRAY=0 = false, want true")
	}
	t.Setenv("SOS_GUI_NO_TRAY", "")
	if !trayEnabled() {
		t.Errorf("trayEnabled() with SOS_GUI_NO_TRAY unset = false, want true")
	}
}

// showMainWindow and refreshTrayMenu must be safe before any
// window or tray exists: a tray click racing startup, and a menu
// refresh without a tray, must log (or no-op), never panic.
func TestTrayNilSafe(t *testing.T) {
	a := &nativeApp{}
	a.showMainWindow()
	a.refreshTrayMenu()
}

func TestShouldParkOnClose(t *testing.T) {
	cases := []struct {
		name     string
		tray     *mygo.Tray
		quitting bool
		want     bool
	}{
		{"no tray", nil, false, false},
		{"mygo tray", &mygo.Tray{}, false, true},
		{"mygo tray quitting", &mygo.Tray{}, true, false},
		{"no tray quitting", nil, true, false},
	}
	for _, c := range cases {
		a := &nativeApp{tray: c.tray, quitting: c.quitting}
		if got := a.shouldParkOnClose(); got != c.want {
			t.Errorf("%s: shouldParkOnClose() = %v, want %v", c.name, got, c.want)
		}
	}
}

// Note: mygo.NewTray, OnClick, SetMenu and the tray menu itself
// cannot be exercised in headless tests — NewTray panics before
// the app is ready and needs a real tray host (a desktop panel)
// to show an icon. Those paths are verified on a real machine
// only: tray icon appears, left-click restores the window (KDE /
// waybar / quickshell; GNOME AppIndicator needs a double click,
// single click opens the menu), the menu shows the disabled
// status line + "显示主窗口" + separator + "退出", and with
// SOS_GUI_NO_TRAY=1 closing the window quits instead of parking.

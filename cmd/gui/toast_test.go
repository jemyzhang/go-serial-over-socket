package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// Status toasts (the bottom status line is gone): setStatus shows
// its message as a toast below the toolbar, centered. The tests below
// mount the app headlessly and read the toasts out of the frame.

// toastTestApp is the shared mount for the toast tests: a
// loopback-backed app with a resident serial terminal, settled.
func toastTestApp(t *testing.T) (*nativeApp, *termSession, *ui.Tester) {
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

// TestSetStatusShowsToast checks a success toast shows, below
// the toolbar and centered in the window.
func TestSetStatusShowsToast(t *testing.T) {
	app, sess, tt := toastTestApp(t)
	defer sess.term.Close()

	app.setStatus("端口 %s 别名已设为 %s", "ttyUSB0", "测试串口")
	tt.Frame()
	const msg = "端口 ttyUSB0 别名已设为 测试串口"
	if !tt.HasText(msg) {
		t.Fatalf("success toast missing; texts = %v", tt.Texts())
	}
	r, ok := tt.Find(msg)
	if !ok {
		t.Fatalf("toast for %q not found", msg)
	}
	// Below the toolbar (46px) with a gap, and centered: the
	// window is 1200 wide, so the toast's center x is ~600.
	if r.Y < 46 || r.Y > 120 {
		t.Errorf("toast at %v is not below the toolbar", r)
	}
	if cx := r.X + r.W/2; cx < 550 || cx > 650 {
		t.Errorf("toast at %v is not centered (center x=%v)", r, cx)
	}
}

// TestSetStatusErrorStaysLonger checks the error/success split:
// an error toast (Danger, 8s) outlives a normal one (4s), so a
// later success stacking above it cannot hide it unread.
func TestSetStatusErrorStaysLonger(t *testing.T) {
	app, sess, tt := toastTestApp(t)
	defer sess.term.Close()

	app.setStatus("端口 %s 别名已设为 %s", "ttyUSB0", "测试串口")
	app.setStatus("连接失败: %v", "boom")
	tt.Frame()
	if !tt.HasText("端口 ttyUSB0 别名已设为 测试串口") {
		t.Fatal("success toast missing")
	}
	if !tt.HasText("连接失败: boom") {
		t.Fatal("error toast missing")
	}
	tt.Advance(5 * time.Second)
	if tt.HasText("端口 ttyUSB0 别名已设为 测试串口") {
		t.Error("normal toast must be gone after 5s")
	}
	if !tt.HasText("连接失败: boom") {
		t.Error("error toast must still show after 5s")
	}
	tt.Advance(4 * time.Second)
	if tt.HasText("连接失败: boom") {
		t.Error("error toast must be gone after 9s")
	}
}

// TestSetStatusProgressReplacedByResult checks the connect flow:
// the result updates the in-progress toast in place, so no stale
// "正在连接…" is left beside its "连接成功".
func TestSetStatusProgressReplacedByResult(t *testing.T) {
	app, sess, tt := toastTestApp(t)
	defer sess.term.Close()

	app.setStatus("正在连接 %s…", "ttyUSB0")
	tt.Frame()
	if !tt.HasText("正在连接 ttyUSB0…") {
		t.Fatalf("progress toast missing; texts = %v", tt.Texts())
	}
	app.replaceStaleStatus("正在连接 ttyUSB0…", "ttyUSB0 连接成功")
	tt.Frame()
	if tt.HasText("正在连接 ttyUSB0…") {
		t.Error("progress toast must be replaced, not left beside the result")
	}
	if !tt.HasText("ttyUSB0 连接成功") {
		t.Errorf("result toast missing; texts = %v", tt.Texts())
	}
}

// TestAboutSection checks the About section's content: version,
// GitHub link, copyright, MyGo info — and that the GitHub link
// is clickable (the test host records the open; a broken link
// path would fail the click).
func TestAboutSection(t *testing.T) {
	app, sess, tt := toastTestApp(t)
	defer sess.term.Close()

	app.openSettingsSection(settingsTabAbout)
	tt.Frame()
	if !tt.HasText(versionString()) {
		t.Errorf("version %q missing; texts = %v", versionString(), tt.Texts())
	}
	if !tt.HasText("github.com/jemyzhang/go-serial-over-socket") {
		t.Errorf("GitHub link missing; texts = %v", tt.Texts())
	}
	if !tt.HasText("MIT License，Copyright 2026 Jemy Zhang") {
		t.Errorf("copyright missing; texts = %v", tt.Texts())
	}
	if !tt.HasText("Built with MyGo " + guiMyGoVersion) {
		t.Errorf("MyGo info missing; texts = %v", tt.Texts())
	}
	if !tt.HasText("mygo.run") {
		t.Errorf("MyGo link missing; texts = %v", tt.Texts())
	}
	if err := tt.Click("github.com/jemyzhang/go-serial-over-socket"); err != nil {
		t.Errorf("GitHub link not clickable: %v", err)
	}
}

// TestSettingsSectionsShowNoDescription checks the one-line
// description under each section's big title is gone (2026-12-09):
// all five sections render, but none of their desc sentences
// shows as a text element.
func TestSettingsSectionsShowNoDescription(t *testing.T) {
	app, sess, tt := toastTestApp(t)
	defer sess.term.Close()

	app.openSettings()
	tt.Frame()
	texts := tt.Texts()
	for _, sec := range settingsSections {
		for _, got := range texts {
			if got == sec.desc {
				t.Errorf("section %q description still shown: %q", sec.id, sec.desc)
			}
		}
	}
}

// TestAboutTitleAppearsOnce checks the About section shows the
// word "关于" exactly once in the whole panel: the section header
// eyebrow shows only the number when title == label, the big
// title keeps the word, and aboutTab has no title of its own
// (2026-12-09; the device screenshot showed it three times).
func TestAboutTitleAppearsOnce(t *testing.T) {
	app, sess, tt := toastTestApp(t)
	defer sess.term.Close()

	app.openSettings()
	tt.Frame()
	joined := strings.Join(tt.Texts(), "\n")
	if n := strings.Count(joined, "关于"); n != 1 {
		t.Errorf("关于 appears %d times, want 1; texts = %v", n, tt.Texts())
	}
}

// TestSectionSearchStillUsesDescription checks the desc field
// still drives the panel search even though it is no longer
// displayed: "GitHub" only appears in the About section's desc.
func TestSectionSearchStillUsesDescription(t *testing.T) {
	got := visiblePanelSections("GitHub", "")
	if len(got) != 1 || got[0].id != settingsTabAbout {
		t.Errorf("search \"GitHub\" = %v, want only the About section", got)
	}
}

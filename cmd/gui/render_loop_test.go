package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// Reproduction for the real-device report on the mygo 1.0 branch
// (focus wrong, window flickering non-stop): at rest the app must
// not rebuild the terminal pane. A no-op invalidate (the breath
// tick's job, every 900ms) syncs the mirrors; if any of those Sets
// wakes the terminalView Dynamic, the terminal element is remade
// and repainted on every tick — the flicker — and the remade
// element re-evaluates AutoFocus, which yanks the focus — the
// wrong focus. tt.Stats().Made counts nodes made: it must stay
// (near-)flat across no-op invalidates once settled.
func TestNoOpInvalidateDoesNotRebuildTerminal(t *testing.T) {
	srv := &loopbackServer{}
	app, sess := splitShortcutApp(t, srv)
	defer sess.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	colsFull, _ := sess.term.Size()
	_, rowsFull := sess.term.Size()
	waitReadySize(t, srv, rowsFull, colsFull)
	for i := 0; i < 3; i++ {
		tt.Frame()
	}
	before := tt.Stats()
	for i := 0; i < 10; i++ {
		app.invalidate()
		tt.Frame()
	}
	after := tt.Stats()
	t.Logf("rest invalidate x10: Made %d -> %d (delta %d), Painted delta %d, Bindings delta %d, Frames delta %d",
		before.Made, after.Made, after.Made-before.Made,
		after.Painted-before.Painted, after.Bindings-before.Bindings,
		after.Frames-before.Frames)
	// A settled window rebuilds nothing on a no-op invalidate:
	// allow a small slack for the dot's own breath repaint, not
	// a whole terminal pane (dozens of row nodes) per tick.
	if d := after.Made - before.Made; d > 20 {
		t.Errorf("10 no-op invalidates made %d nodes, want <= 20 (terminal pane is being rebuilt at rest)", d)
	}
}

// Focus must survive no-op invalidates: after the user moves the
// focus to the command input, breath ticks must not yank it back
// to the terminal (or drop it). Typing is the focus probe: text
// only lands in the input while the input holds the focus.
func TestFocusSurvivesNoOpInvalidate(t *testing.T) {
	srv := &loopbackServer{}
	app, sess := splitShortcutApp(t, srv)
	defer sess.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	colsFull, _ := sess.term.Size()
	_, rowsFull := sess.term.Size()
	waitReadySize(t, srv, rowsFull, colsFull)
	for i := 0; i < 3; i++ {
		tt.Frame()
	}
	if !tt.Focused("Terminal") {
		t.Errorf("terminal must hold the focus at startup (lastTermID empty mounts it focused)")
	}
	clickCmdInput(t, tt)
	tt.Type("X")
	if got := peekSig(app.cmdInputSig); got != "X" {
		t.Fatalf("typing after clicking the command input must land in it, got %q (input never got the focus)", got)
	}
	if tt.Focused("Terminal") {
		t.Fatalf("terminal must not hold the focus after the command input was clicked")
	}
	for i := 0; i < 10; i++ {
		app.invalidate()
		tt.Frame()
		if tt.Focused("Terminal") {
			t.Fatalf("terminal re-took the focus on no-op invalidate %d", i+1)
		}
	}
	tt.Type("Y")
	if got := peekSig(app.cmdInputSig); got != "XY" {
		t.Errorf("after 10 no-op invalidates the command input must still hold the focus, cmdInput = %q", got)
	}
}

// A recording's size grows on every breath tick while data flows:
// logStateSig genuinely changes then, so the strip must update —
// but only the strip. If the terminalView Dynamic subscribed to
// logStateSig, every tick would remake the whole terminal pane
// (flicker + focus loss while recording). The strip's Show/Text
// read logStateSig through their own Memo/binding scopes, so the
// pane stays put and the size text still refreshes.
func TestRecordingSizeUpdateDoesNotRebuildTerminal(t *testing.T) {
	srv := &loopbackServer{}
	// The server must report the port connected: a reconnect's
	// fresh disconnected list would make the onPorts safety net
	// legitimately stop the recording mid-test.
	srv.setPortsConnected(true)
	app, sess := splitShortcutApp(t, srv)
	defer sess.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	colsFull, _ := sess.term.Size()
	_, rowsFull := sess.term.Size()
	waitReadySize(t, srv, rowsFull, colsFull)
	for i := 0; i < 3; i++ {
		tt.Frame()
	}
	path := filepath.Join(t.TempDir(), "rec.log")
	if err := app.startLocalRecording("ttyUSB0", path); err != nil {
		t.Fatalf("startLocalRecording: %v", err)
	}
	defer func() { _, _, _, _ = app.stopLocalRecording("ttyUSB0") }()
	app.invalidate()
	tt.Frame()
	stripText := func() string {
		for _, s := range tt.Texts() {
			if strings.HasPrefix(s, "录制中 ") {
				return s
			}
		}
		return ""
	}
	if got := stripText(); got == "" {
		t.Fatalf("recording strip must show after starting a recording; texts = %v", tt.Texts())
	}
	before := tt.Stats()
	// Ten breath ticks with data flowing: the size grows each
	// time, the strip text must follow, the pane must not move.
	for i := 0; i < 10; i++ {
		app.writeRecording("ttyUSB0", make([]byte, 300))
		app.invalidate()
		tt.Frame()
		if !tt.Focused("Terminal") {
			t.Fatalf("terminal lost the focus on recording tick %d", i+1)
		}
	}
	after := tt.Stats()
	t.Logf("recording ticks x10: Made %d -> %d (delta %d), Painted delta %d",
		before.Made, after.Made, after.Made-before.Made,
		after.Painted-before.Painted)
	// Steady state is 2 nodes per tick: the pill's record
	// button sits in its own ui.Dynamic on logStateSig and
	// remakes on each size change — by design, and tiny.
	// A terminal-pane rebuild would be dozens per tick.
	if d := after.Made - before.Made; d > 30 {
		t.Errorf("10 recording-size ticks made %d nodes, want <= 30 (terminal pane is being rebuilt while recording)", d)
	}
	if got := stripText(); !strings.Contains(got, "2.9 KB") {
		t.Errorf("recording strip must show the grown size (3000 B = 2.9 KB), got %q; all texts = %v; recording=%v logState=%v",
			got, tt.Texts(), app.isRecording("ttyUSB0"), peekSig(app.logStateSig))
	}
}

// A real broadcast change — a port appears — rebuilds the pane
// (portListSig genuinely changed), but the focus must survive the
// rebuild: the remade terminal takes the focus its predecessor
// had, instead of mounting unfocused.
func TestFocusSurvivesRealBroadcastChange(t *testing.T) {
	srv := &loopbackServer{}
	app, sess := splitShortcutApp(t, srv)
	defer sess.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	colsFull, _ := sess.term.Size()
	_, rowsFull := sess.term.Size()
	waitReadySize(t, srv, rowsFull, colsFull)
	for i := 0; i < 3; i++ {
		tt.Frame()
	}
	if !tt.Focused("Terminal") {
		t.Fatalf("terminal must hold the focus at startup")
	}
	app.mu.Lock()
	app.ports["ttyUSB1"] = PortInfo{ID: "ttyUSB1", Status: "disconnected", Connected: false, Baudrate: 115200, Databits: 8, Stopbit: 1, Parity: "N"}
	app.portIDs = append(app.portIDs, "ttyUSB1")
	app.mu.Unlock()
	app.invalidate()
	tt.Frame()
	if !tt.Focused("Terminal") {
		t.Fatalf("terminal must keep the focus after a real ports-broadcast rebuild")
	}
}

// feedAndPaintedDelta feeds one line through the real path
// (onData -> portConn -> plugin read loop -> write -> redraw) and
// returns the Painted delta across two frames with NO app
// invalidate in between. A live draw hook posts a view refresh,
// so the new rows paint and Painted rises; a dead hook posts
// nothing and Painted stays flat.
func feedAndPaintedDelta(t *testing.T, tt *ui.Tester, app *nativeApp, sess *termSession, line string) (paintedDelta int) {
	t.Helper()
	app.onData("ttyUSB0", []byte(line))
	time.Sleep(200 * time.Millisecond)
	if !strings.Contains(sess.term.Text(), strings.TrimSpace(line)) {
		t.Fatalf("emulator never got %q (text = %q)", strings.TrimSpace(line), sess.term.Text())
	}
	before := tt.Stats()
	tt.Frame()
	tt.Frame()
	after := tt.Stats()
	return after.Painted - before.Painted
}

// A Feed must paint promptly after a pane rebuild, with no
// unrelated invalidate: the 2026-12-08 device report (serial
// output lagging and incomplete). The rebuild used to leave the
// plugin's redraw hook dead — the old root's cleanup nils it
// after the new View stored it — so output only appeared on the
// next blink or rebuild. mygo 1.0.0-beta.8 fixed that upstream
// (the cleanup only clears the hook it stored), so a Feed
// repaints within a frame or two with no re-arm dance.
func TestFeedPaintsPromptlyAfterRebuild(t *testing.T) {
	srv := &loopbackServer{}
	app, sess := splitShortcutApp(t, srv)
	defer sess.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	colsFull, _ := sess.term.Size()
	_, rowsFull := sess.term.Size()
	waitReadySize(t, srv, rowsFull, colsFull)
	for i := 0; i < 3; i++ {
		tt.Frame()
	}
	// At settle the hook is alive: a Feed paints within 2 frames.
	if d := feedAndPaintedDelta(t, tt, app, sess, "LINE-ONE\r\n"); d <= 0 {
		t.Errorf("at settle: Feed painted nothing (delta %d), want > 0", d)
	}
	// One pane rebuild (the poke), then the same Feed must still
	// paint promptly — no app invalidate in between — and the
	// terminal must keep the focus through the rebuild.
	app.pokeTerminalView()
	waitFrames(t, tt, "pane rebuild to settle", func() bool {
		return tt.Focused("Terminal")
	})
	if d := feedAndPaintedDelta(t, tt, app, sess, "LINE-TWO\r\n"); d <= 0 {
		t.Errorf("after rebuild: Feed painted nothing (delta %d), want > 0 (draw hook dead?)", d)
	}
	if !tt.Focused("Terminal") {
		t.Errorf("terminal must keep the focus after the rebuild")
	}
}

// The cursor is solid exactly when the terminal view is focused:
// the plugin fills the block cursor only when v.focused, and the
// blink timer — the view's steady refresh — only runs then. The
// app used to register its own OnFocus on the terminal element,
// replacing the plugin's handler, so v.focused stayed false
// forever: hollow cursor, no blink. A 1.5s advance repainting
// nothing is the headless symptom; after the fix the blink
// repaints (2-3 cycles at 600ms), at settle and after a rebuild.
func TestTerminalBlinksWhileFocused(t *testing.T) {
	srv := &loopbackServer{}
	app, sess := splitShortcutApp(t, srv)
	defer sess.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	colsFull, _ := sess.term.Size()
	_, rowsFull := sess.term.Size()
	waitReadySize(t, srv, rowsFull, colsFull)
	for i := 0; i < 3; i++ {
		tt.Frame()
	}
	if !tt.Focused("Terminal") {
		t.Fatalf("terminal must hold the focus at startup")
	}
	before := tt.Stats()
	tt.Advance(1500 * time.Millisecond)
	after := tt.Stats()
	if d := after.Painted - before.Painted; d <= 0 {
		t.Errorf("focused terminal must blink-repaint over 1.5s (delta %d), want > 0 (view not focused?)", d)
	}
	app.pokeTerminalView()
	waitFrames(t, tt, "pane rebuild to settle", func() bool {
		return tt.Focused("Terminal")
	})
	before = tt.Stats()
	tt.Advance(1500 * time.Millisecond)
	after = tt.Stats()
	if d := after.Painted - before.Painted; d <= 0 {
		t.Errorf("after rebuild: focused terminal must blink-repaint over 1.5s (delta %d), want > 0", d)
	}
}

// The other half: when the focus is genuinely elsewhere, the
// terminal must NOT blink — the cursor is hollow then, correctly.
// Focusing the split divider moves the focus off both terminals
// without putting a blinking caret anywhere, so a 1.5s advance
// must repaint nothing. (The command input is not used here:
// its own caret blinks, which would repaint too.)
func TestTerminalDoesNotBlinkWhileUnfocused(t *testing.T) {
	srv := &loopbackServer{}
	app, sess := splitShortcutApp(t, srv)
	defer sess.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	colsFull, _ := sess.term.Size()
	_, rowsFull := sess.term.Size()
	waitReadySize(t, srv, rowsFull, colsFull)
	for i := 0; i < 3; i++ {
		tt.Frame()
	}
	app.openLocalTerminal(false)
	for i := 0; i < 5; i++ {
		tt.Frame()
	}
	if err := tt.Focus("Divider"); err != nil {
		t.Fatalf("Focus(Divider): %v", err)
	}
	tt.Frame()
	if tt.Focused("Terminal") {
		t.Fatalf("terminal must not hold the focus after focusing the divider")
	}
	if app.termHadFocus || app.localHadFocus {
		t.Fatalf("neither pane must record focus with the divider focused (term=%v local=%v)", app.termHadFocus, app.localHadFocus)
	}
	before := tt.Stats()
	tt.Advance(1500 * time.Millisecond)
	after := tt.Stats()
	if d := after.Painted - before.Painted; d != 0 {
		t.Errorf("unfocused terminals must not repaint over 1.5s (delta %d), want 0", d)
	}
}

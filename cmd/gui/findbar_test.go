package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
)

// Find bar tests (see findbar.go). Terminals are created BEFORE
// any HOME redirect: terminal.New loads libghostty-vt from the
// user cache, and a temp HOME would make it try to download the
// library instead. The search is driven by the terminal view's
// frames, so the tests pump frames while waiting (waitFor alone
// would never advance it).

// waitFrames advances the Tester's virtual clock until cond holds
// or the iteration budget runs out: the search runs on frames,
// so the clock — not wall time — is what moves it. About 300
// steps of 16ms is ~5s of virtual time.
func waitFrames(t *testing.T, tt *ui.Tester, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 300 && !cond(); i++ {
		tt.Advance(16 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestFindBarOpenClose drives the bar's open/close state: opening
// shows it and focuses the input (the focus request is consumed
// on the next frame); closing ends the search and returns the
// focus to the terminal. With no terminal at all, opening is a
// no-op.
func TestFindBarOpenClose(t *testing.T) {
	app := localTestApp()
	app.ensureSignals()
	sess := app.ensureTerm("ttyUSB0")
	if sess == nil {
		t.Fatal("ensureTerm returned nil")
	}
	defer sess.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()

	app.openFindBar()
	st := app.findStateFor(findPaneSerial)
	if !st.visible.Peek() || !st.focusIn.Peek() || st.term != sess.term {
		t.Errorf("after open: visible=%v focusIn=%v term-set=%v, want true/true/true", st.visible.Peek(), st.focusIn.Peek(), st.term == sess.term)
	}
	// The focus request is consumed by the next frame.
	tt.Frame()
	if st.focusIn.Peek() {
		t.Error("focusIn must be consumed by the next frame")
	}
	// Opening again only refocuses (no toggle, no new state).
	st.query.Set("hello")
	app.openFindBar()
	if !st.visible.Peek() || st.query.Peek() != "hello" {
		t.Errorf("reopen must keep the bar and the query, visible=%v query=%q", st.visible.Peek(), st.query.Peek())
	}

	app.closeFindBar(findPaneSerial)
	if st.visible.Peek() {
		t.Error("close must hide the bar")
	}
	if !app.termFocusPending {
		t.Error("close must request focus back to the serial terminal")
	}
	// Closing again is a no-op, not a panic.
	app.closeFindBar(findPaneSerial)

	// No terminal anywhere: opening is a no-op.
	empty := &nativeApp{
		ports:    map[string]PortInfo{},
		portIDs:  []string{},
		terms:    map[string]*termSession{},
		settings: defaultSettings(),
		drafts:   map[string]*portDraft{},
	}
	empty.openFindBar()
	if peekSig(empty.findSerial.visible) || peekSig(empty.findLocal.visible) {
		t.Error("open with no terminal must be a no-op")
	}
	assertNoUntracked(t, tt)
}

// TestFindBarSearch feeds a real Conn-mode terminal a few lines
// and drives a search through the bar: the count comes from
// OnSearch, Enter/chevrons move the selection, and an empty
// query clears the search.
func TestFindBarSearch(t *testing.T) {
	app := localTestApp()
	app.ensureSignals()
	sess := app.ensureTerm("ttyUSB0")
	if sess == nil {
		t.Fatal("ensureTerm returned nil")
	}
	// ensureTerm runs after the sync above, so re-sync: the
	// render's mirrors must list the new terminal, or the
	// view shows "未选择串口", the terminal never mounts,
	// and the view never drives the search or reports
	// OnSearch. (Render no longer syncs at mount.)
	app.ensureSignals()
	defer sess.term.Close()
	app.onData("ttyUSB0", []byte("hello world\r\nfoo bar\r\nhello again\r\n"))
	waitFor(t, "output to land", func() bool {
		return strings.Contains(sess.term.Text(), "hello")
	})
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()

	app.openFindBar()
	app.findSerial.query.Set("hello")
	// The change detector searches on the next frame; the view
	// drives the search across frames.
	waitFrames(t, tt, "search to find 2 matches", func() bool {
		return sess.term.SearchStatus().Total == 2
	})
	if got := app.findSerial.status.Peek(); got.Total != 2 || got.Selected != 1 {
		t.Errorf("OnSearch status = %+v, want Total 2 Selected 1 (newest)", got)
	}
	// Enter (SearchNext) moves toward older output, Shift+Enter
	// (SearchPrevious) back toward newer.
	app.findEnter(findPaneSerial, false)
	if got := sess.term.SearchStatus().Selected; got != 2 {
		t.Errorf("Selected after SearchNext = %d, want 2 (older match)", got)
	}
	app.findEnter(findPaneSerial, true)
	if got := sess.term.SearchStatus().Selected; got != 1 {
		t.Errorf("Selected after SearchPrevious = %d, want 1 (newest match)", got)
	}
	// No matches: the count reports it, and the status still
	// carries the query.
	app.findSerial.query.Set("zzz")
	// Wait for OnSearch to report it, not the terminal's own
	// status: Search sets the fresh {zzz, Total 0} status
	// synchronously, so the terminal's status alone would pass
	// before any frame drove the search and reported it to
	// the bar.
	waitFrames(t, tt, "search to report no matches", func() bool {
		s := app.findSerial.status.Peek()
		return s.Text == "zzz" && s.Total == 0
	})
	if got := app.findSerial.status.Peek(); got.Total != 0 {
		t.Errorf("OnSearch status for no matches = %+v, want Total 0", got)
	}
	// Empty query ends the search.
	app.findSerial.query.Set("")
	waitFrames(t, tt, "search to end", func() bool {
		return sess.term.SearchStatus().Text == ""
	})
	waitFrames(t, tt, "OnSearch to report the end", func() bool {
		return app.findSerial.status.Peek().Text == ""
	})
	// Closing after the search ended is still clean.
	app.closeFindBar(findPaneSerial)
	if app.findSerial.visible.Peek() {
		t.Error("close must hide the bar")
	}
	assertNoUntracked(t, tt)
}

// TestFindBarTyping drives a search by typing into the bar's
// input, char by char, instead of setting the query signal:
// each keystroke changes the query, and the first one pokes the
// terminal pane to rebuild (see pokeTerminalView), remaking the
// input mid-typing. The query must still come out in order —
// the remade input's caret sits at the end, and the focus
// returns to it — and the search must find both matches.
func TestFindBarTyping(t *testing.T) {
	app := localTestApp()
	app.ensureSignals()
	sess := app.ensureTerm("ttyUSB0")
	if sess == nil {
		t.Fatal("ensureTerm returned nil")
	}
	app.ensureSignals()
	defer sess.term.Close()
	app.onData("ttyUSB0", []byte("hello world\r\nfoo bar\r\nhello again\r\n"))
	waitFor(t, "output to land", func() bool {
		return strings.Contains(sess.term.Text(), "hello")
	})
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()

	app.openFindBar()
	tt.Frame()
	tt.Type("hello")
	if got := app.findSerial.query.Peek(); got != "hello" {
		t.Fatalf("typing into the find input must build the query in order, got %q", got)
	}
	waitFrames(t, tt, "typed search to find 2 matches", func() bool {
		return sess.term.SearchStatus().Total == 2
	})
	if got := app.findSerial.status.Peek(); got.Total != 2 || got.Selected != 1 {
		t.Errorf("OnSearch status = %+v, want Total 2 Selected 1 (newest)", got)
	}
	assertNoUntracked(t, tt)
}

// TestFindBarPerPane checks the bars are independent and that a
// port switch closes the serial bar (the render's terminal
// identity check), while the local bar is untouched.
func TestFindBarPerPane(t *testing.T) {
	stubLookPathFound(t)
	stubTerminalConstructor(t)
	app := localTestApp()
	app.ensureSignals()
	sess0 := app.ensureTerm("ttyUSB0")
	if sess0 == nil {
		t.Fatal("ensureTerm ttyUSB0 returned nil")
	}
	defer sess0.term.Close()
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()

	// Serial bar open with a query.
	app.openFindBar()
	app.findSerial.query.Set("hello")
	tt.Frame()
	if !app.findSerial.visible.Peek() || peekSig(app.findLocal.visible) {
		t.Errorf("after serial open: serial=%v local=%v, want true/false", app.findSerial.visible.Peek(), peekSig(app.findLocal.visible))
	}
	// Local bar opens beside it (focus moved to the local pane
	// on open); the serial bar and its query are untouched.
	app.openLocalTerminal(false)
	if app.localTerm == nil {
		t.Fatal("openLocalTerminal must create the local terminal")
	}
	defer app.closeLocalTerminal()
	tt.Frame()
	if peekSig(app.findPaneSig) != findPaneLocal {
		t.Errorf("findPane after opening the local terminal = %d, want local", peekSig(app.findPaneSig))
	}
	app.openFindBar()
	app.findLocal.query.Set("local-q")
	tt.Frame()
	if !app.findLocal.visible.Peek() || !app.findSerial.visible.Peek() {
		t.Errorf("both bars must stay open: serial=%v local=%v", app.findSerial.visible.Peek(), app.findLocal.visible.Peek())
	}
	if app.findSerial.query.Peek() != "hello" {
		t.Errorf("serial query = %q, want hello (untouched by the local bar)", app.findSerial.query.Peek())
	}
	// Switching ports closes the serial bar (EndSearch on the
	// old terminal) and leaves the local bar alone.
	app.selectPort("ttyUSB1")
	tt.Frame()
	if app.findSerial.visible.Peek() {
		t.Error("port switch must close the serial bar")
	}
	if got := sess0.term.SearchStatus().Text; got != "" {
		t.Errorf("old terminal's search after switch = %q, want ended", got)
	}
	if !app.findLocal.visible.Peek() {
		t.Error("port switch must leave the local bar alone")
	}
	assertNoUntracked(t, tt)
}

// TestFindBarSplitRightStaysTopRight is the regression test for
// the right-split find bar landing at the local pane's LEFT edge
// (Jemy's 2026-11-06 screenshot): the bar's .Right(8) inset put
// its right edge flush on the window edge, past the 4px
// windowMargin, so AttachTo's overflow flip moved it to the
// other side of its anchor. Both bars are opened with real
// searches (distinct counts), and the count texts anchor the
// assertion: the local count must sit in the window's right
// half, hard against the right edge, while the serial count
// stays in the left half, hard against the split.
func TestFindBarSplitRightStaysTopRight(t *testing.T) {
	stubLookPathFound(t)
	// Like stubTerminalConstructor, but the test keeps the local
	// terminal's Conn so it can feed it output to search: the
	// shared stub discards the passed-in options and its Conn
	// with them.
	oldNewTerminal := newTerminalFunc
	localConn := newPortConn(&fakeSender{}, "local")
	newTerminalFunc = func(o terminal.Options) (*terminal.Terminal, error) {
		return terminal.New(terminal.Options{Conn: localConn, OnSearch: o.OnSearch, OnKey: o.OnKey})
	}
	t.Cleanup(func() { newTerminalFunc = oldNewTerminal })
	app := localTestApp()
	app.ensureSignals()
	sess := app.ensureTerm("ttyUSB0")
	if sess == nil {
		t.Fatal("ensureTerm returned nil")
	}
	// ensureTerm runs after the sync above, so re-sync: the
	// render's mirrors must list the new terminal, or the
	// view shows "未选择串口" and the terminal never mounts.
	app.ensureSignals()
	defer sess.term.Close()
	app.onData("ttyUSB0", []byte("hello world\r\nhello again\r\n"))
	waitFor(t, "serial output to land", func() bool {
		return strings.Contains(sess.term.Text(), "hello again")
	})
	app.openLocalTerminal(false)
	lt := app.localTerm
	if lt == nil {
		t.Fatal("openLocalTerminal must create the local terminal")
	}
	defer app.closeLocalTerminal()
	localConn.deliver([]byte("cd ~/workspace\r\n"))
	waitFor(t, "local output to land", func() bool {
		return strings.Contains(lt.term.Text(), "workspace")
	})

	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	// The retained layout settles a frame late: at mount the
	// serial terminal is still full-width and the local one
	// still at its dial size. A search started now would lose
	// its selection when the split settles and resizes the
	// terminal (the native search re-indexes on a grid change),
	// so settle the split first: invalidate rebuilds the view,
	// then wait for both panes to reach their split sizes.
	app.invalidate()
	waitFrames(t, tt, "split to settle", func() bool {
		sc, _ := sess.term.Size()
		lc, _ := lt.term.Size()
		return sc < 148 && lc != 80
	})

	setSig(app.findPaneSig, findPaneSerial)
	app.openFindBar()
	app.findSerial.query.Set("hello")
	waitFrames(t, tt, "serial search to find 2 matches", func() bool {
		return sess.term.SearchStatus().Total == 2
	})
	setSig(app.findPaneSig, findPaneLocal)
	app.openFindBar()
	app.findLocal.query.Set("workspace")
	waitFrames(t, tt, "local search to find 1 match", func() bool {
		return lt.term.SearchStatus().Total == 1
	})
	tt.Frame()

	// Right split: the serial pane is the left half, the local
	// pane the right half; each bar hangs off its own pane's
	// top-right corner, 8px in from the pane edge.
	assertBar := func(name, count string, wantRightMin, wantRightMax float32) {
		t.Helper()
		r, ok := tt.Find(count)
		if !ok {
			t.Fatalf("%s count %q not rendered: texts = %v", name, count, tt.Texts())
		}
		if right := r.X + r.W; right < wantRightMin || right > wantRightMax {
			t.Errorf("%s count %q right edge = %.0f, want %.0f..%.0f (bar flipped or misplaced)", name, count, right, wantRightMin, wantRightMax)
		}
	}
	assertBar("serial", "1 of 2", 300, 600)
	assertBar("local", "1 of 1", 1000, 1200)

	// Below split: both panes are full-width, so both bars must
	// sit hard against the window's right edge — the same flip
	// would have hit them here too.
	setSig(app.splitLayoutSig, splitLayoutBelow)
	tt.Frame()
	assertBar("serial (below)", "1 of 2", 1000, 1200)
	assertBar("local (below)", "1 of 1", 1000, 1200)
	assertNoUntracked(t, tt)
}

// TestFindBarLocalOnSearch checks the local terminal's OnSearch
// wiring through the stub's recorded options: the callback is
// set, current statuses land in the local bar, stale ones (a
// query the bar no longer shows) and ones arriving after the
// bar closed are ignored.
func TestFindBarLocalOnSearch(t *testing.T) {
	stubLookPathFound(t)
	calls := stubTerminalConstructor(t)
	app := localTestApp()
	app.ensureSignals()
	app.openLocalTerminal(false)
	lt := app.localTerm
	if lt == nil {
		t.Fatal("openLocalTerminal must create the local terminal")
	}
	defer app.closeLocalTerminal()
	if len(*calls) != 1 {
		t.Fatalf("constructor calls = %d, want 1", len(*calls))
	}
	onSearch := (*calls)[0].OnSearch
	if onSearch == nil {
		t.Fatal("local terminal must set OnSearch")
	}
	st := app.findStateFor(findPaneLocal)
	st.visible.Set(true)
	st.query.Set("x")
	onSearch(terminal.SearchStatus{Text: "x", Total: 3, Selected: 2})
	if got := st.status.Peek(); got.Total != 3 || got.Selected != 2 {
		t.Errorf("local status after OnSearch = %+v, want Total 3 Selected 2", got)
	}
	// Stale: a status for another query is ignored.
	onSearch(terminal.SearchStatus{Text: "y", Total: 1, Selected: 1})
	if got := st.status.Peek(); got.Total != 3 {
		t.Errorf("stale OnSearch must be ignored, status = %+v", got)
	}
	// Hidden: statuses are ignored until the bar opens again.
	st.visible.Set(false)
	onSearch(terminal.SearchStatus{Text: "x", Total: 5, Selected: 1})
	if got := st.status.Peek(); got.Total != 3 {
		t.Errorf("OnSearch while hidden must be ignored, status = %+v", got)
	}
	// No Untracked assertion: this test drives the callback
	// directly and never mounts a tester.
}

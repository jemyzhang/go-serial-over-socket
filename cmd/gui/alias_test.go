package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
)

// assertNoUntracked fails the test if the view read a signal
// outside a binding while this tester ran. OwnedWrites is NOT
// asserted here: render() calls ensureSignals() at mount, which
// syncs the server-driven mirrors into signals in the view body,
// so every test that mounts app.render() reports those mount
// writes (see the report for the full note).
func assertNoUntracked(t *testing.T, tt *ui.Tester) {
	t.Helper()
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
}

// aliasTester builds a one-port app with a loopback WS client and
// the settings panel open on the ports section, ready to render.
// initialAlias is the port's alias as reported by the server.
func aliasTester(t *testing.T, initialAlias string) (*nativeApp, *loopbackServer, *ui.Tester, func()) {
	t.Helper()
	fake := &fakeSender{}
	conn := newPortConn(fake, "ttyUSB0")
	term, err := terminal.New(terminal.Options{Conn: conn})
	if err != nil {
		t.Fatalf("terminal.New: %v", err)
	}
	srv := &loopbackServer{}
	httpSrv := httptest.NewServer(http.HandlerFunc(srv.handler))
	client, err := dialWS(httpSrv.URL, wsCallbacks{})
	if err != nil {
		term.Close()
		httpSrv.Close()
		t.Fatalf("dialWS: %v", err)
	}
	app := &nativeApp{
		client:      client,
		wsConnected: true,
		ports:       map[string]PortInfo{"ttyUSB0": {ID: "ttyUSB0", Status: "connected", Connected: true, Alias: initialAlias, Baudrate: 115200, Databits: 8, Stopbit: 1, Parity: "N"}},
		portIDs:     []string{"ttyUSB0"},
		selected:    "ttyUSB0",
		terms:       map[string]*termSession{"ttyUSB0": {term: term, conn: conn}},
		settings:    defaultSettings(),
		drafts:      map[string]*portDraft{},
	}
	cleanup := func() {
		_ = client.conn.Close()
		_ = term.Close()
		httpSrv.Close()
	}
	// The panel state lives in signals now: create them and open
	// the panel on the ports section before mounting.
	app.ensureSignals()
	setSig(app.settingsOpenSig, true)
	setSig(app.panelSectionSig, settingsTabPorts)
	tt := ui.NewTester(func() { app.render() }, 1200, 750)
	tt.Frame()
	return app, srv, tt, cleanup
}

// openAliasRow clicks the port's 别名 button and leaves the
// alias row open, so the test can click into the input.
func openAliasRow(t *testing.T, tt *ui.Tester) {
	t.Helper()
	if err := tt.Click("别名"); err != nil {
		t.Fatalf("click 别名: %v; texts = %v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("设备别名") {
		t.Fatalf("alias row did not open; texts = %v", tt.Texts())
	}
}

// clickAliasInput clicks the middle of the alias TextInput: on
// the label/save-button line, between the label's right edge and
// the save button's left edge.
func clickAliasInput(t *testing.T, tt *ui.Tester) {
	t.Helper()
	labelRect, ok := tt.Find("设备别名")
	if !ok {
		t.Fatalf("设备别名 label not found; texts = %v", tt.Texts())
	}
	saveRect, ok := tt.Find("保存别名")
	if !ok {
		t.Fatalf("保存别名 button not found; texts = %v", tt.Texts())
	}
	x := (labelRect.X + labelRect.W + saveRect.X) / 2
	y := saveRect.Y + saveRect.H/2
	tt.ClickAt(ui.Point{X: x, Y: y})
	tt.Frame()
}

// waitAliasCommand polls the loopback server for a set_port_alias
// command carrying want, failing with the recorded commands.
func waitAliasCommand(t *testing.T, srv *loopbackServer, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		for _, cmd := range loopbackCommands(srv) {
			if cmd["type"] == "set_port_alias" && cmd["alias"] == want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no set_port_alias %q; commands = %v", want, loopbackCommands(srv))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAliasSaveSendsNewAlias reproduces the reported bug: edit the
// alias in the settings panel, save it, and the set_port_alias on
// the wire must carry the new alias.
func TestAliasSaveSendsNewAlias(t *testing.T) {
	app, srv, tt, cleanup := aliasTester(t, "")
	defer cleanup()
	openAliasRow(t, tt)
	clickAliasInput(t, tt)
	tt.Type("newname")
	tt.Frame()
	app.mu.Lock()
	draftAlias := ""
	if d := app.drafts["ttyUSB0"]; d != nil {
		draftAlias = d.alias.Peek()
	}
	app.mu.Unlock()
	if draftAlias != "newname" {
		t.Fatalf("draft.alias = %q, want %q (typed text never reached the binding)", draftAlias, "newname")
	}
	if err := tt.Click("保存别名"); err != nil {
		t.Fatalf("click 保存别名: %v", err)
	}
	tt.Frame()
	waitAliasCommand(t, srv, "newname")
	assertNoUntracked(t, tt)
}

// TestAliasClearSendsEmpty clears an existing alias: select all
// in the input, delete, save, and the wire must carry an empty
// alias (the server clears it).
func TestAliasClearSendsEmpty(t *testing.T) {
	_, srv, tt, cleanup := aliasTester(t, "sensor")
	defer cleanup()
	openAliasRow(t, tt)
	clickAliasInput(t, tt)
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Key(0, ui.KeyBackspace)
	tt.Frame()
	if err := tt.Click("保存别名"); err != nil {
		t.Fatalf("click 保存别名: %v", err)
	}
	tt.Frame()
	waitAliasCommand(t, srv, "")
	assertNoUntracked(t, tt)
}

// TestAliasSaveShowsNewAlias saves a new alias and, when the
// server's broadcast comes back with it, the port row shows the
// new alias as its title.
func TestAliasSaveShowsNewAlias(t *testing.T) {
	app, srv, tt, cleanup := aliasTester(t, "")
	defer cleanup()
	openAliasRow(t, tt)
	clickAliasInput(t, tt)
	tt.Type("newname")
	tt.Frame()
	if err := tt.Click("保存别名"); err != nil {
		t.Fatalf("click 保存别名: %v", err)
	}
	tt.Frame()
	waitAliasCommand(t, srv, "newname")
	app.onPorts(map[string]PortInfo{
		"ttyUSB0": {ID: "ttyUSB0", Status: "connected", Connected: true, Alias: "newname", Baudrate: 115200, Databits: 8, Stopbit: 1, Parity: "N"},
	})
	tt.Frame()
	if !tt.HasText("newname") {
		t.Errorf("row title still shows the old name after broadcast; texts = %v", tt.Texts())
	}
	assertNoUntracked(t, tt)
}

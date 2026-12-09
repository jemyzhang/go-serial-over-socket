package web

import (
	"embed"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jemyzhang/serial-over-socket-go/config"
	"github.com/jemyzhang/serial-over-socket-go/internal/serial"
)

// aliasServer builds a WebServer with two ports over a real
// WebSocket pair, so set_port_alias can be driven end to end:
// ttyUSB0 has stable hardware identity (ByIDName), ttyUSB1 has
// none (nil PortInfo, no /dev node in the test env). It returns
// the server, the manager, the config, the server-side conn (for
// the WebSocketClient the handler writes to) and the test-side
// conn (for reading replies and broadcasts).
func aliasServer(t *testing.T) (*WebServer, *serial.Manager, *config.Config, *websocket.Conn, *websocket.Conn) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0600); err != nil {
		t.Fatalf("seed config.json: %v", err)
	}
	t.Chdir(dir)

	mgr := serial.NewManager()
	portCfg := &config.SerialPortConfig{Baudrate: 115200, Databits: 8, Stopbit: 1, Parity: "N"}
	if err := mgr.AddPortWithInfo("ttyUSB0", portCfg, &serial.PortInfo{
		ID:         "ttyUSB0",
		DevicePath: "/dev/ttyUSB0",
		ByIDName:   "usb-FTDI_FT232R_USB_UART_AK08MDAM-if00-port0",
		Vendor:     "FTDI",
		Product:    "FT232R USB UART",
		Serial:     "AK08MDAM",
	}); err != nil {
		t.Fatalf("AddPortWithInfo ttyUSB0: %v", err)
	}
	if err := mgr.AddPortWithInfo("ttyUSB1", portCfg, nil); err != nil {
		t.Fatalf("AddPortWithInfo ttyUSB1: %v", err)
	}
	cfg := &config.Config{PortProfiles: map[string]*config.PortProfile{}}
	ws, err := NewWebServer(cfg, mgr, embed.FS{}, embed.FS{})
	if err != nil {
		t.Fatalf("NewWebServer: %v", err)
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	var serverConn *websocket.Conn
	upgraded := make(chan struct{})
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		serverConn = c
		close(upgraded)
	}))
	t.Cleanup(httpSrv.Close)
	clientConn, _, err := websocket.DefaultDialer.Dial("ws://"+strings.TrimPrefix(httpSrv.URL, "http://")+"/", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { clientConn.Close() })
	select {
	case <-upgraded:
	case <-time.After(3 * time.Second):
		t.Fatal("server side never upgraded")
	}
	t.Cleanup(func() { serverConn.Close() })
	return ws, mgr, cfg, serverConn, clientConn
}

// aliasClient registers a ready WebSocketClient wrapping the
// server-side conn, so broadcasts reach the test-side conn.
func aliasClient(t *testing.T, ws *WebServer, serverConn *websocket.Conn) *WebSocketClient {
	t.Helper()
	client := &WebSocketClient{ID: "test", Conn: serverConn, RemoteAddr: "test", ReadyTime: time.Now()}
	client.setReady(true, 24, 80)
	ws.mu.Lock()
	ws.clients["test"] = client
	ws.mu.Unlock()
	return client
}

// readPortsBroadcast reads messages from the test-side conn until
// a "ports" message arrives, and returns its ports map.
func readPortsBroadcast(t *testing.T, conn *websocket.Conn) map[string]map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("no ports broadcast within 5s")
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			continue
		}
		var msg map[string]interface{}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg["type"] != "ports" {
			continue
		}
		ports := map[string]map[string]interface{}{}
		if pm, ok := msg["ports"].(map[string]interface{}); ok {
			for id, entry := range pm {
				if em, ok := entry.(map[string]interface{}); ok {
					ports[id] = em
				}
			}
		}
		return ports
	}
}

// TestSetPortAliasRoundTrip drives set_port_alias through the real
// handler and asserts the alias comes back in the broadcast and
// in the manager — for a hardware-identified port and for a port
// with no stable hardware identity.
func TestSetPortAliasRoundTrip(t *testing.T) {
	ws, mgr, cfg, serverConn, clientConn := aliasServer(t)
	client := aliasClient(t, ws, serverConn)

	setAlias := func(portID, alias string) map[string]map[string]interface{} {
		t.Helper()
		msg, _ := json.Marshal(map[string]string{"type": "set_port_alias", "port_id": portID, "alias": alias})
		ws.handleWebSocketCommand(client, msg)
		return readPortsBroadcast(t, clientConn)
	}

	ports := setAlias("ttyUSB0", "sensor")
	if got := ports["ttyUSB0"]["alias"]; got != "sensor" {
		t.Errorf("broadcast ttyUSB0 alias = %v, want %q (full ports = %v)", got, "sensor", ports)
	}
	if got := mgr.GetPortAlias("ttyUSB0"); got != "sensor" {
		t.Errorf("GetPortAlias(ttyUSB0) = %q, want %q", got, "sensor")
	}

	ports = setAlias("ttyUSB1", "plain")
	if got := ports["ttyUSB1"]["alias"]; got != "plain" {
		t.Errorf("broadcast ttyUSB1 alias = %v, want %q (full ports = %v)", got, "plain", ports)
	}
	if got := mgr.GetPortAlias("ttyUSB1"); got != "plain" {
		t.Errorf("GetPortAlias(ttyUSB1) = %q, want %q", got, "plain")
	}

	// A later config save (connect flow) must not wipe the alias:
	// for the identity-less port it lives under the portID key,
	// for the hardware port under the stable keys.
	noAliasProfile := &config.PortProfile{Baudrate: 9600, Databits: 8, Stopbit: 1, Parity: "N"}
	ws.savePortProfileKeys("ttyUSB1", noAliasProfile)
	if got := mgr.GetPortAlias("ttyUSB1"); got != "plain" {
		t.Errorf("GetPortAlias(ttyUSB1) after config save = %q, want %q", got, "plain")
	}
	ws.savePortProfileKeys("ttyUSB0", &config.PortProfile{Baudrate: 9600, Databits: 8, Stopbit: 1, Parity: "N"})
	if got := mgr.GetPortAlias("ttyUSB0"); got != "sensor" {
		t.Errorf("GetPortAlias(ttyUSB0) after config save = %q, want %q", got, "sensor")
	}
	// And the portID-keyed copy of a hardware port must stay
	// alias-free, so a future device on that node never inherits it.
	if p := cfg.PortProfiles["ttyUSB0"]; p == nil || p.Alias != "" {
		t.Errorf("portID-keyed profile for ttyUSB0 = %+v, want Alias empty", p)
	}
}

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
	"github.com/jemyzhang/serial-over-socket-go/pkg/version"
)

// settingsTab values: the settings panel's numbered sections, in
// Tern style: a fixed-width full-height side panel, not a modal.
// The layout has no navigation views at all — the terminal is
// always the window, and ports/history/WebDAV/settings live only
// inside this panel. panelSection "" means "show all sections";
// otherwise only that section is shown (the category icons toggle
// between one section and all).
const (
	settingsTabPorts      = "ports"
	settingsTabHistory    = "history"
	settingsTabSync       = "sync"
	settingsTabAppearance = "appearance"
	settingsTabAbout      = "about"
)

// sectionDef is one numbered settings-panel section: the number
// is fixed per category (not its position in a filtered list),
// icon is the section's parsed SVG (see icons.go), and desc
// carries the searchable terms for the panel's search box.
type sectionDef struct {
	id, label, num, title, desc string
	icon                        *ui.SVG
}

// Icon set — Jemy's SVGs (see icons.go for the full story):
// close, plus, download (plain arrow), search, settings, serial,
// history, appearance, WebDAV, the two split icons, power, the
// status dot, record, day and night are all parsed SVGs drawn
// with ui.Icon in the text color. What stays a text glyph:
// the find-bar ↑/↓ and the local pane's >_. History: the all-herdr geometric set landed
// 2026-11-06 and looked bad on the real device, then the mixed
// text-glyph set (⚙ ⌕ ⤓ × │ ─ 🔌 🕘 ☁ ◐) also looked bad, so
// Jemy handed over SVG artwork — do not "unify" these back to
// text glyphs. Still out: 🔍/⬇/✕/◫/◪/☀/☾.
var settingsSections = []sectionDef{
	{settingsTabPorts, "端口", "01", "端口与连接", "管理串口设备、连接状态、别名与波特率配置。点一行切换当前终端。", iconSerial},
	{settingsTabHistory, "历史", "02", "命令历史", "已保存的命令记录，可直接发送到串口、行内编辑、删除、导出或导入。", iconHistory},
	{settingsTabSync, "同步", "03", "WebDAV 同步", "WebDAV 同步配置与连接测试。", iconWebDAV},
	{settingsTabAppearance, "外观", "04", "外观与终端行为", "界面深浅主题、终端配色、系统字体与字号，以及回滚行数、选中即复制与本地终端复用器。", iconAppearance},
	{settingsTabAbout, "关于", "05", "关于", "版本、GitHub 链接、版权与 MyGo 信息。", iconInfo},
}

// matchSectionText is the panel search predicate: empty query
// matches everything, otherwise a case-insensitive substring
// match over the section's number + label + title + description.
func matchSectionText(query, haystack string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return true
	}
	return strings.Contains(strings.ToLower(haystack), q)
}

// visiblePanelSections applies the category filter ("" = all) and
// then the search query, in that order.
func visiblePanelSections(query, filter string) []sectionDef {
	var out []sectionDef
	for _, s := range settingsSections {
		if filter != "" && s.id != filter {
			continue
		}
		if !matchSectionText(query, s.num+" "+s.label+" "+s.title+" "+s.desc) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// termSession is one port's resident terminal: created on first
// select (or first data for that port) and kept in the map, so
// switching tabs never rebuilds it and never loses its screen —
// the WebUI's per-port xterm model.
type termSession struct {
	term *terminal.Terminal
	conn *portConn
}

// portDraft holds one port card's editable fields. The WebUI cards
// read their selects straight from the DOM; here the drafts live in
// the app and are initialized from the port's reported config.
// portDraft is a port row's editable config/alias. Its fields are
// signals: the panel's TextInput/Select bind to them directly
// (mygo 1.0), and saveCardAlias/saveCardConfig read them via Peek.
type portDraft struct {
	alias, baud, databits, stopbit, parity *ui.Signal[string]
}

func draftFromInfo(info PortInfo) *portDraft {
	baud := info.Baudrate
	if baud == 0 {
		baud = 115200
	}
	databits := info.Databits
	if databits == 0 {
		databits = 8
	}
	stopbit := info.Stopbit
	if stopbit == 0 {
		stopbit = 1
	}
	parity := info.Parity
	if parity == "" {
		parity = "N"
	}
	return &portDraft{
		alias:    ui.NewSignal(info.Alias),
		baud:     ui.NewSignal(strconv.Itoa(baud)),
		databits: ui.NewSignal(strconv.Itoa(databits)),
		stopbit:  ui.NewSignal(strconv.FormatFloat(stopbit, 'f', -1, 64)),
		parity:   ui.NewSignal(parity),
	}
}

// nativeApp holds the whole native GUI state. Methods run on either
// the UI thread (view function, button clicks) or the WS read loop's
// goroutine (ports/data/status/history/webdav/log callbacks); all
// shared state is behind mu, and win.Invalidate asks the UI thread
// for a new frame.
type nativeApp struct {
	mu       sync.Mutex
	client   *wsClient
	embedded localServer

	wsConnected bool
	ports       map[string]PortInfo
	portIDs     []string
	selected    string
	terms       map[string]*termSession
	conn        *portConn // selected session's conn (onData fallback)

	settings Settings
	fontFams []string

	// status is the last operational message, kept as a plain
	// record for the reconnect note (previousStatus) and for
	// replaceStaleStatus's exact-text compare. It is no longer
	// displayed anywhere: the message shows as a toast (see
	// toastQueue), and the bottom status line is gone.
	status string
	// toastQueue holds status toasts waiting for the UI thread:
	// setStatus appends from any goroutine, syncSignals drains
	// it via Context.AddToast. Guarded by mu, like status.
	toastQueue []ui.Toast
	// updateDismissed is the release tag whose update prompt was
	// dismissed this session (see promptUpdate): the startup
	// check does not re-prompt for it; a manual check still
	// shows it. updateChecking / updateBusy guard overlapping
	// update work (a check while one runs, an update while one
	// runs). Guarded by mu.
	updateDismissed string
	updateChecking  bool
	updateBusy      bool

	// Terminal view. termFocusPending / localFocusPending ask
	// the next pane build to give the terminal the keyboard
	// focus (set by a pill-body click, by closing a find bar,
	// and by Enter in the command bar; the pane views apply
	// AutoFocus on request — the 0.7.4 design, restored after
	// the 1.0 focus Watches proved to focus the stale element
	// before the Dynamic rebuild). The flag clears in the
	// pane's Focused Watch when the focus actually lands, not
	// at build time: the Dynamic rebuilds more than once per
	// frame, and a build whose element the next rebuild
	// discards must not swallow the request. A missing pane
	// drops nothing: the request lingers until its pane is
	// built again and gains the focus. UI thread only: both
	// endpoints run on the main thread.
	termFocusPending  bool
	localFocusPending bool
	// termHadFocus / localHadFocus record whether the pane's
	// terminal currently holds the keyboard focus: a rebuild
	// of a pane whose terminal had the focus mounts the new
	// element focused, so the focus survives the rebuild
	// instead of falling off the remade element. Without
	// this, every rebuild dropped the focus even at rest —
	// the 2026-12-08 device report (focus wrong, constant
	// flicker): syncSignals woke the pane Dynamic on every
	// invalidate, the element was remade, and the remade
	// element mounted unfocused. Recorded in the pane's
	// Focused Watch with the flag (see above), never at build
	// time. UI thread only, like the focus flags.
	termHadFocus  bool
	localHadFocus bool
	// lastTermID is the port id of the serial terminal that
	// last gained the focus: a pane build for a different
	// port mounts its terminal focused, exactly like 0.7.4's
	// unconditional AutoFocus on a fresh element — startup
	// auto-select, a pill or panel port switch, and a reselect
	// all focus the new terminal without setting the flag. A
	// rebuild of the same terminal does not refocus it, so a
	// broadcast, a breath tick, or an invalidate never steals
	// the focus from the command bar, the panel, or the find
	// input. Recorded in the pane's Focused Watch with the
	// flag (see above), never at build time. UI thread only,
	// like the focus flags.
	lastTermID string
	// localTerm is the single global split-pane local terminal
	// (see localterm.go): it is not in terms, so no serial path
	// sees it.
	localTerm *localTerminal
	// splitLayout / splitPercent are the live split state: the
	// layout ("right" | "below") and the serial pane's share in
	// percent (0,100]. UI thread only: the Split binds
	// splitPercentSig, so dragging the divider writes here
	// directly; a.settings only mirrors them for saving (see
	// syncSplitSettings).
	splitLayoutSig  *ui.Signal[string]
	splitPercentSig *ui.Signal[float32]
	// paneZoomed / zoomedPane are the Ctrl+Shift+L zoom: one
	// pane at full terminal-area size (zoomedPane is
	// findPaneSerial | findPaneLocal, valid only while
	// paneZoomed). UI thread only.
	paneZoomedSig *ui.Signal[bool]
	zoomedPaneSig *ui.Signal[int]
	// helpOpen is the Ctrl+Shift+? shortcut help overlay (the
	// backdrop AutoFocuses on mount; no focus-pending flag).
	// UI thread only.
	helpOpenSig *ui.Signal[bool]
	// lastSizeCols / lastSizeRows are the last serial size
	// reported to the server (0,0 = none yet). mu-guarded:
	// onSerialResize runs on the plugin's tellConn goroutine.
	lastSizeCols, lastSizeRows int
	// findPane is the terminal pane that last had the keyboard
	// focus (findPaneSerial | findPaneLocal): the find bar opens
	// on it. findSerial / findLocal are the panes' find bars
	// (see findbar.go). UI thread only.
	findPaneSig    *ui.Signal[int]
	findSerial     findState
	findLocal      findState
	cmdInputSig    *ui.Signal[string]
	cmdHistIdxSig  *ui.Signal[int]  // index into cmdList, -1 = none
	histNavIdx     int              // index into full history for ↑/↓ without dropdown, -1 = none
	cmdHistHideSig *ui.Signal[bool] // Esc hid the dropdown; cleared on the next input edit
	prevCmdInput   string
	// cmdListSig is the dropdown's match list, frozen while the
	// user navigates it (see cmdBarView): the input is re-filled
	// from it on every ↑/↓, so recomputing the list from the
	// filled text would move the rows under the selection.
	cmdListSig *ui.Signal[[]string]
	// cmdCaretEndSig asks for the caret at the end of the input
	// (set by a history fill in cmdBarKey; consumed by the caret
	// Watch in render). k.SetText only clamps the caret, it does
	// not move it, so a fill from offset 0 would otherwise leave
	// the caret at 0. UI thread only.
	cmdCaretEndSig *ui.Signal[bool]
	// cmdInputEl is the command bar's TextArea element, kept so
	// the caret Watch can move its selection; set when the view
	// mounts (see cmdBarView).
	cmdInputEl *ui.TextAreaElement
	// serialTermEl / localTermEl are the mounted terminal view
	// elements, kept so the focus Watches can focus them; set
	// via .Ref when the panes mount (see serialPaneView /
	// localPaneView).
	serialTermEl, localTermEl ui.Element
	// pillEls are the mounted toolbar pill elements, keyed by
	// port id, kept so the strip's drop handler can read their
	// live centers at drop time. Plain (UI thread only):
	// builders write it, the drop handler reads it. A pill that
	// unmounted keeps a dead element, whose Bounds is empty.
	pillEls map[string]ui.Element
	// localDirSig is the local terminal's live directory (the
	// plugin's OSC 7 report, localTerm.dir as fallback): the
	// header reads it, and syncSignals refreshes it on every
	// invalidate, so a cd shows within a breath tick. UI thread
	// only: written by syncSignals, read by the view.
	localDirSig *ui.Signal[string]

	// History view.
	history         []HistoryEntry
	histFilterSig   *ui.Signal[string]
	histEditIDSig   *ui.Signal[string] // row under inline edit, "" = none
	histEditTextSig *ui.Signal[string]
	clearArmedSig   *ui.Signal[bool]

	// WebDAV view staging fields (UI thread only; onWebDAV copies
	// into them under mu). Binding inputs straight to a.webdav
	// would race the WS goroutine's whole-struct assignment.
	// wdLast* keeps the last server-pushed config so closing the
	// panel (or switching sections) without saving can reload it.
	wdURLSig      *ui.Signal[string]
	wdUserSig     *ui.Signal[string]
	webdavPassSig *ui.Signal[string]
	webdavIntFSig *ui.Signal[float64]
	webdavMaxFSig *ui.Signal[float64]
	wdPassSet     bool
	wdLastURL     string
	wdLastUser    string
	wdLastIntF    float64
	wdLastMaxF    float64
	wdLastPassSet bool

	// Cloud backup list (sync tab), via the server's
	// /api/webdav/list proxy endpoint. Loading/loaded/err are the
	// list's states: the list is fetched once when the sync tab
	// first renders, and again on refresh or after an upload,
	// delete, or import (refreshWebDAVBackupList resets loaded;
	// the next sync-tab render refetches). wdDelArmed is the
	// two-step delete confirm: first click arms that file's
	// button ("确认删除？"), second executes. wdBackingUp guards
	// the 立即备份 button against double sends.
	wdBackupsSig     *ui.Signal[[]webdavBackupFile]
	wdListLoadingSig *ui.Signal[bool]
	wdListLoadedSig  *ui.Signal[bool]
	wdListErrSig     *ui.Signal[string]
	wdDelArmedSig    *ui.Signal[string]
	wdBackingUp      bool
	// Plain mirrors of the list state above (Rule C): the fetch
	// goroutine and the WS handlers write these under mu, and
	// syncSignals copies them into the signals on invalidate.
	wdBackups     []webdavBackupFile
	wdListLoading bool
	wdListLoaded  bool
	wdListErr     string

	// Client-side recording, per port: a port's entry exists
	// while that port is recording (local file + bytes so far).
	// Guarded by recMu, never by mu: see recording.go for the
	// lock ordering rule.
	recMu      sync.Mutex
	recordings map[string]*localRecording

	// saveDialog is the native save dialog, injectable in tests.
	// Nil means the real mygo.Dialog.Save; tests override it to
	// return a temp path (success) or "" (user cancelled).
	saveDialog func(defPath string) (string, error)

	// desktopPrompted guards the desktop-entry install prompt:
	// once per run (see desktop_linux.go).
	desktopPrompted atomic.Bool

	// pendingSend buffers bytes addressed to a port while it is
	// not connected, and autoConnect marks ports with a
	// connect_port request outstanding (see sendSerial). Both
	// are lazily created under mu: tests build nativeApp
	// literals without them, and a nil map is only ever read
	// outside sendSerial's locked init.
	pendingSend map[string][]byte
	autoConnect map[string]bool

	// Add-port modal.
	addOpenSig  *ui.Signal[bool]
	addPathSig  *ui.Signal[string]
	addAliasSig *ui.Signal[string]
	drafts      map[string]*portDraft

	// Settings panel (Ctrl+,): fixed-width side panel, "" filter =
	// show all sections, otherwise only that section.
	settingsOpenSig *ui.Signal[bool]
	panelSectionSig *ui.Signal[string]
	panelSearchSig  *ui.Signal[string]
	// portsTab expansion: at most one config row and one alias row
	// open at a time (empty = none).
	portConfigOpenSig *ui.Signal[string]
	portAliasOpenSig  *ui.Signal[string]

	// Settings view staging fields: inputs bind here (UI thread
	// only); the appearance section's own Save button copies them
	// into settings under mu. Binding inputs straight to settings
	// would race the WS goroutine's settings reads.
	setScrollFSig      *ui.Signal[float64]
	setFontSizeFSig    *ui.Signal[float64]
	setFontFamilySig   *ui.Signal[string]
	setTermThemeSig    *ui.Signal[string]
	setCopyOnSelectSig *ui.Signal[bool]
	setMultiplexerSig  *ui.Signal[string] // local terminal multiplexer ("tmux" | "无")
	setTmuxSessionSig  *ui.Signal[string] // tmux session name for a new local terminal

	// Reconnect target (set by main once the base URL is known).
	base string

	win      *mygo.Window
	shutOnce sync.Once

	// Tray state (see tray.go): tray is nil when the tray is
	// disabled or unavailable, and quitting is set by
	// OnBeforeQuit so the close handler lets a real quit through.
	// Both are touched only on the UI thread (setupTray, the
	// OnClose handler, OnBeforeQuit), like the previous client's.
	tray     *mygo.Tray
	quitting bool

	// Dot flash driver: a ticker flips breathTarget between dim
	// and full every 900ms; the toolbar dot takes the snapshot
	// target directly (step flash, 1.8s cycle) instead of a smooth
	// Animate interpolation — the interpolation's duration used
	// to match the ticker period, so it never settled and mygo
	// redrew the whole window at display refresh rate while any
	// port was connected. Started once from main; stopped on
	// shutdown. The view reads it through breathSig, never live.
	breathTarget float32
	breathOnce   sync.Once
	breathStop   chan struct{}

	// View signals for server-driven state (mygo 1.0 retained
	// mode): the plain fields above stay the source of truth —
	// WS goroutines and handlers write them under mu — and
	// invalidate() copies them into these signals on the UI
	// thread (see syncSignals). The view reads only the signals.
	// Signals for UI-only or input-bound state live next to the
	// plain fields they replace, above; this block holds only
	// the mirrored ones.
	portListSig  *ui.Signal[[]PortInfo]
	selectedSig  *ui.Signal[string]
	settingsSig  *ui.Signal[Settings]
	wsConnSig    *ui.Signal[bool]
	historySig   *ui.Signal[[]HistoryEntry]
	termsSig     *ui.Signal[map[string]*termSession]
	localTermSig *ui.Signal[*localTerminal]
	logStateSig  *ui.Signal[map[string]portLogState]
	breathSig    *ui.Signal[float32]
	fontFamsSig  *ui.Signal[[]string]
	wdPassSetSig *ui.Signal[bool]
	// viewGenSig is a generation counter the terminal pane
	// Dynamic reads: bumping it rebuilds the pane once. The
	// only bumper is pokeTerminalView, for the plugin view's
	// refresh (see there): mirror Sets are now no-ops when
	// nothing changed, so an invalidate alone no longer
	// rebuilds, and the find search's first refresh would
	// otherwise never come.
	viewGenSig *ui.Signal[int]
	// ctx is the window context captured when the view mounts;
	// invalidate() posts the signal sync through it, so WS
	// goroutines never touch signals off the UI thread. Guarded
	// by ctxMu: render sets it on the UI thread while a WS
	// callback may read it.
	ctxMu sync.Mutex
	ctx   *ui.Context
}

func newNativeApp(embedded localServer) *nativeApp {
	s := loadSettings()
	a := &nativeApp{
		embedded:   embedded,
		ports:      map[string]PortInfo{},
		terms:      map[string]*termSession{},
		drafts:     map[string]*portDraft{},
		settings:   s,
		fontFams:   listMonoFontFamilies(),
		status:     "就绪",
		histNavIdx: -1,
	}
	a.breathTarget = 1.0
	a.breathStop = make(chan struct{})
	a.ensureSignals()
	a.setTermThemeSig.Set(s.TermTheme)
	a.setFontFamilySig.Set(s.FontFamily)
	a.setCopyOnSelectSig.Set(s.CopyOnSelect)
	a.setMultiplexerSig.Set(s.Multiplexer)
	a.setTmuxSessionSig.Set(s.TmuxSession)
	a.setScrollFSig.Set(float64(s.Scrollback))
	a.setFontSizeFSig.Set(float64(s.FontSize))
	a.splitLayoutSig.Set(s.SplitLayout)
	a.splitPercentSig.Set(s.SplitPercent)
	a.webdavIntFSig.Set(60)
	a.webdavMaxFSig.Set(10)
	return a
}

// ensureSignalStructs creates every view signal the app still
// lacks (tests build nativeApp literals without them; the real app
// goes through newNativeApp). It only creates: it writes no
// signal, so render may call it at mount — writing a signal in
// the view body would be an OwnedWrite. The mirrors are synced
// by ensureSignals (newNativeApp, tests) and by invalidate
// afterwards, never here.
func (a *nativeApp) ensureSignalStructs() {
	newS := func() *ui.Signal[string] { return ui.NewSignal("") }
	newB := func() *ui.Signal[bool] { return ui.NewSignal(false) }
	newI := func() *ui.Signal[int] { return ui.NewSignal(0) }
	newF := func() *ui.Signal[float64] { return ui.NewSignal(float64(0)) }
	newF32 := func() *ui.Signal[float32] { return ui.NewSignal(float32(0)) }
	if a.splitLayoutSig == nil {
		a.splitLayoutSig = newS()
	}
	if a.splitPercentSig == nil {
		a.splitPercentSig = newF32()
	}
	if a.localDirSig == nil {
		a.localDirSig = newS()
	}
	if a.pillEls == nil {
		a.pillEls = map[string]ui.Element{}
	}
	if a.paneZoomedSig == nil {
		a.paneZoomedSig = newB()
	}
	if a.zoomedPaneSig == nil {
		a.zoomedPaneSig = newI()
	}
	if a.helpOpenSig == nil {
		a.helpOpenSig = newB()
	}
	if a.findPaneSig == nil {
		a.findPaneSig = newI()
	}
	if a.cmdInputSig == nil {
		a.cmdInputSig = newS()
	}
	if a.cmdHistIdxSig == nil {
		a.cmdHistIdxSig = ui.NewSignal(-1)
	}
	if a.cmdHistHideSig == nil {
		a.cmdHistHideSig = newB()
	}
	if a.cmdListSig == nil {
		a.cmdListSig = ui.NewSignalFunc([]string(nil), slices.Equal)
	}
	if a.cmdCaretEndSig == nil {
		a.cmdCaretEndSig = newB()
	}
	if a.histFilterSig == nil {
		a.histFilterSig = newS()
	}
	if a.histEditIDSig == nil {
		a.histEditIDSig = newS()
	}
	if a.histEditTextSig == nil {
		a.histEditTextSig = newS()
	}
	if a.clearArmedSig == nil {
		a.clearArmedSig = newB()
	}
	if a.wdURLSig == nil {
		a.wdURLSig = newS()
	}
	if a.wdUserSig == nil {
		a.wdUserSig = newS()
	}
	if a.webdavPassSig == nil {
		a.webdavPassSig = newS()
	}
	if a.webdavIntFSig == nil {
		a.webdavIntFSig = newF()
	}
	if a.webdavMaxFSig == nil {
		a.webdavMaxFSig = newF()
	}
	if a.addOpenSig == nil {
		a.addOpenSig = newB()
	}
	if a.addPathSig == nil {
		a.addPathSig = newS()
	}
	if a.addAliasSig == nil {
		a.addAliasSig = newS()
	}
	if a.settingsOpenSig == nil {
		a.settingsOpenSig = newB()
	}
	if a.panelSectionSig == nil {
		a.panelSectionSig = newS()
	}
	if a.panelSearchSig == nil {
		a.panelSearchSig = newS()
	}
	if a.portConfigOpenSig == nil {
		a.portConfigOpenSig = newS()
	}
	if a.portAliasOpenSig == nil {
		a.portAliasOpenSig = newS()
	}
	if a.setScrollFSig == nil {
		a.setScrollFSig = newF()
	}
	if a.setFontSizeFSig == nil {
		a.setFontSizeFSig = newF()
	}
	if a.setFontFamilySig == nil {
		a.setFontFamilySig = newS()
	}
	if a.setTermThemeSig == nil {
		a.setTermThemeSig = newS()
	}
	if a.setCopyOnSelectSig == nil {
		a.setCopyOnSelectSig = newB()
	}
	if a.setMultiplexerSig == nil {
		a.setMultiplexerSig = newS()
	}
	if a.setTmuxSessionSig == nil {
		a.setTmuxSessionSig = newS()
	}
	if a.wdBackupsSig == nil {
		a.wdBackupsSig = ui.NewSignalFunc([]webdavBackupFile(nil), slices.Equal)
	}
	if a.wdListLoadingSig == nil {
		a.wdListLoadingSig = newB()
	}
	if a.wdListLoadedSig == nil {
		a.wdListLoadedSig = newB()
	}
	if a.wdListErrSig == nil {
		a.wdListErrSig = newS()
	}
	if a.wdDelArmedSig == nil {
		a.wdDelArmedSig = newS()
	}
	if a.portListSig == nil {
		a.portListSig = ui.NewSignalFunc([]PortInfo(nil), slices.Equal)
	}
	if a.selectedSig == nil {
		a.selectedSig = newS()
	}
	if a.settingsSig == nil {
		a.settingsSig = ui.NewSignal(Settings{})
	}
	if a.wsConnSig == nil {
		a.wsConnSig = newB()
	}
	if a.historySig == nil {
		a.historySig = ui.NewSignalFunc([]HistoryEntry(nil), slices.Equal)
	}
	if a.termsSig == nil {
		a.termsSig = ui.NewSignalFunc(map[string]*termSession(nil), maps.Equal)
	}
	if a.localTermSig == nil {
		a.localTermSig = ui.NewSignal[*localTerminal](nil)
	}
	if a.logStateSig == nil {
		a.logStateSig = ui.NewSignalFunc(map[string]portLogState(nil), maps.Equal)
	}
	if a.breathSig == nil {
		a.breathSig = newF32()
	}
	if a.fontFamsSig == nil {
		a.fontFamsSig = ui.NewSignalFunc([]string(nil), slices.Equal)
	}
	if a.wdPassSetSig == nil {
		a.wdPassSetSig = newB()
	}
	if a.viewGenSig == nil {
		a.viewGenSig = ui.NewSignal(0)
	}
}

// ensureSignals creates every view signal the app still lacks
// and refreshes the server-driven mirrors from the plain fields,
// so a view mounted after plain state changed still shows
// current values. Input-bound and UI-only signals have no plain
// source: they are created at their zero values and never synced
// here. Idempotent; newNativeApp and tests call it after mutating
// plain state. It must NOT run in render's body: syncSignals
// writes signals, which the retained mode reports as OwnedWrites
// — render calls ensureSignalStructs instead.
func (a *nativeApp) ensureSignals() {
	a.ensureSignalStructs()
	// A zero or out-of-range percent (e.g. a test-built app)
	// reads as the default, as the old per-frame clamp did.
	if v := a.splitPercentSig.Peek(); v <= 0 || v > 100 {
		a.splitPercentSig.Set(defaultSplitPercent)
	}
	a.syncSignals()
}

// setBase records the server base URL for reconnect.
func (a *nativeApp) setBase(base string) {
	a.mu.Lock()
	a.base = base
	a.mu.Unlock()
}

// appSender routes terminal keystrokes through the app's current WS
// client, so a reconnect (client swap) does not strand the resident
// terminals on a dead connection.
type appSender struct{ a *nativeApp }

func (s *appSender) WriteData(portID, data string) error {
	return s.a.sendSerial(portID, data)
}

// reconnect re-dials the server and swaps the client, mirroring the
// WebUI sidebar's reconnect. Terminals keep working: their Conns
// write through appSender, which follows the new client.
func (a *nativeApp) reconnect() {
	a.mu.Lock()
	base, old := a.base, a.client
	a.mu.Unlock()
	if base == "" {
		a.setStatus("重连需要服务地址（本地模式请重启应用）")
		return
	}
	// Callbacks mirror main.go's wiring exactly: every field must be
	// set here too, or the reconnected client silently drops that
	// round trip (onBackupResult was once missed this way, leaving
	// a manual backup stuck "uploading" forever).
	client, err := dialWS(base, wsCallbacks{
		onPorts:        a.onPorts,
		onStatus:       a.onStatus,
		onData:         a.onData,
		onError:        a.onError,
		onHistory:      a.onHistory,
		onWebDAV:       a.onWebDAV,
		onBackupResult: a.backupHistoryResult,
		onDisconnect:   a.onWSDisconnect,
	})
	if err != nil {
		a.setStatus("重连失败: %v", err)
		return
	}
	// The swap finalizes the old connection's state (ports unknown,
	// any in-flight backup cleared with an unknown-result note) so
	// the post-swap status below can preserve the backup note.
	// Recordings are deliberately NOT touched here: they bind to
	// the GUI process and survive the swap, and frames from the
	// new connection keep appending to the same files.
	a.onWSDisconnect(old)
	a.mu.Lock()
	previousStatus := a.status
	a.mu.Unlock()
	a.attachClient(client)
	if old != nil {
		old.Close()
	}
	if strings.Contains(previousStatus, "备份结果未知") {
		a.setStatus("服务已重连%s", strings.TrimPrefix(previousStatus, "服务连接已断开，请重连"))
	}
	client.start()
	_ = client.GetPorts()
	_ = client.GetHistory()
	_ = client.GetWebDAVConfig()
	// A backup in flight on the old client can never report now:
	// the old connection is closed and the new one carries no
	// pending request. Drop the guard so the button works again,
	// and say the result is unknown — never success, never
	// failure. The server-side upload may still have completed;
	// the list invalidation below makes the next sync-tab visit
	// refetch, which is the source of truth. A late result from
	// the old connection, if one still arrives, is still accepted
	// by backupHistoryResult (it only clears the flag and reports
	// what actually happened). On a failed dial above, the old
	// client stays attached, so its late result may still arrive
	// and the flag is deliberately left alone here.
	a.mu.Lock()
	backingUp := a.wdBackingUp
	a.wdBackingUp = false
	a.mu.Unlock()
	if backingUp {
		a.setStatus("上次 WebDAV 备份结果未知（重连前发出），请以备份列表为准")
		a.refreshWebDAVBackupList()
	}
}

// attachClient wires the WS client after dialing and before the read
// loop starts, so no callback can observe a nil client.
// A stale connection cannot mark its replacement disconnected.
func (a *nativeApp) attachClient(client *wsClient) {
	a.mu.Lock()
	a.client = client
	a.wsConnected = true
	a.mu.Unlock()
	a.setStatus("服务连接成功")
}

// onWSDisconnect handles only the current client. Recordings are
// deliberately untouched here: they bind to the GUI process, not to
// the server connection, so a live recording survives a WS
// disconnect and keeps appending once a new connection delivers
// frames (a gap during the outage is silent by design). A stale
// connection cannot mark its replacement disconnected.
func (a *nativeApp) onWSDisconnect(client *wsClient) {
	a.mu.Lock()
	if client == nil || a.client != client || !a.wsConnected {
		a.mu.Unlock()
		return
	}
	a.wsConnected = false
	for id, port := range a.ports {
		port.Connected = false
		port.Status = "unknown"
		a.ports[id] = port
	}
	backup := a.wdBackingUp
	if backup {
		a.wdBackingUp = false
		a.wdListLoaded = false
		a.wdListErr = ""
		a.wdBackups = nil
	}
	status := "服务连接已断开，请重连"
	if backup {
		status += "；备份结果未知，请查看备份列表"
	}
	a.status = status
	a.toastQueue = append(a.toastQueue, statusToast(status))
	a.mu.Unlock()
	a.invalidate()
}

// syncSignals copies the server-driven plain fields into their
// view signals. It runs on the UI thread only (via invalidate's
// Post, or directly from ensureSignals at mount). Nil-safe: a
// test-built app that never mounted has no signals yet.
func (a *nativeApp) syncSignals() {
	a.mu.Lock()
	ports := a.ports
	portIDs := append([]string(nil), a.portIDs...)
	selected := a.selected
	settings := a.settings
	wsConn := a.wsConnected
	history := append([]HistoryEntry(nil), a.history...)
	terms := make(map[string]*termSession, len(a.terms))
	for id, sess := range a.terms {
		terms[id] = sess
	}
	localTerm := a.localTerm
	breath := a.breathTarget
	fontFams := append([]string(nil), a.fontFams...)
	wdPassSet := a.wdPassSet
	wdBackups := append([]webdavBackupFile(nil), a.wdBackups...)
	wdListLoading := a.wdListLoading
	wdListLoaded := a.wdListLoaded
	wdListErr := a.wdListErr
	// Toasts queued by setStatus (any goroutine) are taken
	// here, on the UI thread: Context.AddToast runs on the UI
	// thread, and this is where the invalidate post lands.
	// Before mount there is no context yet, so the queue waits
	// for the next sync instead of being dropped.
	a.ctxMu.Lock()
	toastCtx := a.ctx
	a.ctxMu.Unlock()
	toasts := a.toastQueue
	if toastCtx != nil {
		a.toastQueue = nil
	}
	a.mu.Unlock()
	portList := make([]PortInfo, 0, len(portIDs))
	for _, id := range portIDs {
		if info, ok := ports[id]; ok {
			portList = append(portList, info)
		}
	}
	if a.portListSig != nil {
		a.portListSig.Set(portList)
	}
	if a.selectedSig != nil {
		a.selectedSig.Set(selected)
	}
	if a.settingsSig != nil {
		a.settingsSig.Set(settings)
	}
	if a.wsConnSig != nil {
		a.wsConnSig.Set(wsConn)
	}
	if a.historySig != nil {
		a.historySig.Set(history)
	}
	if a.termsSig != nil {
		a.termsSig.Set(terms)
	}
	if a.localTermSig != nil {
		a.localTermSig.Set(localTerm)
	}
	// The local terminal's live directory (OSC 7): the plugin
	// holds it, not a plain field, so it is read here — on the
	// UI thread, via the invalidate post — and mirrored for the
	// header. The starting directory is the fallback while the
	// shell has not reported one yet. An unchanged value does
	// not notify (string ==), so the header only rebuilds on a
	// real cd.
	localDir := ""
	if localTerm != nil {
		if localTerm.term != nil {
			localDir = localTerm.term.Dir()
		}
		if localDir == "" {
			localDir = localTerm.dir
		}
	}
	if a.localDirSig != nil {
		a.localDirSig.Set(localDir)
	}
	if a.breathSig != nil {
		a.breathSig.Set(breath)
	}
	if a.fontFamsSig != nil {
		a.fontFamsSig.Set(fontFams)
	}
	if a.wdPassSetSig != nil {
		a.wdPassSetSig.Set(wdPassSet)
	}
	if a.wdBackupsSig != nil {
		a.wdBackupsSig.Set(wdBackups)
	}
	if a.wdListLoadingSig != nil {
		a.wdListLoadingSig.Set(wdListLoading)
	}
	if a.wdListLoadedSig != nil {
		a.wdListLoadedSig.Set(wdListLoaded)
	}
	if a.wdListErrSig != nil {
		a.wdListErrSig.Set(wdListErr)
	}
	// Recording indicators come from local files, not the
	// server. This is the one place that nests app mutex ->
	// recMu; no path takes them in the reverse order (see
	// recording.go).
	a.recMu.Lock()
	var logState map[string]portLogState
	if len(a.recordings) > 0 {
		logState = make(map[string]portLogState, len(a.recordings))
		for id, rec := range a.recordings {
			logState[id] = portLogState{filename: rec.path, size: rec.size}
		}
	}
	a.recMu.Unlock()
	if a.logStateSig != nil {
		a.logStateSig.Set(logState)
	}
	// Show the queued status toasts, in order. Same-ID toasts
	// update in place (see statusToast), so a result replaces
	// its in-progress toast instead of stacking beside it.
	if toastCtx != nil {
		for _, t := range toasts {
			toastCtx.AddToast(t)
		}
	}
	// A focus request that lands while the pane's element
	// already exists must reach the live element: AutoFocus
	// only applies at build time, and no-op invalidates no
	// longer rebuild the pane (see the mirror-signal equality
	// above), so a request would otherwise wait for a rebuild
	// that never comes — Enter in the command bar and the
	// Ctrl+Shift+[ / ] pane jump both set the flag and then
	// invalidate, and the focus stayed where it was. Focus()
	// is a no-op on a stale Ref (an element removed by a
	// rebuild, or never built), so a request for a pane that
	// is not built yet still lingers for the next build, and
	// the flag still clears in the Focused Watch when the
	// focus lands. UI thread only, like the rest of this
	// function.
	if a.termFocusPending && a.serialTermEl.Valid() {
		a.serialTermEl.Focus()
	}
	if a.localFocusPending && a.localTermEl.Valid() {
		a.localTermEl.Focus()
	}
}

// setCtx records the window context for invalidate's Post.
// Called from render at mount, on the UI thread.
func (a *nativeApp) setCtx(c *ui.Context) {
	a.ctxMu.Lock()
	a.ctx = c
	a.ctxMu.Unlock()
}

// setSig sets a view signal, tolerating a test-built app whose
// signals were never created (render creates them at mount via
// ensureSignals).
func setSig[T any](sig *ui.Signal[T], v T) {
	if sig != nil {
		sig.Set(v)
	}
}

// peekSig reads a view signal without subscribing, tolerating a
// test-built app whose signals were never created (zero value).
func peekSig[T any](sig *ui.Signal[T]) (v T) {
	if sig != nil {
		return sig.Peek()
	}
	return
}

func (a *nativeApp) invalidate() {
	a.ctxMu.Lock()
	ctx := a.ctx
	a.ctxMu.Unlock()
	// Post is safe from any goroutine and drops silently once
	// the window is gone; before mount there is no view to
	// update, so there is nothing to do.
	if ctx != nil {
		ctx.Post(func() { a.syncSignals() })
	}
}

// runOnUI runs fn on the UI thread (via the window context), so
// it may touch view signals — background goroutines must never
// do that directly (the reactive system is not thread-safe).
// With no window yet (a test-built app that never mounted) it
// runs inline: there is no UI thread to race with.
func (a *nativeApp) runOnUI(fn func()) {
	a.ctxMu.Lock()
	ctx := a.ctx
	a.ctxMu.Unlock()
	if ctx != nil {
		ctx.Post(fn)
		return
	}
	fn()
}

// pokeTerminalView rebuilds the terminal pane once, so the
// plugin's view refreshes. It is the way to make the view
// refresh on demand for a find search starting: the search
// only advances on a view refresh, and with the box settled
// and the focus in the find input (no cursor blink) there
// is no other refresh source — the search would sit at
// Searching forever. The rebuild itself no longer leaves the
// draw hook dead: mygo 1.0.0-beta.8 fixed that upstream (the
// old root's cleanup only clears the hook it stored), so the
// poke is one rebuild, not a workaround for a dead hook. One rebuild per
// search start, not per keystroke: while a search is already
// driving, its own timer keeps refreshing, so later query
// changes ride along without a poke (see the query Watch).
func (a *nativeApp) pokeTerminalView() {
	setSig(a.viewGenSig, peekSig(a.viewGenSig)+1)
}

// setStatus records the latest operational message and shows
// it as a toast below the toolbar (see toast.go): the message
// is queued under mu and shown by syncSignals on the UI
// thread, so this stays safe from any goroutine. The call
// sites and wording are unchanged — only the display moved.
func (a *nativeApp) setStatus(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	a.mu.Lock()
	a.status = msg
	a.toastQueue = append(a.toastQueue, statusToast(msg))
	a.mu.Unlock()
	a.invalidate()
}

// replaceStaleStatus swaps the last message from an in-progress
// line for one port to its result line, but only when the last
// message is still exactly that in-progress text — and updates
// the in-progress toast in place, so the result never stacks
// beside the "正在连接/断开 …" it replaces. Anything newer — a
// later operation, another port's message, an error reason, the
// disconnect auto-stop note — never matches, so it is never
// clobbered.
func (a *nativeApp) replaceStaleStatus(old, new string) {
	a.mu.Lock()
	changed := false
	if a.status == old {
		a.status = new
		id := old
		if isStatusProgress(old) {
			id = statusProgressToastID
		}
		a.toastQueue = append(a.toastQueue, statusToastWithID(id, new))
		changed = true
	}
	a.mu.Unlock()
	if changed {
		a.invalidate()
	}
}

func (a *nativeApp) palette() palette {
	a.mu.Lock()
	dark := a.settings.Dark
	a.mu.Unlock()
	if dark {
		return darkPalette
	}
	return lightPalette
}

// --- WS callbacks (read loop goroutine) ---------------------------

func (a *nativeApp) onPorts(ports map[string]PortInfo) {
	a.mu.Lock()
	// Merge the fresh list over the retained one: a port the
	// server still lists replaces its entry — a re-plugged
	// port clears Gone and comes back on its resident session,
	// history kept, no new window. A port that vanished from
	// the list stays, marked Gone: its window and scrollback
	// survive until the user closes them (see
	// closeRetainedPort), and its draft stays for the
	// reconnect. Nothing closes here anymore: the old code
	// closed every gone port's terminal on the spot, which
	// is what hid the history on unplug.
	merged := make(map[string]PortInfo, len(ports))
	for id, info := range ports {
		merged[id] = info
	}
	for id, info := range a.ports {
		if _, ok := ports[id]; !ok {
			info.Status = "disconnected"
			info.Connected = false
			info.Gone = true
			merged[id] = info
		}
	}
	a.ports = merged
	// The order is the user's (see movePortTo): keep the pills
	// where they are across broadcasts instead of re-sorting.
	a.portIDs = mergePortOrder(a.portIDs, merged)
	_, stillThere := merged[a.selected]
	needReselect := a.selected == "" || !stillThere
	next := ""
	if needReselect && len(a.portIDs) > 0 {
		next = a.portIDs[0]
	}
	if !stillThere {
		a.selected = ""
		a.conn = nil
	}
	a.mu.Unlock()
	// Ports the fresh list shows as gone, disconnected, or
	// error stop recording (see stopRecordingOnDisconnect):
	// this is the safety net when a port_status reply was
	// missed. Collect under the lock, act outside it; the
	// helper is a no-op for ports that never recorded.
	var stopRec []string
	a.recMu.Lock()
	recIDs := make([]string, 0, len(a.recordings))
	for id := range a.recordings {
		recIDs = append(recIDs, id)
	}
	a.recMu.Unlock()
	a.mu.Lock()
	for _, id := range recIDs {
		if info, ok := a.ports[id]; !ok || info.Status == "disconnected" || info.Status == "error" {
			stopRec = append(stopRec, id)
		}
	}
	a.mu.Unlock()
	for _, id := range stopRec {
		a.stopRecordingOnDisconnect(id)
	}
	// Settle stale in-progress lines against the fresh list
	// (broadcast safety net, mirroring onStatus): a
	// connected port replaces its connect line, a
	// disconnected/errored port its disconnect line. The
	// exact-match guard keeps anything newer untouched, and
	// this runs after the auto-stop above so a recording
	// port keeps its auto-stop note. Collected under the
	// lock, applied outside it.
	var staleConnect, staleDisconnect []string
	a.mu.Lock()
	for id, info := range a.ports {
		if info.Connected {
			staleConnect = append(staleConnect, id)
		} else if info.Status == "disconnected" || info.Status == "error" {
			staleDisconnect = append(staleDisconnect, id)
		}
	}
	a.mu.Unlock()
	for _, id := range staleConnect {
		a.replaceStaleStatus(fmt.Sprintf("正在连接 %s…", id), fmt.Sprintf("%s 连接成功", id))
	}
	for _, id := range staleDisconnect {
		a.replaceStaleStatus(fmt.Sprintf("正在断开 %s…", id), fmt.Sprintf("%s 已断开", id))
	}
	if needReselect && next != "" {
		a.selectPort(next)
	}
	// Settle auto-connect buffers against the fresh list: a
	// broadcast is the safety net when a port_status reply was
	// missed (e.g. across a reconnect). A port the user closed
	// drops its buffer; a connected one flushes; an error or
	// disconnected one — a vanished port is retained as
	// disconnected, so it lands here too — only clears the
	// outstanding flag, so the next write retries (see
	// sendSerial).
	flush := map[string][]byte{}
	a.mu.Lock()
	for id, buf := range a.pendingSend {
		info, ok := a.ports[id]
		if !ok {
			delete(a.pendingSend, id)
			delete(a.autoConnect, id)
			continue
		}
		switch {
		case info.Connected:
			delete(a.pendingSend, id)
			delete(a.autoConnect, id)
			flush[id] = buf
		case info.Status == "error" || info.Status == "disconnected":
			delete(a.autoConnect, id)
		}
	}
	client := a.client
	a.mu.Unlock()
	for id, buf := range flush {
		if client != nil && len(buf) > 0 {
			_ = client.WriteData(id, string(buf))
		}
	}
	a.invalidate()
}

func (a *nativeApp) onStatus(portID, status string) {
	a.mu.Lock()
	if info, ok := a.ports[portID]; ok {
		info.Status = status
		info.Connected = status == "connected"
		a.ports[portID] = info
	}
	a.mu.Unlock()
	// Settle auto-connect state (see sendSerial): a connect
	// flushes its buffered bytes in order; any other terminal
	// state ends the outstanding request but keeps the buffer,
	// so the next write retries the connect.
	switch status {
	case "connected":
		if buf := a.takePending(portID); len(buf) > 0 {
			a.mu.Lock()
			client := a.client
			a.mu.Unlock()
			if client != nil {
				_ = client.WriteData(portID, string(buf))
			}
			// Without a server the bytes have nowhere to go;
			// takePending already dropped them.
		}
		// The connect is done, so its in-progress line must
		// not linger: replace it with the result — but only
		// if nothing newer has taken the line since (see
		// replaceStaleStatus). This covers both the manual
		// connect button and the sendSerial auto-connect,
		// which both announce with the same line.
		a.replaceStaleStatus(fmt.Sprintf("正在连接 %s…", portID), fmt.Sprintf("%s 连接成功", portID))
	case "error", "disconnected":
		a.mu.Lock()
		delete(a.autoConnect, portID)
		a.mu.Unlock()
		// A port that went away stops recording too (see
		// stopRecordingOnDisconnect); the heuristic error
		// marks in onError deliberately do NOT stop anything
		// — they carry no port, and the port may still be
		// alive, so only this authoritative status does.
		a.stopRecordingOnDisconnect(portID)
		// Replace the disconnect in-progress line after the
		// auto-stop above, so a recording port keeps its
		// more informative auto-stop note (the guard then
		// finds no match and leaves it alone), while a
		// non-recording port gets its plain result line.
		// An error status only ever replaces a disconnect
		// line, never a connect line: failure reasons arrive
		// via onError and must not be overwritten here.
		a.replaceStaleStatus(fmt.Sprintf("正在断开 %s…", portID), fmt.Sprintf("%s 已断开", portID))
	}
	a.invalidate()
}

// onData routes a binary frame to its own port's terminal, whether
// or not that port is the visible tab — this is what keeps
// background tabs' history. The conn fallback preserves the old
// single-terminal shape for callers without a terms entry.
func (a *nativeApp) onData(portID string, data []byte) {
	// Client-side recording follows the port's data stream, not
	// the visible tab: background ports record exactly like the
	// selected one, and the write happens even when no terminal
	// session exists yet for the port.
	a.writeRecording(portID, data)
	a.mu.Lock()
	sess, ok := a.terms[portID]
	conn, selected := a.conn, a.selected
	a.mu.Unlock()
	if ok {
		sess.conn.deliver(data)
		return
	}
	if conn != nil && portID == selected {
		conn.deliver(data)
		return
	}
	// First data for an unseen but known port: give it a resident
	// terminal so its output accumulates before the user ever opens
	// its tab. Frames for ports no longer listed are dropped.
	a.mu.Lock()
	_, known := a.ports[portID]
	a.mu.Unlock()
	if !known {
		return
	}
	a.ensureTerm(portID)
	a.mu.Lock()
	sess, ok = a.terms[portID]
	a.mu.Unlock()
	if ok {
		sess.conn.deliver(data)
	}
}

func (a *nativeApp) onError(msg string) {
	a.setStatus("服务器错误: %s", msg)
	// A failed connect_port arrives as a bare error message with
	// no port attached, so attribute it to the outstanding
	// auto-connects, if any: mark each "error" (red dot by the
	// existing rule) and clear its flag, so the next write
	// retries. The reason itself stays in the toast above
	// — no dialog. With no auto-connect outstanding
	// (e.g. an explicit button connect failed), the toast
	// alone carries the reason and nothing is re-marked. The
	// attribution is heuristic — an unrelated error landing in
	// the same window mis-marks at most a transient red dot,
	// corrected by the next port_status or ports broadcast —
	// but it is what keeps a failed auto-connect retryable:
	// without it, the flag would stick and no later keystroke
	// would ever re-initiate.
	a.mu.Lock()
	for id := range a.autoConnect {
		delete(a.autoConnect, id)
		if info, ok := a.ports[id]; ok {
			info.Status = "error"
			a.ports[id] = info
		}
	}
	a.mu.Unlock()
	a.invalidate()
}

func (a *nativeApp) onHistory(entries []HistoryEntry) {
	a.mu.Lock()
	a.history = entries
	a.mu.Unlock()
	a.invalidate()
}

func (a *nativeApp) onWebDAV(cfg WebDAVConfig) {
	a.mu.Lock()
	a.wdPassSet = cfg.PasswordSet
	a.wdLastURL = cfg.URL
	a.wdLastUser = cfg.Username
	a.wdLastPassSet = cfg.PasswordSet
	if cfg.Interval > 0 {
		a.wdLastIntF = float64(cfg.Interval)
	}
	if cfg.MaxBackups > 0 {
		a.wdLastMaxF = float64(cfg.MaxBackups)
	}
	a.mu.Unlock()
	// The staging inputs bind to signals, which only the UI
	// thread may write: post the update (this runs on the WS
	// read loop's goroutine). Before mount there is no panel
	// to update; reloadPanelStaging re-reads wdLast* when the
	// panel opens.
	a.ctxMu.Lock()
	ctx := a.ctx
	a.ctxMu.Unlock()
	if ctx == nil {
		return
	}
	url, user := cfg.URL, cfg.Username
	interval, maxBackups := cfg.Interval, cfg.MaxBackups
	ctx.Post(func() {
		if a.wdURLSig != nil {
			a.wdURLSig.Set(url)
		}
		if a.wdUserSig != nil {
			a.wdUserSig.Set(user)
		}
		if interval > 0 && a.webdavIntFSig != nil {
			a.webdavIntFSig.Set(float64(interval))
		}
		if maxBackups > 0 && a.webdavMaxFSig != nil {
			a.webdavMaxFSig.Set(float64(maxBackups))
		}
		if a.webdavPassSig != nil {
			a.webdavPassSig.Set("")
		}
		a.syncSignals() // wdPassSet mirror
	})
}

// portLogState is one port's recording indicator for the
// snapshot: the local file path and how many bytes it holds so
// far. The live state (handle, buffered writer) lives in
// localRecording under recMu; the snapshot copies only these two
// display fields.
type portLogState struct {
	filename string
	size     int64
}

// stopRecordingOnDisconnect ends one port's local recording
// because the port went away: an explicit disconnect, a
// port_status disconnected/error broadcast, or a ports broadcast
// showing it gone. It is a no-op when the port is not recording,
// so a broadcast arriving twice (or after a manual stop) does
// nothing. The local file is flushed and closed, so it never
// resumes appending on reconnect — reconnect therefore never
// resumes a recording. The toast names the port, so a
// multi-port user knows which recording ended. A flush failure
// reports as an error (naming port, path, and the incomplete-file
// risk) instead of the success sentence; the file stays on disk.
func (a *nativeApp) stopRecordingOnDisconnect(portID string) {
	a.mu.Lock()
	display := portID
	if info, ok := a.ports[portID]; ok && info.Alias != "" {
		display = info.Alias
	}
	a.mu.Unlock()
	path, _, ok, flushErr := a.stopLocalRecording(portID)
	if !ok {
		return
	}
	if flushErr != nil {
		// A flush failure must not wear the success sentence:
		// the file stays on disk, but it may be missing data,
		// and the user needs to know that instead of reading
		// "记录已自动停止" as a clean stop.
		a.setStatus("%s 已断开，记录刷盘失败，文件可能缺数据：%s：%v", display, path, flushErr)
	} else {
		a.setStatus("%s 已断开，记录已自动停止", display)
	}
	a.invalidate()
}

// --- terminal lifecycle --------------------------------------------

// copyOnSelectMode maps the CopyOnSelect setting to the plugin's
// CopyOnSelect value: Clipboard when on, None when off.
func copyOnSelectMode(on bool) terminal.CopyOnSelect {
	if on {
		return terminal.CopyOnSelectClipboard
	}
	return terminal.CopyOnSelectNone
}

// ensureTerm returns the resident terminal for a port, creating it
// (with the current font/theme settings) on first use. Creation
// happens outside mu: terminal.New may load the native library.
// The Conn writes through appSender, so it survives reconnects.
func (a *nativeApp) ensureTerm(portID string) *termSession {
	a.mu.Lock()
	if sess, ok := a.terms[portID]; ok {
		a.mu.Unlock()
		return sess
	}
	settings := a.settings
	cols := a.lastSizeCols
	a.mu.Unlock()
	conn := newPortConn(&appSender{a}, portID)
	// Resize reports go to the server (see onSerialResize): the
	// plugin tells Conn the size on every paint-driven change,
	// and the server only ever learns it this way (the dial's
	// terminal_ready carries a fixed 80x24). Set before
	// terminal.New: the plugin cannot report before the first
	// paint, which happens after ensureTerm returns.
	conn.onResize = func(cols, rows int) { a.onSerialResize(portID, cols, rows) }
	term, err := terminal.New(terminal.Options{
		Conn:       conn,
		Font:       terminal.Font{Family: settings.FontFamily, Size: float32(settings.FontSize)},
		Theme:      terminalTheme(settings.TermTheme),
		Scrollback: settings.scrollbackBytes(cols),
		// CopyOnSelect follows the appearance section's switch
		// (default on): a mouse selection is written to the
		// clipboard as it ends, as Ghostty's copy-on-select =
		// clipboard; Select All copies too. The cost is that
		// every mouse selection overwrites the clipboard.
		CopyOnSelect: copyOnSelectMode(settings.CopyOnSelect),
		// No ClipboardRead on purpose: its zero value denies
		// program clipboard reads (OSC 52 "?", OSC 5522), which
		// is the behavior v0.4.8 already had — that version
		// wired no read callback into libghostty-vt at all, so
		// reads went unanswered. Opting into ClipboardAllow
		// would let any program on the serial line read the
		// user's clipboard, which this app never asked for.
		// No OnPaste either: with it unset the plugin pastes
		// the clipboard text to the program by default.
		// No OnScroll callback on purpose: the plugin scrolls the
		// scrollback natively on wheel and Shift+PageUp/Down
		// (stay when scrolled up, follow at the bottom). A previous
		// follow-lock implementation vetoed both here via OnScroll/
		// OnKey, which froze the viewport and made the wheel and
		// keyboard scrolling silently dead while the switch
		// defaulted ON — that veto is deleted, not disabled, and
		// the AutoScroll checkbox with it (see README). The
		// plugin exposes no scroll-to-bottom call, so a "force
		// back to bottom on new data" switch cannot be
		// implemented honestly and is not kept as a dead switch.
		OnKey: func(mods ui.Modifiers, key ui.Key) bool {
			return a.terminalKeyHandled(portID, mods, key)
		},
		// OnSearch feeds the find bar's count (see
		// recordFindStatus): it runs on the main thread, from
		// the view's frame drive. Only the selected port's bar
		// takes statuses: a search ending on a port the user
		// has left must not overwrite the current port's count.
		OnSearch: func(s terminal.SearchStatus) {
			a.mu.Lock()
			selected := a.selected
			a.mu.Unlock()
			if portID != selected {
				return
			}
			a.recordFindStatus(findPaneSerial, s)
		},
	})
	if err != nil {
		a.setStatus("创建终端失败: %v", err)
		return nil
	}
	sess := &termSession{term: term, conn: conn}
	a.mu.Lock()
	if old, ok := a.terms[portID]; ok {
		a.mu.Unlock()
		_ = term.Close()
		return old
	}
	a.terms[portID] = sess
	a.mu.Unlock()
	return sess
}

// onSerialResize reports a serial terminal's new size to the
// server as a terminal_ready resend (the server's case is a
// setReady overwrite). It runs on the plugin's tellConn
// goroutine, so it only touches mu-guarded state and the
// client's writeMu (via sendTerminalReady): no UI state, no
// invalidate. Only the selected port's size is reported (the
// visible pane; every serial pane shares the pane and the font,
// so the size is the same for all of them), and only when it
// differs from the last reported size. The local terminal never
// reports: the server only knows serial ports. The check and
// the record happen atomically under mu, before the send, so a
// failed send is the only way the record and the server can
// diverge — and then the connection is broken anyway (the
// reconnect path re-announces 80x24).
func (a *nativeApp) onSerialResize(portID string, cols, rows int) {
	a.mu.Lock()
	client := a.client
	if portID != a.selected || client == nil || (cols == a.lastSizeCols && rows == a.lastSizeRows) {
		a.mu.Unlock()
		return
	}
	a.lastSizeCols, a.lastSizeRows = cols, rows
	a.mu.Unlock()
	_ = client.sendTerminalReady(rows, cols)
}

// selectPort switches the visible tab: it binds the WS connection
// (select_port, as the WebUI's switchToPort does) and shows the
// port's resident terminal. It never rebuilds the terminal.
func (a *nativeApp) selectPort(portID string) {
	a.mu.Lock()
	if portID == a.selected {
		a.mu.Unlock()
		return
	}
	client := a.client
	a.mu.Unlock()
	if client != nil {
		if err := client.SelectPort(portID); err != nil {
			a.setStatus("选择串口失败: %v", err)
			return
		}
	}
	sess := a.ensureTerm(portID)
	a.mu.Lock()
	a.selected = portID
	if sess != nil {
		a.conn = sess.conn
	} else {
		a.conn = nil
	}
	a.mu.Unlock()
	a.invalidate()
	if a.win != nil {
		a.win.SetTitle("GoSerialOverSocket — " + portID)
	}
}

// selectAdjacentPort switches the visible terminal to the previous
// (dir < 0) or next (dir > 0) port in pill order, wrapping around:
// Ctrl+Shift+Left/Right, the keyboard equivalent of clicking a
// pill. With fewer than two ports there is nothing to switch to;
// with no port selected, right takes the first and left the last.
// It mirrors a pill click exactly (selectPort plus the focus
// request and the command-dropdown hide), so the new terminal
// takes the keyboard focus. Note the tradeoff, shared with Ctrl+S
// and Ctrl+,: this chord no longer reaches the device as an arrow
// escape sequence.
func (a *nativeApp) selectAdjacentPort(dir int) {
	a.mu.Lock()
	ids := a.portIDs
	cur := a.selected
	a.mu.Unlock()
	if len(ids) < 2 {
		return
	}
	idx := -1
	for i, id := range ids {
		if id == cur {
			idx = i
			break
		}
	}
	var target string
	if idx < 0 {
		if dir < 0 {
			target = ids[len(ids)-1]
		} else {
			target = ids[0]
		}
	} else {
		target = ids[(idx+dir+len(ids))%len(ids)]
	}
	a.selectPort(target)
	a.termFocusPending = true
	setSig(a.cmdHistHideSig, true)
}

// movePortTo moves dragged to index in pill order (clamped to
// the range after removing it); a no-op when the id is unknown.
// The terminal windows follow the pills: terminalView renders
// the selected port, and selectAdjacentPort walks portIDs, so
// both follow this order with no other change.
func (a *nativeApp) movePortTo(dragged string, index int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	di := -1
	for i, id := range a.portIDs {
		if id == dragged {
			di = i
			break
		}
	}
	if di < 0 {
		return
	}
	ids := append([]string(nil), a.portIDs...)
	ids = append(ids[:di], ids[di+1:]...)
	if index < 0 {
		index = 0
	}
	if index > len(ids) {
		index = len(ids)
	}
	ids = append(ids[:index], append([]string{dragged}, ids[index:]...)...)
	a.portIDs = ids
	a.invalidate()
}

// mergePortOrder keeps the user's pill order across ports
// broadcasts: ids still listed keep their places (a drag
// reorder survives the next broadcast), ids the user closed
// drop out, and genuinely new ports append in sorted order at
// the end. The first broadcast starts from an empty order, so
// it is just the sorted list, as before.
func mergePortOrder(current []string, ports map[string]PortInfo) []string {
	kept := make([]string, 0, len(current)+len(ports))
	seen := make(map[string]bool, len(current))
	for _, id := range current {
		if _, ok := ports[id]; ok {
			kept = append(kept, id)
			seen[id] = true
		}
	}
	for _, id := range sortedPortIDs(ports) {
		if !seen[id] {
			kept = append(kept, id)
		}
	}
	return kept
}

func (a *nativeApp) closeAllTerms() {
	a.mu.Lock()
	sessions := make([]*termSession, 0, len(a.terms))
	for _, sess := range a.terms {
		sessions = append(sessions, sess)
	}
	a.terms = map[string]*termSession{}
	a.conn = nil
	a.mu.Unlock()
	for _, sess := range sessions {
		_ = sess.term.Close()
	}
}

// closeRetainedPort closes a retained (hardware-gone) window at
// the user's explicit request: the session, its draft, its pill
// and any unsent buffer go away for good, and the selection
// moves to the first remaining port. Only a Gone port closes
// this way — a live port's window is never user-closed, it
// comes back on the next broadcast. A re-plugged port starts a
// fresh session: the history the user chose to discard is gone,
// as asked. The close entry lives on the pill.
func (a *nativeApp) closeRetainedPort(id string) {
	a.mu.Lock()
	info, ok := a.ports[id]
	if !ok || !info.Gone {
		a.mu.Unlock()
		return
	}
	sess := a.terms[id]
	delete(a.terms, id)
	delete(a.ports, id)
	delete(a.drafts, id)
	delete(a.pendingSend, id)
	delete(a.autoConnect, id)
	ids := make([]string, 0, len(a.portIDs))
	for _, pid := range a.portIDs {
		if pid != id {
			ids = append(ids, pid)
		}
	}
	a.portIDs = ids
	wasSelected := a.selected == id
	next := ""
	if wasSelected {
		a.selected = ""
		a.conn = nil
		if len(ids) > 0 {
			next = ids[0]
		}
	}
	a.mu.Unlock()
	if sess != nil {
		_ = sess.term.Close()
	}
	if next != "" {
		a.selectPort(next)
		// Mirror a pill click: the new terminal takes the
		// keyboard focus.
		a.termFocusPending = true
	} else if a.win != nil {
		a.win.SetTitle("GoSerialOverSocket")
	}
	a.invalidate()
}

// terminalKeyHandled decides the app-level terminal key
// interceptions, shared by every resident terminal's OnKey
// callback. Ctrl+S runs the same merged save action as the
// toolbar's "保存输出" button and never reaches the device as
// XOFF: the same rule the TUI and WebUI follow (see PR #14),
// enforced here at the key level, per terminal so it saves the
// focused port's output. Ctrl+, toggles settings even when the
// terminal has the focus and would otherwise swallow the key
// before the frame-level Context.Shortcut in render sees it.
// Ctrl+Shift+Left/Right switches the visible terminal to the
// adjacent port in pill order (the keyboard equivalent of
// clicking a pill) and never reaches the device as an arrow
// escape sequence. Everything else returns false so the plugin
// sees it — notably Shift+PageUp/Down, which the plugin scrolls
// natively (a previous follow-lock veto swallowed those here,
// which made wheel and keyboard scrolling silently dead; see
// README). Ctrl+Shift+C is deliberately NOT intercepted here:
// with DevTools off, the framework no longer preempts it, so it
// reaches the plugin's own copy handler.
// windowShortcutKey runs the window-wide shortcuts for a key the
// terminal plugin would otherwise send to the program: in 1.0 the
// engine gives the focused element's OnKey the first crack, and
// the plugin sends any key OnKey leaves to the program — never on
// to the window's shortcuts. So the shortcuts only survive with
// a terminal focused by being claimed here, the plugin's designed
// interception point (see terminalKeyHandled, and the local
// terminal's OnKey). The window-level ui.Shortcut registrations
// in render cover the same actions when the focus is elsewhere
// (command bar, panel); a key reaches exactly one of the two.
// While the help overlay is open every shortcut only closes it
// (the overlay's backdrop holds the focus then, so this is a
// second guard).
func (a *nativeApp) windowShortcutKey(mods ui.Modifiers, key ui.Key) bool {
	if a.closeIfHelpOpen() {
		return true
	}
	if mods&ui.Ctrl != 0 && key == ui.KeyComma {
		a.toggleSettings()
		return true
	}
	if mods&ui.Ctrl == 0 || mods&ui.Shift == 0 {
		return false
	}
	switch key {
	case ui.KeyLeft:
		a.selectAdjacentPort(-1)
	case ui.KeyRight:
		a.selectAdjacentPort(1)
	case ui.KeyF:
		a.openFindBar()
	case ui.KeyEnter:
		a.toggleLocalTerminal()
	case ui.KeyL:
		a.toggleZoom()
	case ui.KeyK:
		a.clearFocusedPane()
	case ui.KeySlash:
		a.openHelp()
	case ui.KeyBracketLeft:
		a.focusPane(findPaneSerial)
	case ui.KeyBracketRight:
		a.focusPane(findPaneLocal)
	default:
		return false
	}
	return true
}

// terminalKeyHandled is the serial terminals' OnKey: Ctrl+S saves
// the current serial output, and the window shortcuts (see
// windowShortcutKey) are claimed before the plugin can send them
// to the serial program. Anything else reaches the program.
func (a *nativeApp) terminalKeyHandled(portID string, mods ui.Modifiers, key ui.Key) bool {
	if mods&ui.Ctrl != 0 && key == ui.KeyS {
		a.saveOutputFor(portID)
		return true
	}
	return a.windowShortcutKey(mods, key)
}

// --- actions (UI thread) -------------------------------------------

// requestConnect sends a single connect_port request for id with
// the port's resolved config. It reports only the request error;
// the connect's outcome arrives asynchronously as a port_status
// message or an error message (see onStatus/onError).
func (a *nativeApp) requestConnect(id string) error {
	a.mu.Lock()
	client := a.client
	draft := a.drafts[id]
	info := a.ports[id]
	a.mu.Unlock()
	if client == nil || id == "" {
		return fmt.Errorf("not connected to server")
	}
	baud, databits, stopbit, parity := configFromDraft(draft, info)
	return client.ConnectPortFull(id, baud, databits, stopbit, parity)
}

func (a *nativeApp) connectPort(id string) {
	a.mu.Lock()
	client := a.client
	info, known := a.ports[id]
	a.mu.Unlock()
	if client == nil || id == "" {
		return
	}
	if known && info.Gone {
		// The hardware is gone: connecting is impossible
		// until it is plugged back in, so say so instead of
		// sending a connect for a port the server no longer
		// knows. The pill's power button is disabled for a
		// gone port too; this guard covers the panel's
		// connect button and any other caller.
		a.setStatus("%s 已断开，硬件已拔出", id)
		return
	}
	if err := a.requestConnect(id); err != nil {
		a.setStatus("连接失败: %v", err)
		return
	}
	a.setStatus("正在连接 %s…", id)
}

// pendingSendCap bounds the per-port auto-connect buffer: input
// typed while a port stays unconnected is low-rate, and anything
// past the cap is dropped rather than growing without bound.
const pendingSendCap = 64 * 1024

// sendSerial writes data to a port, auto-connecting it on first
// use. Terminal keystrokes (via appSender) and command-bar sends
// (via deliverCommand) share it, so typing into a disconnected
// terminal never hits a "[Not connected]" dead end:
//
//   - connected: the bytes go out immediately, as before.
//   - disconnected: the bytes are buffered and one connect_port
//     request is issued. While that request is outstanding —
//     the port's status is "connecting", or this app's
//     autoConnect flag is set — further writes only append to
//     the buffer, never re-initiate.
//   - the buffer flushes in order when onStatus reports the port
//     connected (or a ports broadcast shows it connected).
//   - a failed connect leaves no dialog and no extra toast: the
//     server's error message already lands in a toast
//     via onError, which also clears the outstanding flag and
//     marks the port "error" (red dot by the existing rule).
//     The buffered bytes are kept, so the next write retries
//     the connect and, on success, flushes everything in order.
//
// A nil return means "accepted": sent now, or buffered for the
// flush. Only a missing server connection is an error. Keystrokes
// only ever arrive from the focused terminal's Conn, so this
// auto-connect is inherently focused-port-only; the explicit
// connect/disconnect buttons and menus are untouched.
func (a *nativeApp) sendSerial(id, data string) error {
	a.mu.Lock()
	client := a.client
	info, known := a.ports[id]
	if client == nil {
		a.mu.Unlock()
		return fmt.Errorf("not connected to server")
	}
	if known && info.Gone {
		// The hardware is gone and the window is retained:
		// nothing goes to the dead port, no buffer, no
		// auto-connect — the caller reports the failure
		// (deliverCommand puts it in a toast; a
		// keystroke just drops).
		a.mu.Unlock()
		return fmt.Errorf("%s 已断开", id)
	}
	if known && info.Connected {
		a.mu.Unlock()
		return client.WriteData(id, data)
	}
	if a.pendingSend == nil {
		a.pendingSend = map[string][]byte{}
	}
	if a.autoConnect == nil {
		a.autoConnect = map[string]bool{}
	}
	buf := append(a.pendingSend[id], data...)
	if len(buf) > pendingSendCap {
		buf = buf[:pendingSendCap]
	}
	a.pendingSend[id] = buf
	initiate := !a.autoConnect[id] && !(known && info.Status == "connecting")
	if initiate {
		a.autoConnect[id] = true
	}
	a.mu.Unlock()
	if !initiate {
		return nil
	}
	if err := a.requestConnect(id); err != nil {
		// The request itself failed (e.g. the socket broke):
		// clear the flag so the next write retries, and leave
		// the real reason in the toast.
		a.mu.Lock()
		delete(a.autoConnect, id)
		a.mu.Unlock()
		a.setStatus("连接失败: %v", err)
		return nil
	}
	a.setStatus("正在连接 %s…", id)
	return nil
}

// takePending removes and returns a port's buffered bytes, and
// clears its auto-connect flag. Callers flush outside the lock.
func (a *nativeApp) takePending(id string) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	buf := a.pendingSend[id]
	delete(a.pendingSend, id)
	delete(a.autoConnect, id)
	return buf
}

func (a *nativeApp) disconnectPort(id string) {
	a.mu.Lock()
	client := a.client
	info, known := a.ports[id]
	a.mu.Unlock()
	if client == nil || id == "" {
		return
	}
	if known && info.Gone {
		// Already disconnected: the hardware is gone, so
		// there is nothing to disconnect server-side.
		return
	}
	if err := client.DisconnectPort(id); err != nil {
		a.setStatus("断开失败: %v", err)
		return
	}
	a.setStatus("正在断开 %s…", id)
}

func (a *nativeApp) connectSelected() { a.connectPort(a.selectedID()) }
func (a *nativeApp) disconnectSelected() {
	a.disconnectPort(a.selectedID())
}

func (a *nativeApp) selectedID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.selected
}

// configFromDraft resolves a port's connect/config parameters: the
// card draft wins when present, else the port's reported config,
// else the WebUI card defaults (115200/8/1/N).
func configFromDraft(draft *portDraft, info PortInfo) (baud, databits int, stopbit float64, parity string) {
	baud, databits, stopbit, parity = info.Baudrate, info.Databits, info.Stopbit, info.Parity
	if baud == 0 {
		baud = 115200
	}
	if databits == 0 {
		databits = 8
	}
	if stopbit == 0 {
		stopbit = 1
	}
	if parity == "" {
		parity = "N"
	}
	if draft == nil {
		return
	}
	if v, err := strconv.Atoi(draft.baud.Peek()); err == nil && v > 0 {
		baud = v
	}
	if v, err := strconv.Atoi(draft.databits.Peek()); err == nil && v > 0 {
		databits = v
	}
	if v, err := strconv.ParseFloat(draft.stopbit.Peek(), 64); err == nil && v > 0 {
		stopbit = v
	}
	if draft.parity.Peek() != "" {
		parity = draft.parity.Peek()
	}
	return
}

func (a *nativeApp) saveCardConfig(id string) {
	a.mu.Lock()
	client := a.client
	draft := a.drafts[id]
	info := a.ports[id]
	a.mu.Unlock()
	if client == nil || id == "" {
		return
	}
	baud, databits, stopbit, parity := configFromDraft(draft, info)
	if err := client.ConfigurePortFull(id, baud, databits, stopbit, parity); err != nil {
		a.setStatus("保存配置失败: %v", err)
		return
	}
	a.setStatus("端口 %s 配置已保存", id)
}

func (a *nativeApp) saveCardAlias(id string) {
	a.mu.Lock()
	client := a.client
	draft := a.drafts[id]
	a.mu.Unlock()
	if client == nil || id == "" || draft == nil {
		return
	}
	alias := strings.TrimSpace(draft.alias.Peek())
	if err := client.SetPortAlias(id, alias); err != nil {
		a.setStatus("保存别名失败: %v", err)
		return
	}
	if alias == "" {
		a.setStatus("端口 %s 别名已清除", id)
	} else {
		a.setStatus("端口 %s 别名已设为 %s", id, alias)
	}
}

// deliverCommand records a command in the server-side history and
// sends it to a port (plus the fixed CRLF line ending), like the
// WebUI's sendTerminalInput (which records history even when the
// port is not connected). The send goes through sendSerial, so
// an unconnected port auto-connects with the command buffered
// instead of the old "[Not connected]" in-terminal dead end.
// It never touches the command bar's input: the bar and the
// history Send button share it, and only the bar clears its own
// input after sending.
func (a *nativeApp) deliverCommand(id, text string) {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if id == "" || strings.TrimSpace(text) == "" {
		return
	}
	if client != nil {
		_ = client.AddCommand(id, text)
	}
	// commandWire, not the raw draft: a multi-line draft (or a
	// multi-line history entry) carries "\n" between lines, and
	// the device expects CRLF per line.
	if err := a.sendSerial(id, commandWire(text)+defaultLineEnding); err != nil {
		a.setStatus("发送失败: %v", err)
	}
}

// commandWire converts a command draft to what goes on the wire:
// every line ends with CRLF, never a bare LF. Normalize any CRLF
// already in the text first, so a history entry recorded with
// CRLF does not double it, then "\n" to CRLF. The history
// record keeps the draft as typed.
func commandWire(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
}

// sendCommandBar sends the command bar's line and clears it.
func (a *nativeApp) sendCommandBar() {
	a.mu.Lock()
	id := a.selected
	a.mu.Unlock()
	text := peekSig(a.cmdInputSig)
	a.deliverCommand(id, text)
	setSig(a.cmdInputSig, "")
	setSig(a.cmdHistIdxSig, -1)
	a.mu.Lock()
	a.histNavIdx = -1
	a.mu.Unlock()
	// As in the Enter path: the input is empty now, so a fill's
	// caret request is moot — and applying it would yank the
	// focus back to the input.
	setSig(a.cmdCaretEndSig, false)
	a.invalidate()
}

// sendHistoryDirect sends a history entry straight to the selected
// port's serial line — one click, no detour through the command
// bar. The bar's input is left untouched.
func (a *nativeApp) sendHistoryDirect(cmd string) {
	a.deliverCommand(a.selectedID(), cmd)
	a.invalidate()
}

// historyMatches implements the WebUI dropdown rule exactly:
// commands containing the query (case-insensitive), last 10 of the
// matches, reversed.
func historyMatches(query string, entries []HistoryEntry) []string {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	var matches []string
	for _, e := range entries {
		if strings.Contains(strings.ToLower(e.Command), q) {
			matches = append(matches, e.Command)
		}
	}
	if len(matches) > 10 {
		matches = matches[len(matches)-10:]
	}
	for i, j := 0, len(matches)-1; i < j; i, j = i+1, j-1 {
		matches[i], matches[j] = matches[j], matches[i]
	}
	return matches
}

// saveOutputFor is the single merged save action behind both the
// toolbar's "保存输出" button and Ctrl+S: it saves the visible
// terminal's screen + scrollback text (the plugin's Text(), the
// native equivalent of the WebUI's selectAll/getSelection). It
// always shows the native save dialog (default file
// serial_<port>_<timestamp>.txt in the home directory); if the
// user cancels or closes the dialog, NOTHING is written — the old
// export fallback that wrote the default path anyway is gone.
// The old Ctrl+S raw-snapshot save is gone with it: the merged
// action saves rendered text only.
func (a *nativeApp) saveOutputFor(portID string) {
	a.mu.Lock()
	sess := a.terms[portID]
	saveDialog := a.saveDialog
	a.mu.Unlock()
	if sess == nil || portID == "" {
		a.setStatus("没有选中的终端，无法保存")
		return
	}
	content := sess.term.Text()
	if content == "" {
		a.setStatus("终端为空，无需保存")
		return
	}
	name := fmt.Sprintf("serial_%s_%s.txt", portID, time.Now().Format("20060102_150405"))
	home, herr := os.UserHomeDir()
	if herr != nil {
		a.setStatus("保存失败: %v", herr)
		return
	}
	defPath := filepath.Join(home, name)
	var path string
	var err error
	if saveDialog != nil {
		path, err = saveDialog(defPath)
	} else {
		path, err = mygo.Dialog.Save(mygo.SaveDialogOptions{DefaultPath: defPath})
	}
	if err != nil || path == "" {
		a.setStatus("已取消保存")
		return
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		a.setStatus("保存失败: %v", err)
		return
	}
	a.setStatus("输出已保存: %s", path)
}

// toggleLoggingFor flips client-side logging for ONE port:
// raw frames are appended to a local file as they arrive, in
// local and remote mode alike (the file is always local now —
// remote mode no longer has a server-side path). Other ports'
// recordings are untouched. Starting pops the native save
// dialog first (default serial_<port>_<timestamp>.log in the
// home directory); cancelling the dialog does NOT start
// recording — there is no fallback here, the program must not
// decide on its own. Stopping never prompts and reports the
// local path and size. Recording binds to the GUI process:
// it survives WS disconnects and reconnects, ends on port
// disconnect, and is flushed and closed on quit; it does not
// resume after a GUI restart.
// Status notes carry the port's display name, so a note
// about one port is never mistaken for another.
func (a *nativeApp) toggleLoggingFor(portID string) {
	if portID == "" {
		return
	}
	a.mu.Lock()
	saveDialog := a.saveDialog
	display := portID
	if info, ok := a.ports[portID]; ok && info.Alias != "" {
		display = info.Alias
	}
	a.mu.Unlock()
	if a.isRecording(portID) {
		path, size, _, flushErr := a.stopLocalRecording(portID)
		if flushErr != nil {
			a.setStatus("%s 停止记录失败：%v", display, flushErr)
		} else {
			a.setStatus("%s 停止记录：%s（%s）", display, path, formatBytes(size))
		}
		a.invalidate()
		return
	}
	name := fmt.Sprintf("serial_%s_%s.log", portID, time.Now().Format("20060102_150405"))
	home, herr := os.UserHomeDir()
	if herr != nil {
		a.setStatus("记录失败: %v", herr)
		return
	}
	defPath := filepath.Join(home, name)
	var path string
	var err error
	if saveDialog != nil {
		path, err = saveDialog(defPath)
	} else {
		path, err = mygo.Dialog.Save(mygo.SaveDialogOptions{DefaultPath: defPath})
	}
	if err != nil || path == "" {
		a.setStatus("已取消记录 %s", display)
		return
	}
	a.mu.Lock()
	if !a.wsConnected {
		a.mu.Unlock()
		a.setStatus("服务已断开，无法开始记录；请先重连")
		return
	}
	err = a.startLocalRecording(portID, path)
	a.mu.Unlock()
	if err != nil {
		a.setStatus("记录操作失败: %v", err)
		return
	}
	a.invalidate()
}

// --- history view actions -----------------------------------------

// startInlineHistoryEdit turns one history row into its inline
// editor (no modal): the row's text becomes an editable field
// with its own save/cancel buttons.
func (a *nativeApp) startInlineHistoryEdit(id, cmd string) {
	setSig(a.histEditIDSig, id)
	setSig(a.histEditTextSig, cmd)
	a.invalidate()
}

func (a *nativeApp) cancelInlineHistoryEdit() {
	setSig(a.histEditIDSig, "")
	a.invalidate()
}

func (a *nativeApp) saveInlineHistoryEdit() {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	id, text := peekSig(a.histEditIDSig), peekSig(a.histEditTextSig)
	if client == nil || id == "" || strings.TrimSpace(text) == "" {
		return
	}
	if err := client.EditCommand(id, text); err != nil {
		a.setStatus("编辑失败: %v", err)
		return
	}
	setSig(a.histEditIDSig, "")
	a.invalidate()
}

func (a *nativeApp) deleteHistory(id string) {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return
	}
	if err := client.DeleteCommand(id); err != nil {
		a.setStatus("删除失败: %v", err)
	}
}

// clearHistory deletes every entry one by one: the server has no
// clear-all message, and replace_history with an empty list is a
// no-op there (parseHistoryBytes returns nil for it). The WebUI's
// clear only wipes its local copy; deleting each id clears the
// server copy for real.
func (a *nativeApp) clearHistory() {
	a.mu.Lock()
	client := a.client
	entries := append([]HistoryEntry(nil), a.history...)
	a.mu.Unlock()
	setSig(a.clearArmedSig, false)
	if client == nil {
		return
	}
	for _, e := range entries {
		_ = client.DeleteCommand(e.ID)
	}
	a.setStatus("历史已清空（%d 条）", len(entries))
}

func (a *nativeApp) exportHistory() {
	a.mu.Lock()
	entries := append([]HistoryEntry(nil), a.history...)
	a.mu.Unlock()
	if len(entries) == 0 {
		a.setStatus("暂无历史可导出")
		return
	}
	cmds := make([]string, 0, len(entries))
	for _, e := range entries {
		cmds = append(cmds, e.Command)
	}
	doc := map[string]any{
		"version":    "1.0",
		"exportDate": time.Now().Format(time.RFC3339),
		"commands":   cmds,
	}
	data, _ := json.MarshalIndent(doc, "", "  ")
	name := fmt.Sprintf("command_history_%s.json", time.Now().Format("2006-01-02"))
	home, herr := os.UserHomeDir()
	if herr != nil {
		a.setStatus("导出失败: %v", herr)
		return
	}
	defPath := filepath.Join(home, name)
	// Same injectable seam as saveOutputFor/toggleLoggingFor, so
	// tests can drive cancel and error without a real dialog.
	// Cancel or dialog error returns WITHOUT writing: falling
	// back to the default name here used to truncate whatever
	// that day's default file already held.
	var path string
	var err error
	if a.saveDialog != nil {
		path, err = a.saveDialog(defPath)
	} else {
		path, err = mygo.Dialog.Save(mygo.SaveDialogOptions{DefaultPath: defPath})
	}
	if err != nil {
		a.setStatus("导出失败: %v", err)
		return
	}
	if path == "" {
		a.setStatus("已取消导出")
		return
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		a.setStatus("导出失败: %v", err)
		return
	}
	a.setStatus("历史已导出: %s", path)
}

func (a *nativeApp) importHistory(merge bool) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{})
	if err != nil || len(paths) == 0 {
		if err != nil {
			a.setStatus("导入失败: %v", err)
		}
		return
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		a.setStatus("导入失败: %v", err)
		return
	}
	var doc struct {
		Commands []json.RawMessage `json:"commands"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || doc.Commands == nil {
		a.setStatus("导入失败: 文件格式不正确，需要 {\"commands\": [...]}")
		return
	}
	var cmds []string
	for _, raw := range doc.Commands {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			cmds = append(cmds, s)
			continue
		}
		var obj struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(raw, &obj); err == nil && obj.Command != "" {
			cmds = append(cmds, obj.Command)
		}
	}
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return
	}
	if merge {
		err = client.MergeHistory(cmds)
	} else {
		err = client.ReplaceHistory(cmds)
	}
	if err != nil {
		a.setStatus("导入失败: %v", err)
		return
	}
	mode := "替换"
	if merge {
		mode = "合并"
	}
	a.setStatus("已导入 %d 条历史（%s）", len(cmds), mode)
}

// --- WebDAV actions ------------------------------------------------

func (a *nativeApp) saveWebDAV() {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	cfg := WebDAVConfig{
		URL:        peekSig(a.wdURLSig),
		Username:   peekSig(a.wdUserSig),
		Interval:   int(peekSig(a.webdavIntFSig)),
		MaxBackups: int(peekSig(a.webdavMaxFSig)),
	}
	pass := peekSig(a.webdavPassSig)
	if client == nil {
		return
	}
	if err := client.SetWebDAVConfig(cfg, pass, false); err != nil {
		a.setStatus("保存 WebDAV 配置失败: %v", err)
		return
	}
	a.setStatus("WebDAV 配置已保存")
}

func (a *nativeApp) clearWebDAVPassword() {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	cfg := WebDAVConfig{URL: peekSig(a.wdURLSig), Username: peekSig(a.wdUserSig)}
	if client == nil {
		return
	}
	if err := client.SetWebDAVConfig(cfg, "", true); err != nil {
		a.setStatus("清除密码失败: %v", err)
		return
	}
	a.setStatus("已保存的 WebDAV 密码已清除")
}

// testWebDAV tests the WebDAV configuration the same way the WebUI
// does: push the form values to the server first, then probe the
// server's SAVED configuration via /api/webdav/test.
//
// The old native test sent a PROPFIND straight from the GUI with
// the form's password field — but the panel never loads the saved
// password (the server never sends it back), so testing without
// re-typing the password always failed 401. Pushing first (empty
// password = keep saved, per the server) makes the test test what
// the server will actually use.
//
// Side effect, identical to the WebUI test: pushing SAVES the form
// values (URL, user, interval, max backups, password if typed).
// The ack wait orders the probe after the push: without it the
// probe could race the push and test the previous configuration.
// Runs off the UI thread; results land in a toast.
func (a *nativeApp) testWebDAV() {
	a.mu.Lock()
	client := a.client
	base := a.base
	a.mu.Unlock()
	cfg := WebDAVConfig{
		URL:        peekSig(a.wdURLSig),
		Username:   peekSig(a.wdUserSig),
		Interval:   int(peekSig(a.webdavIntFSig)),
		MaxBackups: int(peekSig(a.webdavMaxFSig)),
	}
	pass := peekSig(a.webdavPassSig)
	if strings.TrimSpace(cfg.URL) == "" {
		a.setStatus("请先填写 WebDAV 服务器 URL")
		return
	}
	if client == nil {
		a.setStatus("未连接服务器，无法测试")
		return
	}
	a.setStatus("正在测试 WebDAV 连接…")
	go func() {
		ackCh, err := client.SetWebDAVConfigWithAck(cfg, pass, false)
		if err != nil {
			a.setStatus("WebDAV 配置推送失败: %v", err)
			return
		}
		select {
		case <-ackCh:
		case <-time.After(5 * time.Second):
			a.setStatus("WebDAV 配置推送超时，未测试")
			return
		}
		res, err := testWebDAVEndpoint(base)
		if err != nil {
			a.setStatus("WebDAV 测试失败: %v", err)
			return
		}
		switch {
		case res.ErrMsg != "":
			a.setStatus("WebDAV 测试失败: %s", res.ErrMsg)
		case res.Ok:
			a.setStatus("WebDAV 连接正常（HTTP %d）", res.Status)
		case res.Status == 401 || res.Status == 403:
			a.setStatus("WebDAV 认证失败（HTTP %d），请检查用户名密码", res.Status)
		default:
			a.setStatus("WebDAV 测试异常（HTTP %d）", res.Status)
		}
	}()
}

// backupWebDAVNow uploads the server's current history as a new
// cloud backup right now (the server prunes to MaxBackups, so the
// button path cannot grow the backup set unboundedly). The result
// arrives asynchronously as backup_history_result (see
// backupHistoryResult); the button is guarded against double sends
// while one is in flight.
func (a *nativeApp) backupWebDAVNow() {
	a.mu.Lock()
	client := a.client
	if client == nil {
		a.mu.Unlock()
		return
	}
	if a.wdBackingUp {
		a.mu.Unlock()
		a.setStatus("正在备份，请稍候")
		return
	}
	a.wdBackingUp = true
	a.mu.Unlock()
	if err := client.BackupHistoryNow(); err != nil {
		a.mu.Lock()
		a.wdBackingUp = false
		a.mu.Unlock()
		a.setStatus("备份失败: %v", err)
		return
	}
	a.setStatus("正在上传备份…")
}

// backupHistoryResult is the backup_history_now round trip's landing
// point (wired in main.go and in reconnect). On success the backup list refreshes
// (the new file should appear in it); on failure the reason lands
// in a toast — never silent.
func (a *nativeApp) backupHistoryResult(ok bool, errMsg string) {
	a.mu.Lock()
	a.wdBackingUp = false
	a.mu.Unlock()
	if !ok {
		if errMsg == "" {
			errMsg = "未知错误"
		}
		a.setStatus("WebDAV 备份失败: %s", errMsg)
		return
	}
	a.setStatus("WebDAV 备份已完成")
	a.refreshWebDAVBackupList()
}

// refreshWebDAVBackupList invalidates the cached backup list so the
// next sync-tab render refetches it. It does not fetch directly:
// the sync tab's render trigger owns fetching (once per entry),
// and a list refresh while the user is on another tab simply
// refetches on the next visit.
func (a *nativeApp) refreshWebDAVBackupList() {
	a.mu.Lock()
	a.wdListLoaded = false
	a.wdListErr = ""
	a.wdBackups = nil
	a.mu.Unlock()
	a.invalidate()
}

// fetchWebDAVBackups loads the cloud backup list off the UI thread
// and stores it (or the failure) for the sync tab to render. The
// reason for a failure goes to a toast; the list area
// itself only shows the generic failed state, never a silent blank.
func (a *nativeApp) fetchWebDAVBackups() {
	a.mu.Lock()
	base := a.base
	a.mu.Unlock()
	files, err := fetchWebDAVBackupList(base)
	a.mu.Lock()
	a.wdListLoading = false
	if err != nil {
		a.wdListLoaded = false
		a.wdListErr = err.Error()
	} else {
		a.wdListLoaded = true
		a.wdListErr = ""
		a.wdBackups = files
	}
	a.mu.Unlock()
	if err != nil {
		a.setStatus("备份列表加载失败: %v", err)
	}
	a.invalidate()
}

// importWebDAVBackup downloads one cloud backup and imports it.
// Merge goes through merge_history with ids preserved, so the
// server's deletion tombstones skip entries deleted locally.
// Replace goes through replace_history with ids preserved, and the
// server clears the restored ids' tombstones (a deliberate
// un-delete). The list refreshes afterwards either way.
func (a *nativeApp) importWebDAVBackup(name string, merge bool) {
	a.mu.Lock()
	client := a.client
	base := a.base
	a.mu.Unlock()
	if client == nil {
		return
	}
	mode := "合并"
	if !merge {
		mode = "替换"
	}
	a.setStatus("正在导入云端备份 %s（%s）…", name, mode)
	go func() {
		entries, err := downloadWebDAVBackup(base, name)
		if err != nil {
			a.setStatus("导入失败: %v", err)
			a.refreshWebDAVBackupList()
			return
		}
		if merge {
			err = client.MergeHistoryEntries(entries)
		} else {
			err = client.ReplaceHistoryEntries(entries)
		}
		if err != nil {
			a.setStatus("导入失败: %v", err)
		} else {
			a.setStatus("已导入 %d 条历史（%s）", len(entries), mode)
		}
		a.refreshWebDAVBackupList()
	}()
}

// deleteWebDAVBackupFile deletes one cloud backup file (cloud copy
// only; local history is untouched) and refreshes the list.
func (a *nativeApp) deleteWebDAVBackupFile(name string) {
	a.mu.Lock()
	base := a.base
	a.mu.Unlock()
	a.setStatus("正在删除云端备份 %s…", name)
	go func() {
		if err := deleteWebDAVBackup(base, name); err != nil {
			a.setStatus("删除失败: %v", err)
		} else {
			a.setStatus("已删除云端备份 %s", name)
		}
		a.refreshWebDAVBackupList()
	}()
}

// --- settings actions ----------------------------------------------

// applyAppearanceSettings saves the appearance section's own
// staging fields (theme is separate: its toggle saves at once).
// It is the section's own Save button — there is no panel-wide
// save bar anymore, so every section saves where it lives.
func (a *nativeApp) applyAppearanceSettings() {
	// The dragged percent lives only in splitPercentSig until a
	// save; sync it into the settings struct first, or this
	// save would write the stale saved value over it.
	a.syncSplitSettings()
	a.mu.Lock()
	a.settings.Scrollback = int(peekSig(a.setScrollFSig))
	a.settings.FontSize = int(peekSig(a.setFontSizeFSig))
	a.settings.FontFamily = peekSig(a.setFontFamilySig)
	a.settings.TermTheme = peekSig(a.setTermThemeSig)
	a.settings.CopyOnSelect = peekSig(a.setCopyOnSelectSig)
	a.settings.Multiplexer = peekSig(a.setMultiplexerSig)
	a.settings.TmuxSession = peekSig(a.setTmuxSessionSig)
	s := a.settings
	terms := make([]*termSession, 0, len(a.terms))
	for _, sess := range a.terms {
		terms = append(terms, sess)
	}
	// The local terminal shares font, theme and copy-on-select
	// with the serial terminals (creation and live apply); it is
	// not in a.terms, so the loop above never sees it. The
	// multiplexer and session name only affect a NEW local
	// terminal, like scrollback.
	localTerm := a.localTerm
	a.mu.Unlock()
	if err := s.save(); err != nil {
		a.setStatus("保存设置失败: %v", err)
		return
	}
	for _, sess := range terms {
		sess.term.SetFont(terminal.Font{Family: s.FontFamily, Size: float32(s.FontSize)})
		sess.term.SetTheme(terminalTheme(s.TermTheme), nil)
		sess.term.SetCopyOnSelect(copyOnSelectMode(s.CopyOnSelect))
	}
	if localTerm != nil {
		localTerm.term.SetFont(terminal.Font{Family: s.FontFamily, Size: float32(s.FontSize)})
		localTerm.term.SetTheme(terminalTheme(s.TermTheme), nil)
		localTerm.term.SetCopyOnSelect(copyOnSelectMode(s.CopyOnSelect))
	}
	a.setStatus("外观设置已保存（字号/字体/终端配色/选中即复制即时生效；回滚行数、复用器与会话名仅对新终端生效）")
	a.invalidate()
}

func (a *nativeApp) toggleAppTheme() {
	// Sync the live split state first: this save would
	// otherwise write the stale saved percent over a drag.
	a.syncSplitSettings()
	a.mu.Lock()
	a.settings.Dark = !a.settings.Dark
	s := a.settings
	a.mu.Unlock()
	_ = s.save()
	a.invalidate()
}

// --- settings panel (Ctrl+,) --------------------------------------

// toggleSettings is what Ctrl+, runs (both call sites): the
// panel closes with cancelSettings semantics — settingsOpen off
// and un-saved staging dropped, exactly like Esc/× — and opens
// with openSettings semantics, keeping the current category
// filter. openSettings itself stays open-only: the empty state's
// button, in-panel entries, and later pill buttons still use it.
func (a *nativeApp) toggleSettings() {
	if peekSig(a.settingsOpenSig) {
		a.cancelSettings()
	} else {
		a.openSettings()
	}
}

// openSettings shows the settings panel, keeping the current
// category filter. It is also the terminal OnKey fallback for
// Ctrl+,: Context.Shortcut (checked in render) does not fire when
// the terminal view itself consumed the key.
func (a *nativeApp) openSettings() {
	setSig(a.settingsOpenSig, true)
	a.invalidate()
}

// openSettingsSection shows the settings panel filtered to one
// section (the empty state's "前往端口管理" button uses ports).
func (a *nativeApp) openSettingsSection(section string) {
	setSig(a.panelSectionSig, section)
	setSig(a.settingsOpenSig, true)
	a.invalidate()
}

// openPortSettings is the pill's settings-icon button action: it opens the
// panel filtered to the ports section with that port's config
// expanded inline. It does not switch the current terminal —
// the button is about this port, not the selected one.
func (a *nativeApp) openPortSettings(portID string) {
	setSig(a.panelSectionSig, settingsTabPorts)
	setSig(a.settingsOpenSig, true)
	setSig(a.portConfigOpenSig, portID)
	a.invalidate()
}

// reloadSettingsStaging copies the saved settings back into the
// staging fields, dropping un-saved edits.
func (a *nativeApp) reloadSettingsStaging() {
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	setSig(a.setScrollFSig, float64(s.Scrollback))
	setSig(a.setFontSizeFSig, float64(s.FontSize))
	setSig(a.setFontFamilySig, s.FontFamily)
	setSig(a.setTermThemeSig, s.TermTheme)
	setSig(a.setCopyOnSelectSig, s.CopyOnSelect)
	setSig(a.setMultiplexerSig, s.Multiplexer)
	setSig(a.setTmuxSessionSig, s.TmuxSession)
}

// reloadPanelStaging drops every un-saved panel edit at once:
// appearance staging, WebDAV staging (back to the last
// server-pushed config), port card drafts, expansion state, and
// any inline history edit. It runs on every panel close and on
// every category switch, so an un-saved edit never leaks into
// another section or a later open.
func (a *nativeApp) reloadPanelStaging() {
	a.reloadSettingsStaging()
	a.mu.Lock()
	wdLastURL, wdLastUser := a.wdLastURL, a.wdLastUser
	wdLastIntF, wdLastMaxF := a.wdLastIntF, a.wdLastMaxF
	wdLastPassSet := a.wdLastPassSet
	a.wdPassSet = wdLastPassSet
	a.drafts = map[string]*portDraft{}
	a.mu.Unlock()
	setSig(a.wdURLSig, wdLastURL)
	setSig(a.wdUserSig, wdLastUser)
	setSig(a.webdavIntFSig, wdLastIntF)
	setSig(a.webdavMaxFSig, wdLastMaxF)
	setSig(a.webdavPassSig, "")
	setSig(a.portConfigOpenSig, "")
	setSig(a.portAliasOpenSig, "")
	setSig(a.histEditIDSig, "")
}

// cancelSettings closes the panel and drops un-saved staging edits.
func (a *nativeApp) cancelSettings() {
	setSig(a.settingsOpenSig, false)
	a.reloadPanelStaging()
	a.invalidate()
}

// guiVersion is the short version string shown in the UI, computed
// once: "<version>-<short commit>". It prefers the commit injected
// via -ldflags (release builds); a plain source build has none
// injected, so it falls back to the vcs.revision stamped by `go
// build` from a checkout — without the fallback every branch build
// would read the default "v1.0.0" and be indistinguishable. A dirty
// tree appends "-dirty". It lives in the About section now (the
// status line that used to carry it is gone).
var guiVersion = displayVersion()

func versionString() string { return guiVersion }

// displayCommit is the full commit hash behind versionString:
// the -ldflags-injected value, or the vcs.revision stamped by
// `go build` from a checkout; "" when neither is available.
// The About section links it to its commit page on GitHub.
func displayCommit() string {
	if commit := version.GitCommit; commit != "" && commit != "none" {
		return commit
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if rev, _ := vcsCommit(bi.Settings); rev != "" {
			return rev
		}
	}
	return ""
}

// mygoVersionFallback is the MyGo version in go.mod, used when
// the build info carries no dependency list (see
// displayMyGoVersion). Update it with the upgrade.
const mygoVersionFallback = "v1.0.0-beta.8"

// guiMyGoVersion is the MyGo framework version the binary was
// built with, computed once: the dependency list stamped by
// `go build`, falling back to the go.mod version above.
var guiMyGoVersion = displayMyGoVersion()

func displayMyGoVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := mygoVersionFromDeps(bi.Deps); v != "" {
			return v
		}
	}
	return mygoVersionFallback
}

// mygoVersionFromDeps extracts the mygo module version from a
// build's dependency list.
func mygoVersionFromDeps(deps []*debug.Module) string {
	for _, d := range deps {
		if d.Path == "github.com/egoist/mygo" {
			return d.Version
		}
	}
	return ""
}

// displayVersion builds the short "<version>-<short commit>" string.
func displayVersion() string {
	commit := version.GitCommit
	dirty := false
	if commit == "" || commit == "none" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			commit, dirty = vcsCommit(bi.Settings)
		}
	}
	if len(commit) > 7 {
		commit = commit[:7]
	}
	if commit == "" || commit == "none" {
		return version.Get()
	}
	if dirty {
		return version.Get() + "-" + commit + "-dirty"
	}
	return version.Get() + "-" + commit
}

// vcsCommit extracts the stamped revision and dirty flag from build
// settings (see displayVersion).
func vcsCommit(settings []debug.BuildSetting) (string, bool) {
	rev, modified := "", false
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	return rev, modified
}

// --- shutdown --------------------------------------------------------

// startBreathing starts the dot-flash ticker (see the field
// comment). The view takes each flipped target directly, so a
// redraw happens once per 900ms tick — never a continuous
// animation, which is what used to keep the whole window
// redrawing at display refresh rate. Invalidate is safe from any
// goroutine.
func (a *nativeApp) startBreathing() {
	a.breathOnce.Do(func() {
		if a.breathStop == nil {
			a.breathStop = make(chan struct{})
		}
		stop := a.breathStop
		go func() {
			t := time.NewTicker(900 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					a.mu.Lock()
					a.breathTarget = nextBreathTarget(a.breathTarget)
					a.mu.Unlock()
					a.invalidate()
				}
			}
		}()
	})
}

func (a *nativeApp) shutdown() {
	a.shutOnce.Do(func() {
		if a.breathStop != nil {
			close(a.breathStop)
		}
		for _, err := range a.closeAllRecordings() {
			log.Printf("recording close failed: %v", err)
		}
		a.closeAllTerms()
		// The local terminal is not in terms: close it too, so
		// its shell dies with the app. (Parking to the tray does
		// not shut down, so the shell keeps running there.)
		// Sync the split state first (closeLocalTerminal does
		// the same); the struct must hold the last dragged
		// position even though no save runs at shutdown.
		a.syncSplitSettings()
		a.closeLocalTerminal()
		a.mu.Lock()
		client, embedded := a.client, a.embedded
		a.mu.Unlock()
		if client != nil {
			client.Close()
		}
		if embedded != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = embedded.Shutdown(ctx)
		}
	})
}

package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/jemyzhang/serial-over-socket-go/pkg/version"
)

// One-click update tests. The seam vars (fetch, executable path,
// reexec, writability, privileged runner) are overridden here and
// restored per test; tests run sequentially, so the global version
// vars are safe to swap with save/restore.

// fakeReleaseVersion makes this test binary look like a release
// build of ver (ldflags-injected values), restoring after.
func fakeReleaseVersion(t *testing.T, ver string) {
	t.Helper()
	ov, oc, od := version.Version, version.GitCommit, version.BuildDate
	version.Version = ver
	version.GitCommit = "0123456789abcdef0123456789abcdef01234567"
	version.BuildDate = "2026-12-09T00:00:00Z"
	t.Cleanup(func() {
		version.Version, version.GitCommit, version.BuildDate = ov, oc, od
	})
}

// TestCompareVersions checks the tag comparison: newer, equal,
// older, prereleases, and missing v prefixes.
func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.0.5", "v1.0.6", -1},
		{"v1.0.6", "v1.0.5", 1},
		{"v1.0.5", "v1.0.5", 0},
		{"1.0.5", "v1.0.5", 0},
		{"v1.0.5", "v1.0.10", -1},
		{"v1.10.0", "v1.9.9", 1},
		{"v1.0.6-beta.1", "v1.0.6", -1},
		{"v1.0.6", "v1.0.6-beta.1", 1},
		{"v1.0.6-beta.1", "v1.0.6-beta.2", -1},
		{"v1.0.5", "v1.0.5-beta.1", 1},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestIsReleaseBuild checks the gate: ldflags-injected values
// count as a release build, the source-build defaults do not.
func TestIsReleaseBuild(t *testing.T) {
	fakeReleaseVersion(t, "v1.0.5")
	if !isReleaseBuild() {
		t.Error("injected version values must count as a release build")
	}
	version.GitCommit = "none"
	version.BuildDate = "unknown"
	if isReleaseBuild() {
		t.Error("source-build defaults must not count as a release build")
	}
	version.GitCommit = "0123456789abcdef0123456789abcdef01234567"
	if isReleaseBuild() {
		t.Error("a commit without a build date must not count as a release build")
	}
}

// TestVerifyChecksums checks the sha256 gate: matching passes,
// a wrong hash or a missing entry refuses.
func TestVerifyChecksums(t *testing.T) {
	dir := t.TempDir()
	data := []byte("fake tarball bytes")
	tarPath := filepath.Join(dir, updateTarballName)
	if err := os.WriteFile(tarPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	hexSum := hex.EncodeToString(sum[:])
	cases := []struct {
		name    string
		sums    string
		wantErr bool
	}{
		{"plain", hexSum + "  " + updateTarballName + "\n", false},
		{"starred", hexSum + " *" + updateTarballName + "\n", false},
		{"wrong hash", strings.Repeat("0", 64) + "  " + updateTarballName + "\n", true},
		{"missing entry", hexSum + "  other.tgz\n", true},
	}
	for _, c := range cases {
		sumPath := filepath.Join(dir, "checksums-"+c.name+".txt")
		if err := os.WriteFile(sumPath, []byte(c.sums), 0o644); err != nil {
			t.Fatal(err)
		}
		err := verifyChecksums(tarPath, sumPath)
		if c.wantErr && err == nil {
			t.Errorf("%s: expected an error", c.name)
		}
		if !c.wantErr && err != nil {
			t.Errorf("%s: unexpected error: %v", c.name, err)
		}
	}
}

// fakeBinary writes an executable shell script that reports ver
// on -v, mimicking a built binary for the -v checks.
func fakeBinary(t *testing.T, dir, name, ver string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\n" +
		"echo GoSerialOverSocket\n" +
		"echo \"Version:    " + ver + "\"\n" +
		"echo \"Git Commit: test\"\n" +
		"echo \"Build Date: unknown\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// makeTestTarball builds a release tarball in dir holding the
// three binaries (shell scripts reporting ver) plus a junk file
// and a tar-slip entry, and returns its path and a matching
// checksums.txt path.
func makeTestTarball(t *testing.T, dir, ver string) (tarPath, sumPath string) {
	t.Helper()
	tarPath = filepath.Join(dir, updateTarballName)
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	add := func(name, body string, mode int64) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range updateBinaries {
		add("sos/"+name, "#!/bin/sh\necho GoSerialOverSocket\necho \"Version:    "+ver+"\"\n", 0o755)
	}
	add("sos/README.md", "junk, ignored\n", 0o644)
	add("../evil.sh", "echo evil\n", 0o755)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	sumPath = filepath.Join(dir, updateChecksumsName)
	if err := os.WriteFile(sumPath, []byte(hex.EncodeToString(sum[:])+"  "+updateTarballName+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return tarPath, sumPath
}

// TestExtractBinaries checks the tarball unpack: only the three
// known binaries come out (junk and the slip entry are dropped),
// executable, and a tarball missing one refuses.
func TestExtractBinaries(t *testing.T) {
	dir := t.TempDir()
	tarPath, sumPath := makeTestTarball(t, dir, "v9.9.9")
	if err := verifyChecksums(tarPath, sumPath); err != nil {
		t.Fatalf("test tarball must verify: %v", err)
	}
	dest := filepath.Join(dir, "new")
	if err := extractBinaries(tarPath, dest); err != nil {
		t.Fatalf("extract failed: %v", err)
	}
	for _, name := range updateBinaries {
		st, err := os.Stat(filepath.Join(dest, name))
		if err != nil {
			t.Errorf("%s missing after extract: %v", name, err)
			continue
		}
		if st.Mode().Perm()&0o111 == 0 {
			t.Errorf("%s is not executable after extract", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, "evil.sh")); err == nil {
		t.Error("tar-slip entry must not be extracted")
	}
	if _, err := os.Stat(filepath.Join(dest, "README.md")); err == nil {
		t.Error("junk entries must not be extracted")
	}
	if err := verifyBinaryVersion(filepath.Join(dest, "sos-gui"), "v9.9.9"); err != nil {
		t.Errorf("extracted sos-gui -v check failed: %v", err)
	}

	// A tarball missing sos-client refuses.
	badPath := filepath.Join(dir, "bad.tgz")
	bf, err := os.Create(badPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(bf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"sos-gui", "sos-server"} {
		body := "#!/bin/sh\necho x\n"
		if err := tw.WriteHeader(&tar.Header{Name: "sos/" + name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := bf.Close(); err != nil {
		t.Fatal(err)
	}
	if err := extractBinaries(badPath, filepath.Join(dir, "bad-new")); err == nil {
		t.Error("tarball missing sos-client must be refused")
	}
}

// TestInstallBinaries checks backup + replace + rollback: a
// success leaves new binaries and .bak backups (a binary the
// install never had is skipped), and a failure mid-replace
// restores the old binaries.
func TestInstallBinaries(t *testing.T) {
	install := t.TempDir()
	newDir := t.TempDir()
	write := func(dir, name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(install, "sos-gui", "old-gui")
	write(install, "sos-server", "old-server")
	write(newDir, "sos-gui", "new-gui")
	write(newDir, "sos-server", "new-server")
	write(newDir, "sos-client", "new-client")
	if err := installBinaries(install, newDir); err != nil {
		t.Fatalf("install failed: %v", err)
	}
	read := func(dir, name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := read(install, "sos-gui"); got != "new-gui" {
		t.Errorf("sos-gui = %q, want new-gui", got)
	}
	if got := read(install, "sos-server"); got != "new-server" {
		t.Errorf("sos-server = %q, want new-server", got)
	}
	if _, err := os.Stat(filepath.Join(install, "sos-client")); err == nil {
		t.Error("sos-client must not be added when the install never had it")
	}
	if got := read(install, "sos-gui.bak"); got != "old-gui" {
		t.Errorf("sos-gui.bak = %q, want old-gui", got)
	}
	if got := read(install, "sos-server.bak"); got != "old-server" {
		t.Errorf("sos-server.bak = %q, want old-server", got)
	}

	// Rollback: the sos-server backup cannot land — its .bak
	// slot holds a non-empty directory — after sos-gui was
	// already backed up, so the install must restore sos-gui
	// and leave sos-server alone.
	install2 := t.TempDir()
	newDir2 := t.TempDir()
	write(install2, "sos-gui", "old-gui")
	write(install2, "sos-server", "old-server")
	write(newDir2, "sos-gui", "new-gui")
	write(newDir2, "sos-server", "new-server")
	write(newDir2, "sos-client", "new-client")
	bakDir := filepath.Join(install2, "sos-server.bak")
	if err := os.Mkdir(bakDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bakDir, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installBinaries(install2, newDir2); err == nil {
		t.Fatal("expected a backup failure")
	}
	if got := read(install2, "sos-gui"); got != "old-gui" {
		t.Errorf("after rollback sos-gui = %q, want old-gui", got)
	}
	if got := read(install2, "sos-server"); got != "old-server" {
		t.Errorf("after rollback sos-server = %q, want old-server", got)
	}
	if _, err := os.Stat(filepath.Join(install2, "sos-gui.bak")); err == nil {
		t.Error("rollback must consume the .bak files")
	}

	// No sos-gui in the install dir: refuse, touch nothing.
	install3 := t.TempDir()
	if err := installBinaries(install3, newDir); err == nil {
		t.Error("install without sos-gui must be refused")
	}
}

// TestRunApplyUpdate drives the privileged helper in-process:
// success installs and keeps a backup, a bad checksum refuses
// with the old install untouched, and bad arguments fail.
func TestRunApplyUpdate(t *testing.T) {
	dir := t.TempDir()
	tarPath, sumPath := makeTestTarball(t, dir, "v9.9.9")
	install := t.TempDir()
	fakeBinary(t, install, "sos-gui", "v1.0.5")
	fakeBinary(t, install, "sos-server", "v1.0.5")

	if code := runApplyUpdate(install, tarPath, sumPath, "v9.9.9"); code != 0 {
		t.Fatalf("helper exit %d, want 0", code)
	}
	out, err := os.ReadFile(filepath.Join(install, "sos-gui"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "v9.9.9") {
		t.Errorf("installed sos-gui does not report v9.9.9: %q", out)
	}
	bak, err := os.ReadFile(filepath.Join(install, "sos-gui.bak"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bak), "v1.0.5") {
		t.Errorf("backup does not hold the old binary: %q", bak)
	}
	if err := verifyBinaryVersion(filepath.Join(install, "sos-gui"), "v9.9.9"); err != nil {
		t.Errorf("installed binary -v check failed: %v", err)
	}

	// Bad checksums: refuse, old install untouched.
	badSum := filepath.Join(dir, "bad-sums.txt")
	if err := os.WriteFile(badSum, []byte(strings.Repeat("0", 64)+"  "+updateTarballName+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	install2 := t.TempDir()
	fakeBinary(t, install2, "sos-gui", "v1.0.5")
	if code := runApplyUpdate(install2, tarPath, badSum, "v9.9.9"); code == 0 {
		t.Fatal("helper must refuse a bad checksum")
	}
	out, err = os.ReadFile(filepath.Join(install2, "sos-gui"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "v1.0.5") {
		t.Errorf("refused install must keep the old binary: %q", out)
	}

	// Bad arguments: relative paths and a dir without sos-gui.
	if code := runApplyUpdate("relative", tarPath, sumPath, "v9.9.9"); code == 0 {
		t.Error("helper must refuse relative paths")
	}
	if code := runApplyUpdate(t.TempDir(), tarPath, sumPath, "v9.9.9"); code == 0 {
		t.Error("helper must refuse a dir without sos-gui")
	}
}

// releaseTestServer serves a fake GitHub release: the latest
// endpoint plus the tarball and checksums.
func releaseTestServer(t *testing.T, tag, tarPath, sumPath string) *httptest.Server {
	t.Helper()
	tarData, err := os.ReadFile(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	sumData, err := os.ReadFile(sumPath)
	if err != nil {
		t.Fatal(err)
	}
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+updateRepo+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		assets := []map[string]any{
			{"name": updateTarballName, "size": len(tarData), "browser_download_url": srv.URL + "/dl/" + updateTarballName},
			{"name": updateChecksumsName, "size": len(sumData), "browser_download_url": srv.URL + "/dl/" + updateChecksumsName},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "assets": assets})
	})
	mux.HandleFunc("/dl/"+updateTarballName, func(w http.ResponseWriter, r *http.Request) {
		w.Write(tarData)
	})
	mux.HandleFunc("/dl/"+updateChecksumsName, func(w http.ResponseWriter, r *http.Request) {
		w.Write(sumData)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// waitForText waits until the tester shows text (the update
// prompt, a toast), failing the test on timeout. The update
// work is async and can finish between polls, so tests wait
// for the visible outcome, not for a busy flag.
func waitForText(t *testing.T, tt *ui.Tester, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText(want) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("text %q never appeared; texts = %v", want, tt.Texts())
}

// waitForCond waits until cond is true, failing on timeout.
func waitForCond(t *testing.T, tt *ui.Tester, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not happen within 15s", what)
}

// updateTestApp mounts the app with the update seams pointed at
// a fake release server and a fake release version.
func updateTestApp(t *testing.T, tag string) (*nativeApp, *termSession, *ui.Tester, *httptest.Server) {
	t.Helper()
	fakeReleaseVersion(t, "v1.0.5")
	dir := t.TempDir()
	tarPath, sumPath := makeTestTarball(t, dir, tag)
	srv := releaseTestServer(t, tag, tarPath, sumPath)
	oldBase, oldFetch := updateAPIBase, fetchLatestReleaseFn
	updateAPIBase = srv.URL
	t.Cleanup(func() { updateAPIBase, fetchLatestReleaseFn = oldBase, oldFetch })
	app, sess, tt := toastTestApp(t)
	return app, sess, tt, srv
}

// TestUpdatePromptDismissed checks the prompt flow: a newer
// release prompts, closing it (timeout) dismisses the tag for
// this session, and the startup check does not re-prompt.
func TestUpdatePromptDismissed(t *testing.T) {
	app, sess, tt, _ := updateTestApp(t, "v9.9.9")
	defer sess.term.Close()

	app.checkUpdate(false)
	tt.Frame()
	if !tt.HasText("发现新版本 v9.9.9") {
		t.Fatalf("update prompt missing; texts = %v", tt.Texts())
	}
	if !tt.HasText("更新") {
		t.Fatalf("update action missing; texts = %v", tt.Texts())
	}
	tt.Advance(61 * time.Second)
	tt.Frame()
	app.mu.Lock()
	dismissed := app.updateDismissed
	app.mu.Unlock()
	if dismissed != "v9.9.9" {
		t.Errorf("dismissed = %q, want v9.9.9", dismissed)
	}
	app.checkUpdate(false)
	tt.Frame()
	if tt.HasText("发现新版本 v9.9.9") {
		t.Error("dismissed tag must not re-prompt this session")
	}
}

// TestAboutCheckUpdateButton checks the About section's 检查更新
// button runs a check and prompts when a newer release exists.
func TestAboutCheckUpdateButton(t *testing.T) {
	app, sess, tt, _ := updateTestApp(t, "v9.9.9")
	defer sess.term.Close()

	app.openSettingsSection(settingsTabAbout)
	tt.Frame()
	if !tt.HasText("检查更新") {
		t.Fatalf("check-update button missing; texts = %v", tt.Texts())
	}
	if err := tt.Click("检查更新"); err != nil {
		t.Fatalf("check-update button not clickable: %v", err)
	}
	waitForText(t, tt, "发现新版本 v9.9.9")
}

// TestManualCheckUpToDate checks a manual check with no newer
// release reports up to date instead of prompting.
func TestManualCheckUpToDate(t *testing.T) {
	app, sess, tt, _ := updateTestApp(t, "v1.0.5")
	defer sess.term.Close()

	app.checkUpdateManual()
	tt.Frame()
	if !tt.HasText("已是最新版本 v1.0.5") {
		t.Errorf("up-to-date toast missing; texts = %v", tt.Texts())
	}
	if tt.HasText("发现新版本") {
		t.Error("must not prompt when already up to date")
	}
}

// TestSourceBuildSkipsCheck checks a source build never hits the
// API: the manual check explains instead.
func TestSourceBuildSkipsCheck(t *testing.T) {
	app, sess, tt := toastTestApp(t)
	defer sess.term.Close()

	oldFetch := fetchLatestReleaseFn
	fetchLatestReleaseFn = func(ctx context.Context) (*latestRelease, error) {
		t.Fatal("source builds must not fetch the release API")
		return nil, nil
	}
	t.Cleanup(func() { fetchLatestReleaseFn = oldFetch })

	// Defaults are the source-build values (v1.0.0 / none /
	// unknown); make sure the test binary really has them.
	if isReleaseBuild() {
		t.Skip("test binary looks like a release build; cannot test the source-build path")
	}
	app.checkUpdateManual()
	tt.Frame()
	if !tt.HasText("当前是源码构建，不检查更新") {
		t.Errorf("source-build toast missing; texts = %v", tt.Texts())
	}
}

// TestUpdateStartupCheck checks the delayed startup check
// prompts once a newer release is found.
func TestUpdateStartupCheck(t *testing.T) {
	app, sess, tt, _ := updateTestApp(t, "v9.9.9")
	defer sess.term.Close()

	oldDelay := updateStartupDelayVar
	updateStartupDelayVar = 0
	t.Cleanup(func() { updateStartupDelayVar = oldDelay })
	// Synchronous here (production launches it in a goroutine):
	// the delay is 0 and the fake API answers at once.
	app.checkUpdateOnStartup()
	tt.Frame()
	if !tt.HasText("发现新版本 v9.9.9") {
		t.Errorf("startup check prompt missing; texts = %v", tt.Texts())
	}
}

// TestRunUpdateEndToEnd drives the full one-click flow against
// the fake release server: click 更新, download, verify,
// replace, restart (stubbed) — old binary backed up, new one
// in place.
func TestRunUpdateEndToEnd(t *testing.T) {
	app, sess, tt, _ := updateTestApp(t, "v9.9.9")
	defer sess.term.Close()

	install := t.TempDir()
	fakeBinary(t, install, "sos-gui", "v1.0.5")
	fakeBinary(t, install, "sos-server", "v1.0.5")
	oldExe, oldReexec := updateExecutablePath, updateReexec
	var reexecCalled atomic.Bool
	var reexecPath atomic.Value // string: the path runUpdate hands to the restart
	updateExecutablePath = func() (string, error) { return filepath.Join(install, "sos-gui"), nil }
	updateReexec = func(exe string) error { reexecCalled.Store(true); reexecPath.Store(exe); return nil }
	t.Cleanup(func() { updateExecutablePath, updateReexec = oldExe, oldReexec })

	app.checkUpdate(false)
	tt.Frame()
	if !tt.HasText("发现新版本 v9.9.9") {
		t.Fatalf("update prompt missing; texts = %v", tt.Texts())
	}
	if err := tt.Click("更新"); err != nil {
		t.Fatalf("update action not clickable: %v", err)
	}
	waitForCond(t, tt, "restart after a successful install", reexecCalled.Load)
	if !reexecCalled.Load() {
		t.Error("update must restart after a successful install")
	}
	// The restart must target the new binary at its real path:
	// the install renamed the running binary to sos-gui.bak,
	// and a fresh os.Executable() lookup after that returns
	// the backup — the old version — instead.
	if got, _ := reexecPath.Load().(string); got != filepath.Join(install, "sos-gui") {
		t.Errorf("restart target = %q, want %q", got, filepath.Join(install, "sos-gui"))
	}
	out, err := os.ReadFile(filepath.Join(install, "sos-gui"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "v9.9.9") {
		t.Errorf("installed sos-gui does not report v9.9.9: %q", out)
	}
	bak, err := os.ReadFile(filepath.Join(install, "sos-gui.bak"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bak), "v1.0.5") {
		t.Errorf("backup does not hold the old binary: %q", bak)
	}
	if tt.HasText("失败") {
		t.Errorf("no failure toast expected; texts = %v", tt.Texts())
	}
}

// TestRunUpdatePrivilegedBranch checks the unwritable-dir route:
// the decision (not chmod — tests run as root, so permission
// bits cannot simulate it) picks the privileged helper, which
// installs, and the GUI restarts.
func TestRunUpdatePrivilegedBranch(t *testing.T) {
	app, sess, tt, _ := updateTestApp(t, "v9.9.9")
	defer sess.term.Close()

	install := t.TempDir()
	fakeBinary(t, install, "sos-gui", "v1.0.5")
	fakeBinary(t, install, "sos-server", "v1.0.5")
	oldExe, oldReexec, oldWritable, oldPriv := updateExecutablePath, updateReexec, updateDirWritable, updateRunPrivileged
	var privilegedCalled, reexecCalled atomic.Bool
	var reexecPath atomic.Value // string: the path runUpdate hands to the restart
	updateExecutablePath = func() (string, error) { return filepath.Join(install, "sos-gui"), nil }
	updateReexec = func(exe string) error { reexecCalled.Store(true); reexecPath.Store(exe); return nil }
	updateDirWritable = func(dir string) bool { return false }
	updateRunPrivileged = func(dir, tar, sum, ver string) error {
		privilegedCalled.Store(true)
		if code := runApplyUpdate(dir, tar, sum, ver); code != 0 {
			return fmt.Errorf("helper exited %d", code)
		}
		return nil
	}
	t.Cleanup(func() {
		updateExecutablePath, updateReexec, updateDirWritable, updateRunPrivileged = oldExe, oldReexec, oldWritable, oldPriv
	})

	app.checkUpdate(false)
	tt.Frame()
	if err := tt.Click("更新"); err != nil {
		t.Fatalf("update action not clickable: %v", err)
	}
	waitForCond(t, tt, "restart after a privileged install", func() bool { return privilegedCalled.Load() && reexecCalled.Load() })
	if !privilegedCalled.Load() {
		t.Error("unwritable install dir must take the privileged path")
	}
	if !reexecCalled.Load() {
		t.Error("privileged install must restart after success")
	}
	// Same restart-target contract as the direct path: the
	// helper renamed the running binary to .bak, so the
	// restart must use the pre-install path, not a fresh
	// lookup (which would return the backup).
	if got, _ := reexecPath.Load().(string); got != filepath.Join(install, "sos-gui") {
		t.Errorf("restart target = %q, want %q", got, filepath.Join(install, "sos-gui"))
	}
	out, err := os.ReadFile(filepath.Join(install, "sos-gui"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "v9.9.9") {
		t.Errorf("installed sos-gui does not report v9.9.9: %q", out)
	}
}

// TestRunUpdatePkexecMissing checks the no-pkexec fallback: the
// toast names the manual sudo command and the old install is
// left alone.
func TestRunUpdatePkexecMissing(t *testing.T) {
	app, sess, tt, _ := updateTestApp(t, "v9.9.9")
	defer sess.term.Close()

	install := t.TempDir()
	fakeBinary(t, install, "sos-gui", "v1.0.5")
	oldExe, oldWritable, oldPriv := updateExecutablePath, updateDirWritable, updateRunPrivileged
	updateExecutablePath = func() (string, error) { return filepath.Join(install, "sos-gui"), nil }
	updateDirWritable = func(dir string) bool { return false }
	updateRunPrivileged = func(dir, tar, sum, ver string) error {
		return &pkexecMissingError{cmd: manualUpdateCommand("sos-gui", dir, tar, sum, ver)}
	}
	t.Cleanup(func() {
		updateExecutablePath, updateDirWritable, updateRunPrivileged = oldExe, oldWritable, oldPriv
	})

	app.checkUpdate(false)
	tt.Frame()
	if err := tt.Click("更新"); err != nil {
		t.Fatalf("update action not clickable: %v", err)
	}
	waitForText(t, tt, "未找到 pkexec，无法自动安装")
	if !tt.HasText("sudo") {
		t.Errorf("manual command missing from the toast; texts = %v", tt.Texts())
	}
	out, err := os.ReadFile(filepath.Join(install, "sos-gui"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "v1.0.5") {
		t.Errorf("failed update must keep the old binary: %q", out)
	}
}

// TestStripBakSuffix pins the one-suffix rule: only a trailing
// ".bak" is dropped, anything else (including ".bak" in the
// middle) is left alone.
func TestStripBakSuffix(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/usr/bin/sos-gui", "/usr/bin/sos-gui"},
		{"/usr/bin/sos-gui.bak", "/usr/bin/sos-gui"},
		{"/usr/bin/sos-gui.bak.bak", "/usr/bin/sos-gui.bak"},
		{"/usr/bin/sos-gui.backup", "/usr/bin/sos-gui.backup"},
		{"/usr/bin/.bak", "/usr/bin/"},
		{"", ""},
	}
	for _, c := range cases {
		if got := stripBakSuffix(c.in); got != c.want {
			t.Errorf("stripBakSuffix(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestRenameThenExecRunsOldBinary pins the OS premise behind the
// restart bug with a real process: a helper binary renames
// itself to .bak (what installBinaries does to the running
// binary), then re-execs the path a fresh os.Executable()
// returns — and the second run is still the OLD binary.
// The fix is that runUpdate never does this lookup: it passes
// the pre-install path to the restart instead.
func TestRenameThenExecRunsOldBinary(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	dir := t.TempDir()
	src := `package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

func main() {
	exe, _ := os.Executable()
	fmt.Println("exe:", exe)
	fmt.Println("version: old")
	if strings.HasSuffix(exe, ".bak") {
		return // second run: we are the backup now
	}
	if err := os.Rename(exe, exe+".bak"); err != nil {
		fmt.Println("rename failed:", err)
		os.Exit(1)
	}
	exe2, _ := os.Executable()
	fmt.Println("after rename, exe:", exe2)
	if err := syscall.Exec(exe2, os.Args, os.Environ()); err != nil {
		fmt.Println("exec failed:", err)
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "sos-gui")
	cmd := exec.Command("go", "build", "-o", bin, filepath.Join(dir, "main.go"))
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building helper: %v\n%s", err, out)
	}
	out, err := exec.Command(bin).CombinedOutput()
	if err != nil {
		t.Fatalf("helper run failed: %v\n%s", err, out)
	}
	if got := strings.Count(string(out), "version: old"); got != 2 {
		t.Errorf("expected the old binary to run twice (before + after restart), got %d runs:\n%s", got, out)
	}
	if want := "after rename, exe: " + bin + ".bak"; !strings.Contains(string(out), want) {
		t.Errorf("fresh os.Executable() after rename must return the .bak path:\n%s", out)
	}
}

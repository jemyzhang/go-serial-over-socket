package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/jemyzhang/serial-over-socket-go/pkg/version"
)

// One-click update (2026-12-09): the GUI checks GitHub releases
// on startup (release builds only) and offers a one-click update —
// download, verify, back up, replace, restart, roll back on
// failure. Nothing here runs silently in the background: the user
// clicks 更新 to start, and every failure surfaces as a toast.
// The standalone sos-server (systemd) is out of scope: only the
// three binaries sitting next to the running GUI are replaced; a
// systemd service keeps its own binary and must be updated by
// hand. A package-manager install (deb/rpm) is out of scope too:
// replacing files the package manager owns would fight it, so the
// updater refuses and says to use the package manager instead.

const (
	updateRepo          = "jemyzhang/go-serial-over-socket"
	updateTarballName   = "sos-linux-amd64.tar.gz"
	updateChecksumsName = "checksums.txt"
	// updatePromptTimeout is how long the "new version" toast
	// stays: long enough to read and click, then it clears on
	// its own (closing it marks the tag dismissed for the
	// session, see promptUpdate).
	updatePromptTimeout = 60 * time.Second
	// updateStartupDelay is how long after the window comes up
	// the startup check waits, so it never blocks startup.
	updateStartupDelay = 10 * time.Second
)

// updateBinaries are the only files the updater ever touches,
// in the install directory and in the release tarball.
var updateBinaries = []string{"sos-gui", "sos-server", "sos-client"}

// stripBakSuffix drops one trailing ".bak" from a binary path.
//
// The updater backs the running binary up to <name>.bak with
// os.Rename, and on Linux /proc/self/exe follows the rename: any
// os.Executable() call after the backup returns the .bak path.
// Callers that need the real install path (restart, desktop
// entry) must strip it, so a process launched from a .bak —
// including one the buggy restart left behind — heals itself
// back to the real binary instead of re-execing the old one.
func stripBakSuffix(path string) string {
	return strings.TrimSuffix(path, ".bak")
}

// Test seams (overridden in tests; never in production code).
var (
	updateAPIBase         = "https://api.github.com"
	updateExecutablePath  = os.Executable
	updateReexec          = reexecSelf
	updateDirWritable     = dirWritable
	updateRunPrivileged   = runPrivilegedHelper
	updateVerifyBinary    = verifyBinaryVersion
	fetchLatestReleaseFn  = fetchLatestRelease
	updateStartupDelayVar = updateStartupDelay
)

var errRateLimited = errors.New("GitHub API 限额已用完")

// isReleaseBuild reports whether this binary is a release build:
// the release workflow injects Version, GitCommit and BuildDate
// via -ldflags, while a plain source build carries the defaults
// (v1.0.0 / none / unknown). Only release builds check for
// updates — a source build would otherwise misreport.
func isReleaseBuild() bool {
	return version.GitCommit != "" && version.GitCommit != "none" &&
		version.BuildDate != "" && version.BuildDate != "unknown"
}

// parseVersion splits a "v1.2.3" / "1.2.3-beta.1" tag into its
// numeric core and prerelease part. ok is false when the core is
// not dot-separated numbers.
func parseVersion(s string) (nums []int, pre string, ok bool) {
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if i := strings.IndexByte(s, '-'); i >= 0 {
		pre, s = s[i+1:], s[:i]
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return nil, "", false
	}
	for _, p := range strings.Split(s, ".") {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, "", false
		}
		nums = append(nums, n)
	}
	return nums, pre, true
}

// compareVersions compares two version tags: -1 when a < b, 0
// when equal, +1 when a > b. A release outranks its own
// prerelease; prereleases compare lexically. Unparseable input
// compares equal (the caller validates the latest tag first, so
// this never silently picks an update).
func compareVersions(a, b string) int {
	an, ap, aok := parseVersion(a)
	bn, bp, bok := parseVersion(b)
	if !aok || !bok {
		return 0
	}
	for i := 0; i < len(an) || i < len(bn); i++ {
		av, bv := 0, 0
		if i < len(an) {
			av = an[i]
		}
		if i < len(bn) {
			bv = bn[i]
		}
		if av != bv {
			if av < bv {
				return -1
			}
			return 1
		}
	}
	if ap == bp {
		return 0
	}
	if ap == "" {
		return 1
	}
	if bp == "" {
		return -1
	}
	if ap < bp {
		return -1
	}
	return 1
}

// latestRelease is the newest release on GitHub, with the asset
// URLs the updater needs.
type latestRelease struct {
	Tag         string
	Tarball     string
	Checksums   string
	TarballSize int64
}

// fetchLatestRelease reads /releases/latest from the public GitHub
// API: the repo is public, so no auth is needed (anonymous quota
// is 60 requests/hour; one check per launch is far under it).
func fetchLatestRelease(ctx context.Context) (*latestRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateAPIBase+"/repos/"+updateRepo+"/releases/latest", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "GoSerialOverSocket")
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			return nil, errRateLimited
		}
		return nil, fmt.Errorf("GitHub API 请求被拒（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API 返回 HTTP %d", resp.StatusCode)
	}
	var r struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name               string `json:"name"`
			Size               int64  `json:"size"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	rel := &latestRelease{Tag: r.TagName}
	for _, a := range r.Assets {
		switch a.Name {
		case updateTarballName:
			rel.Tarball, rel.TarballSize = a.BrowserDownloadURL, a.Size
		case updateChecksumsName:
			rel.Checksums = a.BrowserDownloadURL
		}
	}
	if rel.Tag == "" || rel.Tarball == "" || rel.Checksums == "" {
		return nil, fmt.Errorf("最新 release 缺少安装包")
	}
	return rel, nil
}

// checkForUpdate fetches the latest release and reports whether
// it is newer than this build. An unparseable latest tag is an
// error, not a silent skip.
func checkForUpdate(ctx context.Context) (*latestRelease, bool, error) {
	rel, err := fetchLatestReleaseFn(ctx)
	if err != nil {
		return nil, false, err
	}
	if _, _, ok := parseVersion(rel.Tag); !ok {
		return nil, false, fmt.Errorf("最新版本号无法解析：%s", rel.Tag)
	}
	return rel, compareVersions(version.Get(), rel.Tag) < 0, nil
}

// downloadFile fetches url into path, reporting progress (done
// bytes, total bytes, -1 when unknown). A short body is an
// interrupted download, not a success.
func downloadFile(ctx context.Context, url, path string, progress func(done, total int64)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "GoSerialOverSocket")
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载返回 HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	pr := &progressReader{r: resp.Body, total: resp.ContentLength, report: progress}
	if _, err := io.Copy(f, pr); err != nil {
		return err
	}
	if resp.ContentLength >= 0 && pr.done != resp.ContentLength {
		return fmt.Errorf("下载中断（只拿到 %d / %d 字节）", pr.done, resp.ContentLength)
	}
	return nil
}

// progressReader reports every whole megabyte read.
type progressReader struct {
	r      io.Reader
	done   int64
	total  int64
	report func(done, total int64)
	next   int64
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if p.report != nil && p.done >= p.next {
		p.next = p.done + 1<<20
		p.report(p.done, p.total)
	}
	return n, err
}

// downloadRelease downloads the tarball and its checksums into
// dir (both verified later; nothing is trusted yet).
func downloadRelease(ctx context.Context, rel *latestRelease, dir string, progress func(done, total int64)) (tarPath, sumPath string, err error) {
	tarPath = filepath.Join(dir, updateTarballName)
	sumPath = filepath.Join(dir, updateChecksumsName)
	if err := downloadFile(ctx, rel.Tarball, tarPath, progress); err != nil {
		return "", "", err
	}
	if err := downloadFile(ctx, rel.Checksums, sumPath, nil); err != nil {
		return "", "", err
	}
	return tarPath, sumPath, nil
}

// verifyChecksums checks the tarball's sha256 against the entry
// for it in checksums.txt (sha256sum format: "<hash>  <name>").
func verifyChecksums(tarPath, sumPath string) error {
	data, err := os.ReadFile(sumPath)
	if err != nil {
		return err
	}
	want := ""
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if name := strings.TrimPrefix(f[1], "*"); name == updateTarballName || filepath.Base(name) == updateTarballName {
			want = f[0]
			break
		}
	}
	if want == "" {
		return fmt.Errorf("checksums.txt 里没有 %s", updateTarballName)
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(want) {
		return fmt.Errorf("sha256 不匹配，安装包可能已损坏")
	}
	return nil
}

// extractBinaries unpacks the tarball into destDir, taking only
// the three known binaries under sos/. Entries outside that set,
// absolute paths and ".." escapes are rejected (tar slip).
func extractBinaries(tarPath, destDir string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	want := map[string]bool{}
	for _, name := range updateBinaries {
		want["sos/"+name] = true
	}
	tr := tar.NewReader(gz)
	found := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := filepath.Clean("/" + hdr.Name)[1:]
		if !want["sos/"+filepath.Base(name)] || filepath.Dir(name) != "sos" {
			continue
		}
		base := filepath.Base(name)
		out, err := os.OpenFile(filepath.Join(destDir, base), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		if err := os.Chmod(out.Name(), 0o755); err != nil {
			return err
		}
		found[base] = true
	}
	for _, name := range updateBinaries {
		if !found[name] {
			return fmt.Errorf("安装包里没有 %s", name)
		}
	}
	return nil
}

// verifyBinaryVersion runs path -v and checks it reports the
// expected tag. -v only prints the version and exits, so it is
// safe to run on a fresh binary before installing it.
func verifyBinaryVersion(path, wantTag string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "-v").Output()
	if err != nil {
		return fmt.Errorf("运行 %s -v 失败：%w", filepath.Base(path), err)
	}
	if !strings.Contains(string(out), wantTag) {
		return fmt.Errorf("%s -v 未报告 %s", filepath.Base(path), wantTag)
	}
	return nil
}

// dirWritable reports whether a file can be created in dir. It
// only probes; it creates and removes a temp file.
func dirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".gos-update-test-*")
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(f.Name())
	return true
}

// packageManagerOwner reports the package owning path (deb/rpm),
// or "" when no package manager claims it (or neither tool
// exists). Read-only: it only asks.
func packageManagerOwner(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tool := range [][]string{{"dpkg-query", "-S", "--"}, {"rpm", "-qf", "--"}} {
		out, err := exec.CommandContext(ctx, tool[0], tool[1], tool[2], path).Output()
		if err == nil {
			if owner := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]); owner != "" {
				return owner
			}
		}
	}
	return ""
}

// installBinaries backs up and replaces the known binaries in
// installDir with the ones in newDir. sos-gui must be there (we
// only replace where the app lives); sos-server / sos-client are
// replaced only when the install already has them. On any error
// it rolls back every rename it made, so the install is never
// left half-replaced. One backup per binary (<name>.bak) is kept.
func installBinaries(installDir, newDir string) error {
	if _, err := os.Stat(filepath.Join(installDir, "sos-gui")); err != nil {
		return fmt.Errorf("安装目录里没有 sos-gui：%s", installDir)
	}
	touched := map[string]bool{}
	rollback := func() {
		for name := range touched {
			os.Rename(filepath.Join(installDir, name+".bak"), filepath.Join(installDir, name))
		}
	}
	// Back up everything first, then replace: a failure in
	// either phase rolls back to the pre-update state.
	for _, name := range updateBinaries {
		src := filepath.Join(newDir, name)
		if _, err := os.Stat(src); err != nil {
			rollback()
			return fmt.Errorf("新包里没有 %s：%w", name, err)
		}
		dst := filepath.Join(installDir, name)
		if _, err := os.Stat(dst); err != nil {
			if name == "sos-gui" {
				rollback()
				return fmt.Errorf("安装目录里没有 sos-gui：%s", installDir)
			}
			continue
		}
		os.Remove(dst + ".bak")
		if err := os.Rename(dst, dst+".bak"); err != nil {
			rollback()
			return fmt.Errorf("备份 %s 失败：%w", name, err)
		}
		touched[name] = true
	}
	for name := range touched {
		if err := os.Rename(filepath.Join(newDir, name), filepath.Join(installDir, name)); err != nil {
			rollback()
			return fmt.Errorf("替换 %s 失败，已回滚：%w", name, err)
		}
	}
	return nil
}

// restoreBackups puts the .bak files back over the installed
// binaries (used when the post-install check fails).
func restoreBackups(installDir string) {
	for _, name := range updateBinaries {
		bak := filepath.Join(installDir, name+".bak")
		if _, err := os.Stat(bak); err == nil {
			os.Rename(bak, filepath.Join(installDir, name))
		}
	}
}

// --- privileged helper ------------------------------------------

// pkexecMissingError is returned when pkexec is not installed:
// the caller shows the manual sudo command instead of failing
// silently.
type pkexecMissingError struct{ cmd string }

func (e *pkexecMissingError) Error() string { return "未找到 pkexec：" + e.cmd }

// manualUpdateCommand is the command the user runs by hand when
// the privileged install cannot run itself (no pkexec, or the
// polkit prompt was dismissed).
func manualUpdateCommand(exe, dir, tarPath, sumPath, ver string) string {
	return fmt.Sprintf("sudo %q --apply-update %q %q %q %q", exe, dir, tarPath, sumPath, ver)
}

// runPrivilegedHelper runs the helper as root via pkexec: the
// helper is this same binary in --apply-update mode. Its stdout
// is kept for the error toast when it fails.
func runPrivilegedHelper(installDir, tarPath, sumPath, ver string) error {
	exe, err := updateExecutablePath()
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("pkexec"); err != nil {
		return &pkexecMissingError{cmd: manualUpdateCommand(exe, installDir, tarPath, sumPath, ver)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pkexec", exe, "--apply-update", installDir, tarPath, sumPath, ver)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("特权安装失败：%s", msg)
		}
		return fmt.Errorf("特权安装失败（可能取消了授权）")
	}
	return nil
}

// runApplyUpdate is the privileged helper itself: sos-gui
// --apply-update <dir> <tarball> <checksums> <version>. It runs
// as root, so it trusts nothing from its caller: it re-verifies
// the checksums, the new binary and the installed binary, and
// rolls back on failure. It only ever touches the three known
// binary names in the target directory, and it refuses a
// package-manager install (replacing those files would fight
// the package manager). Returns a process exit code.
func runApplyUpdate(dir, tarPath, sumPath, ver string) int {
	fail := func(format string, args ...any) int {
		fmt.Fprintf(os.Stderr, "apply-update: "+format+"\n", args...)
		return 1
	}
	if dir == "" || tarPath == "" || sumPath == "" || ver == "" {
		fmt.Fprintln(os.Stderr, "用法：sos-gui --apply-update <安装目录> <安装包> <校验文件> <版本>")
		return 2
	}
	if !filepath.IsAbs(dir) || !filepath.IsAbs(tarPath) || !filepath.IsAbs(sumPath) {
		return fail("路径必须是绝对路径")
	}
	// Containment: the package must come from the temp dir,
	// where the unprivileged GUI stages a verified download —
	// the helper never installs an arbitrary file handed to it.
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return fail("无法确定临时目录：%v", err)
	}
	for _, p := range []string{tarPath, sumPath} {
		rp, err := filepath.EvalSymlinks(p)
		if err != nil {
			return fail("安装包不存在：%s", p)
		}
		if rp != tmp && !strings.HasPrefix(rp, tmp+string(os.PathSeparator)) {
			return fail("安装包必须在临时目录内：%s", p)
		}
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fail("安装目录无效：%v", err)
	}
	if resolvedDir == "/" {
		return fail("拒绝安装到 /")
	}
	guiPath := filepath.Join(resolvedDir, "sos-gui")
	if st, err := os.Stat(guiPath); err != nil || st.IsDir() {
		return fail("安装目录里没有 sos-gui：%s", resolvedDir)
	}
	if owner := packageManagerOwner(guiPath); owner != "" {
		return fail("检测到包管理器安装（%s），请用包管理器更新", owner)
	}
	if err := verifyChecksums(tarPath, sumPath); err != nil {
		return fail("校验失败：%v", err)
	}
	newDir, err := os.MkdirTemp("", "gos-helper-*")
	if err != nil {
		return fail("无法创建临时目录：%v", err)
	}
	defer os.RemoveAll(newDir)
	if err := extractBinaries(tarPath, newDir); err != nil {
		return fail("解压失败：%v", err)
	}
	if err := updateVerifyBinary(filepath.Join(newDir, "sos-gui"), ver); err != nil {
		return fail("新二进制校验失败：%v", err)
	}
	if err := installBinaries(resolvedDir, newDir); err != nil {
		return fail("安装失败：%v", err)
	}
	if err := updateVerifyBinary(guiPath, ver); err != nil {
		restoreBackups(resolvedDir)
		return fail("安装后校验失败，已恢复旧版：%v", err)
	}
	fmt.Printf("更新已安装：%s\n", ver)
	return 0
}

// --- app wiring ---------------------------------------------------

// queueToast queues a toast for the UI thread, like setStatus
// does: any goroutine may call it, syncSignals drains it.
func (a *nativeApp) queueToast(t ui.Toast) {
	a.mu.Lock()
	a.toastQueue = append(a.toastQueue, t)
	a.mu.Unlock()
	a.invalidate()
}

// noteUpdateDismissed records that the update prompt for tag was
// dismissed this session; the startup check does not re-prompt
// for it (a manual check still shows it).
func (a *nativeApp) noteUpdateDismissed(tag string) {
	a.mu.Lock()
	a.updateDismissed = tag
	a.mu.Unlock()
}

// checkUpdateOnStartup waits a little after the window comes up,
// then checks once. It never blocks startup.
func (a *nativeApp) checkUpdateOnStartup() {
	time.Sleep(updateStartupDelayVar)
	a.checkUpdate(false)
}

// checkUpdateManual is the About section's 检查更新 button.
func (a *nativeApp) checkUpdateManual() { a.checkUpdate(true) }

// checkUpdate checks for a newer release and prompts when there
// is one. manual (the About button) always reports the outcome;
// the startup check stays quiet when there is nothing new, but a
// failed check still toasts — never a silent failure.
func (a *nativeApp) checkUpdate(manual bool) {
	a.mu.Lock()
	if a.updateChecking {
		a.mu.Unlock()
		a.setStatus("正在检查更新，请稍候")
		return
	}
	if a.updateBusy {
		a.mu.Unlock()
		a.setStatus("正在更新，请稍候")
		return
	}
	a.updateChecking = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.updateChecking = false
		a.mu.Unlock()
	}()

	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		if manual {
			a.setStatus("当前平台不支持自动更新")
		}
		return
	}
	if !isReleaseBuild() {
		if manual {
			a.setStatus("当前是源码构建，不检查更新")
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rel, newer, err := checkForUpdate(ctx)
	if err != nil {
		if errors.Is(err, errRateLimited) {
			a.setStatus("检查更新失败：GitHub API 限额已用完，请稍后再试")
		} else {
			a.setStatus("检查更新失败：%v", err)
		}
		return
	}
	if !newer {
		if manual {
			a.setStatus("已是最新版本 %s", version.Get())
		}
		return
	}
	a.mu.Lock()
	dismissed := a.updateDismissed == rel.Tag
	a.mu.Unlock()
	if dismissed && !manual {
		return
	}
	a.promptUpdate(rel)
}

// promptUpdate shows the "new version" toast: 更新 starts the
// download, closing it (timeout or Escape) dismisses the tag
// for this session. Closing also fires when 更新 is clicked —
// harmless, the update is already running by then.
func (a *nativeApp) promptUpdate(rel *latestRelease) {
	tag := rel.Tag
	a.queueToast(ui.Toast{
		ID:          "update-available",
		Title:       fmt.Sprintf("发现新版本 %s", tag),
		Description: fmt.Sprintf("当前 %s，点击更新下载并重启", version.Get()),
		Action:      "更新",
		Timeout:     updatePromptTimeout,
		OnAction:    func() { go a.runUpdate(rel) },
		OnClose:     func() { a.noteUpdateDismissed(tag) },
	})
}

// runUpdate downloads, verifies, installs and restarts for rel.
// It runs in its own goroutine; every failure toasts and leaves
// the old install in place.
func (a *nativeApp) runUpdate(rel *latestRelease) {
	a.mu.Lock()
	if a.updateBusy {
		a.mu.Unlock()
		return
	}
	a.updateBusy = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.updateBusy = false
		a.mu.Unlock()
	}()

	exe, err := updateExecutablePath()
	if err != nil {
		a.setStatus("更新失败：无法确定安装位置：%v", err)
		return
	}
	// Canonicalize once, before the install renames anything:
	// a process launched from a .bak (left behind by the old
	// restart) reports the .bak path here, and every later use
	// — install dir, manual command, restart target — must
	// mean the real binary.
	exe = stripBakSuffix(exe)
	installDir := filepath.Dir(exe)
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		a.setStatus("当前平台不支持自动更新")
		return
	}
	// Pre-flight, before any download: a package-manager install
	// is refused outright, and the writable check decides the
	// route now — the user is told up front when admin rights
	// will be needed, not after waiting for a download.
	if owner := packageManagerOwner(filepath.Join(installDir, "sos-gui")); owner != "" {
		a.setStatus("检测到包管理器安装（%s），请用包管理器更新", owner)
		return
	}
	privileged := !updateDirWritable(installDir)
	if rel.TarballSize > 0 {
		if free, ferr := dirFreeBytes(os.TempDir()); ferr == nil && free >= 0 {
			if need := rel.TarballSize*2 + 16<<20; free < need {
				a.setStatus("更新失败：临时目录空间不足（需要约 %s）", formatBytes(need))
				return
			}
		}
	}
	staging, err := os.MkdirTemp("", "gos-update-*")
	if err != nil {
		a.setStatus("更新失败：无法创建临时目录：%v", err)
		return
	}
	keepStaging := false
	defer func() {
		if !keepStaging {
			os.RemoveAll(staging)
		}
	}()

	if privileged {
		a.setStatus("正在下载更新…（安装到 %s 需要管理员权限）", installDir)
	} else {
		a.setStatus("正在下载更新…")
	}
	tarPath, sumPath, err := downloadRelease(context.Background(), rel, staging, func(done, total int64) {
		if total > 0 {
			a.setStatus("正在下载更新… %d%%", done*100/total)
		}
	})
	if err != nil {
		a.setStatus("下载更新失败：%v", err)
		return
	}
	if err := verifyChecksums(tarPath, sumPath); err != nil {
		a.setStatus("更新校验失败：%v", err)
		return
	}
	newDir := filepath.Join(staging, "new")
	if err := extractBinaries(tarPath, newDir); err != nil {
		a.setStatus("更新解压失败：%v", err)
		return
	}
	if err := updateVerifyBinary(filepath.Join(newDir, "sos-gui"), rel.Tag); err != nil {
		a.setStatus("更新校验失败：%v", err)
		return
	}

	if privileged {
		if err := updateRunPrivileged(installDir, tarPath, sumPath, rel.Tag); err != nil {
			// The staged package is what the manual command
			// needs, so it stays on disk.
			keepStaging = true
			manual := manualUpdateCommand(exe, installDir, tarPath, sumPath, rel.Tag)
			var missing *pkexecMissingError
			if errors.As(err, &missing) {
				a.queueToast(ui.Toast{ID: "update-manual", Title: "未找到 pkexec，无法自动安装", Description: "请在终端运行：" + manual, Type: "error", Timeout: 60 * time.Second})
			} else {
				a.queueToast(ui.Toast{ID: "update-manual", Title: "特权安装失败", Description: err.Error() + "。可手动运行：" + manual, Type: "error", Timeout: 60 * time.Second})
			}
			return
		}
	} else {
		if err := installBinaries(installDir, newDir); err != nil {
			a.setStatus("更新安装失败：%v", err)
			return
		}
		if err := updateVerifyBinary(filepath.Join(installDir, "sos-gui"), rel.Tag); err != nil {
			restoreBackups(installDir)
			a.setStatus("更新校验失败，已恢复旧版：%v", err)
			return
		}
	}

	// Installed: show the restart note, let one frame render
	// it, then shut down cleanly and re-exec the new binary.
	// The embedded server is in-process, so it restarts with
	// the GUI; a standalone systemd server is untouched.
	// shutdown touches view signals, so it runs on the UI
	// thread — the background goroutine only waits for the
	// note to show, then hands the restart over.
	// The restart target is the exe path captured before the
	// install, not a fresh os.Executable(): the backup renamed
	// the running binary to .bak, and on Linux a fresh lookup
	// after that returns the .bak path — the old binary.
	a.queueToast(statusToastWithID(statusProgressToastID, "更新完成，正在重启…"))
	time.Sleep(900 * time.Millisecond)
	os.RemoveAll(staging)
	a.runOnUI(func() {
		a.shutdown()
		if err := updateReexec(exe); err != nil {
			a.setStatus("更新已安装，重启失败：%v，请手动重启应用", err)
		}
	})
}

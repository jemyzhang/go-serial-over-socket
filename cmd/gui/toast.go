package main

import (
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Status toasts: the bottom status line is gone (2026-12-09), so
// operational messages show as toasts below the toolbar,
// centered, instead. setStatus keeps its ~90 call sites and its wording;
// it only changes where the message goes: the text is queued
// (any goroutine) and shown by syncSignals on the UI thread.

const (
	// statusProgressToastID is the one shared slot for
	// in-progress toasts ("正在…"): a new progress message
	// updates the same toast in place, and its result
	// (replaceStaleStatus) updates that same toast, so a
	// connect never leaves a stale "正在连接…" beside its
	// "连接成功".
	statusProgressToastID = "status-progress"
	// statusErrorTimeout is how long an error toast stays:
	// longer than the framework default, so a later success
	// toast stacking above it cannot hide it before it is read.
	statusErrorTimeout = 8 * time.Second
)

// statusErrorMarkers classifies a status message as a failure /
// cannot-proceed note. "需要" is deliberately NOT one of them:
// "终端为空，无需保存" contains it as a substring but is not an
// error; the reconnect case is covered by "需要服务地址".
var statusErrorMarkers = []string{"失败", "错误", "无法", "请先", "异常", "超时", "未连接", "还没连上", "未知", "请重连", "需要服务地址", "请检查"}

// isStatusProgress reports whether msg is an in-progress note.
func isStatusProgress(msg string) bool {
	return strings.HasPrefix(msg, "正在") || strings.Contains(msg, "请稍候")
}

// isStatusError reports whether msg is a failure / cannot-proceed
// note (see statusErrorMarkers).
func isStatusError(msg string) bool {
	for _, m := range statusErrorMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// statusToast builds the toast for a status message: progress
// shares one slot (see statusProgressToastID), everything else
// is keyed by its own text, so repeating the same message
// refreshes the one showing instead of stacking duplicates.
func statusToast(msg string) ui.Toast {
	id := msg
	if isStatusProgress(msg) {
		id = statusProgressToastID
	}
	return statusToastWithID(id, msg)
}

// statusToastWithID is statusToast with an explicit ID: the
// result of an in-progress operation keeps the progress toast's
// ID so it updates in place.
func statusToastWithID(id, msg string) ui.Toast {
	t := ui.Toast{ID: id, Title: msg}
	if isStatusError(msg) {
		t.Type = "error"
		t.Timeout = statusErrorTimeout
	}
	return t
}

// toastViewport puts the window's toasts below the toolbar,
// centered: the toast layer is a full-window overlay, so the
// column holding them spans the window width (Left/Right 0),
// sits one gap below the toolbar (toolbarHeight), and centers
// its rows. Centered under the toolbar they cover neither the
// toolbar buttons nor the settings panel, which the old
// top-right spot did.
func toastViewport(v ui.Element) {
	v.Style(s.Position(s.Absolute), s.Top(toolbarHeight+12), s.Left(0), s.Right(0), s.Align(s.Center), s.Gap(8))
}

// toastRow renders one toast: the framework default row's look
// (dark pill, Danger for errors) — only the placement is ours,
// so a toast still reads as a toast.
func toastRow(t ui.ToastParts) {
	var errorLook s.Attr
	if t.Type == "error" {
		errorLook = s.Of(s.Background(s.Palette.Danger), s.TextColor(s.Palette.AccentText))
	}
	t.Root.Style(s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(12), s.Padding(8, 14), s.Radius(8), s.MaxWidth(480),
		s.Background(s.Palette.Inverse), s.TextColor(s.Palette.InverseText),
		s.Shadow(s.BoxShadow{Y: 4, Blur: 16, Color: s.RGBA(0, 0, 0, 0.2)}), errorLook)
	ui.Column().Style(s.Grow(1), s.Gap(2)).Children(func() {
		ui.Text(t.Title).Style(s.FontWeight(s.Medium))
		if t.Description != "" {
			ui.Text(t.Description).Style(s.Opacity(0.75))
		}
	})
	if t.Action != "" {
		t.ActionButton().Children(func() { ui.Text(t.Action) })
	}
}

package main

import (
	"runtime/debug"
	"testing"

	"github.com/jemyzhang/serial-over-socket-go/pkg/version"
)

// TestDisplayVersion checks the string shown in the About
// section: non-empty, and carrying a short commit whenever one is
// available — injected via -ldflags (release builds) or stamped by
// `go build` from a checkout (branch builds). `go test` binaries
// carry no vcs info, so the fallback path is covered through
// vcsCommit with fabricated settings instead.
func TestDisplayVersion(t *testing.T) {
	// Injected commit: a release build's -ldflags value.
	old := version.GitCommit
	version.GitCommit = "5715250992ea9a9535969fc379198eed65c0892a"
	defer func() { version.GitCommit = old }()
	if got := displayVersion(); got != "v1.0.0-5715250" {
		t.Fatalf("injected commit: got %q, want %q", got, "v1.0.0-5715250")
	}
}

func TestDisplayVersionNoCommit(t *testing.T) {
	// No injection and (under `go test`) no stamped vcs info: the
	// string degrades to the bare version, never empty.
	old := version.GitCommit
	version.GitCommit = "none"
	defer func() { version.GitCommit = old }()
	if got := displayVersion(); got == "" {
		t.Fatal("version string is empty")
	} else if got != "v1.0.0" {
		t.Fatalf("no commit source: got %q, want %q", got, "v1.0.0")
	}
}

func TestVCSCommit(t *testing.T) {
	rev, dirty := vcsCommit([]debug.BuildSetting{
		{Key: "vcs.revision", Value: "5715250992ea9a9535969fc379198eed65c0892a"},
		{Key: "vcs.time", Value: "2026-12-08T12:19:48Z"},
		{Key: "vcs.modified", Value: "false"},
	})
	if rev != "5715250992ea9a9535969fc379198eed65c0892a" || dirty {
		t.Fatalf("clean tree: rev %q dirty %v", rev, dirty)
	}
	rev, dirty = vcsCommit([]debug.BuildSetting{
		{Key: "vcs.revision", Value: "abc1234"},
		{Key: "vcs.modified", Value: "true"},
	})
	if rev != "abc1234" || !dirty {
		t.Fatalf("dirty tree: rev %q dirty %v", rev, dirty)
	}
	if rev, dirty := vcsCommit(nil); rev != "" || dirty {
		t.Fatalf("no settings: rev %q dirty %v", rev, dirty)
	}
}

func TestMyGoVersionFromDeps(t *testing.T) {
	got := mygoVersionFromDeps([]*debug.Module{
		{Path: "example.com/other", Version: "v1.2.3"},
		{Path: "github.com/egoist/mygo", Version: "v1.0.0-beta.8"},
	})
	if got != "v1.0.0-beta.8" {
		t.Fatalf("mygo dep: got %q, want %q", got, "v1.0.0-beta.8")
	}
	if got := mygoVersionFromDeps(nil); got != "" {
		t.Fatalf("no deps: got %q, want empty", got)
	}
}

func TestDisplayMyGoVersion(t *testing.T) {
	// The test binary's own build info carries the mygo
	// dependency, so this reads the real version, not the
	// fallback; either way it must be a non-empty version.
	if got := displayMyGoVersion(); got == "" || got[0] != 'v' {
		t.Fatalf("mygo version: got %q, want a v-prefixed version", got)
	}
}

//go:build linux

package main

import (
	"os"
	"syscall"
)

// reexecSelf replaces this process with the binary at the same
// path (possibly just updated), keeping argv and environment.
// The old image's fds are close-on-exec, so the embedded
// server's listener is released and the new process can bind
// the same port — no spawn-then-exit race.
func reexecSelf() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(exe, os.Args, os.Environ())
}

// dirFreeBytes reports the free bytes on the filesystem holding
// dir, or -1 when it cannot be told.
func dirFreeBytes(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return -1, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

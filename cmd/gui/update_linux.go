//go:build linux

package main

import (
	"os"
	"syscall"
)

// reexecSelf replaces this process with the binary at exe
// (possibly just updated), keeping argv and environment.
// The old image's fds are close-on-exec, so the embedded
// server's listener is released and the new process can bind
// the same port — no spawn-then-exit race.
// exe must be the path captured before the install renamed the
// running binary to .bak; a trailing .bak is still stripped
// defensively, so a caller that hands over a stale lookup
// re-execs the real binary instead of the backup.
func reexecSelf(exe string) error {
	return syscall.Exec(stripBakSuffix(exe), os.Args, os.Environ())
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

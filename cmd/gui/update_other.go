//go:build !linux

package main

import "errors"

// One-click update is Linux-only (the release ships one
// linux/amd64 tarball), so these are stubs that keep the other
// platforms compiling; the platform gate in checkUpdate never
// lets them run.
func reexecSelf(exe string) error { return errors.New("自动更新重启仅支持 Linux") }

func dirFreeBytes(dir string) (int64, error) { return -1, errors.New("未知") }

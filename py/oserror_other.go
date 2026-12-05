//go:build !windows

package py

import "syscall"

// windowsError is false off Windows, where a syscall.Errno is the C errno.
func windowsError(syscall.Errno) (winerror int64, msg string, ok bool) { return 0, "", false }

// errnoValue returns the C errno of e, which a syscall.Errno is on Unix.
func errnoValue(e syscall.Errno) (int64, bool) { return int64(e), true }

//go:build linux || darwin

package extshim

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// writeFile writes img to a file named name in a new directory under parent (os.TempDir if
// empty) and returns its path and a function that removes the directory.
//
// The loader opens the path after this returns, so whoever can replace the file or one of
// its directories in between chooses the code this process loads. The path is the
// parent's real path (no symbolic links), and every directory on it up to / must be owned
// by root or this process's user and not writable by other users, unless it is sticky
// (/tmp): another user can then neither rename nor replace anything on the path. The
// new directory is this user's and private (0700), and the file is created there, never
// opened through an existing name or link (O_EXCL|O_NOFOLLOW). This process's own user
// is trusted: it can change this process's memory anyway.
func writeFile(parent, name string, img []byte) (path string, remove func(), err error) {
	if parent == "" {
		parent = os.TempDir()
	}
	if parent, err = filepath.Abs(parent); err != nil {
		return "", nil, err
	}
	if parent, err = filepath.EvalSymlinks(parent); err != nil {
		return "", nil, err
	}
	euid := os.Geteuid()
	for p := parent; ; p = filepath.Dir(p) {
		if err := checkDir(p, euid, false); err != nil {
			return "", nil, err
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	dir, err := os.MkdirTemp(parent, "pythago-shim-")
	if err != nil {
		return "", nil, err
	}
	remove = func() { os.RemoveAll(dir) }
	defer func() {
		if err != nil {
			remove()
		}
	}()
	if err := checkDir(dir, euid, true); err != nil {
		return "", nil, err
	}
	path = filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o400)
	if err != nil {
		return "", nil, err
	}
	if _, err := f.Write(img); err != nil {
		f.Close()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		return "", nil, err
	}
	return path, remove, nil
}

// checkDir checks the directory at path as writeFile requires: own (the new directory)
// means owned by euid and closed to everyone else.
func checkDir(path string, euid int, own bool) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("extshim: %s: no owner or mode to check", path)
	}
	if problem := dirProblem(st.Uid, uint32(st.Mode), euid, own); problem != "" {
		return fmt.Errorf("extshim: %s %s, so another user could replace the shim before it is loaded", path, problem)
	}
	return nil
}

// dirProblem says what makes a directory with this owner and mode (st_mode bits) unsafe
// to hold the shim, or returns "".
func dirProblem(uid, mode uint32, euid int, own bool) string {
	const ifmt, ifdir, isvtx = 0o170000, 0o040000, 0o1000
	switch {
	case mode&ifmt != ifdir:
		return "is not a directory"
	case own && int64(uid) != int64(euid):
		return fmt.Sprintf("is owned by uid %d, not this process's user (uid %d)", uid, euid)
	case own && mode&0o077 != 0:
		return fmt.Sprintf("is open to other users (mode %#o)", mode&0o7777)
	case uid != 0 && int64(uid) != int64(euid):
		return fmt.Sprintf("is owned by uid %d, neither root nor this process's user (uid %d)", uid, euid)
	case mode&0o022 != 0 && mode&isvtx == 0:
		return fmt.Sprintf("is writable by other users and not sticky (mode %#o)", mode&0o7777)
	}
	return ""
}

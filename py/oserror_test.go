package py_test

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/moriyoshi/pythago/py"
)

// osErrorFields is a Python expression describing the exception e: its type and
// OSError's attributes, and str(e).
const osErrorFields = "(type(e).__name__, e.errno, e.strerror, e.filename, e.filename2, getattr(e, 'winerror', None), str(e))"

// describeOSError returns osErrorFields of the exception err holds.
func describeOSError(t *testing.T, err error) string {
	t.Helper()
	pe := pyErr(t, err)
	e := pe.Exception()
	defer e.Close()
	setMain(t, "e", e)
	return evalRepr(t, osErrorFields)
}

func evalRepr(t *testing.T, expr string) string {
	t.Helper()
	o := evalObj(t, "repr("+expr+")")
	defer o.Close()
	s, err := o.GoString()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// stockOSError runs src, which must raise OSError, and returns osErrorFields of it.
func stockOSError(t *testing.T, src string) string {
	t.Helper()
	if err := py.Exec("try:\n    " + src + "\nexcept OSError as exc:\n    e = exc\nelse:\n    raise AssertionError('no OSError')\n"); err != nil {
		t.Fatal(err)
	}
	return evalRepr(t, osErrorFields)
}

// OSError gives a Go error from the os package the OSError Python's own call would
// raise: the subclass for its errno, errno, strerror, the file names, and str().
func TestOSErrorStock(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	do(t, func() error {
		setMain(t, "missing", missing)
		setMain(t, "file", file)
		for _, c := range []struct {
			name  string
			goErr func() error
			stock string // the Python call that fails the same way
			typ   string
		}{
			{"stat", func() error { _, err := os.Stat(missing); return err }, "__import__('os').stat(missing)", "FileNotFoundError"},
			{"mkdir", func() error { return os.Mkdir(file, 0o755) }, "__import__('os').mkdir(file)", "FileExistsError"},
			{"rename", func() error { return os.Rename(missing, file) }, "__import__('os').rename(missing, file)", "FileNotFoundError"},
			{"listdir", func() error { _, err := os.ReadDir(file); return err }, "__import__('os').listdir(file)", "NotADirectoryError"},
		} {
			if runtime.GOOS == "windows" && c.name == "listdir" {
				continue // Go opens the directory, Python lists it: different calls fail
			}
			err := c.goErr()
			if err == nil {
				t.Fatalf("%s: no Go error", c.name)
			}
			got := describeOSError(t, py.OSError(err))
			want := stockOSError(t, c.stock)
			if got != want {
				t.Errorf("%s (%v):\n got %s\nwant %s", c.name, err, got, want)
			}
			if got[:len(c.typ)+2] != "('"+c.typ {
				t.Errorf("%s: %s, want %s", c.name, got, c.typ)
			}
		}
		return nil
	})
}

// OSError on Unix: errno is the C errno and the subclass is Python's for it, also for
// errors from package net; permission errors are PermissionError.
func TestOSErrorErrno(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix errno values")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o755)
	_, permErr := os.Open(filepath.Join(locked, "x"))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	_, refused := net.Dial("tcp", addr)
	do(t, func() error {
		if permErr != nil { // nil when running as root
			setMain(t, "path", filepath.Join(locked, "x"))
			got, want := describeOSError(t, py.OSError(permErr)), stockOSError(t, "open(path)")
			if got != want {
				t.Errorf("permission:\n got %s\nwant %s", got, want)
			}
		}
		if refused == nil {
			t.Fatal("connect succeeded")
		}
		got := describeOSError(t, py.OSError(refused))
		want := evalRepr(t, "('ConnectionRefusedError', __import__('errno').ECONNREFUSED, __import__('os').strerror(__import__('errno').ECONNREFUSED), None, None, None, '[Errno %d] %s' % (__import__('errno').ECONNREFUSED, __import__('os').strerror(__import__('errno').ECONNREFUSED)))")
		if got != want {
			t.Errorf("connection refused (%v):\n got %s\nwant %s", refused, got, want)
		}
		return nil
	})
}

// Without a syscall.Errno, io/fs and os sentinel errors map to their errno, by name in
// Python's errno module; other errors become a plain OSError; a Python exception is
// returned as it is, and nil as nil.
func TestOSErrorSentinels(t *testing.T) {
	_, mapErr := fstest.MapFS{}.Open("absent.txt")
	do(t, func() error {
		for _, c := range []struct {
			name string
			err  error
			want string // a Python expression for osErrorFields
		}{
			{"fs.FS", mapErr, "('FileNotFoundError', errno.ENOENT, os.strerror(errno.ENOENT), 'absent.txt', None, None, '[Errno %d] %s: %r' % (errno.ENOENT, os.strerror(errno.ENOENT), 'absent.txt'))"},
			{"ErrExist", fs.ErrExist, "('FileExistsError', errno.EEXIST, os.strerror(errno.EEXIST), None, None, None, '[Errno %d] %s' % (errno.EEXIST, os.strerror(errno.EEXIST)))"},
			{"ErrPermission", &fs.PathError{Op: "open", Path: "p", Err: fs.ErrPermission}, "('PermissionError', errno.EACCES, os.strerror(errno.EACCES), 'p', None, None, '[Errno %d] %s: %r' % (errno.EACCES, os.strerror(errno.EACCES), 'p'))"},
			{"ErrDeadlineExceeded", os.ErrDeadlineExceeded, "('TimeoutError', errno.ETIMEDOUT, os.strerror(errno.ETIMEDOUT), None, None, None, '[Errno %d] %s' % (errno.ETIMEDOUT, os.strerror(errno.ETIMEDOUT)))"},
			{"LinkError", &os.LinkError{Op: "link", Old: "a", New: "b", Err: fs.ErrExist}, "('FileExistsError', errno.EEXIST, os.strerror(errno.EEXIST), 'a', 'b', None, '[Errno %d] %s: %r -> %r' % (errno.EEXIST, os.strerror(errno.EEXIST), 'a', 'b'))"},
			{"other", errors.New("not an OS error"), "('OSError', None, None, None, None, None, 'not an OS error')"},
		} {
			if err := py.Exec("import errno, os"); err != nil {
				return err
			}
			if got, want := describeOSError(t, py.OSError(c.err)), evalRepr(t, c.want); got != want {
				t.Errorf("%s (%v):\n got %s\nwant %s", c.name, c.err, got, want)
			}
		}
		if py.OSError(nil) != nil {
			t.Error("OSError(nil) is not nil")
		}
		_, err := py.Eval("1/0")
		if got := py.OSError(err); got != err {
			t.Errorf("OSError of a Python exception: %v, want it unchanged", got)
		}
		return nil
	})
}

// An OSError returned from a Func raises the OSError subclass in Python.
func TestOSErrorFromFunc(t *testing.T) {
	dir := t.TempDir()
	do(t, func() error {
		f, err := py.NewFunc("go_stat", func(args []*py.Object, _ py.Kwargs) (any, error) {
			p, err := args[0].GoString()
			if err != nil {
				return nil, err
			}
			_, err = os.Stat(p)
			return nil, py.OSError(err)
		})
		if err != nil {
			return err
		}
		defer f.Close()
		setMain(t, "go_stat", f)
		setMain(t, "path", filepath.Join(dir, "nothing"))
		return py.Exec(`
import os
try:
    go_stat(path)
except FileNotFoundError as e:
    try:
        os.stat(path)
    except FileNotFoundError as s:
        assert (e.errno, e.strerror, e.filename, str(e)) == (s.errno, s.strerror, s.filename, str(s)), (e, s)
else:
    raise AssertionError("no FileNotFoundError")
`)
	})
}

// A syscall.Errno with no Windows error code behind it (on Windows, one of Go's invented
// values) maps to the OSError subclass for the errno of the same name.
func TestOSErrorErrnoNames(t *testing.T) {
	do(t, func() error {
		if err := py.Exec("import errno, os"); err != nil {
			return err
		}
		for _, c := range []struct {
			err  syscall.Errno
			name string
			typ  string
		}{
			{syscall.EINTR, "EINTR", "InterruptedError"},
			{syscall.EPIPE, "EPIPE", "BrokenPipeError"},
			{syscall.ECHILD, "ECHILD", "ChildProcessError"},
			{syscall.EAGAIN, "EAGAIN", "BlockingIOError"},
		} {
			want := evalRepr(t, fmt.Sprintf("(%q, errno.%s, os.strerror(errno.%[2]s), None, None, None, '[Errno %%d] %%s' %% (errno.%[2]s, os.strerror(errno.%[2]s)))", c.typ, c.name))
			if got := describeOSError(t, py.OSError(os.NewSyscallError("call", c.err))); got != want {
				t.Errorf("%s:\n got %s\nwant %s", c.name, got, want)
			}
		}
		return nil
	})
}

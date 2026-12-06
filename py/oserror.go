package py

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// OSError returns the error that raises err in Python as the OSError that Python's own
// call would have raised: the subclass for its errno (FileNotFoundError for ENOENT,
// PermissionError for EACCES and EPERM, ConnectionRefusedError, TimeoutError, ...), with
// errno, strerror, and filename and filename2 from an [*fs.PathError] or [*os.LinkError]
// in err's chain. It is an [*Error], as [NewError] makes one; a nil err returns nil, and
// an err that already holds a Python exception (an *Error in its chain) is returned as it
// is.
//
// The errno is that of the [syscall.Errno] in err's chain: on Unix it is the C errno,
// and strerror is os.strerror's text for it, as in Python. On Windows a Windows error
// code (ERROR_*, WSAE*) is passed as winerror, from which Python derives errno as it does
// for its own calls, with the system's message for the code; one of Go's invented errno
// values (syscall.EINTR, ...) maps by name to Python's errno module. Without an Errno,
// fs.ErrNotExist, fs.ErrExist, fs.ErrPermission, fs.ErrInvalid, fs.ErrClosed and
// os.ErrDeadlineExceeded map to ENOENT, EEXIST, EACCES, EINVAL, EBADF and ETIMEDOUT (an
// fs.FS such as embed.FS reports a missing file so); any other error becomes
// OSError(err.Error()), with no errno.
func OSError(err error) error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) {
		return err
	}
	var filename, filename2 any // nil is None
	var le *os.LinkError
	var pathErr *fs.PathError
	if errors.As(err, &le) {
		filename, filename2 = le.Old, le.New
	} else if errors.As(err, &pathErr) {
		filename = pathErr.Path
	}
	cls := borrow(cExcOSError)
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		if winerror, msg, ok := windowsError(errno); ok {
			// OSError(errno, strerror, filename, winerror[, filename2]): errno is ignored
			// when winerror is an int.
			if filename2 != nil {
				return NewError(cls, nil, msg, filename, winerror, filename2)
			}
			return NewError(cls, nil, msg, filename, winerror)
		}
		if n, ok := errnoValue(errno); ok {
			return newOSError(cls, n, filename, filename2)
		}
	}
	for _, s := range sentinelErrnos {
		if errors.Is(err, s.err) {
			n, e := errnoByName(s.name)
			if e != nil {
				return e
			}
			return newOSError(cls, n, filename, filename2)
		}
	}
	return NewError(cls, err.Error())
}

// sentinelErrnos maps the errors package os and io/fs report without a syscall.Errno to
// the names of their errno values in Python's errno module.
var sentinelErrnos = []struct {
	err  error
	name string
}{
	{fs.ErrNotExist, "ENOENT"},
	{fs.ErrExist, "EEXIST"},
	{fs.ErrPermission, "EACCES"},
	{fs.ErrInvalid, "EINVAL"},
	{fs.ErrClosed, "EBADF"},
	{os.ErrDeadlineExceeded, "ETIMEDOUT"},
}

// newOSError returns the error that raises OSError(n, os.strerror(n)[, filename]), which
// Python turns into the subclass for errno n, with filename2 set afterwards: passed as
// OSError's fifth argument it needs a fourth, winerror, which on Windows, even None,
// makes str() read "[WinError None] ...".
func newOSError(cls *Object, n int64, filename, filename2 any) error {
	msg, err := strerror(n)
	if err != nil {
		return err
	}
	args := []any{n, msg, filename}
	if filename == nil && filename2 == nil {
		args = args[:2]
	}
	p, err := callValues(cls.p, args, 0)
	if err != nil {
		return err
	}
	if p == 0 {
		return fetchError()
	}
	if filename2 != nil {
		if err := borrow(p).SetAttr("filename2", filename2); err != nil {
			decRef(p)
			return err
		}
	}
	return raiseObject(p)
}

// strerror returns Python's os.strerror(n).
func strerror(n int64) (string, error) {
	m, err := Import("os")
	if err != nil {
		return "", err
	}
	defer m.Close()
	f, err := m.Attr("strerror")
	if err != nil {
		return "", err
	}
	defer f.Close()
	r, err := f.CallArgs(Int(n))
	if err != nil {
		return "", err
	}
	defer r.Close()
	return r.GoString()
}

// errnoByName returns errno.<name> from Python's errno module.
func errnoByName(name string) (int64, error) {
	m, err := Import("errno")
	if err != nil {
		return 0, err
	}
	defer m.Close()
	v, err := m.Attr(name)
	if err != nil {
		return 0, err
	}
	defer v.Close()
	return v.Int64()
}

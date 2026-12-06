package py

import (
	"fmt"
	"syscall"
	"unicode/utf16"
)

// windowsError returns e as OSError's winerror, with the system's message for it, if it
// is a Windows error code (ERROR_*, WSAE*; syscall.ENOENT and ENOTDIR are
// ERROR_FILE_NOT_FOUND and ERROR_PATH_NOT_FOUND), rather than one of the errno values Go
// invents from APPLICATION_ERROR up. Python derives errno, and so the OSError subclass,
// from winerror (winerror_to_errno).
func windowsError(e syscall.Errno) (winerror int64, msg string, ok bool) {
	if e >= syscall.APPLICATION_ERROR {
		return 0, "", false
	}
	return int64(e), systemMessage(e), true
}

// systemMessage returns the system's message for e as CPython's
// PyErr_SetExcFromWindowsErr gets it: FormatMessageW in the user's language
// (MAKELANGID(LANG_NEUTRAL, SUBLANG_DEFAULT); Go's Errno.Error asks for US English),
// without trailing white space, control characters and periods, or "Windows Error 0x%x"
// if the system has none.
func systemMessage(e syscall.Errno) string {
	const (
		flags        = syscall.FORMAT_MESSAGE_FROM_SYSTEM | syscall.FORMAT_MESSAGE_IGNORE_INSERTS
		userLanguage = 0x0400 // MAKELANGID(LANG_NEUTRAL, SUBLANG_DEFAULT)
	)
	for size := 512; size <= 1<<16; size *= 4 {
		buf := make([]uint16, size)
		n, err := syscall.FormatMessage(flags, 0, uint32(e), userLanguage, buf, nil)
		if err == syscall.ERROR_INSUFFICIENT_BUFFER {
			continue
		}
		if err != nil || n == 0 {
			break
		}
		for n > 0 && (buf[n-1] <= ' ' || buf[n-1] == '.') {
			n--
		}
		return string(utf16.Decode(buf[:n]))
	}
	return fmt.Sprintf("Windows Error 0x%x", uint32(e))
}

// errnoValue returns the value in Python's errno module of the errno Go invented for e
// (syscall.EINTR, ...), by name; false for a name it does not know or errno lacks.
func errnoValue(e syscall.Errno) (int64, bool) {
	name, ok := inventedErrnos[e]
	if !ok {
		return 0, false
	}
	n, err := errnoByName(name)
	return n, err == nil
}

// inventedErrnos names the errno values Go invents on Windows for which Python has an
// OSError subclass, and other common ones.
var inventedErrnos = map[syscall.Errno]string{
	syscall.EAGAIN:        "EAGAIN",
	syscall.EALREADY:      "EALREADY",
	syscall.EINPROGRESS:   "EINPROGRESS",
	syscall.EWOULDBLOCK:   "EWOULDBLOCK",
	syscall.EPIPE:         "EPIPE",
	syscall.ESHUTDOWN:     "ESHUTDOWN",
	syscall.ECHILD:        "ECHILD",
	syscall.ECONNABORTED:  "ECONNABORTED",
	syscall.ECONNREFUSED:  "ECONNREFUSED",
	syscall.ECONNRESET:    "ECONNRESET",
	syscall.EEXIST:        "EEXIST",
	syscall.EISDIR:        "EISDIR",
	syscall.EINTR:         "EINTR",
	syscall.EACCES:        "EACCES",
	syscall.EPERM:         "EPERM",
	syscall.ESRCH:         "ESRCH",
	syscall.ETIMEDOUT:     "ETIMEDOUT",
	syscall.EINVAL:        "EINVAL",
	syscall.EBADF:         "EBADF",
	syscall.ENOSPC:        "ENOSPC",
	syscall.ENOTEMPTY:     "ENOTEMPTY",
	syscall.EROFS:         "EROFS",
	syscall.EMFILE:        "EMFILE",
	syscall.ENFILE:        "ENFILE",
	syscall.ENAMETOOLONG:  "ENAMETOOLONG",
	syscall.EXDEV:         "EXDEV",
	syscall.ENOSYS:        "ENOSYS",
	syscall.ENOTSUP:       "ENOTSUP",
	syscall.EOPNOTSUPP:    "EOPNOTSUPP",
	syscall.EBUSY:         "EBUSY",
	syscall.EIO:           "EIO",
	syscall.ENOMEM:        "ENOMEM",
	syscall.EFBIG:         "EFBIG",
	syscall.ESPIPE:        "ESPIPE",
	syscall.EMLINK:        "EMLINK",
	syscall.ELOOP:         "ELOOP",
	syscall.EADDRINUSE:    "EADDRINUSE",
	syscall.EADDRNOTAVAIL: "EADDRNOTAVAIL",
	syscall.ENETUNREACH:   "ENETUNREACH",
	syscall.EHOSTUNREACH:  "EHOSTUNREACH",
	syscall.ENOTCONN:      "ENOTCONN",
	syscall.ENOTSOCK:      "ENOTSOCK",
	syscall.EAFNOSUPPORT:  "EAFNOSUPPORT",
	syscall.EDEADLK:       "EDEADLK",
	syscall.ERANGE:        "ERANGE",
	syscall.EDOM:          "EDOM",
	syscall.E2BIG:         "E2BIG",
	syscall.ENOEXEC:       "ENOEXEC",
	syscall.ENXIO:         "ENXIO",
	syscall.ENODEV:        "ENODEV",
	syscall.ETXTBSY:       "ETXTBSY",
}

package py

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unsafe"
)

// Error is a Python exception.
type Error struct {
	Type      string // the exception's type, qualified by its module unless builtin
	Message   string // str(exception)
	Traceback string // the traceback as Python prints it
	exc       *Object
	fresh     bool   // made by NewError, Raise or OSError: raise sets it as Python's raise statement does
	exit      int    // SystemExit's status
	isExit    bool   // the exception is a SystemExit, or of a subclass
	exitPrint bool   // python prints exitMsg on exit
	exitMsg   string // str(code), or str(exception) when it has no code
}

// SystemExit reports whether the exception is a SystemExit (sys.exit()), or of a
// subclass, and the exit status Python would use: 0 for a None code, the integer code
// (-1 for one outside int64), or 1 for any other value, which python prints to stderr
// ([Run] does too).
func (e *Error) SystemExit() (status int, ok bool) { return e.exit, e.isExit }

func (e *Error) Error() string {
	if e.Message == "" {
		return e.Type
	}
	return e.Type + ": " + e.Message
}

// Exception returns a new reference to the exception object.
func (e *Error) Exception() *Object { return e.exc.NewRef() }

// Matches reports whether the exception is an instance of typ, an exception class or a
// tuple of them (recursively), as an except clause naming typ would catch it: subclasses
// match. It is false for an Error that holds no exception (one not made by package py).
// Like Object methods, it must be called inside Do or a Go function called from Python.
func (e *Error) Matches(typ *Object) bool {
	if e == nil || e.exc == nil || e.exc.p == 0 || typ == nil {
		return false
	}
	typ.live()
	return call2(cErrGivenExceptionMatches, e.exc.p, typ.p) != 0
}

// fetchError takes the raised exception, clearing Python's error indicator. Its
// lookups hold raw references, released as soon as they are read (an owned *Object
// costs 3 allocations: the Object and its cleanup), and pass their names as constant C
// strings.
func fetchError() error {
	p := call0(cErrGetRaised)
	if p == 0 {
		return errors.New("py: C API call failed without setting an exception")
	}
	e := &Error{exc: own(p)}
	e.describe(p)
	e.Traceback = formatException(p)
	return e
}

// describe sets e's Type, Message and SystemExit status from the exception p.
func (e *Error) describe(p uintptr) {
	if cls := quiet(call2(cObjectGetAttrString, p, cname("__class__\x00"))); cls != 0 {
		e.Type = quietStr(call2(cObjectGetAttrString, cls, cname("__qualname__\x00")))
		if mod := quiet(call2(cObjectGetAttrString, cls, cname("__module__\x00"))); mod != 0 {
			if m := utf8View(mod); len(m) > 0 && string(m) != "builtins" {
				e.Type = string(m) + "." + e.Type
			}
			decRef(mod)
		}
		decRef(cls)
	}
	e.Message = quietStr(call1(cObjectStr, p))
	if call2(cErrGivenExceptionMatches, p, cExcSystemExit) != 0 {
		e.setExit(p)
	}
}

// setExit sets the status python's command line exits with for the SystemExit p, and
// what it prints first (as _Py_HandleSystemExit does): 0 for a None code, an int code
// (-1 for one that does not fit), else 1 after printing str(code), or str(p) if code
// cannot be read.
func (e *Error) setExit(p uintptr) {
	e.isExit, e.exit = true, 1
	code := quiet(call2(cObjectGetAttrString, p, cname("code\x00")))
	if code == 0 {
		e.exitPrint, e.exitMsg = true, e.Message
		return
	}
	switch int32(call1(cPyKind, code)) {
	case kindNone:
		e.exit = 0
	case kindInt, kindBool:
		if n, overflow := longAsInt64(code); overflow || n == -1 && call0(cErrOccurred) != 0 {
			call0(cErrClear)
			e.exit = -1
		} else {
			e.exit = int(n)
		}
	default: // sys.exit("message")
		e.exitPrint, e.exitMsg = true, quietStr(call1(cObjectStr, code))
	}
	decRef(code)
}

// formatException is "".join(traceback.format_exception(exc)), or "" if that fails
// (best effort, as for quiet). The lines are read where they are, not decoded into
// strings first.
func formatException(exc uintptr) string {
	tb := quiet(call1(cImportImportModule, cname("traceback\x00")))
	if tb == 0 {
		return ""
	}
	defer decRef(tb)
	f := quiet(call2(cObjectGetAttrString, tb, cname("format_exception\x00")))
	if f == 0 {
		return ""
	}
	defer decRef(f)
	cell := getOutCell() // its p is the one-argument vector: a local would escape
	cell.p = exc
	lines := quiet(call4(cObjectVectorcallDict, f, uintptr(unsafe.Pointer(&cell.p)), 1, 0))
	putOutCell(cell)
	if lines == 0 {
		return ""
	}
	defer decRef(lines)
	n := int(int64(call1(cListSize, lines)))
	if n < 0 { // not a list
		call0(cErrClear)
		return ""
	}
	var b strings.Builder
	for i := range n {
		if l := quiet(call2(cListGetItemRef, lines, uintptr(i))); l != 0 {
			b.Write(utf8View(l)) // copied before l is released
			decRef(l)
		}
	}
	return b.String()
}

// cname is the address of s, a NUL-terminated constant, as a C string: static data,
// where callStr0 and callStr1 copy a name into a new C string on every call.
func cname(s string) uintptr { return uintptr(unsafe.Pointer(unsafe.StringData(s))) }

// quiet returns p, a new reference, clearing the error when p is NULL; for best-effort
// lookups while building an Error.
func quiet(p uintptr) uintptr {
	if p == 0 {
		call0(cErrClear)
	}
	return p
}

// quietStr is the str p (a new reference, which it releases) as a Go string, or "" if p
// is NULL or not a str, clearing the error.
func quietStr(p uintptr) string {
	if quiet(p) == 0 {
		return ""
	}
	s := string(utf8View(p))
	decRef(p)
	return s
}

// utf8View is the UTF-8 form of the str p, which p owns: valid while p lives. It is nil,
// with the error cleared, if p is not a str or has no UTF-8 form.
func utf8View(p uintptr) []byte {
	cell := getOutCell() // a local would escape on every call
	s := call2(cUnicodeAsUTF8AndSize, p, uintptr(unsafe.Pointer(&cell.n)))
	n := cell.n
	putOutCell(cell)
	if s == 0 {
		call0(cErrClear)
		return nil
	}
	return unsafe.Slice((*byte)(cptr(s)), n)
}

// raise sets err as the current Python exception: a Python exception is re-raised, any
// other error becomes RuntimeError. An exception that passed through Go (an Error from a
// failed call) propagates unchanged, as through a Python frame; one made by NewError,
// Raise or OSError is raised as Python's raise statement raises it, PyErr_SetObject
// setting its __context__ to the exception being handled, if any, as PyErr_SetString
// does for the RuntimeError.
func raise(err error) {
	var pe *Error
	if errors.As(err, &pe) && pe.exc != nil && pe.exc.p != 0 {
		if pe.fresh {
			typ := call1(cObjectType, pe.exc.p)
			call2(cErrSetObject, typ, pe.exc.p)
			decRef(typ)
			return
		}
		incRef(pe.exc.p)
		call1(cErrSetRaised, pe.exc.p) // steals
		return
	}
	p := cString(err.Error())
	call2(cErrSetString, cExcRuntimeError, uintptr(unsafe.Pointer(p)))
	runtime.KeepAlive(p)
}

func panicError(v any) error { return fmt.Errorf("py: Go function panicked: %v", v) }

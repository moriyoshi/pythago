package py

import (
	"fmt"
	"runtime"
	"unsafe"
)

// Builtin returns builtins.name: a builtin function, type or constant, such as an
// exception class to pass to [NewError] or [Error.Matches] (Builtin("KeyError")). A name
// that builtins lacks is an AttributeError.
func Builtin(name string) (*Object, error) {
	m := call1(cImportAddModuleRef, cname("builtins\x00"))
	if m == 0 {
		return nil, fetchError()
	}
	defer decRef(m)
	return result(callStr1(cObjectGetAttrString, m, name))
}

// NewError returns the error that raises typ(*args) in Python, as Python's raise
// statement would: returned from a [Func], it raises that exception, with its
// __context__ set to the exception being handled, if any. The arguments are converted
// with [From]. It is an [*Error] (whose Traceback is empty: the exception has not been
// raised yet), unless typ(*args) fails: then it is that failure, a TypeError if the result
// is not an exception (as in Python), or a conversion error.
func NewError(typ *Object, args ...any) error {
	typ.live()
	p, err := callValues(typ.p, args, 0)
	if err != nil {
		return err
	}
	if p == 0 {
		return fetchError()
	}
	return raiseObject(p)
}

// Raise returns the error that raises exc in Python, as the statement raise exc does: exc
// is an exception, or an exception class, which is called with no arguments. Returned
// from a [Func], it raises the exception, with its __context__ set to the exception being
// handled, if any; an exception caught earlier keeps its traceback, which grows from
// there. Anything else is a TypeError, as in Python. The error is an [*Error]; Raise
// takes a new reference to exc.
func Raise(exc *Object) error {
	exc.live()
	incRef(exc.p)
	return raiseObject(exc.p)
}

// Python's type flags (object.h).
const (
	tpflagsBaseExcSubclass = 1 << 30
	tpflagsTypeSubclass    = 1 << 31
)

// typeFlags returns the flags of the type of p (PyType_GetFlags of Py_TYPE(p)), or of p
// itself if self. The flags fit in 32 bits, the width of C's unsigned long on Windows.
func typeFlags(p uintptr, self bool) uint32 {
	if self {
		return uint32(call1(cTypeGetFlags, p))
	}
	t := call1(cObjectType, p)
	f := uint32(call1(cTypeGetFlags, t))
	decRef(t)
	return f
}

// raiseObject turns exc, a new reference it takes, into the error that raises it, as
// ceval's do_raise does: an exception class is called with no arguments and must return
// an instance; anything but an exception instance becomes a TypeError, with do_raise's
// messages.
func raiseObject(exc uintptr) error {
	f := typeFlags(exc, false)
	if f&tpflagsTypeSubclass != 0 && typeFlags(exc, true)&tpflagsBaseExcSubclass != 0 { // an exception class
		cls := exc
		defer decRef(cls)
		exc = call4(cObjectVectorcallDict, cls, 0, 0, 0) // cls()
		if exc == 0 {
			return fetchError()
		}
		if typeFlags(exc, false)&tpflagsBaseExcSubclass == 0 {
			t := own(call1(cObjectType, exc))
			defer t.Close()
			decRef(exc)
			c, _ := borrow(cls).Repr()
			r, _ := t.Repr()
			return typeError(fmt.Sprintf("calling %s should have returned an instance of BaseException, not %s", c, r))
		}
		f = tpflagsBaseExcSubclass
	}
	if f&tpflagsBaseExcSubclass == 0 {
		decRef(exc)
		return typeError("exceptions must derive from BaseException")
	}
	e := &Error{exc: own(exc), fresh: true}
	e.describe(exc)
	return e
}

// typeError returns the error that raises TypeError(msg).
func typeError(msg string) error { return NewError(borrow(cExcTypeError), msg) }

// NewException returns a new exception class, as PyErr_NewException makes one: name is
// "module.Class" (the module goes to __module__), base is the base class, or a tuple of
// them, nil meaning Exception. Raise it with [NewError] or [Raise], match it with
// [Error.Matches]; to let Python code import it, set it as a module attribute.
func NewException(name string, base *Object) (*Object, error) {
	var b uintptr
	if base != nil {
		base.live()
		b = base.p
	}
	s := cString(name)
	p := call3(cErrNewException, uintptr(unsafe.Pointer(s)), b, 0)
	runtime.KeepAlive(s)
	return result(p)
}

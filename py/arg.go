package py

import (
	"math"
	"runtime"
	"unsafe"
)

// An Arg is an argument of [Object.CallArgs]: a Go value with its kind, built by [Int],
// [Float], [Bool], [Str], [Bytes], [Obj] or [Any]. The call converts it as [From]
// converts the same value, but an Arg holds it without an interface: as an argument of
// [Object.Call], an int64 outside 0 to 255, a float64, a string or a []byte is boxed,
// one allocation each, where an Arg costs none. The zero Arg is None.
//
// An Arg of [Str] or [Bytes] refers to the string or slice, which the call copies into
// the new object: changing the slice before the call changes the argument, and nothing
// Python keeps refers to it afterwards.
type Arg struct {
	kind argKind
	n    uint64         // Bool, Int: the value; Float: its bits; Str, Bytes: the length
	p    unsafe.Pointer // Str, Bytes: the data; Obj: the *Object
	x    any            // Any: the value
}

type argKind uint8

const (
	argNone argKind = iota
	argBool
	argInt
	argFloat
	argStr
	argBytes
	argObj
	argAny
)

// Int is n, a Python int.
func Int(n int64) Arg { return Arg{kind: argInt, n: uint64(n)} }

// Float is f, a Python float.
func Float(f float64) Arg { return Arg{kind: argFloat, n: math.Float64bits(f)} }

// Bool is b, a Python bool.
func Bool(b bool) Arg {
	a := Arg{kind: argBool}
	if b {
		a.n = 1
	}
	return a
}

// Str is a Python str of s, which is UTF-8: invalid UTF-8 fails the call with
// UnicodeDecodeError, as with Call.
func Str(s string) Arg {
	return Arg{kind: argStr, n: uint64(len(s)), p: unsafe.Pointer(unsafe.StringData(s))}
}

// Bytes is a Python bytes object of b's contents, copied by the call; a nil b is b"".
func Bytes(b []byte) Arg {
	return Arg{kind: argBytes, n: uint64(len(b)), p: unsafe.Pointer(unsafe.SliceData(b))}
}

// Obj is o itself: the call passes the object, borrowing the caller's reference, which o
// keeps. A borrowed argument of a [Func] may be passed during its call. As with Call, a
// closed o fails the call, and a nil one panics.
func Obj(o *Object) Arg { return Arg{kind: argObj, p: unsafe.Pointer(o)} }

// Any is v converted with [From], as an argument of [Object.Call]: for any other kind,
// such as a [Tuple], a map or a [Func]. A value that does not fit in an interface's
// word (an int64 outside 0 to 255, a string, a slice) is boxed when it becomes v.
func Any(v any) Arg { return Arg{kind: argAny, x: v} }

// set describes a for the C call as setValue describes the same value: with its
// helpers, chosen by the same tests.
func (a *Arg) set(pv *pyValue, arena *[]byte) error {
	switch a.kind {
	case argNone:
		*pv = pyValue{tag: pvNone}
	case argBool:
		setBool(pv, a.n != 0)
	case argInt:
		setInt(pv, int64(a.n))
	case argFloat:
		setFloat(pv, math.Float64frombits(a.n))
	case argStr:
		s := unsafe.String((*byte)(a.p), a.n)
		if len(s) > maxInline {
			return setStrObject(pv, s)
		}
		setStr(pv, s, arena)
	case argBytes:
		b := unsafe.Slice((*byte)(a.p), a.n)
		if len(b) > maxInline {
			return setBytesObject(pv, b)
		}
		setBytes(pv, b, arena)
	case argObj:
		o := (*Object)(a.p)
		if o == nil || o.p == 0 {
			return setObject(pv, o)
		}
		setBorrowed(pv, o)
	default:
		return setValue(pv, a.x, arena)
	}
	return nil
}

// CallArgs calls o(*args), each argument converted as [From] converts its value, and
// returns the result or the raised exception as Call does. It is Call without an
// interface per argument: a call whose arguments are ints, floats, bools, strs, bytes,
// objects or None allocates nothing in Go but the result's [*Object] (none for None,
// True and False). The args slice does not escape, so a call written as
//
//	r, err := f.CallArgs(py.Obj(app), py.Int(id), py.Bytes(body))
//
// needs no allocation for it either.
func (o *Object) CallArgs(args ...Arg) (*Object, error) {
	o.live()
	p, err := callArgs(o.p, args)
	if err != nil {
		return nil, err
	}
	return result(p)
}

// callArgs is callValues for Args.
func callArgs(callable uintptr, args []Arg) (uintptr, error) {
	sc := acquireCall()
	defer sc.release()
	items := sc.vals.Take(len(args))
	arena := sc.bytes.Rest()
	for i := range args {
		if err := args[i].set(&items[i], &arena); err != nil {
			releaseValues(items[:i])
			for _, a := range args[i+1:] {
				if a.kind == argAny {
					dropRef(a.x)
				}
			}
			sc.bytes.Adopt(arena)
			return 0, err
		}
	}
	sc.bytes.Adopt(arena)
	// Passed in the call expression: call5's uintptrescapes keeps both arrays on the
	// heap (C must never read goroutine-stack memory).
	r := call5(cPyCall, callable, uintptr(len(args)), uintptr(unsafe.Pointer(unsafe.SliceData(items))),
		uintptr(unsafe.Pointer(unsafe.SliceData(arena))), 0)
	runtime.KeepAlive(args) // the *Object values passed as borrowed references
	return r, nil
}

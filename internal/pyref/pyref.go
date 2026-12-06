// Package pyref hands a Python reference from package py to package aio without a
// *py.Object, which costs an allocation and a GC cleanup to make, and a cleanup's Stop and
// a C call to release. aio's channel results take their leases (*py.OwnedBuffer,
// *py.String) this way: one owned Object a message less on the poll path, two on the
// ready path, where the result tuple was an Object too (2026-12-02).
package pyref

// Ref is a new (owned) reference to a Python object, its PyObject*. Package py's
// conversion steals it: py.From, py.ListResult.Build, a py.Func's result, a call's
// arguments (Call, CallArgs), and a Ref in a py.Tuple or []any that one of those
// converts. It is stolen also when that conversion fails, so a Ref must reach exactly one
// of them, and nothing else: a Ref dropped leaks its object, and one converted twice is
// released twice.
type Ref struct{ P uintptr }

// Take consumes a lease, a *py.OwnedBuffer or *py.String, into a Ref to what its
// TakeObject returns (a nil one, None). Package py sets it at init. Call it with a thread
// state.
var Take func(lease any) (Ref, error)

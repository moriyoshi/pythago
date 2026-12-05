package py

import (
	"errors"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Func is a Go implementation of a Python callable. args and kw are borrowed: they are
// valid only during the call (keep one with NewRef). That covers the args slice, kw, and
// every *Object in them: later calls reuse their memory once this one has returned, so a
// Func must not keep them past its return, in a struct, a closure or another goroutine.
// Keep a NewRef or a converted value instead; keyword names are ordinary strings. A
// borrowed *Object used after its call returned panics until a later call reuses its
// memory, and then reads that call's argument; with [Config.CheckBorrows] it always
// panics. A Func takes any number of positional and keyword arguments. The
// result is converted with [From]; a returned *Object passes its reference to Python. A
// returned error is raised in Python: an *Error re-raises its exception, any other error
// raises RuntimeError, and so does a panic.
//
// The function runs on the calling Python thread's OS thread with its thread state
// attached; use [Release] around blocking work.
type Func func(args []*Object, kw Kwargs) (any, error)

// Kwargs are the keyword arguments of a call of a [Func], in the order the caller passed
// them. A Kwargs and the *Object values it returns are borrowed like the positional
// arguments: valid only until the Func returns. The names are Go strings that may be
// kept. The zero Kwargs has no arguments.
type Kwargs struct {
	names []string
	vals  []Object
}

// Len returns the number of keyword arguments.
func (k Kwargs) Len() int { return len(k.names) }

// Name returns the name of keyword argument i.
func (k Kwargs) Name(i int) string { return k.names[i] }

// Value returns the value of keyword argument i (borrowed).
func (k Kwargs) Value(i int) *Object { return &k.vals[i] }

// Get returns the value of the keyword argument name (borrowed), or nil if the caller
// did not pass it.
func (k Kwargs) Get(name string) *Object {
	for i, n := range k.names {
		if n == name {
			return &k.vals[i]
		}
	}
	return nil
}

// Each calls yield with each keyword argument's name and value (borrowed), in the
// caller's order, until yield returns false: range over kw.Each (`for name, v := range
// kw.Each`), which allocates nothing.
func (k Kwargs) Each(yield func(string, *Object) bool) {
	for i, n := range k.names {
		if !yield(n, &k.vals[i]) {
			return
		}
	}
}

// Map returns the keyword arguments as a new map. The values are still borrowed.
func (k Kwargs) Map() map[string]*Object {
	m := make(map[string]*Object, len(k.names))
	for i, n := range k.names {
		m[n] = &k.vals[i]
	}
	return m
}

// The registry of Go functions. The C glue gives a function's self, an int, to dispatch
// as the index of its Func in funcs. A NewFunc function's self is an instance of the
// handle class (handleSrc), an int subclass, one instance per function, whose __del__ calls
// releaseHandle, which frees the slot: funcs[index] is cleared and the index reused, and
// the PyMethodDef is freed. So the Func, and whatever it captures, lives as long as the
// handle, which lives at least as long as the function object (its m_self).
//
// Why the handle and not a weak reference to the function: a builtin function is
// weakly referenceable, but CPython calls the weak reference callbacks first thing in
// its dealloc (meth_dealloc), which reads the PyMethodDef after them (its flags, for
// the defining class), so freeing the PyMethodDef there, or from another thread once
// the callback ran, would be a use after free. meth_dealloc releases m_self after its
// last read of the PyMethodDef (CPython's comment there: "PyMethodDef m_ml, which could
// be kept alive by m_self"), so the handle's death is when the slot is free. Nothing in
// CPython reads the PyMethodDef of a function after the function is gone.
//
// A slot is keyed by its handle's address (funcHandles): releaseHandle frees only the
// slot of the handle registered at that address, so another instance of the class
// (copy.copy of a handle, a pickle) dying frees nothing, and a slot is freed once. A
// call in flight cannot see its slot reused: its caller holds the function, which holds
// the handle, and dispatch has read the Func before calling it. (Python code that calls
// a live handle's __del__ itself frees its slot early; nothing guards against that.)
//
// Lock order: funcsMu is never held across a call into Python, since any Python call
// can free a handle and so call releaseHandle, on this goroutine or another thread.
var (
	funcsMu     sync.RWMutex
	funcs       []Func          // by index; nil once released
	funcDefs    []uintptr       // by index: the PyMethodDef and its name (one C block)
	funcFree    []int           // released indices, which newFunc reuses
	funcHandles map[uintptr]int // a live handle's address → its index
	handleClass atomic.Pointer[Object]
)

// handleSrc defines the class of the self of every NewFunc function. Its __del__ runs
// when the handle is freed, on whichever thread frees it, and also in a forked child,
// where Go functions raise, and late in finalization: it must never raise, so it swallows
// everything (a bare except, which looks up no name).
const handleSrc = `
class GoFuncHandle(int):
    """The self of a Go function (py.NewFunc): its index in py's table of functions.
    The function's Go value is released when this is freed."""
    __slots__ = ()

    def __del__(self, _release=_release):
        try:
            _release(self)
        except:
            pass

del _release
`

// NewFunc returns a Python builtin function named name that calls fn. fn is released
// when Python frees the function object (when nothing refers to it or to its __self__,
// a handle that holds its index), so a closure and what it captures are not kept past
// the function. Like every object py makes, the function belongs to the main
// interpreter.
func NewFunc(name string, fn Func) (*Object, error) {
	cls, err := handles()
	if err != nil {
		return nil, err
	}
	return newFunc(name, fn, cls)
}

// handles returns the handle class, which it makes on first use. Two goroutines may both
// make one (free-threaded, or the GIL switching inside the class statement); the first
// stored is kept. No lock is held while Python runs (see funcsMu).
func handles() (*Object, error) {
	if c := handleClass.Load(); c != nil {
		return c, nil
	}
	rel, err := newFunc("release", releaseHandle, nil)
	if err != nil {
		return nil, err
	}
	g, err := From(map[string]any{"__name__": "pythago", "_release": rel})
	rel.Close()
	if err != nil {
		return nil, err
	}
	defer g.Close()
	if err := ExecIn(handleSrc, g); err != nil {
		return nil, err
	}
	c, err := g.Item("GoFuncHandle")
	if err != nil {
		return nil, err
	}
	if !handleClass.CompareAndSwap(nil, c) {
		c.Close()
		c = handleClass.Load()
	}
	return c, nil
}

// newFunc makes the function. Its self is an instance of cls, or with cls nil a plain
// int, which is never released: releaseHandle's own function, whose death would call it.
func newFunc(name string, fn Func, cls *Object) (*Object, error) {
	const methFastcallKeywords = 0x80 | 0x02
	// The PyMethodDef must outlive the function object: it and its name are one block of
	// C memory, freed with the slot.
	words := 4 * unsafe.Sizeof(uintptr(0))
	def := call2(cMemRawCalloc, words+uintptr(len(name))+1, 1)
	if def == 0 {
		return nil, errors.New("py: out of memory for a Go function")
	}
	cname := def + words
	copy(unsafe.Slice((*byte)(cptr(cname)), len(name)), name)
	d := (*[4]uintptr)(cptr(def))
	d[0], d[1], d[2] = cname, cPyFastcall, methFastcallKeywords
	funcsMu.Lock()
	var idx int
	if n := len(funcFree); n > 0 {
		idx, funcFree = funcFree[n-1], funcFree[:n-1]
		funcs[idx], funcDefs[idx] = fn, def
	} else {
		idx = len(funcs)
		funcs, funcDefs = append(funcs, fn), append(funcDefs, def)
	}
	funcsMu.Unlock()
	var self *Object
	var err error
	if cls == nil {
		self, err = From(idx)
	} else {
		self, err = cls.Call(idx)
	}
	if err != nil {
		releaseIndex(idx)
		return nil, err
	}
	if cls != nil {
		registerHandle(self.p, idx)
	}
	f, err := result(call4(cCMethodNew, def, self.p, 0, 0))
	if err != nil && cls == nil {
		releaseIndex(idx)
	}
	// A handle's slot is released by its __del__, when this closes the last reference:
	// at once if PyCMethod_New failed.
	self.Close()
	return f, err
}

// registerHandle records the live handle at address h as the owner of slot idx. An entry
// already there is a handle that was freed without releasing its slot (its __del__
// failed): that slot's function is gone, since h now holds another object, so it is
// released.
func registerHandle(h uintptr, idx int) {
	funcsMu.Lock()
	if funcHandles == nil {
		funcHandles = map[uintptr]int{}
	}
	old, stale := funcHandles[h]
	funcHandles[h] = idx
	funcsMu.Unlock()
	if stale {
		releaseIndex(old)
	}
}

// releaseHandle is the handle's __del__: it releases the slot of the handle it is passed,
// if that handle is the one registered at its address (see funcHandles).
func releaseHandle(a []*Object, _ Kwargs) (any, error) {
	if len(a) != 1 {
		return nil, nil
	}
	funcsMu.Lock()
	idx, ok := funcHandles[a[0].p]
	delete(funcHandles, a[0].p)
	funcsMu.Unlock()
	if ok {
		releaseIndex(idx)
	}
	return nil, nil
}

// releaseIndex frees slot idx: its Func and its PyMethodDef.
func releaseIndex(idx int) {
	funcsMu.Lock()
	def := funcDefs[idx]
	funcs[idx], funcDefs[idx] = nil, 0
	funcFree = append(funcFree, idx)
	funcsMu.Unlock()
	call1(cMemRawFree, def)
}

// callFrame is a call of a Func: pythago_py_fastcall's struct pythago_call.
type callFrame struct {
	args     uintptr // PyObject *const *: the positional, then the keyword arguments
	nargs    int
	kwnames  uintptr // tuple of the keyword names, or NULL
	nkw      int
	index    int // the Func's index in funcs
	result   uintptr
	borrowed uintptr // result is a borrowed reference that C turns into a new one
	decoded  uintptr // *pyValue: every argument (positional, then keyword), decoded in C
	names    uintptr // *pyValue: every keyword name, decoded in C
}

// dispatchFrame is the Go entry point of every Func: pythago_py_fastcall hands it a
// callFrame through crosscall2, or on Windows a syscall.NewCallback (see setCallback).
func dispatchFrame(frame unsafe.Pointer) {
	c := (*callFrame)(frame)
	c.result, c.borrowed = dispatch(c)
}

// dispatch runs the Func of call c. Its arguments, positional slice and keyword names
// come from a call scope, released once the Func has returned (or panicked) and
// returnValue has read its result, which may be one of the arguments. An argument's
// decoded value stays in C's array (pre points into it), which lives until the call
// returns, as the argument does.
func dispatch(c *callFrame) (ret, borrowed uintptr) {
	funcsMu.RLock()
	var fn Func
	if c.index < len(funcs) {
		fn = funcs[c.index]
	}
	funcsMu.RUnlock()
	if fn == nil {
		raise(errors.New("pythago: unknown Go function"))
		return 0, 0
	}
	n := c.nargs + c.nkw
	argv := unsafe.Slice((*uintptr)(cptr(c.args)), n)
	dec := unsafe.Slice((*pyValue)(cptr(c.decoded)), n)
	sc := acquireCall()
	defer func() {
		if v := recover(); v != nil {
			raise(panicError(v))
			ret, borrowed = 0, 0
		}
		sc.release()
	}()
	var (
		objs  []Object
		pos   []*Object
		names []string
	)
	if n <= len(sc.objsIn) {
		objs, pos, names = sc.objsIn[:n:n], sc.ptrsIn[:c.nargs:c.nargs], sc.strsIn[:c.nkw:c.nkw]
		sc.inline = n
	} else {
		objs, pos, names = sc.objs.Take(n), sc.ptrs.Take(c.nargs), sc.strs.Take(c.nkw)
	}
	for i := range objs {
		// The whole Object is written: a reused one keeps nothing of an earlier call
		// (the poison, the str cache).
		objs[i] = Object{p: argv[i], borrowed: true}
		if dec[i].tag != pvObject {
			objs[i].pre = &dec[i]
		}
	}
	for i := range pos {
		pos[i] = &objs[i]
	}
	for i := range names {
		var err error
		if names[i], err = kwName(c, i, &sc.n); err != nil {
			raise(err)
			return 0, 0
		}
	}
	res, err := fn(pos, Kwargs{names: names, vals: objs[c.nargs:]})
	if err != nil {
		raise(err)
		return 0, 0
	}
	ret, borrowed, err = returnValue(res)
	if err != nil {
		raise(err)
		return 0, 0
	}
	return ret, borrowed
}

// errReturnedClosed is the RuntimeError of a Func that returned a closed *Object.
var errReturnedClosed = errors.New("py: a Go function returned a closed *Object")

// returnValue converts a Func's result for C: a new reference, or (borrowed = 1) one
// that C takes a new reference to itself, which saves a C call for None, booleans and
// returned arguments. A nil *Object returns None.
func returnValue(res any) (p, borrowed uintptr, err error) {
	switch v := res.(type) {
	case nil:
		return cNone, 1, nil
	case bool:
		if v {
			return cTrue, 1, nil
		}
		return cFalse, 1, nil
	case *Object:
		if v == nil {
			return cNone, 1, nil
		}
		v.live() // a released argument or Iterator item: panics with errReleased
		if v.p == 0 {
			return 0, 0, errReturnedClosed
		}
		if v.borrowed {
			return v.p, 1, nil
		}
		return v.steal(), 0, nil
	}
	p, err = fromRaw(res)
	return p, 0, err
}

// NewModule creates a module with the given attributes and adds it to sys.modules, so
// Python code can import it. Func values become builtin functions; other values are
// converted with [From].
func NewModule(name string, attrs map[string]any) (*Object, error) {
	m, err := result(callStr0(cModuleNew, name))
	if err != nil {
		return nil, err
	}
	for k, v := range attrs {
		if f, ok := v.(func([]*Object, Kwargs) (any, error)); ok {
			v = Func(f)
		}
		if f, ok := v.(Func); ok {
			fo, err := NewFunc(k, f)
			if err != nil {
				m.Close()
				return nil, err
			}
			v = fo
			defer fo.Close()
		}
		if err := m.SetAttr(k, v); err != nil {
			m.Close()
			return nil, err
		}
	}
	modules := borrow(call0(cImportGetModuleDict))
	if err := modules.SetItem(name, m); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

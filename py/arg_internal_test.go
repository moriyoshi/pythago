package py

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"
	"unsafe"
)

// argCase is a Go value and the Arg for it, which convert the same way.
type argCase struct {
	name  string
	v     any
	a     Arg
	fails string // what Call with v fails with: "" (it does not), or part of its error or panic
}

// argCases are the edges of each Arg kind: the small-int cache and the int64 bounds,
// float specials, str and bytes on both sides of maxInline (empty, nil, multi-byte and
// invalid UTF-8), objects (nil and closed included) and values converted by From (Any).
// obj is a live object, closed a closed one, l a lease of 8 bytes and big one of 4 KiB.
func argCases(obj, closed *Object, l, big *pinnedLease) []argCase {
	var cs []argCase
	for _, n := range []int64{0, 1, -1, -5, -6, 255, 256, 257, -257, 1 << 31, -1 << 31, 1 << 32,
		math.MaxInt32, math.MinInt32, math.MaxInt64, math.MinInt64, math.MaxInt64 - 1, math.MinInt64 + 1} {
		cs = append(cs, argCase{fmt.Sprintf("Int(%d)", n), n, Int(n), ""})
	}
	for _, f := range []float64{0, math.Copysign(0, -1), 1.5, -2.25, math.NaN(), math.Inf(1), math.Inf(-1),
		math.MaxFloat64, math.SmallestNonzeroFloat64, 1e300} {
		cs = append(cs, argCase{fmt.Sprintf("Float(%g)", f), f, Float(f), ""})
	}
	cs = append(cs, argCase{"Bool(true)", true, Bool(true), ""}, argCase{"Bool(false)", false, Bool(false), ""},
		argCase{"Arg{}", nil, Arg{}, ""})
	strs := []string{"", "a", "héllo, 日本", "\x00nul\x00", "\xff\xfe invalid"}
	for _, n := range []int{maxInline - 1, maxInline, maxInline + 1, 4096, 1 << 20} {
		strs = append(strs, strings.Repeat("s", n), strings.Repeat("é", n/2+1))
	}
	strs = append(strs, strings.Repeat("x", maxInline+1)+"\xff") // invalid, converted on its own
	for _, s := range strs {
		c := argCase{name: fmt.Sprintf("Str(%d bytes)", len(s)), v: s, a: Str(s)}
		if strings.Contains(s, "\xff") {
			c.fails = "UnicodeDecodeError"
		}
		cs = append(cs, c)
	}
	for _, b := range [][]byte{nil, {}, {0}, bytes.Repeat([]byte{0xff}, maxInline), bytes.Repeat([]byte{1}, maxInline+1),
		bytes.Repeat([]byte("b"), 1<<16)} {
		cs = append(cs, argCase{fmt.Sprintf("Bytes(%d bytes, nil %v)", len(b), b == nil), b, Bytes(b), ""})
	}
	cs = append(cs,
		argCase{"Obj(obj)", obj, Obj(obj), ""},
		// Both fail as From does: a closed Object is NULL to C, and a nil one panics.
		argCase{"Obj(closed)", closed, Obj(closed), "without setting an exception"},
		argCase{"Obj(nil)", (*Object)(nil), Obj(nil), "nil pointer dereference"},
		argCase{"Any(Tuple)", Tuple{int64(1) << 40, "s", obj}, Any(Tuple{int64(1) << 40, "s", obj}), ""},
		argCase{"Any(map)", map[string]any{"k": []byte("v")}, Any(map[string]any{"k": []byte("v")}), ""},
		argCase{"Any(int64)", int64(1) << 40, Any(int64(1) << 40), ""},
		argCase{"Any(uint64)", uint64(math.MaxUint64), Any(uint64(math.MaxUint64)), ""},
		argCase{"Any(lease)", l, Any(l), ""},
		argCase{"Any(big lease)", big, Any(big), ""},
	)
	return cs
}

// describe is what C receives for one value: the pyValue, and for an arena payload or an
// object converted on its own, the value it stands for (repr and type), which pointers
// and offsets would not show. A conversion error is described as its text.
func describe(t *testing.T, pv pyValue, arena []byte, err error) string {
	t.Helper()
	if err != nil {
		return "error: " + err.Error()
	}
	switch pv.tag {
	case pvStr, pvBytes:
		return fmt.Sprintf("tag %d, payload %q", pv.tag, arena[pv.a:pv.a+pv.b])
	case pvObject:
		if pv.a == 0 {
			return "tag 0, NULL"
		}
		o := own(uintptr(pv.a))
		defer o.Close()
		r, err := o.Repr()
		if err != nil {
			t.Fatal(err)
		}
		tp, _ := o.Attr("__class__")
		defer tp.Close()
		name, _ := tp.Attr("__name__")
		defer name.Close()
		n, _ := name.GoString()
		if len(r) > 64 {
			r = fmt.Sprintf("%s…(%d)", r[:64], len(r))
		}
		return fmt.Sprintf("tag 0, %s %s", n, r)
	}
	return fmt.Sprintf("tag %d, a %#x, b %d", pv.tag, pv.a, pv.b)
}

// describeSet describes what set left in pv and arena, or its panic.
func describeSet(t *testing.T, pv *pyValue, arena *[]byte, set func() error) (s string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			s = fmt.Sprintf("panic: %v", r)
		}
	}()
	err := set()
	return describe(t, *pv, *arena, err)
}

// TestArgDescribesAsSetValue: each Arg is described for C exactly as setValue describes
// the same Go value (an argument of Call, an item of From's containers), into a fresh
// arena and one already holding a payload. A lease ends once either way.
func TestArgDescribesAsSetValue(t *testing.T) {
	if err := Do(func() error {
		obj, err := Eval("object()")
		if err != nil {
			return err
		}
		defer obj.Close()
		closed, _ := Eval("[]")
		closed.Close()
		l := &pinnedLease{b: []byte("leased!!")}
		big := &pinnedLease{b: bytes.Repeat([]byte("L"), 4096)}
		for _, c := range argCases(obj, closed, l, big) {
			for _, prefix := range []string{"", "prefix"} {
				var want, got pyValue
				arenaW, arenaG := []byte(prefix), []byte(prefix)
				dw := describeSet(t, &want, &arenaW, func() error { return setValue(&want, c.v, &arenaW) })
				dg := describeSet(t, &got, &arenaG, func() error { return c.a.set(&got, &arenaG) })
				if dw != dg || want.tag != got.tag || want.b != got.b || (want.tag != pvObject && want.a != got.a) {
					t.Errorf("%s (arena %q): described as %s (%+v), want %s (%+v), as setValue describes %T",
						c.name, prefix, dg, got, dw, want, c.v)
				}
			}
		}
		if l.released != 4 || big.released != 4 {
			t.Errorf("leases released %d and %d times, want 4 each (once per conversion)", l.released, big.released)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// callOutcome is what a call made of: its result's repr, its error, or its panic.
func callOutcome(call func() (*Object, error)) (s string) {
	defer func() {
		if r := recover(); r != nil {
			s = fmt.Sprintf("panic: %v", r)
		}
	}()
	r, err := call()
	if err != nil {
		return "error: " + err.Error()
	}
	defer r.Close()
	rs, err := r.Repr()
	if err != nil {
		return "repr error: " + err.Error()
	}
	return rs
}

// TestCallArgsMatchesCall: a call through CallArgs reaches Python as the same call with
// the same values through Call does, value by value (type and repr), all of them in one
// call, and inside a Func with its borrowed argument passed on. Errors match too: the
// invalid UTF-8 strs raise UnicodeDecodeError from C (inline) or from the conversion
// (past maxInline), a value From cannot convert fails before the call, and a closed
// object fails in C. The objects keep their reference counts: Obj borrows.
func TestCallArgsMatchesCall(t *testing.T) {
	if err := Do(func() error {
		show, err := Eval("lambda *a: [(type(x).__name__, x if len(repr(x)) <= 80 else (len(x), hash(x))) for x in a]")
		if err != nil {
			return err
		}
		defer show.Close()
		obj, err := Eval("object()")
		if err != nil {
			return err
		}
		defer obj.Close()
		closed, _ := Eval("[]")
		closed.Close()
		refs := func() int64 {
			n, _ := Eval("__import__('sys').getrefcount")
			defer n.Close()
			r, err := n.Call(obj)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			v, _ := r.Int64()
			return v
		}
		before := refs()
		l, big := &pinnedLease{b: []byte("leased!!")}, &pinnedLease{b: bytes.Repeat([]byte("L"), 4096)}
		l2, big2 := &pinnedLease{b: l.b}, &pinnedLease{b: big.b}
		cases := argCases(obj, closed, l, big)
		cases2 := argCases(obj, closed, l2, big2) // the leases end once per call
		var vs []any
		var as []Arg
		for i, c := range cases {
			want := callOutcome(func() (*Object, error) { return show.Call(c.v) })
			got := callOutcome(func() (*Object, error) { return show.CallArgs(cases2[i].a) })
			if got != want {
				t.Errorf("%s: CallArgs gave %.200s, want %.200s (as Call with a %T)", c.name, got, want, c.v)
			}
			if testing.Verbose() {
				t.Logf("%s: %.120s", c.name, got)
			}
			if c.fails == "" && !strings.HasPrefix(want, "[") || c.fails != "" && !strings.Contains(want, c.fails) {
				t.Errorf("%s: Call gave %.200s, want a list, or a failure with %q", c.name, want, c.fails)
			}
			if !strings.HasPrefix(want, "error") && !strings.HasPrefix(want, "panic") {
				vs, as = append(vs, c.v), append(as, cases2[i].a)
			}
		}
		if l.released != 1 || l2.released != 1 || big.released != 1 || big2.released != 1 {
			t.Errorf("leases released %d, %d, %d, %d times, want once each", l.released, l2.released, big.released, big2.released)
		}
		// All the values that convert, in one call each way.
		want := callOutcome(func() (*Object, error) { return show.Call(vs...) })
		got := callOutcome(func() (*Object, error) { return show.CallArgs(as...) })
		if got != want || !strings.HasPrefix(want, "[") {
			t.Errorf("all %d values in one call: CallArgs gave %.300s, want %.300s", len(as), got, want)
		}
		// A borrowed argument of a Func, passed on during its call.
		is, err := Eval("lambda a, b: a is b")
		if err != nil {
			return err
		}
		defer is.Close()
		fn, err := NewFunc("pass_on", func(args []*Object, _ Kwargs) (any, error) {
			r, err := is.CallArgs(Obj(args[0]), Obj(obj))
			if err != nil {
				return nil, err
			}
			defer r.Close()
			return r.Truth()
		})
		if err != nil {
			return err
		}
		defer fn.Close()
		r, err := fn.CallArgs(Obj(obj))
		if err != nil {
			return err
		}
		if ok, _ := r.Truth(); !ok {
			t.Error("a borrowed argument passed on with Obj is not the same object")
		}
		r.Close()
		if after := refs(); after != before {
			t.Errorf("obj's reference count went from %d to %d over the calls (Obj must borrow)", before, after)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCallArgsNoAlloc: a call through CallArgs of a function returning None allocates
// nothing in Go: no argument is boxed (an int64 past the small-int cache, a float, strs
// and bytes on both sides of maxInline, an object, None), and the variadic slice stays on
// the stack. The same call through Call allocates (the control for the measurement).
func TestCallArgsNoAlloc(t *testing.T) {
	if err := Do(func() error {
		f, err := Eval("lambda *a: None")
		if err != nil {
			return err
		}
		defer f.Close()
		obj, err := Eval("object()")
		if err != nil {
			return err
		}
		defer obj.Close()
		small, large := []byte("small"), bytes.Repeat([]byte("b"), 4*maxInline)
		longStr := strings.Repeat("s", 4*maxInline)
		n := int64(1) << 40
		viaArgs := func() {
			r, err := f.CallArgs(Int(n), Int(-n), Float(1.5), Bool(true), Str("short"), Str(longStr),
				Bytes(small), Bytes(large), Obj(obj), Arg{})
			if err != nil {
				t.Fatal(err)
			}
			r.Close()
		}
		viaAny := func() {
			r, err := f.Call(n, -n, 1.5, true, "short", longStr, small, large, obj, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.Close()
		}
		viaArgs()
		if got := testing.AllocsPerRun(1000, viaArgs); got != 0 {
			t.Errorf("CallArgs: %v allocations per call, want 0 (an argument boxed, or the args slice escapes?)", got)
		}
		got := testing.AllocsPerRun(1000, viaAny)
		if got == 0 {
			t.Error("Call of the same values: 0 allocations; the measurement does not see boxing")
		}
		t.Logf("the same call through Call: %v allocations", got)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCallArgsErrors: a Python exception from the callee comes back as Call returns it
// (an *Error of the same type and message); a conversion that fails partway, in Go (a
// value From rejects) or in C (an invalid UTF-8 str), releases the arguments already
// converted (o's reference count, held by a tuple converted on its own, is back), and a
// later call works.
func TestCallArgsErrors(t *testing.T) {
	if err := Do(func() error {
		boom, err := Eval("lambda *a: (_ for _ in ()).throw(ValueError('boom %d' % len(a)))")
		if err != nil {
			return err
		}
		defer boom.Close()
		_, errAny := boom.Call(int64(1), "x")
		_, errArgs := boom.CallArgs(Int(1), Str("x"))
		ea, ok1 := errAny.(*Error)
		eg, ok2 := errArgs.(*Error)
		if !ok1 || !ok2 || ea.Type != eg.Type || ea.Message != eg.Message || eg.Type != "ValueError" || eg.Message != "boom 2" {
			t.Errorf("CallArgs raised %#v, want %#v (as Call), a ValueError 'boom 2'", errArgs, errAny)
		}
		o, err := Eval("object()")
		if err != nil {
			return err
		}
		defer o.Close()
		refcount, err := Eval("__import__('sys').getrefcount")
		if err != nil {
			return err
		}
		defer refcount.Close()
		refs := func() int64 {
			r, err := refcount.CallArgs(Obj(o))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			n, _ := r.Int64()
			return n
		}
		id, err := Eval("lambda *a: a")
		if err != nil {
			return err
		}
		defer id.Close()
		before := refs()
		long := strings.Repeat("y", 2*maxInline)
		for _, c := range []struct {
			name string
			bad  Arg
			v    any // bad as a value for Call
			want string
		}{
			{"a value From rejects", Any(struct{}{}), struct{}{}, "py: cannot convert struct {} to a Python object"},
			{"an invalid UTF-8 str", Str("\xff"), "\xff", "UnicodeDecodeError"},
			{"a long invalid UTF-8 str", Str(long + "\xff"), long + "\xff", "UnicodeDecodeError"},
		} {
			_, err := id.CallArgs(Any(Tuple{o}), Str(long), c.bad, Any(Tuple{o}))
			_, errAny := id.Call(Tuple{o}, long, c.v, Tuple{o})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: CallArgs returned %v, want an error with %q", c.name, err, c.want)
			} else if errAny == nil || errAny.Error() != err.Error() {
				t.Errorf("%s: CallArgs returned %q, Call %v", c.name, err, errAny)
			}
			if after := refs(); after != before {
				t.Errorf("%s: o's reference count went from %d to %d (an argument converted before the failure leaked)", c.name, before, after)
			}
		}
		r, err := id.CallArgs(Int(7))
		if err != nil {
			return fmt.Errorf("a call after the failures: %w", err)
		}
		defer r.Close()
		if s, _ := r.Repr(); s != "(7,)" {
			t.Errorf("a call after the failures returned %s, want (7,)", s)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkServeCallArgs is a call of five arguments, as wsgi's serve takes them,
// through CallArgs; BenchmarkServeCall is the same call through Call.
func BenchmarkServeCallArgs(b *testing.B) {
	benchServe(b, func(f, app, base *Object, h int64, packed []byte) (*Object, error) {
		return f.CallArgs(Obj(app), Obj(base), Int(h), Bytes(packed), Bytes(nil))
	})
}

func BenchmarkServeCall(b *testing.B) {
	empty := any([]byte{})
	benchServe(b, func(f, app, base *Object, h int64, packed []byte) (*Object, error) {
		return f.Call(app, base, h, packed, empty)
	})
}

func benchServe(b *testing.B, call func(f, app, base *Object, h int64, packed []byte) (*Object, error)) {
	if err := Do(func() error {
		f, err := Eval("lambda *a: None")
		if err != nil {
			return err
		}
		defer f.Close()
		app, _ := Eval("object()")
		defer app.Close()
		base, _ := Eval("{}")
		defer base.Close()
		packed := bytes.Repeat([]byte("k\x00v\x00"), 100) // 400 bytes, past maxInline
		b.ReportAllocs()
		for b.Loop() {
			r, err := call(f, app, base, int64(1)<<20, packed)
			if err != nil {
				b.Fatal(err)
			}
			r.Close()
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
}

// TestBuildNilArena: Go passes C a NULL arena when it copied no payload (a new call
// scope's byte lane has no memory yet), so pythago_py_build and pythago_py_call build
// empty str and bytes payloads without reading the arena.
func TestBuildNilArena(t *testing.T) {
	if sc := callScopes.New().(*callScope); unsafe.SliceData(sc.bytes.Rest()) != nil {
		t.Fatal("a new call scope's arena is not nil: this test no longer covers what callers pass")
	}
	if err := Do(func() error {
		items := []pyValue{{tag: pvStr}, {tag: pvBytes}, {tag: pvInt, a: 7}}
		check := func(what string, p uintptr) {
			o, err := result(p)
			if err != nil {
				t.Errorf("%s with a NULL arena: %v", what, err)
				return
			}
			defer o.Close()
			if r, err := o.Repr(); err != nil || r != "('', b'', 7)" {
				t.Errorf("%s with a NULL arena = %s (%v), want ('', b'', 7)", what, r, err)
			}
		}
		check("pythago_py_build", call4(cPyBuild, buildTuple, uintptr(len(items)),
			uintptr(unsafe.Pointer(unsafe.SliceData(items))), 0))
		f, err := Eval("lambda *a: a")
		if err != nil {
			return err
		}
		defer f.Close()
		check("pythago_py_call", call5(cPyCall, f.p, uintptr(len(items)),
			uintptr(unsafe.Pointer(unsafe.SliceData(items))), 0, 0))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

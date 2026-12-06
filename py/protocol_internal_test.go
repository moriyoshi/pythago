package py

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// noException fails the test if Python's error indicator is set, and clears it.
func noException(t *testing.T, what string) {
	t.Helper()
	if call0(cErrOccurred) != 0 {
		t.Errorf("%s left an exception set", what)
		call0(cErrClear)
	}
}

// A missing attribute or key is (nil, false, nil) with no exception left set, and so is
// an iterator's end; a lookup's other exceptions are fetched, so none is left set either.
func TestLookupsLeaveNoException(t *testing.T) {
	if err := Do(func() error {
		if err := Exec(`
class _P:
    @property
    def bad(self):
        raise ValueError("bad")
_p = _P()
_d = {"a": 1}
`); err != nil {
			return err
		}
		p, err := Eval("_p")
		if err != nil {
			return err
		}
		defer p.Close()
		d, err := Eval("_d")
		if err != nil {
			return err
		}
		defer d.Close()

		if v, ok, err := p.LookupAttr("absent"); v != nil || ok || err != nil {
			t.Errorf("LookupAttr(absent) = %v, %v, %v", v, ok, err)
		}
		noException(t, "LookupAttr(absent)")
		if has, err := p.HasAttr("absent"); has || err != nil {
			t.Errorf("HasAttr(absent) = %v, %v", has, err)
		}
		noException(t, "HasAttr(absent)")
		if v, ok, err := d.LookupItem("z"); v != nil || ok || err != nil {
			t.Errorf("LookupItem(z) = %v, %v, %v", v, ok, err)
		}
		noException(t, "LookupItem(z)")
		if in, err := d.Contains("z"); in || err != nil {
			t.Errorf("Contains(z) = %v, %v", in, err)
		}
		noException(t, "Contains(z)")

		if _, _, err := p.LookupAttr("bad"); err == nil {
			t.Error("LookupAttr(bad): no error")
		}
		noException(t, "LookupAttr(bad)")
		if _, err := p.HasAttr("bad"); err == nil {
			t.Error("HasAttr(bad): no error")
		}
		noException(t, "HasAttr(bad)")
		if err := d.DelItem("z"); err == nil {
			t.Error("DelItem(z): no error")
		}
		noException(t, "DelItem(z)")

		r, err := Eval("iter([1])")
		if err != nil {
			return err
		}
		defer r.Close()
		it, err := r.Iter()
		if err != nil {
			return err
		}
		for it.Next() {
		}
		noException(t, "an iterator's end")
		it.Close()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// With Config.CheckBorrows every item is an *Object of its own, which panics once the
// next Next has released it; without it the Iterator reuses one *Object, and iterating
// allocates nothing per item.
func TestIteratorItemsBorrowed(t *testing.T) {
	if err := Do(func() error {
		allocs := func(n int) float64 {
			r, err := Eval(fmt.Sprintf("range(%d)", n))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			return testing.AllocsPerRun(100, func() {
				it, err := r.Iter()
				if err != nil {
					t.Fatal(err)
				}
				for it.Next() {
				}
				it.Close()
			})
		}
		// The Iterator, its references and its cleanup, whatever the length.
		if one, many := allocs(1), allocs(1000); one != many || one > 4 {
			t.Errorf("iterating range(1): %v allocations, range(1000): %v; want the same, at most 4", one, many)
		}
		r, err := Eval("range(1000)")
		if err != nil {
			return err
		}
		defer r.Close()

		defer func(saved bool) { checkBorrows = saved }(checkBorrows)
		checkBorrows = true
		it, err := r.Iter()
		if err != nil {
			return err
		}
		defer it.Close()
		it.Next()
		first := it.Item()
		if n, err := first.Int64(); n != 0 || err != nil {
			t.Fatalf("first item %d, %v", n, err)
		}
		it.Next()
		if it.Item() == first {
			t.Fatal("with CheckBorrows, the second item reuses the first's *Object")
		}
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "borrowed *Object was used after") {
					t.Errorf("the first item after Next: recover() = %v", r)
				}
			}()
			first.Int64()
		}()
		if n, err := it.Item().Int64(); n != 1 || err != nil {
			t.Errorf("second item %d, %v", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An Iterator dropped without Close is released by its cleanup: the iterator and the
// current item are released the next time a goroutine enters Python.
func TestIteratorCleanup(t *testing.T) {
	if err := Do(func() error {
		return Exec(`
import weakref
_released = []
class _Item:
    def __init__(self):
        weakref.finalize(self, _released.append, "item")
def _gen():
    try:
        yield _Item()  # the Iterator holds the only reference
        yield _Item()
    finally:
        _released.append("generator")
`)
	}); err != nil {
		t.Fatal(err)
	}
	if err := Do(func() error {
		g, err := Eval("_gen()")
		if err != nil {
			return err
		}
		defer g.Close()
		it, err := g.Iter()
		if err != nil {
			return err
		}
		if !it.Next() {
			t.Fatal("no item")
		}
		return nil // it is unreachable from here on, never closed
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		runtime.GC()
		var got string
		if err := Do(func() error {
			r, err := Eval("repr(sorted(_released))")
			if err != nil {
				return err
			}
			defer r.Close()
			got, err = r.GoString()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if got == "['generator', 'item']" {
			return
		}
		if i == 100 {
			t.Fatalf("released %s, want the generator and the item", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

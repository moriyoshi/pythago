package py

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
	"weak"
)

// What NewFunc does (func.go): the function's self is an instance of GoFuncHandle (an int
// subclass holding the Func's index in funcs), registered by address in funcHandles. Its
// __del__ calls releaseHandle, which clears funcs[index], frees the PyMethodDef and puts
// the index on funcFree for the next NewFunc. These tests observe that through the Go
// values a Func captures (weak pointers to them go nil once nothing keeps them) and
// through the slots (funcs[index] nil, the index reused).

// funcIndex returns the index of the Go function f (its __self__).
func funcIndex(t *testing.T, f *Object) int {
	t.Helper()
	h, err := f.Attr("__self__")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	n, err := h.Int64()
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

// slotLive reports whether slot idx holds a Func.
func slotLive(idx int) bool {
	funcsMu.RLock()
	defer funcsMu.RUnlock()
	return idx < len(funcs) && funcs[idx] != nil
}

func funcsLen() int {
	funcsMu.RLock()
	defer funcsMu.RUnlock()
	return len(funcs)
}

func handlesLen() int {
	funcsMu.RLock()
	defer funcsMu.RUnlock()
	return len(funcHandles)
}

// bigFuncs makes n Go functions in a new Python list, each capturing a 1 MiB array of
// its own and returning its first byte, i; it returns the list, the function indices and
// weak pointers to the arrays.
func bigFuncs(t *testing.T, n int) (*Object, []int, []weak.Pointer[[1 << 20]byte]) {
	t.Helper()
	l, err := Eval("[]")
	if err != nil {
		t.Fatal(err)
	}
	idx := make([]int, n)
	wps := make([]weak.Pointer[[1 << 20]byte], n)
	for i := range n {
		buf := new([1 << 20]byte)
		buf[0] = byte(i)
		wps[i] = weak.Make(buf)
		f, err := NewFunc("big", func([]*Object, Kwargs) (any, error) { return int(buf[0]), nil })
		if err != nil {
			t.Fatal(err)
		}
		idx[i] = funcIndex(t, f)
		app, err := l.Attr("append")
		if err != nil {
			t.Fatal(err)
		}
		r, err := app.Call(f)
		app.Close()
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
	}
	return l, idx, wps
}

// liveBufs counts the arrays still reachable once the Go collector has run.
func liveBufs(wps []weak.Pointer[[1 << 20]byte]) int {
	runtime.GC()
	runtime.GC()
	n := 0
	for _, w := range wps {
		if w.Value() != nil {
			n++
		}
	}
	return n
}

func pyCollect(t *testing.T) {
	t.Helper()
	if err := Exec("import gc; gc.collect()"); err != nil {
		t.Fatal(err)
	}
}

// 200 functions capturing 1 MiB each: while Python holds them their slots are live, each
// call reaches its own Func, and the arrays stay; once Python frees them every slot is
// released and every array collected, and the next 200 reuse the slots (funcs does not
// grow). Before the fix the 200 MiB stayed for the life of the process.
func TestFuncReleasedWhenFreed(t *testing.T) {
	const n = 200
	if err := Do(func() error {
		pyCollect(t)
		handles0 := handlesLen()
		l, idx, wps := bigFuncs(t, n)
		g, err := From(map[string]any{"fs": l})
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		if err := ExecIn("assert [f() for f in fs] == [i % 256 for i in range(len(fs))]", g); err != nil {
			t.Fatal(err)
		}
		for i, x := range idx {
			if !slotLive(x) {
				t.Fatalf("function %d's slot %d released while Python holds it", i, x)
			}
		}
		if got := liveBufs(wps); got != n {
			t.Fatalf("%d of %d captured arrays live while Python holds the functions", got, n)
		}
		if got := handlesLen(); got != handles0+n {
			t.Errorf("%d registered handles with %d functions, want %d", got, n, handles0+n)
		}
		l.Close()
		if err := ExecIn("del fs", g); err != nil {
			t.Fatal(err)
		}
		kept := 0
		for _, x := range idx {
			if slotLive(x) {
				kept++
			}
		}
		if kept != 0 {
			t.Errorf("%d of %d slots not released after Python freed their functions", kept, n)
		}
		if got := liveBufs(wps); got != 0 {
			t.Errorf("%d of %d captured arrays (1 MiB each) still live after Python freed their functions", got, n)
		}
		if got := handlesLen(); got != handles0 {
			t.Errorf("%d registered handles after the functions were freed, want %d", got, handles0)
		}
		size := funcsLen()
		l2, _, wps2 := bigFuncs(t, n)
		if got := funcsLen(); got != size {
			t.Errorf("funcs grew from %d to %d: released slots were not reused", size, got)
		}
		l2.Close()
		if got := liveBufs(wps2); got != 0 {
			t.Errorf("%d of %d arrays of the second round live after their list was closed", got, n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// newIDFunc returns a Go function returning id, and its index.
func newIDFunc(t *testing.T, id int) (*Object, int) {
	t.Helper()
	f, err := NewFunc("id", func([]*Object, Kwargs) (any, error) { return id, nil })
	if err != nil {
		t.Fatal(err)
	}
	return f, funcIndex(t, f)
}

// A function in a reference cycle is released when the cycle collector frees it; one
// whose __self__ (the handle) is kept keeps its slot until the handle is freed too.
func TestFuncReleaseCycleAndHandle(t *testing.T) {
	if err := Do(func() error {
		pyCollect(t)
		f, x := newIDFunc(t, 7)
		g, err := From(map[string]any{"f": f})
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		if err := ExecIn("import gc\ngc.disable()\nc = [f]\nc.append(c)\ndel f, c", g); err != nil {
			t.Fatal(err)
		}
		if !slotLive(x) {
			t.Fatal("a function in an uncollected cycle was released")
		}
		if err := ExecIn("gc.enable()\ngc.collect()", g); err != nil {
			t.Fatal(err)
		}
		if slotLive(x) {
			t.Error("a function in a collected cycle kept its slot")
		}

		f2, x2 := newIDFunc(t, 8)
		if err := g.SetItem("f", f2); err != nil {
			t.Fatal(err)
		}
		f2.Close()
		if err := ExecIn("h = f.__self__\ndel f", g); err != nil {
			t.Fatal(err)
		}
		if !slotLive(x2) {
			t.Fatal("slot released while the function's handle (__self__) is alive")
		}
		if err := ExecIn("del h", g); err != nil {
			t.Fatal(err)
		}
		if slotLive(x2) {
			t.Error("slot kept after the function and its handle were freed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Other instances of the handle class (made directly, by copy.copy or by pickle's
// protocol 2 reduction) holding a live function's index release nothing when they die:
// the function keeps its slot and its own Func.
func TestFuncForgedHandleReleasesNothing(t *testing.T) {
	if err := Do(func() error {
		f, x := newIDFunc(t, 41)
		g, err := From(map[string]any{"f": f})
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		if err := ExecIn(`
import copy, gc
h = f.__self__
for forged in (type(h)(int(h)), copy.copy(h), copy.deepcopy(h), int.__new__(type(h), int(h))):
    assert forged == h and forged is not h, (forged, h)
del forged, h
gc.collect()
`, g); err != nil {
			t.Fatal(err)
		}
		if !slotLive(x) {
			t.Fatal("a forged handle's death released a live function's slot")
		}
		// A new function made now must not take the live function's slot.
		f2, x2 := newIDFunc(t, 42)
		defer f2.Close()
		if x2 == x {
			t.Fatalf("a new function took live slot %d", x)
		}
		if err := ExecIn("assert f() == 41, f()", g); err != nil {
			t.Error(err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Functions made, called and freed concurrently from goroutines (each in its own Do) and
// freed on Python threads, which on free-threaded builds run in parallel: every call
// reaches its own Func (no slot is reused while its function lives), and every function
// is released in the end.
func TestFuncReleaseConcurrent(t *testing.T) {
	const goroutines, rounds, per = 8, 20, 16
	var (
		mu  sync.Mutex
		wps []weak.Pointer[[64]byte]
	)
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for gi := range goroutines {
		wg.Go(func() {
			errs <- Do(func() error {
				for r := range rounds {
					l, err := Eval("[]")
					if err != nil {
						return err
					}
					want := make([]any, per)
					for i := range per {
						id := gi<<16 | r<<8 | i
						want[i] = int64(id)
						buf := new([64]byte)
						mu.Lock()
						wps = append(wps, weak.Make(buf))
						mu.Unlock()
						f, err := NewFunc("id", func([]*Object, Kwargs) (any, error) { return id + int(buf[0]), nil })
						if err != nil {
							return err
						}
						app, err := l.Attr("append")
						if err != nil {
							return err
						}
						res, err := app.Call(f)
						app.Close()
						f.Close()
						if err != nil {
							return err
						}
						res.Close()
					}
					g, err := From(map[string]any{"fs": l, "want": want})
					l.Close()
					if err != nil {
						return err
					}
					// Half the rounds free the functions on a Python thread.
					err = ExecIn(`
import threading
got = [f() for f in fs]
assert got == want, (got, want)
if len(want) and want[0] & 0x100:
    t = threading.Thread(target=fs.clear)
    t.start()
    t.join()
del fs
`, g)
					g.Close()
					if err != nil {
						return fmt.Errorf("goroutine %d round %d: %w", gi, r, err)
					}
				}
				return nil
			})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := Do(func() error { pyCollect(t); return nil }); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.GC()
	live := 0
	for _, w := range wps {
		if w.Value() != nil {
			live++
		}
	}
	if live != 0 {
		t.Errorf("%d of %d functions' captured values still live after Python freed them all", live, len(wps))
	}
}

// A function freed in a forked child, where Go functions raise, has its handle's __del__
// swallow the error: no "Exception ignored" report (sys.unraisablehook is not called).
func TestFuncFreedInForkedChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no fork on Windows")
	}
	if err := Do(func() error {
		f, _ := newIDFunc(t, 5)
		g, err := From(map[string]any{"f": f})
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		return ExecIn(`
import gc, os, sys
pid = os.fork()
if pid == 0:
    code = 3
    try:
        seen = []
        sys.unraisablehook = seen.append
        try:
            f()
        except RuntimeError:
            pass
        del f
        gc.collect()
        code = 0 if not seen else 1
    finally:
        os._exit(code)
_, status = os.waitpid(pid, 0)
assert os.waitstatus_to_exitcode(status) == 0, "child exit status %d (1: a handle's __del__ reported an error)" % os.waitstatus_to_exitcode(status)
assert f() == 5
`, g)
	}); err != nil {
		t.Fatal(err)
	}
}

// Go functions freed while the interpreter finalizes (a sys.executable child running
// py.Main, whose Config.Modules hold Go functions until the end) call releaseHandle
// then, from Py_FinalizeEx, and it succeeds. The child wraps the handle class's __del__
// to report each release's outcome on fd 2, without swallowing errors.
func TestFuncReleasedAtFinalization(t *testing.T) {
	if err := Do(func() error {
		return Exec(`
import subprocess, sys
child = r"""
import os, gocfg
cls = type(gocfg.triple.__self__)
release = cls.__del__.__defaults__[0]
def __del__(self, release=release, write=os.write):
    try:
        release(self)
        write(2, b"released\n")
    except BaseException as e:
        write(2, b"release failed: " + repr(e).encode() + b"\n")
cls.__del__ = __del__
del cls, release, __del__
assert gocfg.triple(2) == 6
"""
r = subprocess.run([sys.executable, "-c", child], capture_output=True, timeout=60)
err = r.stderr.decode(errors="replace")
assert r.returncode == 0, (r.returncode, err)
assert "release failed" not in err and "Exception ignored" not in err, err
assert err.count("released") >= 2, err  # gocfg's functions, at least
`)
	}); err != nil {
		t.Fatal(err)
	}
}

package py

import (
	"bytes"
	"strings"
	"testing"
)

// The C API calls that return a pointer and a size through out-parameters
// (PyUnicode_AsUTF8AndSize, PyBytes_AsStringAndSize) take them through a pooled cell:
// locals passed as uintptr(unsafe.Pointer(&x)) moved to the heap on every call (1
// allocation for GoString's C path and quietStr, 2 for Bytes and UnsafeBytes, before
// 2026-11-29). An Object from Eval has no decoded value, so these reach C.

func evalNoPre(t *testing.T, src string) *Object {
	t.Helper()
	o, err := Eval(src)
	if err != nil {
		t.Fatal(err)
	}
	if o.pre != nil {
		t.Fatalf("Eval(%s) has a decoded value: the call would not reach C", src)
	}
	return o
}

// TestGoStringCPathAllocs: GoString of a str without a decoded value allocates its copy
// only, for an ASCII str and for one whose UTF-8 form CPython builds and caches.
func TestGoStringCPathAllocs(t *testing.T) {
	if err := Do(func() error {
		for _, c := range []struct{ src, want string }{
			{"'x' * 40", strings.Repeat("x", 40)},
			{"'\\u00e9\\u3042' * 8", strings.Repeat("éあ", 8)},
		} {
			o := evalNoPre(t, c.src)
			if got := testing.AllocsPerRun(1000, func() {
				if s, err := o.GoString(); err != nil || s != c.want {
					t.Fatalf("GoString(%s) = %q, %v", c.src, s, err)
				}
			}); got != 1 { // the copy
				t.Errorf("GoString(%s): %v allocations per call, want 1 (its copy; the size out-parameter escapes?)", c.src, got)
			}
			o.Close()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestBytesCPathAllocs: Bytes of a bytes object allocates its copy only; UnsafeBytes
// allocates nothing.
func TestBytesCPathAllocs(t *testing.T) {
	want := bytes.Repeat([]byte("abc"), 10)
	if err := Do(func() error {
		o := evalNoPre(t, "b'abc' * 10")
		defer o.Close()
		if got := testing.AllocsPerRun(1000, func() {
			if b, err := o.Bytes(); err != nil || !bytes.Equal(b, want) {
				t.Fatalf("Bytes = %q, %v", b, err)
			}
		}); got != 1 { // the copy
			t.Errorf("Bytes: %v allocations per call, want 1 (its copy; the pointer or size out-parameter escapes?)", got)
		}
		if got := testing.AllocsPerRun(1000, func() {
			if b, err := o.UnsafeBytes(); err != nil || !bytes.Equal(b, want) {
				t.Fatalf("UnsafeBytes = %q, %v", b, err)
			}
		}); got != 0 {
			t.Errorf("UnsafeBytes: %v allocations per call, want 0 (the pointer or size out-parameter escapes?)", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestQuietStrAllocs: quietStr allocates the copy only: nothing for its size
// out-parameter, nor for the str, which it releases as a raw reference (it wrapped it
// in an owned *Object, 3 more allocations, before 2026-11-29).
func TestQuietStrAllocs(t *testing.T) {
	if err := Do(func() error {
		o := evalNoPre(t, "12345678901234567890")
		defer o.Close()
		if got := testing.AllocsPerRun(1000, func() {
			if s := quietStr(call1(cObjectStr, o.p)); s != "12345678901234567890" {
				t.Fatalf("quietStr = %q", s)
			}
		}); got != 1 { // the copy
			t.Errorf("quietStr: %v allocations per call, want 1 (the copy; the str is wrapped, or the size out-parameter escapes?)", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestOutCellErrors: the failing calls still report their errors through the cell path,
// and leave no exception set; stock CPython raises TypeError for both.
func TestOutCellErrors(t *testing.T) {
	if err := Do(func() error {
		i := evalNoPre(t, "7")
		defer i.Close()
		if _, err := i.GoString(); err == nil || !strings.Contains(err.Error(), "TypeError") {
			t.Errorf("GoString(7) = %v, want a TypeError", err)
		}
		if _, err := i.Bytes(); err == nil || !strings.Contains(err.Error(), "TypeError") {
			t.Errorf("Bytes(7) = %v, want a TypeError", err)
		}
		if call0(cErrOccurred) != 0 {
			t.Error("an exception is left set")
			call0(cErrClear)
		}
		// A lone surrogate has no UTF-8 form: PyUnicode_AsUTF8AndSize fails.
		s := evalNoPre(t, "'\\ud800'")
		defer s.Close()
		if _, err := s.GoString(); err == nil || !strings.Contains(err.Error(), "UnicodeEncodeError") {
			t.Errorf("GoString('\\ud800') = %v, want a UnicodeEncodeError", err)
		}
		if got := quietStr(call1(cObjectStr, s.p)); got != "" {
			t.Errorf("quietStr('\\ud800') = %q, want \"\"", got)
		}
		if call0(cErrOccurred) != 0 {
			t.Error("an exception is left set")
			call0(cErrClear)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkGoStringC(b *testing.B) {
	Do(func() error {
		o, err := Eval("'x' * 40")
		if err != nil {
			b.Fatal(err)
		}
		defer o.Close()
		b.ReportAllocs()
		for b.Loop() {
			if _, err := o.GoString(); err != nil {
				b.Fatal(err)
			}
		}
		return nil
	})
}

func BenchmarkUnsafeBytesC(b *testing.B) {
	Do(func() error {
		o, err := Eval("b'abc' * 10")
		if err != nil {
			b.Fatal(err)
		}
		defer o.Close()
		b.ReportAllocs()
		for b.Loop() {
			if _, err := o.UnsafeBytes(); err != nil {
				b.Fatal(err)
			}
		}
		return nil
	})
}

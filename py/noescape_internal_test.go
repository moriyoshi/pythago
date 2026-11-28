package py

import (
	"bytes"
	"math/big"
	"strings"
	"testing"
)

// pinnedLease is a lease.Bytes whose pointer receiver boxes for free, as a server's
// request memory does.
type pinnedLease struct {
	b        []byte
	released int
}

func (l *pinnedLease) LeasedBytes() []byte { return l.b }
func (l *pinnedLease) ReleaseLease()       { l.released++ }

// TestSetValueLargeNoRebox: setValue converts a string or []byte over maxInline on its
// own (fromRaw) from the interface value it was given. Converting the type-switched
// value instead boxes it a second time, 1 allocation per value (2026-11-26: most WSGI
// environs, whose packed headers pass 256 bytes).
func TestSetValueLargeNoRebox(t *testing.T) {
	s := strings.Repeat("s", 4*maxInline)
	b := bytes.Repeat([]byte("b"), 4*maxInline)
	l := &pinnedLease{b: b}
	if err := Do(func() error {
		for _, c := range []struct {
			name string
			v    any
		}{
			{"string", any(s)},
			{"[]byte", any(b)},
			{"string at maxInline+1", any(s[:maxInline+1])},
			{"lease.Bytes", any(l)},
		} {
			var pv pyValue
			var arena []byte
			got := testing.AllocsPerRun(200, func() {
				if err := setValue(&pv, c.v, &arena); err != nil {
					t.Fatal(err)
				}
				if pv.tag != pvObject {
					t.Fatalf("%s: tag %d, want pvObject (converted on its own)", c.name, pv.tag)
				}
				releaseValues([]pyValue{pv})
			})
			if got != 0 {
				t.Errorf("setValue of a %d-byte %s: %v allocations, want 0 (the value boxed again for setObject?)", 4*maxInline, c.name, got)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if l.released != 201 {
		t.Errorf("lease released %d times, want once per conversion (201)", l.released)
	}
}

// TestLargeValuesRoundTrip: str and bytes values on both sides of maxInline, in a tuple,
// a list and a dict (an environ), come back from Python intact.
func TestLargeValuesRoundTrip(t *testing.T) {
	var vals []any
	for _, n := range []int{0, 1, maxInline - 1, maxInline, maxInline + 1, 4096, 1 << 20} {
		s := strings.Repeat("x", n)
		if n >= 2 {
			s = "<" + s[2:] + ">"
		}
		vals = append(vals, s, []byte(strings.ToUpper(s)))
	}
	if err := Do(func() error {
		check := func(what string, got any, want any) {
			t.Helper()
			switch w := want.(type) {
			case string:
				if g, ok := got.(string); !ok || g != w {
					t.Errorf("%s: a %d-byte str came back as %T of length %d", what, len(w), got, lenOf(got))
				}
			case []byte:
				if g, ok := got.([]byte); !ok || !bytes.Equal(g, w) {
					t.Errorf("%s: %d bytes came back as %T of length %d", what, len(w), got, lenOf(got))
				}
			}
		}
		o, err := From(Tuple(vals))
		if err != nil {
			return err
		}
		g, err := o.Go()
		o.Close()
		if err != nil {
			return err
		}
		for i, v := range g.([]any) {
			check("tuple", v, vals[i])
		}
		env := map[string]any{}
		for i, v := range vals {
			env[strings.Repeat("k", i)] = v
		}
		d, err := From(env)
		if err != nil {
			return err
		}
		g, err = d.Go()
		d.Close()
		if err != nil {
			return err
		}
		for k, v := range g.(map[any]any) {
			check("dict", v, env[k.(string)])
		}
		// Through a call: callValues describes its arguments with setValue too.
		id, err := Eval("lambda *a: a")
		if err != nil {
			return err
		}
		defer id.Close()
		r, err := id.Call(vals...)
		if err != nil {
			return err
		}
		g, err = r.Go()
		r.Close()
		if err != nil {
			return err
		}
		for i, v := range g.([]any) {
			check("call", v, vals[i])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func lenOf(v any) int {
	switch v := v.(type) {
	case string:
		return len(v)
	case []byte:
		return len(v)
	}
	return -1
}

// TestReleaseNoAlloc: Release takes the admission slot C reports through a cell that
// does not escape per call (1 allocation per detached write, read or sendfile before
// 2026-11-28).
func TestReleaseNoAlloc(t *testing.T) {
	if err := Do(func() error {
		Release(func() {}) // warm
		if got := testing.AllocsPerRun(1000, func() { Release(func() {}) }); got != 0 {
			t.Errorf("Release: %v allocations per call, want 0 (the slot's out-parameter escapes?)", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestReleaseDetaches: fn runs with no thread state attached and the outer Do's
// admission slot given back, both restored afterwards. A Do inside Release attaches
// again without a slot (it is nested), so its own Release has none to give back.
func TestReleaseDetaches(t *testing.T) {
	get := symbol("PyThreadState_GetUnchecked")
	if get == 0 {
		t.Fatal("PyThreadState_GetUnchecked is not in the image")
	}
	if err := Do(func() error {
		ts, held := call0(get), len(slots)
		if ts == 0 {
			t.Fatal("no thread state inside Do")
		}
		Release(func() {
			if call0(get) != 0 {
				t.Error("a thread state is attached inside Release")
			}
			if n := len(slots); n != held-1 {
				t.Errorf("%d slots held inside Release, want %d (the outer Do's given back)", n, held-1)
			}
			if err := Do(func() error {
				Release(func() {
					if call0(get) != 0 {
						t.Error("a thread state is attached inside a nested Release")
					}
					if n := len(slots); n != held-1 {
						t.Errorf("%d slots held inside the nested Release, want %d", n, held-1)
					}
				})
				if call0(get) == 0 {
					t.Error("no thread state attached after the nested Release")
				}
				if n := len(slots); n != held-1 {
					t.Errorf("%d slots held after the nested Release, want %d (the nested Do took none)", n, held-1)
				}
				return nil
			}); err != nil {
				t.Error(err)
			}
		})
		if got := call0(get); got != ts {
			t.Errorf("thread state %#x after Release, want %#x", got, ts)
		}
		if n := len(slots); n != held {
			t.Errorf("%d slots held after Release, want %d", n, held)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestInt64CPathNoAlloc: Int64 and Go of an int without a decoded value (C's
// PyLong_AsLongLongAndOverflow) take its overflow flag through a cell that does not
// escape per call.
func TestInt64CPathNoAlloc(t *testing.T) {
	if err := Do(func() error {
		o, err := From(int64(1) << 40)
		if err != nil {
			return err
		}
		defer o.Close()
		if o.pre != nil {
			t.Fatal("From's int has a decoded value: Int64 would not reach C")
		}
		if got := testing.AllocsPerRun(1000, func() {
			if n, err := o.Int64(); err != nil || n != 1<<40 {
				t.Fatalf("Int64 = %d, %v", n, err)
			}
		}); got != 0 {
			t.Errorf("Int64: %v allocations per call, want 0 (the overflow out-parameter escapes?)", got)
		}
		if got := testing.AllocsPerRun(1000, func() {
			if v, err := o.Go(); err != nil || v != any(int64(1)<<40) {
				t.Fatalf("Go = %v, %v", v, err)
			}
		}); got != 1 { // the int64 result's box
			t.Errorf("Go of an int: %v allocations per call, want 1 (its result's box)", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestInt64Overflow: Int64 still errors for an int that does not fit, either way, and
// returns the bounds and -1 (PyLong's error value) as values; Go returns a *big.Int
// beyond the bounds. Stock CPython: int.bit_length() > 63 does not fit a long long.
func TestInt64Overflow(t *testing.T) {
	big1 := func(s string) *big.Int { b, _ := new(big.Int).SetString(s, 10); return b }
	if err := Do(func() error {
		for _, c := range []struct {
			src  string
			want int64
			fits bool
		}{
			{"-1", -1, true},
			{"2**63 - 1", 1<<63 - 1, true},
			{"-2**63", -1 << 63, true},
			{"2**63", 0, false},
			{"-2**63 - 1", 0, false},
			{"10**40", 0, false},
			{"-10**40", 0, false},
		} {
			o, err := Eval(c.src)
			if err != nil {
				return err
			}
			n, err := o.Int64()
			switch {
			case c.fits && (err != nil || n != c.want):
				t.Errorf("Int64(%s) = %d, %v; want %d", c.src, n, err, c.want)
			case !c.fits && (err == nil || err.Error() != "py: int does not fit in int64"):
				t.Errorf("Int64(%s) = %d, %v; want the error \"py: int does not fit in int64\"", c.src, n, err)
			}
			if call0(cErrOccurred) != 0 {
				t.Errorf("Int64(%s) left an exception set", c.src)
				call0(cErrClear)
			}
			v, err := o.Go()
			o.Close()
			if err != nil {
				return err
			}
			if c.fits {
				if v != any(c.want) {
					t.Errorf("Go(%s) = %T %v, want int64 %d", c.src, v, v, c.want)
				}
				continue
			}
			s, err := Eval("str(" + c.src + ")")
			if err != nil {
				return err
			}
			text, _ := s.GoString()
			s.Close()
			if b, ok := v.(*big.Int); !ok || b.Cmp(big1(text)) != 0 {
				t.Errorf("Go(%s) = %T %v, want *big.Int %s", c.src, v, v, text)
			}
		}
		// Not an int: the TypeError, not the overflow.
		o, err := Eval("'7'")
		if err != nil {
			return err
		}
		defer o.Close()
		if _, err := o.Int64(); err == nil || !strings.Contains(err.Error(), "TypeError") {
			t.Errorf("Int64('7') = %v, want a TypeError", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The out-parameter cells and the single boxing, timed (with -benchmem).

func BenchmarkRelease(b *testing.B) {
	Do(func() error {
		b.ReportAllocs()
		for b.Loop() {
			Release(func() {})
		}
		return nil
	})
}

func BenchmarkInt64C(b *testing.B) {
	Do(func() error {
		o, err := From(int64(1) << 40)
		if err != nil {
			b.Fatal(err)
		}
		defer o.Close()
		b.ReportAllocs()
		for b.Loop() {
			if _, err := o.Int64(); err != nil {
				b.Fatal(err)
			}
		}
		return nil
	})
}

func BenchmarkSetValueLarge(b *testing.B) {
	v := any(strings.Repeat("s", 1024))
	Do(func() error {
		var pv pyValue
		var arena []byte
		b.ReportAllocs()
		for b.Loop() {
			if err := setValue(&pv, v, &arena); err != nil {
				b.Fatal(err)
			}
			decRef(uintptr(pv.a))
		}
		return nil
	})
}

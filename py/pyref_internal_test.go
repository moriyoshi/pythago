package py

import (
	"strings"
	"testing"

	"github.com/moriyoshi/pythago/internal/pyref"
)

// TestRefStolen: every conversion that may meet a pyref.Ref steals it, exactly once,
// whether it succeeds or fails, and whichever side of the failing value the Ref is on (a
// Ref before it was converted and is released with what was; one after it, which the
// conversion never reached, is released by dropRef, also inside a Tuple or []any; C
// consumes those it was handed when it fails). The object's reference count is the same
// after each case as before.
func TestRefStolen(t *testing.T) {
	if err := Do(func() error {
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
		ref := func() pyref.Ref { incRef(o.p); return pyref.Ref{P: o.p} }
		bad := struct{}{} // From cannot convert it
		var lr ListResult
		before := refs()
		for _, c := range []struct {
			name  string
			conv  func() (*Object, error)
			fails bool
		}{
			{"From", func() (*Object, error) { return From(ref()) }, false},
			{"From of a Tuple", func() (*Object, error) { return From(Tuple{1, ref(), "x"}) }, false},
			{"From of a []any in a Tuple", func() (*Object, error) { return From(Tuple{[]any{ref()}}) }, false},
			{"From of a map", func() (*Object, error) { return From(map[string]any{"k": ref()}) }, false},
			{"ListResult.Build", func() (*Object, error) { return lr.Build([]any{ref(), 2}) }, false}, // closed below
			{"a Func's result", func() (*Object, error) {
				p, borrowed, err := returnValue(Tuple{0, ref()})
				if err != nil || borrowed != 0 {
					t.Fatalf("returnValue: %v, borrowed %d", err, borrowed)
				}
				return own(p), nil
			}, false},
			{"Call", func() (*Object, error) { return id.Call(ref(), 1) }, false},
			{"CallArgs", func() (*Object, error) { return id.CallArgs(Any(ref()), Int(1)) }, false},
			{"From of a Tuple, failing before it", func() (*Object, error) { return From(Tuple{bad, ref()}) }, true},
			{"From of a Tuple, failing after it", func() (*Object, error) { return From(Tuple{ref(), bad}) }, true},
			{"From of a Tuple, failing before a nested one", func() (*Object, error) {
				return From(Tuple{bad, []any{1, Tuple{ref()}}, ref()})
			}, true},
			{"ListResult.Build, failing before it", func() (*Object, error) { return lr.Build([]any{bad, ref()}) }, true},
			{"Call, failing before it", func() (*Object, error) { return id.Call(bad, ref()) }, true},
			{"CallArgs, failing before it", func() (*Object, error) { return id.CallArgs(Any(bad), Any(ref())) }, true},
			{"CallArgs, failing in C, with it in a Tuple", func() (*Object, error) {
				return id.CallArgs(Str("\xff"), Any(Tuple{ref()}))
			}, true},
		} {
			r, err := c.conv()
			switch {
			case c.fails && err == nil:
				t.Errorf("%s: no error", c.name)
			case !c.fails && err != nil:
				t.Errorf("%s: %v", c.name, err)
			case !c.fails:
				if s, _ := r.Repr(); !strings.Contains(s, "object at") {
					t.Errorf("%s: %s does not hold the object", c.name, s)
				}
			}
			r.Close()
			if after := refs(); after != before {
				t.Errorf("%s: the object's reference count went from %d to %d", c.name, before, after)
				before = after // one failure each
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestTakeRef: pyref.Take takes each kind of lease as its TakeObject does, and refuses
// a closed lease, and anything else, without taking it.
func TestTakeRef(t *testing.T) {
	if err := Do(func() error {
		check := func(name string, lease any, want string) {
			t.Helper()
			ref, err := pyref.Take(lease)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			o := own(ref.P)
			defer o.Close()
			if s, _ := o.Repr(); s != want && !strings.HasPrefix(s, want) {
				t.Errorf("%s: took %s, want %s", name, s, want)
			}
		}
		check("a nil *OwnedBuffer", (*OwnedBuffer)(nil), "None")
		check("a nil *String", (*String)(nil), "None")
		check("an *OwnedBuffer of Go memory", NewOwnedBuffer([]byte("go"), true), "<memory at")
		s, err := NewString("text")
		if err != nil {
			return err
		}
		check("a *String", s, "'text'")
		if _, err := pyref.Take(s); err == nil {
			t.Error("a taken *String was taken again")
		}
		closed := NewOwnedBuffer([]byte("x"), false)
		closed.Close()
		if _, err := pyref.Take(closed); err == nil || !strings.Contains(err.Error(), "closed or transferred") {
			t.Errorf("a closed *OwnedBuffer: %v, want a closed-or-transferred error", err)
		}
		if _, err := pyref.Take("not a lease"); err == nil {
			t.Error("a string was taken as a lease")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

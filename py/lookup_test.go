package py_test

import (
	"fmt"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// lookupClasses are the objects the lookup tests probe: attributes that exist, are
// missing, are None, or whose lookup raises AttributeError or another exception.
const lookupClasses = `
class Probe:
    present = 1
    nothing = None
    @property
    def bad(self):
        raise ValueError("bad property")
    @property
    def gone(self):
        raise AttributeError("gone property")
    def __getattr__(self, name):
        if name == "dyn":
            return 5
        if name == "dynbad":
            raise KeyError("from __getattr__")
        raise AttributeError(name)
probe = Probe()
five = 5
class Missing(dict):
    def __missing__(self, key):
        return "default for " + key
class Mapping:
    def __getitem__(self, key):
        if key == "k":
            return "v"
        if key == "boom":
            raise ValueError("boom")
        raise KeyError(key)
    def __delitem__(self, key):
        raise ValueError("cannot delete")
class Container:
    def __contains__(self, v):
        if v == "boom":
            raise ValueError("boom")
        return v == "yes"
def stock(f):
    # f()'s value, or the exception it raises, as text
    try:
        return "ok " + repr(f())
    except Exception as e:
        return type(e).__name__ + ": " + str(e)
`

// outcome renders a lookup's result as stock renders the Python counterpart's.
func outcome(v any, err error) string {
	if err != nil {
		pe, ok := err.(*py.Error)
		if !ok {
			return "go error: " + err.Error()
		}
		return pe.Type + ": " + pe.Message
	}
	if o, ok := v.(*py.Object); ok {
		if o == nil {
			return "ok <missing>"
		}
		s, _ := o.Repr()
		return "ok " + s
	}
	if b, ok := v.(bool); ok {
		if b {
			return "ok True"
		}
		return "ok False"
	}
	return fmt.Sprint("ok ", v)
}

func stockOutcome(t *testing.T, src string) string {
	t.Helper()
	o := evalObj(t, "stock(lambda: "+src+")")
	defer o.Close()
	s, err := o.GoString()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// HasAttr is hasattr; LookupAttr is getattr(o, name, <missing>): both clear only an
// AttributeError, and return any other exception (compared with stock).
func TestAttrLookups(t *testing.T) {
	do(t, func() error {
		if err := py.Exec(lookupClasses + "_missing = type('<missing>', (), {'__repr__': lambda s: '<missing>'})()"); err != nil {
			return err
		}
		probe := evalObj(t, "probe")
		defer probe.Close()
		for _, name := range []string{"present", "nothing", "absent", "bad", "gone", "dyn", "dynbad", "__class__"} {
			has, err := probe.HasAttr(name)
			if got, want := outcome(has, err), stockOutcome(t, fmt.Sprintf("hasattr(probe, %q)", name)); got != want {
				t.Errorf("HasAttr(%s) = %s, stock %s", name, got, want)
			}
			v, ok, err := probe.LookupAttr(name)
			if ok != (v != nil) || (err != nil && ok) {
				t.Errorf("LookupAttr(%s): %v, %v, %v", name, v, ok, err)
			}
			if got, want := outcome(v, err), stockOutcome(t, fmt.Sprintf("getattr(probe, %q, _missing)", name)); got != want {
				t.Errorf("LookupAttr(%s) = %s, stock %s", name, got, want)
			}
			v.Close()
		}
		return nil
	})
}

// LookupItem clears only a KeyError, as dict.get does (compared with o[key] in stock,
// whose KeyError is the missing case).
func TestLookupItem(t *testing.T) {
	do(t, func() error {
		if err := py.Exec(lookupClasses + "d = {'a': 1, 'n': None, 2: 'two'}\nm = Missing(a=1)\nl = [10, 20]\nmp = Mapping()"); err != nil {
			return err
		}
		for _, c := range []struct {
			obj string
			key any
			src string // the key as Python source
		}{
			{"d", "a", "'a'"}, {"d", "n", "'n'"}, {"d", "z", "'z'"}, {"d", 2, "2"},
			{"d", []any{1}, "[1]"},               // unhashable: TypeError
			{"m", "a", "'a'"}, {"m", "z", "'z'"}, // __missing__
			{"l", 1, "1"}, {"l", 5, "5"}, // IndexError is not cleared
			{"mp", "k", "'k'"}, {"mp", "x", "'x'"}, {"mp", "boom", "'boom'"},
			{"five", 0, "0"}, // not subscriptable
		} {
			o := evalObj(t, c.obj)
			v, ok, err := o.LookupItem(c.key)
			o.Close()
			if ok != (v != nil) || (err != nil && ok) {
				t.Errorf("LookupItem(%s[%s]): %v, %v, %v", c.obj, c.src, v, ok, err)
			}
			got := outcome(v, err)
			v.Close()
			want := stockOutcome(t, c.obj+"["+c.src+"]")
			if len(want) > 9 && want[:9] == "KeyError:" {
				want = "ok <missing>"
			}
			if got != want {
				t.Errorf("LookupItem(%s[%s]) = %s, stock %s", c.obj, c.src, got, want)
			}
		}
		return nil
	})
}

// DelAttr and DelItem are del o.name and del o[key]; Contains is the in operator
// (compared with stock).
func TestDelAndContains(t *testing.T) {
	do(t, func() error {
		if err := py.Exec(lookupClasses + `
class Obj:
    pass
def fresh():
    global o, d, mp
    o = Obj(); o.a = 1
    d = {'a': 1, 2: 'two'}
    mp = Mapping()
fresh()
def deleted(src):
    fresh()
    exec(src, globals())
    return (vars(o), d)
`); err != nil {
			return err
		}
		// del through Go on fresh objects, then the same del in Python on fresh ones: the
		// same outcome, and the same objects left.
		compare := func(what string, op func(o *py.Object) error, obj, stmt string) {
			t.Helper()
			if err := py.Exec("fresh()"); err != nil {
				t.Fatal(err)
			}
			o := evalObj(t, obj)
			got := outcome(nil, op(o))
			o.Close()
			if got == "ok <nil>" {
				got = "ok " + evalRepr(t, "(vars(o), d)")
			}
			if want := stockOutcome(t, fmt.Sprintf("deleted(%q)", stmt)); got != want {
				t.Errorf("%s = %s, stock %s", what, got, want)
			}
		}
		for _, c := range []struct {
			obj, name string
		}{{"o", "a"}, {"o", "b"}, {"probe", "present"}, {"five", "real"}} {
			compare("DelAttr("+c.obj+"."+c.name+")", func(o *py.Object) error { return o.DelAttr(c.name) }, c.obj, "del "+c.obj+"."+c.name)
		}
		for _, c := range []struct {
			obj string
			key any
			src string
		}{{"d", "a", "'a'"}, {"d", 2, "2"}, {"d", "z", "'z'"}, {"d", []any{}, "[]"}, {"mp", "k", "'k'"}, {"five", 0, "0"}} {
			compare("DelItem("+c.obj+"["+c.src+"])", func(o *py.Object) error { return o.DelItem(c.key) }, c.obj, "del "+c.obj+"["+c.src+"]")
		}
		for _, c := range []struct {
			obj string
			v   any
			src string
		}{
			{"[1, 2, 3]", 2, "2"}, {"[1, 2, 3]", 4, "4"}, {"'xyz'", "y", "'y'"}, {"'xyz'", 1, "1"},
			{"{'a': 1}", "a", "'a'"}, {"{'a': 1}", 1, "1"}, {"{'a': 1}", []any{}, "[]"},
			{"Container()", "yes", "'yes'"}, {"Container()", "no", "'no'"}, {"Container()", "boom", "'boom'"},
			{"iter(range(3))", 1, "1"}, {"five", 1, "1"}, {"None", nil, "None"},
		} {
			o := evalObj(t, c.obj)
			in, err := o.Contains(c.v)
			o.Close()
			if got, want := outcome(in, err), stockOutcome(t, c.src+" in "+c.obj); got != want {
				t.Errorf("Contains(%s in %s) = %s, stock %s", c.src, c.obj, got, want)
			}
		}
		return nil
	})
}

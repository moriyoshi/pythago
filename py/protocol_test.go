package py_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// builtin returns builtins.name, failing the test if it is missing.
func builtin(t *testing.T, name string) *py.Object {
	t.Helper()
	o, err := py.Builtin(name)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// pyErr returns err as an *py.Error, failing the test if it is not one.
func pyErr(t *testing.T, err error) *py.Error {
	t.Helper()
	var pe *py.Error
	if !errors.As(err, &pe) {
		t.Fatalf("got %v (%T), want a *py.Error", err, err)
	}
	return pe
}

// ints collects the items of an Iterator as int64s.
func ints(t *testing.T, it *py.Iterator) []int64 {
	t.Helper()
	var out []int64
	for it.Next() {
		n, err := it.Item().Int64()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// Iter, Next and Item step through an iterator as a for loop does; an exception raised
// mid-iteration ends it and surfaces through Err; the iterator is released when the
// iteration ends, and by Close before then.
func TestIterator(t *testing.T) {
	do(t, func() error {
		if err := py.Exec(`
import weakref
events = []
def gen(n, fail=None):
    try:
        for i in range(n):
            events.append(("yield", i))
            yield i
        if fail:
            raise ValueError(fail)
    finally:
        events.append("finally")
class Steps:
    # an iterator whose __next__ raises StopIteration itself
    def __init__(self): self.i = 0
    def __iter__(self): return self
    def __next__(self):
        self.i += 1
        if self.i > 3:
            raise StopIteration
        return self.i * 10
class BadIter:
    def __iter__(self): return 42
def err_of(src):
    try:
        exec(src, globals())
    except Exception as e:
        return type(e).__name__ + ": " + str(e)
`); err != nil {
			return err
		}
		eval := func(expr string) *py.Object {
			t.Helper()
			o, err := py.Eval(expr)
			if err != nil {
				t.Fatal(err)
			}
			return o
		}
		events := func() string {
			t.Helper()
			o := eval("repr(events)")
			defer o.Close()
			s, _ := o.GoString()
			if err := py.Exec("events.clear()"); err != nil {
				t.Fatal(err)
			}
			return s
		}

		// A plain range, against list() of the same.
		r := eval("range(5)")
		defer r.Close()
		it, err := r.Iter()
		if err != nil {
			return err
		}
		if it.Item() != nil {
			t.Errorf("Item before Next = %v, want nil", it.Item())
		}
		if got := fmt.Sprint(ints(t, it)); got != "[0 1 2 3 4]" {
			t.Errorf("range(5): %s", got)
		}
		if it.Err() != nil || it.Next() || it.Item() != nil {
			t.Errorf("after the end: Err %v, Next true or Item %v", it.Err(), it.Item())
		}
		it.Close()
		it.Close() // a second Close does nothing

		// Exhaustion releases the iterator before Close: no reference to the generator
		// is left.
		if err := py.Exec("g = gen(2); ref = weakref.ref(g)"); err != nil {
			return err
		}
		g := eval("g")
		if err := py.Exec("del g"); err != nil {
			return err
		}
		it, err = g.Iter()
		g.Close()
		if err != nil {
			return err
		}
		if got := fmt.Sprint(ints(t, it)); got != "[0 1]" {
			t.Errorf("gen(2): %s", got)
		}
		if e := events(); e != "[('yield', 0), ('yield', 1), 'finally']" {
			t.Errorf("events after exhaustion: %s", e)
		}
		if s := evalRepr(t, "ref()"); s != "None" {
			t.Errorf("after exhaustion, before Close, the generator is still referenced: %s", s)
		}
		it.Close()

		// An exception mid-iteration: the items before it, then Err.
		g = eval("gen(2, 'mid-iteration')")
		it, err = g.Iter()
		g.Close()
		if err != nil {
			return err
		}
		if got := fmt.Sprint(ints(t, it)); got != "[0 1]" {
			t.Errorf("gen(2, fail): %s", got)
		}
		pe := pyErr(t, it.Err())
		if pe.Type != "ValueError" || pe.Message != "mid-iteration" || !strings.Contains(pe.Traceback, ", in gen\n") {
			t.Errorf("Err: %q %q\n%s", pe.Type, pe.Message, pe.Traceback)
		}
		if it.Next() || it.Err() != pe {
			t.Errorf("Next after the exception: true, or Err changed to %v", it.Err())
		}
		it.Close()
		if it.Err() != pe {
			t.Errorf("Close changed Err to %v", it.Err())
		}
		events()

		// Close before the end releases the generator (and its frame: finally runs), and
		// the current item; the item's *Object panics once released.
		if err := py.Exec("g = gen(5); ref = weakref.ref(g)"); err != nil {
			return err
		}
		g = eval("g")
		if err := py.Exec("del g"); err != nil {
			return err
		}
		it, err = g.Iter()
		g.Close()
		if err != nil {
			return err
		}
		if !it.Next() {
			t.Fatal("no first item")
		}
		item := it.Item()
		kept := item.NewRef()
		it.Close()
		alive := eval("ref() is not None")
		if b, _ := alive.Truth(); b {
			t.Error("the generator outlived Close")
		}
		if e := events(); e != "[('yield', 0), 'finally']" {
			t.Errorf("events after Close: %s", e)
		}
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "borrowed *Object was used after") {
					t.Errorf("an item used after Close: recover() = %v", r)
				}
			}()
			item.Int64()
		}()
		if n, err := kept.Int64(); n != 0 || err != nil {
			t.Errorf("a NewRef of the item after Close: %d %v", n, err)
		}
		kept.Close()

		// __next__ raising StopIteration ends the iteration cleanly.
		s := eval("Steps()")
		defer s.Close()
		it, err = s.Iter()
		if err != nil {
			return err
		}
		if got := fmt.Sprint(ints(t, it)); got != "[10 20 30]" || it.Err() != nil {
			t.Errorf("Steps: %s, Err %v", got, it.Err())
		}
		it.Close()

		// iter() failures, with iter()'s exceptions (compared with stock below).
		for _, c := range []struct{ expr, stock string }{
			{"5", "iter(5)"},
			{"BadIter()", "iter(BadIter())"},
		} {
			o := eval(c.expr)
			_, err := o.Iter()
			o.Close()
			pe := pyErr(t, err)
			want := eval(fmt.Sprintf("err_of(%q)", c.stock))
			ws, _ := want.GoString()
			want.Close()
			if pe.Error() != ws {
				t.Errorf("Iter of %s: %q, stock %q", c.expr, pe.Error(), ws)
			}
		}
		return nil
	})
}

// Each yields the remaining items; breaking out leaves the Iterator open where it was.
func TestIteratorEach(t *testing.T) {
	do(t, func() error {
		r := evalObj(t, "iter(range(6))")
		defer r.Close()
		it, err := r.Iter()
		if err != nil {
			return err
		}
		defer it.Close()
		var first []int64
		for item := range it.Each {
			n, _ := item.Int64()
			first = append(first, n)
			if n == 2 {
				break
			}
		}
		rest := ints(t, it)
		if fmt.Sprint(first, rest) != "[0 1 2] [3 4 5]" {
			t.Errorf("Each then Next: %v %v", first, rest)
		}
		return it.Err()
	})
}

// ForEach calls fn per item; an error from fn stops the iteration there and is returned
// as it is, an exception from the iterator is returned, and the iterator is released
// before ForEach returns.
func TestForEach(t *testing.T) {
	do(t, func() error {
		if err := py.Exec(`
advanced = 0
closed = False
def counting(n, fail=False):
    global advanced, closed
    try:
        for i in range(n):
            advanced += 1
            yield i
        if fail:
            raise KeyError("from the generator")
    finally:
        closed = True
`); err != nil {
			return err
		}
		state := func() string {
			o := evalObj(t, "f'{advanced} {closed}'")
			defer o.Close()
			s, _ := o.GoString()
			if err := py.Exec("advanced, closed = 0, False"); err != nil {
				t.Fatal(err)
			}
			return s
		}

		l := evalObj(t, "[1, 2, 3, 4]")
		defer l.Close()
		var sum int64
		if err := l.ForEach(func(item *py.Object) error {
			n, err := item.Int64()
			sum += n
			return err
		}); err != nil || sum != 10 {
			t.Errorf("sum %d, %v", sum, err)
		}

		stop := errors.New("stop here")
		g := evalObj(t, "counting(10)")
		var seen []int64
		err := g.ForEach(func(item *py.Object) error {
			n, _ := item.Int64()
			seen = append(seen, n)
			if n == 2 {
				return fmt.Errorf("wrapped: %w", stop)
			}
			return nil
		})
		g.Close()
		if !errors.Is(err, stop) || fmt.Sprint(seen) != "[0 1 2]" {
			t.Errorf("early stop: %v, saw %v", err, seen)
		}
		if s := state(); s != "3 True" { // advanced 3 times, then closed by ForEach
			t.Errorf("after the early stop, advanced/closed: %s", s)
		}

		g = evalObj(t, "counting(2, fail=True)")
		seen = nil
		err = g.ForEach(func(item *py.Object) error {
			n, _ := item.Int64()
			seen = append(seen, n)
			return nil
		})
		g.Close()
		if pe := pyErr(t, err); pe.Type != "KeyError" || fmt.Sprint(seen) != "[0 1]" {
			t.Errorf("iterator exception: %v, saw %v", err, seen)
		}
		if s := state(); s != "2 True" {
			t.Errorf("after the exception, advanced/closed: %s", s)
		}

		// A dict iterates over its keys; changing its size mid-iteration raises, as in
		// a Python for loop.
		d := evalObj(t, "{'a': 1, 'b': 2}")
		defer d.Close()
		var keys []string
		err = d.ForEach(func(k *py.Object) error {
			s, err := k.GoString()
			keys = append(keys, s)
			if err != nil {
				return err
			}
			return d.SetItem(s+s, 0)
		})
		if pe := pyErr(t, err); pe.Type != "RuntimeError" || pe.Message != "dictionary changed size during iteration" || fmt.Sprint(keys) != "[a]" {
			t.Errorf("dict mutated during ForEach: %v, keys %v", err, keys)
		}

		o := evalObj(t, "3")
		defer o.Close()
		if err := o.ForEach(func(*py.Object) error { return nil }); pyErr(t, err).Type != "TypeError" {
			t.Errorf("ForEach of an int: %v", err)
		}
		return nil
	})
}

var setupRaiseModule sync.Once

// raiseModule is goraise, Go functions that raise through NewError, Raise and OSError.
func raiseModule(t *testing.T) {
	setupRaiseModule.Do(func() {
		do(t, func() error {
			goErr, err := py.NewException("goraise.GoError", nil)
			if err != nil {
				return err
			}
			defer goErr.Close()
			valueError := builtin(t, "ValueError")
			defer valueError.Close()
			lookupError := builtin(t, "LookupError")
			defer lookupError.Close()
			goLookup, err := py.NewException("goraise.GoLookupError", lookupError)
			if err != nil {
				return err
			}
			defer goLookup.Close()
			m, err := py.NewModule("goraise", map[string]any{
				"GoError":       goErr,
				"GoLookupError": goLookup,
				// value_error(msg) raises ValueError(msg).
				"value_error": py.Func(func(args []*py.Object, _ py.Kwargs) (any, error) {
					ve, err := py.Builtin("ValueError")
					if err != nil {
						return nil, err
					}
					defer ve.Close()
					return nil, py.NewError(ve, args[0])
				}),
				// new_error(cls, *args) raises cls(*args).
				"new_error": py.Func(func(args []*py.Object, _ py.Kwargs) (any, error) {
					rest := make([]any, len(args)-1)
					for i, a := range args[1:] {
						rest[i] = a
					}
					return nil, py.NewError(args[0], rest...)
				}),
				// raise_(exc) raises exc, as raise exc does.
				"raise_": py.Func(func(args []*py.Object, _ py.Kwargs) (any, error) {
					return nil, py.Raise(args[0])
				}),
				// passthru(f) calls f and returns its error as it is.
				"passthru": py.Func(func(args []*py.Object, _ py.Kwargs) (any, error) {
					return args[0].Call()
				}),
				// go_error(msg) raises goraise.GoError(msg), wrapped in a Go error.
				"go_error": py.Func(func(args []*py.Object, _ py.Kwargs) (any, error) {
					m, err := py.Import("goraise")
					if err != nil {
						return nil, err
					}
					defer m.Close()
					cls, err := m.Attr("GoError")
					if err != nil {
						return nil, err
					}
					defer cls.Close()
					msg, _ := args[0].GoString()
					return nil, fmt.Errorf("context: %w", py.NewError(cls, msg))
				}),
			})
			if err != nil {
				return err
			}
			m.Close()
			return nil
		})
	})
}

// An error from NewError or Raise, returned from a Func, raises that exception in Python,
// as the raise statement would (the same type, message, identity and __context__), while
// an exception passing through Go is left as it was; the TypeErrors for what cannot be
// raised are stock's.
func TestRaiseFromFunc(t *testing.T) {
	raiseModule(t)
	do(t, func() error {
		return py.Exec(`
import goraise
def caught(f, *a):
    try:
        f(*a)
    except BaseException as e:
        return e
    raise AssertionError("nothing raised")

e = caught(goraise.value_error, "bad value")
assert type(e) is ValueError and e.args == ("bad value",), repr(e)
assert e.__context__ is None and e.__cause__ is None, (e.__context__, e.__cause__)
assert e.__traceback__ is not None

# Raised while another exception is handled: __context__ is that one, as with raise.
def stock_in_except():
    try:
        raise KeyError("handled")
    except KeyError:
        raise ValueError("in except")
def go_in_except():
    try:
        raise KeyError("handled")
    except KeyError:
        goraise.value_error("in except")
s, g = caught(stock_in_except), caught(go_in_except)
assert type(g) is type(s) and g.args == s.args, (g, s)
assert type(g.__context__) is KeyError and g.__context__.args == ("handled",), repr(g.__context__)
assert g.__suppress_context__ == s.__suppress_context__ == False

# NewError with arguments, and a Go-made class.
e = caught(goraise.new_error, OSError, 2, "No such file or directory", "x")
assert type(e) is FileNotFoundError and e.errno == 2 and e.filename == "x", repr(e)
e = caught(goraise.go_error, "made in Go")
assert type(e) is goraise.GoError and str(e) == "made in Go", repr(e)
assert goraise.GoError.__module__ == "goraise" and goraise.GoError.__name__ == "GoError"
assert goraise.GoError.__mro__ == (goraise.GoError, Exception, BaseException, object), goraise.GoError.__mro__
assert issubclass(goraise.GoLookupError, LookupError)

# Raise: an instance is raised itself, keeping its traceback; a class is called.
x = RuntimeError("instance")
e = caught(goraise.raise_, x)
assert e is x and e.__traceback__ is not None
try:
    raise KeyError("first")
except KeyError as k:
    first = k
n = len(__import__("traceback").extract_tb(first.__traceback__))
e = caught(goraise.raise_, first)
assert e is first and len(__import__("traceback").extract_tb(e.__traceback__)) > n
e = caught(goraise.raise_, IndexError)
assert type(e) is IndexError and e.args == (), repr(e)

# What raise refuses, with raise's messages.
class Weird(Exception):
    def __new__(cls, *a):
        return 7
def stock_raise(v):
    raise v
for v in (42, "text", Weird, int):
    s, g = caught(stock_raise, v), caught(goraise.raise_, v)
    assert type(g) is type(s) is TypeError and str(g) == str(s), (v, g, s)
s, g = caught(lambda: stock_raise(Weird("x"))), caught(goraise.new_error, Weird, "x")
assert type(g) is type(s) and str(g) == str(s), (g, s)

# A Python exception through Go keeps its identity, traceback and context.
def inner():
    try:
        raise KeyError("ctx")
    except KeyError:
        raise ValueError("inner")
e = caught(goraise.passthru, inner)
assert type(e) is ValueError and type(e.__context__) is KeyError
def passthru_in_except():
    try:
        raise IndexError("outer handled")
    except IndexError:
        goraise.passthru(inner)
e = caught(passthru_in_except)
assert type(e.__context__) is KeyError, repr(e.__context__)  # not the handled IndexError

# SystemExit raised from Go.
e = caught(goraise.new_error, SystemExit, 3)
assert type(e) is SystemExit and e.code == 3
`)
	})
}

// NewError, Raise and OSError return *Error values describing the exception, which
// Error.Matches matches as an except clause would.
func TestNewErrorValue(t *testing.T) {
	raiseModule(t)
	do(t, func() error {
		ve := builtin(t, "ValueError")
		defer ve.Close()
		pe := pyErr(t, py.NewError(ve, "bad", 2))
		if pe.Type != "ValueError" || pe.Message != "('bad', 2)" || pe.Traceback != "" {
			t.Errorf("NewError: %q %q %q", pe.Type, pe.Message, pe.Traceback)
		}
		se := builtin(t, "SystemExit")
		defer se.Close()
		if st, ok := pyErr(t, py.NewError(se, 4)).SystemExit(); st != 4 || !ok {
			t.Errorf("SystemExit(4): %d %v", st, ok)
		}
		// A conversion failure is the error itself.
		if err := py.NewError(ve, struct{}{}); err == nil || strings.Contains(err.Error(), "ValueError") {
			t.Errorf("NewError with an unconvertible argument: %v", err)
		}
		// A class that is not an exception.
		i := builtin(t, "int")
		defer i.Close()
		if pe := pyErr(t, py.NewError(i, 5)); pe.Type != "TypeError" || pe.Message != "exceptions must derive from BaseException" {
			t.Errorf("NewError(int): %v", pe)
		}
		m, err := py.Import("goraise")
		if err != nil {
			return err
		}
		defer m.Close()
		goErr, err := m.Attr("GoError")
		if err != nil {
			return err
		}
		defer goErr.Close()
		if pe := pyErr(t, py.NewError(goErr, "x")); pe.Type != "goraise.GoError" || pe.Message != "x" {
			t.Errorf("NewError(GoError): %q %q", pe.Type, pe.Message)
		}
		return nil
	})
}

// Error.Matches is isinstance against an exception class or a tuple of them, so
// subclasses match, as in an except clause (compared with stock).
func TestErrorMatches(t *testing.T) {
	raiseModule(t)
	do(t, func() error {
		_, err := py.Eval("{}['k']")
		pe := pyErr(t, err)
		m, err := py.Import("goraise")
		if err != nil {
			return err
		}
		defer m.Close()
		if err := py.Exec("import goraise"); err != nil {
			return err
		}
		for _, c := range []struct {
			typ  string
			want bool
		}{
			{"KeyError", true},
			{"LookupError", true},
			{"Exception", true},
			{"BaseException", true},
			{"ValueError", false},
			{"IndexError", false},
			{"(ValueError, (TypeError, KeyError))", true},
			{"(ValueError, IndexError)", false},
			{"()", false},
			{"goraise.GoLookupError", false},
		} {
			typ := evalObj(t, c.typ)
			stock := evalObj(t, fmt.Sprintf("isinstance(KeyError('k'), %s)", c.typ))
			sb, _ := stock.Truth()
			if got := pe.Matches(typ); got != c.want || got != sb {
				t.Errorf("Matches(%s) = %v, want %v (stock isinstance %v)", c.typ, got, c.want, sb)
			}
			typ.Close()
			stock.Close()
		}
		// A Go-made subclass matches its bases.
		gl, err := m.Attr("GoLookupError")
		if err != nil {
			return err
		}
		defer gl.Close()
		le := builtin(t, "LookupError")
		defer le.Close()
		ke := builtin(t, "KeyError")
		defer ke.Close()
		ge := pyErr(t, py.NewError(gl, "go"))
		if !ge.Matches(gl) || !ge.Matches(le) || ge.Matches(ke) {
			t.Errorf("GoLookupError matches itself %v, LookupError %v, KeyError %v", ge.Matches(gl), ge.Matches(le), ge.Matches(ke))
		}
		var zero py.Error
		if zero.Matches(ke) || pe.Matches(nil) || (*py.Error)(nil).Matches(ke) {
			t.Error("an Error without an exception, or a nil class, matched")
		}
		return nil
	})
}

// Builtin returns builtins' attributes; a missing name is an AttributeError.
func TestBuiltin(t *testing.T) {
	do(t, func() error {
		l := builtin(t, "len")
		defer l.Close()
		r, err := l.Call([]any{1, 2, 3})
		if err != nil {
			return err
		}
		if n, _ := r.Int64(); n != 3 {
			t.Errorf("len = %d", n)
		}
		r.Close()
		if o := builtin(t, "None"); !o.IsNone() {
			t.Error("Builtin(None) is not None")
		}
		_, err = py.Builtin("no_such_builtin")
		ae := builtin(t, "AttributeError")
		defer ae.Close()
		if !pyErr(t, err).Matches(ae) {
			t.Errorf("a missing builtin: %v", err)
		}
		return nil
	})
}

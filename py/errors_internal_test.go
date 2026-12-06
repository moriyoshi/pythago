package py

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// raisedError is the *Error of a ValueError raised two frames deep, for re-raising.
func raisedError(t testing.TB) *Error {
	t.Helper()
	if err := Exec("def _tb_f():\n    _tb_g()\ndef _tb_g():\n    raise ValueError('bad value')\n"); err != nil {
		t.Fatal(err)
	}
	_, err := Eval("_tb_f()")
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("_tb_f() = %v, want a *Error", err)
	}
	return pe
}

// refetch raises pe's exception again and converts it, as every failing call does once
// the exception is raised. The new Error's reference is released at once.
func refetch(pe *Error) *Error {
	incRef(pe.exc.p)
	call1(cErrSetRaised, pe.exc.p) // steals
	e := fetchError().(*Error)
	e.exc.Close()
	return e
}

// formatLines is traceback.format_exception(exc), decoded.
func formatLines(t testing.TB, exc *Object) []string {
	t.Helper()
	f, err := Eval("__import__('traceback').format_exception")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := f.Call(exc)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	v, err := r.Go()
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range v.([]any) {
		lines = append(lines, l.(string))
	}
	return lines
}

// TestFetchErrorAllocs: converting a raised exception allocates the Error, the wrapping
// of its exception (own's 3: the Object and its cleanup), the Type and Message strings,
// and the traceback Builder's growth, which its String shares. Before 2026-11-29 it
// allocated 54 times for this two-frame ValueError: each lookup (__class__,
// __qualname__, __module__, the traceback module, format_exception and its result) was
// wrapped in an owned *Object (3 each), each name was copied into a C string, the
// format_exception call's argument vector moved to the heap, the "builtins" module name
// was copied before being compared, and the lines were decoded into a []any of boxed
// strings before being joined.
func TestFetchErrorAllocs(t *testing.T) {
	if err := Do(func() error {
		pe := raisedError(t)
		defer pe.exc.Close()
		lines := formatLines(t, pe.exc)
		e := refetch(pe)
		if e.Type != "ValueError" || e.Message != "bad value" || e.Traceback != strings.Join(lines, "") ||
			!strings.Contains(e.Traceback, "in _tb_g") {
			t.Fatalf("refetched %q %q\n%s\nwant the traceback\n%s", e.Type, e.Message, e.Traceback, strings.Join(lines, ""))
		}
		wrap := testing.AllocsPerRun(1000, func() { own(call1(cObjectStr, pe.exc.p)).Close() })
		growth := testing.AllocsPerRun(1000, func() {
			var b strings.Builder
			for _, l := range lines {
				b.WriteString(l)
			}
			_ = b.String()
		})
		want := 1 + wrap + 2 + growth
		if got := testing.AllocsPerRun(1000, func() { refetch(pe) }); got != want {
			t.Errorf("fetchError: %v allocations per call, want %v (the Error, own's %v, Type and Message, and the traceback's growth, %v)", got, want, wrap, growth)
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

// TestFetchErrorFormatFails: an exception still converts when Python fails while
// formatting it: when format_exception raises, or returns something other than a list
// (which panicked before 2026-11-29), or a list with an item that is not a str (which is
// left out), and when the exception's str() raises (format_exception copes, as python
// prints it). No exception is left set.
func TestFetchErrorFormatFails(t *testing.T) {
	if err := Do(func() error {
		if err := Exec("import traceback\n_tb_orig = traceback.format_exception\n"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := Exec("traceback.format_exception = _tb_orig\n"); err != nil {
				t.Error(err)
			}
		}()
		for _, c := range []struct{ patch, want string }{
			{"lambda e: 1/0", ""},
			{"lambda e: 'not a list'", ""},
			{"lambda e: None", ""},
			{"lambda e: ['a\\n', 7, b'x', 'b\\n']", "a\nb\n"},
			{"lambda e: ['\\ud800', 'ok\\n']", "ok\n"}, // a lone surrogate has no UTF-8 form
		} {
			if err := Exec("traceback.format_exception = " + c.patch); err != nil {
				t.Fatal(err)
			}
			_, err := Eval("int('x')")
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("%s: got %v", c.patch, err)
			}
			if pe.Type != "ValueError" || !strings.HasPrefix(pe.Message, "invalid literal") || pe.Traceback != c.want {
				t.Errorf("%s: got %q %q %q, want ValueError, invalid literal..., %q", c.patch, pe.Type, pe.Message, pe.Traceback, c.want)
			}
			if call0(cErrOccurred) != 0 {
				t.Errorf("%s: an exception is left set", c.patch)
				call0(cErrClear)
			}
		}
		if err := Exec("traceback.format_exception = _tb_orig\nclass _TbBadStr(Exception):\n    def __str__(self): raise RuntimeError('no str')\n"); err != nil {
			t.Fatal(err)
		}
		_, err := Eval("(_ for _ in ()).throw(_TbBadStr())")
		var pe *Error
		if !errors.As(err, &pe) {
			t.Fatalf("_TbBadStr: got %v", err)
		}
		if pe.Type != "__main__._TbBadStr" || pe.Message != "" || !strings.HasSuffix(pe.Traceback, "_TbBadStr: <exception str() failed>\n") {
			t.Errorf("_TbBadStr: got %q %q\n%s", pe.Type, pe.Message, pe.Traceback)
		}
		if call0(cErrOccurred) != 0 {
			t.Error("_TbBadStr: an exception is left set")
			call0(cErrClear)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestFetchErrorTypes: Type is the qualified name, with the module unless it is builtins.
func TestFetchErrorTypes(t *testing.T) {
	if err := Do(func() error {
		if err := Exec("class _TbOuter:\n    class Inner(Exception): pass\n"); err != nil {
			t.Fatal(err)
		}
		for src, want := range map[string]string{
			"int('x')":                                   "ValueError",
			"__import__('json').loads('{')":              "json.decoder.JSONDecodeError",
			"(_ for _ in ()).throw(_TbOuter.Inner('m'))": "__main__._TbOuter.Inner",
		} {
			_, err := Eval(src)
			var pe *Error
			if !errors.As(err, &pe) || pe.Type != want {
				t.Errorf("%s: got %#v, want Type %q", src, err, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// systemExitCases are SystemExits, of the class and of subclasses, with the status and
// the stderr of stock CPython 3.12 (python3 -I -c src) and of the python command line.
var systemExitCases = []struct {
	src    string
	status int
	stderr string
}{
	{"raise SystemExit(3)", 3, ""},
	{"raise SystemExit", 0, ""},
	{"import sys; sys.exit()", 0, ""},
	{"raise SystemExit(None)", 0, ""},
	{"raise SystemExit(True)", 1, ""},
	{"raise SystemExit(False)", 0, ""},
	{"raise SystemExit(-2)", -2, ""},
	{"raise SystemExit(2**70)", -1, ""}, // the status of an int that does not fit
	{"raise SystemExit(-2**70)", -1, ""},
	{"import sys; sys.exit('bye')", 1, "bye\n"},
	{"raise SystemExit(3.0)", 1, "3.0\n"},
	{"raise SystemExit(1, 2)", 1, "(1, 2)\n"},
	{"class X(SystemExit): pass\nraise X(5)", 5, ""},
	{"class X(SystemExit): pass\nraise X(None)", 0, ""},
	{"class X(SystemExit): pass\nraise X('msg')", 1, "msg\n"},
	{"class X(SystemExit):\n    def __str__(self): return 'custom'\nraise X('bye')", 1, "bye\n"}, // str(code)
	{"class X(SystemExit):\n    code = property(lambda s: 1/0)\nraise X(4)", 1, "4\n"},           // str(exception)
	{"class X(SystemExit):\n    code = property(lambda s: 7)\nraise X('no')", 7, ""},
	{"class X(SystemExit): pass\nclass Y(X): pass\nraise Y(6)", 6, ""},
}

// TestSystemExitStatus: a SystemExit, or one of a subclass, converts to the status and
// the message python's command line exits with; no exception is left set.
func TestSystemExitStatus(t *testing.T) {
	if err := Do(func() error {
		for _, c := range systemExitCases {
			err := Exec(c.src)
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("%s: got %v", c.src, err)
			}
			status, ok := pe.SystemExit()
			msg := ""
			if pe.exitPrint {
				msg = pe.exitMsg + "\n"
			}
			if !ok || status != c.status || msg != c.stderr {
				t.Errorf("%s: SystemExit() = %d, %v, printing %q; want %d, true, printing %q", c.src, status, ok, msg, c.status, c.stderr)
			}
			if call0(cErrOccurred) != 0 {
				t.Errorf("%s: an exception is left set", c.src)
				call0(cErrClear)
			}
		}
		for _, src := range []string{"raise ValueError(3)", "exec('class SystemExit(Exception): pass\\nraise SystemExit(3)', {})"} {
			var pe *Error
			if err := Exec(src); !errors.As(err, &pe) {
				t.Fatalf("%s: got %v", src, err)
			} else if _, ok := pe.SystemExit(); ok {
				t.Errorf("%s: reported as a SystemExit", src)
			}
		}
		return Exec("globals().pop('X', None); globals().pop('Y', None)")
	}); err != nil {
		t.Fatal(err)
	}
}

// qemuNoise matches the lines a child prints under ci's qemu-user (ci/lib.sh run_arch):
// the loader's for the /proc/self/maps shim in LD_PRELOAD, and the shim's own.
var qemuNoise = regexp.MustCompile(`(?m)^(ERROR: ld\.so: object '[^']*nomaps\.so' from LD_PRELOAD .*|nomaps: .*)\n`)

// TestSystemExitStock: [Run]'s exit (exitStatus, which prints to os.Stderr) matches the
// python command line's (a sys.executable child: Py_RunMain's own handling) in status
// and stderr, for every case.
func TestSystemExitStock(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	osStatus := func(n int) int { // what a process exiting with n reports
		if runtime.GOOS == "windows" {
			return int(uint32(n))
		}
		return n & 0xff
	}
	for _, c := range systemExitCases {
		var stderr bytes.Buffer
		cmd := exec.Command(exe, "-I", "-c", c.src)
		cmd.Env = append(os.Environ(), executableEnv+"="+exe)
		cmd.Stderr = &stderr
		code := 0
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("%s: %v", c.src, err)
			}
			code = ee.ExitCode()
		}
		stock := qemuNoise.ReplaceAllString(strings.ReplaceAll(stderr.String(), "\r\n", "\n"), "")
		if code != osStatus(c.status) || stock != c.stderr {
			t.Errorf("%s: python exits %d printing %q; the case says %d (%d), %q", c.src, code, stock, c.status, osStatus(c.status), c.stderr)
		}
		f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
		if err != nil {
			t.Fatal(err)
		}
		var status int
		saved := os.Stderr
		os.Stderr = f
		err = Do(func() error { status = exitStatus(Exec(c.src)); return nil })
		os.Stderr = saved
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		if osStatus(status) != code || string(got) != stock {
			t.Errorf("%s: Run exits %d printing %q; python exits %d printing %q", c.src, osStatus(status), got, code, stock)
		}
	}
	if err := Do(func() error { return Exec("globals().pop('X', None); globals().pop('Y', None)") }); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkFetchError converts a raised ValueError with a two-frame traceback.
func BenchmarkFetchError(b *testing.B) {
	Do(func() error {
		pe := raisedError(b)
		defer pe.exc.Close()
		b.ReportAllocs()
		for b.Loop() {
			refetch(pe)
		}
		return nil
	})
}

package py_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// Under -O and -OO (sys.flags.optimize 1 and 2), a module's .pyc in a Go file system is
// __pycache__/<name>.<cache tag>.opt-1.pyc and .opt-2.pyc, as importlib's
// cache_from_source names it, and the plain .pyc is not used (py/fsimport.go,
// GoFSLoader.get_code). sys.pycache_prefix (-X pycache_prefix) is deliberately not
// honored there: the .pyc files a Go file system ships with its sources stay in use,
// where stock CPython would look only under the prefix (and write its own there).
//
// Each fixture .pyc has a header py_compile wrote for its source at its level, with the
// bytecode of a variant whose V names the file ("pyc0", "pyc1", "pyc2"; "pfx" under the
// prefix) and compiled at the same level, so D (__debug__) is False in a module compiled
// at level 1 or 2, from its source or not. A sys.executable child imports the modules with
// the given command-line flags, from sys.path through stock CPython's FileFinder or from
// Config.Files (os.DirFS); the latter also in a subinterpreter, which must find the same.

// pycOptModules are the opt fixture's modules.
var pycOptModules = []string{
	"opt_all",   // .pyc files at levels 0, 1 and 2, and under the prefix
	"opt_plain", // a level 0 .pyc only
	"opt_one",   // a level 1 .pyc only
	"opt_stale", // levels 0, 1 and 2, the level 1 one's header 10 s off the source's mtime
	"opt_pkg",   // a package: __init__ at levels 0, 1 and 2, and under the prefix
}

// pycOptFixtureSrc writes the fixture into D, and into P the prefix's .pyc files at the
// paths stock CPython computes for D's sources and for the Go file system's virtual ones.
const pycOptFixtureSrc = `
import importlib.util, marshal, os, py_compile, sys
from py_compile import PycInvalidationMode as M

assert sys.pycache_prefix is None
T = 1_700_000_000
SRC = "V = %r\nD = __debug__\nF = __import__('sys')._getframe().f_code.co_filename\n"
TAG = sys.implementation.cache_tag


def source(rel):
    p = os.path.join(D, rel)
    os.makedirs(os.path.dirname(p), exist_ok=True)
    with open(p, "w") as f:
        f.write(SRC % "source")
    ns = T * 10**9 + 700_000_000
    os.utime(p, ns=(ns, ns))
    return p


def pyc(p, cfile, level, v, head=lambda h: h):
    os.makedirs(os.path.dirname(cfile), exist_ok=True)
    py_compile.compile(p, cfile=cfile, doraise=True, optimize=level, invalidation_mode=M.TIMESTAMP)
    with open(cfile, "rb") as f:
        h = f.read(16)
    with open(cfile, "wb") as f:
        f.write(head(h) + marshal.dumps(compile(SRC % v, "/elsewhere.py", "exec", optimize=level)))


def cached(p, level):
    return importlib.util.cache_from_source(p, optimization="" if level == 0 else level)


def prefixed(p):
    # cache_from_source's path with sys.pycache_prefix = P, at level 0.
    head, tail = os.path.split(os.path.abspath(p))
    if head[1:2] == ":" and head[0:1] not in "\\/":
        head = head[2:]
    return os.path.join(P, head.lstrip("\\/"), "%s.%s.pyc" % (tail[:-3], TAG))


def make(rel, levels, prefix=False, stale1=False):
    p = source(rel)
    for level in levels:
        head = lambda h: h
        if stale1 and level == 1:
            head = lambda h: h[:8] + (T + 10).to_bytes(4, "little") + h[12:]
        pyc(p, cached(p, level), level, "pyc%d" % level, head)
    if prefix:
        pyc(p, prefixed(p), 0, "pfx")
        pyc(p, prefixed("/pythago-fs/app/" + rel), 0, "pfx")  # never read: see GoFSLoader


make("opt_all.py", (0, 1, 2), prefix=True)
make("opt_plain.py", (0,))
make("opt_one.py", (1,))
make("opt_stale.py", (0, 1, 2), stale1=True)
make("opt_pkg/__init__.py", (0, 1, 2), prefix=True)
`

// pycOptCheckSrc imports the modules and prints {"optimize": sys.flags.optimize,
// "prefix": whether sys.pycache_prefix is set, module: "V:D"} as JSON, a module whose
// code names a file other than its own followed by "@" and that name. With SUB, a
// subinterpreter must find the same.
const pycOptCheckSrc = `
import json, sys
NAMES = %s
SUB = %s
CHECK = r'''
import importlib, sys


def run():
    out = {"optimize": str(sys.flags.optimize), "prefix": str(sys.pycache_prefix is not None)}
    for n in NAMES:
        m = importlib.import_module(n)
        out[n] = "%%s:%%s" %% (m.V, m.D) + ("" if m.F == m.__file__ else "@" + m.F)
    return out
'''
exec(CHECK)
got = run()
if SUB:
    import _interpreters
    iid = _interpreters.create("isolated")
    try:
        _interpreters.set___main___attrs(iid, {"NAMES": json.dumps(NAMES), "WANT": json.dumps(got)})
        exc = _interpreters.exec(iid, "import json\nNAMES = json.loads(NAMES)\n" + CHECK +
                                 "got = run()\nassert got == json.loads(WANT), got\n")
    finally:
        _interpreters.destroy(iid)
    assert exc is None, getattr(exc, "errdisplay", None) or exc.formatted
print("pyc results " + json.dumps(got))
`

// runPycOptChild runs the check in a sys.executable child started with flags: files is
// PYTHAGO_TEST_FILES, or "" to import dir from sys.path through CPython's own finder
// (without writing bytecode).
func runPycOptChild(t *testing.T, flags []string, files, dir string) map[string]string {
	t.Helper()
	names, _ := json.Marshal(pycOptModules)
	src := fmt.Sprintf(pycOptCheckSrc, names, "True")
	if files == "" {
		src = fmt.Sprintf("import sys\nsys.dont_write_bytecode = True\nsys.path.insert(0, %q)\n", dir) +
			fmt.Sprintf(pycOptCheckSrc, names, "False")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, append(flags, "-c", src)...)
	cmd.Env = append(os.Environ(), py.ExecutableEnv+"="+exe, filesEnv+"="+files)
	out, err := cmd.CombinedOutput()
	_, res, ok := strings.Cut(string(out), "pyc results ")
	var got map[string]string
	if err != nil || !ok || json.Unmarshal([]byte(strings.TrimSpace(res)), &got) != nil {
		t.Fatalf("child %v %q: %v\n%s", flags, files, err, out)
	}
	return got
}

// wantPycOpt is what a child finds at an optimization level: the .pyc of that level
// where it is there and valid, else the source compiled at that level. prefix is stock
// CPython with -X pycache_prefix, which reads only the prefix's .pyc files.
func wantPycOpt(level int, prefix bool) map[string]string {
	debug := pyBool(level == 0)
	pyc := fmt.Sprintf("pyc%d:%s", level, debug)
	src := "source:" + debug
	want := map[string]string{
		"optimize": fmt.Sprint(level), "prefix": pyBool(prefix),
		"opt_all": pyc, "opt_plain": src, "opt_one": src, "opt_stale": pyc, "opt_pkg": pyc,
	}
	switch {
	case prefix:
		want["opt_all"], want["opt_stale"], want["opt_pkg"] = "pfx:True", src, "pfx:True"
	case level == 0:
		want["opt_plain"] = pyc
	case level == 1:
		want["opt_one"], want["opt_stale"] = pyc, src
	}
	return want
}

// pyBool is str(b) in Python.
func pyBool(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

func TestFilesPycOptimize(t *testing.T) {
	dir, prefix := t.TempDir(), t.TempDir()
	do(t, func() error {
		return py.Exec(fmt.Sprintf("D = %q\nP = %q\n", dir, prefix) + pycOptFixtureSrc)
	})
	before := dirDigest(t, dir) + "| " + dirDigest(t, prefix)

	for level, flags := range [][]string{nil, {"-O"}, {"-OO"}} {
		t.Run(fmt.Sprintf("O%d", level), func(t *testing.T) {
			want := wantPycOpt(level, false)
			if d := mapDiff(runPycOptChild(t, flags, "", dir), want); d != "" {
				t.Fatalf("stock CPython differs from what the test expects:%s", d)
			}
			if d := mapDiff(runPycOptChild(t, flags, "dir:"+dir, dir), want); d != "" {
				t.Errorf("os.DirFS differs from stock CPython:%s", d)
			}
		})
	}
	t.Run("pycache_prefix", func(t *testing.T) {
		flags := []string{"-X", "pycache_prefix=" + prefix}
		if d := mapDiff(runPycOptChild(t, flags, "", dir), wantPycOpt(0, true)); d != "" {
			t.Fatalf("stock CPython differs from what the test expects:%s", d)
		}
		// Deliberately not stock: the file system's own .pyc files, not the prefix's.
		want := wantPycOpt(0, false)
		want["prefix"] = "True"
		if d := mapDiff(runPycOptChild(t, flags, "dir:"+dir, dir), want); d != "" {
			t.Errorf("os.DirFS with a pycache_prefix:%s", d)
		}
	})
	if after := dirDigest(t, dir) + "| " + dirDigest(t, prefix); after != before {
		t.Errorf("the fixture changed:\nbefore %s\nafter  %s", before, after)
	}
}

// mapDiff lists where got and want differ, one "key: got X, want Y" a line.
func mapDiff(got, want map[string]string) string {
	var b strings.Builder
	for _, k := range append([]string{"optimize", "prefix"}, pycOptModules...) {
		if g, w := got[k], want[k]; g != w {
			fmt.Fprintf(&b, "\n\t%s: got %q, want %q", k, g, w)
		}
	}
	if len(got) != len(want) && b.Len() == 0 {
		fmt.Fprintf(&b, "\n\tgot %v, want %v", got, want)
	}
	return b.String()
}

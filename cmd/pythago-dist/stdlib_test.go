package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	_ "github.com/moriyoshi/pythago/internal/testimage" // native image and stdlib
	"github.com/moriyoshi/pythago/py"
)

// The tests run packStdlib with this test binary as its Python: started with
// pythonExecutableEnv naming it, it runs a python command line (py.Main) on the test
// image in .work/testimage, which ci/lib.sh generates, with the zip that distFilesEnv
// names, if any, as Config.Files.

// pythonExecutableEnv is py's marker of a process started as sys.executable (py.IsPythonCommand).
const pythonExecutableEnv = "PYTHAGO_PYTHON_EXECUTABLE"

// distFilesEnv names a zip that a child serves as Config.Files.
const distFilesEnv = "PYTHAGO_TEST_DIST_FILES"

func TestMain(m *testing.M) {
	if py.IsPythonCommand() {
		var cfg py.Config
		if z := os.Getenv(distFilesEnv); z != "" {
			zr, err := zip.OpenReader(z)
			if err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
			cfg.Files = zr
		}
		os.Exit(py.Main(cfg, os.Args))
	}
	os.Exit(m.Run())
}

func TestParsePycOptimize(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []int
	}{
		{defaultPycOptimize, []int{0}},
		{"0,1,2", []int{0, 1, 2}},
		{"2, 1,2", []int{1, 2}},
		{"1", []int{1}},
	} {
		got, err := parsePycOptimize(tc.in)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("parsePycOptimize(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{"", "3", "-1", "0,,1", "01", "0 1", "O"} {
		if got, err := parsePycOptimize(in); err == nil {
			t.Errorf("parsePycOptimize(%q) = %v; want an error", in, got)
		}
	}
	// The default image's command line: compileall's, through the driver script, at level
	// 0 (compileall's default level is the interpreter's own, 0 under -I), with the
	// modules named under the code directory rather than the stage.
	levels, _ := parsePycOptimize(defaultPycOptimize)
	got := strings.Join(compileallArgs("S", levels, "D", "/C"), " ")
	if want := "-I S -q -j0 --invalidation-mode unchecked-hash -o 0 -d /C D"; got != want {
		t.Errorf("default compileall arguments: %s, want %s", got, want)
	}
	if got, want := stdlibCodeDir(pbsMeta{version: "3.14", abiTag: "t"}), "/pythago-fs/lib/python3.14t"; got != want {
		t.Errorf("stdlibCodeDir = %s, want %s", got, want)
	}
}

// testPython is the test binary as a Python executable (packStdlib's and the children's)
// and the pbsMeta and cache tag of the Python it runs.
func testPython(t *testing.T) (exe string, meta pbsMeta, tag string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(pythonExecutableEnv, exe) // inherited by packStdlib's children
	out, err := exec.Command(exe, "-I", "-c", "import sys; print('%d.%d' % sys.version_info[:2], sys.implementation.cache_tag, sys.abiflags + '.')").CombinedOutput()
	f := strings.Fields(string(out))
	if err != nil || len(f) != 3 {
		t.Fatalf("python version: %v\n%s", err, out)
	}
	return exe, pbsMeta{version: f[0], abiTag: strings.TrimSuffix(f[2], ".")}, f[1]
}

// writeTree writes files ({slash path: contents}) under dir.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, src := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// pack runs packStdlib on lib with exe as the Python, in the work directory work, and
// returns the zip's path.
func pack(t *testing.T, exe, lib, work string, levels []int, meta pbsMeta) string {
	t.Helper()
	o := &options{work: work, out: filepath.Join(work, "out"), goos: runtime.GOOS, goarch: runtime.GOARCH,
		pycPython: exe, pycLevels: levels}
	if err := os.MkdirAll(o.out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := packStdlib(o, lib, "", meta); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.pycCompiled, levels) {
		t.Fatalf("pycCompiled = %v, want %v", o.pycCompiled, levels)
	}
	return filepath.Join(o.out, "stdlib_"+runtime.GOOS+"_"+runtime.GOARCH+".zip")
}

// runChild runs exe as a Python with args, serving files (a zip, if not empty) as
// Config.Files, and decodes the JSON that follows marker in its output into v; label
// names the child in failures.
func runChild(t *testing.T, label, exe, files, marker string, v any, args ...string) {
	t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Env = os.Environ()
	if files != "" {
		cmd.Env = append(cmd.Env, distFilesEnv+"="+files)
	}
	out, err := cmd.CombinedOutput()
	_, res, ok := strings.Cut(string(out), marker)
	if err != nil || !ok || json.Unmarshal([]byte(strings.TrimSpace(res)), v) != nil {
		t.Fatalf("child %s: %v\n%s", label, err, out)
	}
}

// pycFixture is a small stdlib tree: modules whose values tell the optimization level
// their bytecode was compiled at, a syntax error (no .pyc), and entries packStdlib drops.
var pycFixture = map[string]string{
	"optmod.py":            pycFixtureModule,
	"optpkg/__init__.py":   pycFixtureModule,
	"badsyntax.py":         "def (:\n",
	"test/test_x.py":       "X = 1\n",
	"__pycache__/stale.py": "X = 1\n",
}

// pycFixtureModule's D and A are 1 at level 0 (__debug__ true, the assert runs), and its
// docstring goes at level 2.
const pycFixtureModule = `"""docstring"""
D = int(__debug__)
A = 0
try:
    assert False
except AssertionError:
    A = 1
`

// pycFixtureModules are the fixture's modules with a .pyc.
var pycFixtureModules = []string{"optmod", "optpkg/__init__"}

// pycCheckSrc imports the fixture's modules from Config.Files and prints, as JSON,
// "module": "D A doc compiled loader", compiled telling whether py's importer compiled the
// source (builtins.compile) rather than reading a .pyc.
const pycCheckSrc = `
import builtins, json, sys
compiled = set()
_compile = builtins.compile


def compile(source, filename, *args, **kwargs):
    if isinstance(filename, str):
        compiled.add(filename)
    return _compile(source, filename, *args, **kwargs)


builtins.compile = compile
out = {"optimize": str(sys.flags.optimize)}
for name in ("optmod", "optpkg"):
    m = __import__(name)
    out[name] = "%d %d %d %d %s" % (m.D, m.A, m.__doc__ is not None, m.__file__ in compiled,
                                    type(m.__loader__).__name__)
print("pyc results " + json.dumps(out))
`

// TestPackStdlibPycOptimize packs pycFixture at each set of levels and checks that the
// zip has the .pyc files of those levels and no others, and that a child at each
// optimization level reads the .pyc of its level, holding bytecode compiled at that
// level, where the zip has it, and compiles the source where it does not.
func TestPackStdlibPycOptimize(t *testing.T) {
	exe, meta, tag := testPython(t)
	lib := filepath.Join(t.TempDir(), "lib")
	writeTree(t, lib, pycFixture)

	for _, flagValue := range []string{defaultPycOptimize, "0,1,2", "2,1"} {
		t.Run(flagValue, func(t *testing.T) {
			levels, err := parsePycOptimize(flagValue)
			if err != nil {
				t.Fatal(err)
			}
			zipPath := pack(t, exe, lib, filepath.Join(t.TempDir(), "work"), levels, meta)
			zr, err := zip.OpenReader(zipPath)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, f := range zr.File {
				names = append(names, f.Name)
			}
			zr.Close()
			want := []string{"optmod.py", "optpkg/__init__.py", "badsyntax.py"}
			for _, l := range levels {
				opt := ""
				if l > 0 {
					opt = fmt.Sprintf(".opt-%d", l)
				}
				for _, m := range pycFixtureModules {
					d, base := filepath.Split(m)
					want = append(want, d+"__pycache__/"+base+"."+tag+opt+".pyc")
				}
			}
			slices.Sort(names)
			slices.Sort(want)
			if !slices.Equal(names, want) {
				t.Fatalf("zip entries:\n\t%s\nwant\n\t%s", strings.Join(names, "\n\t"), strings.Join(want, "\n\t"))
			}

			for level, flags := range [][]string{nil, {"-O"}, {"-OO"}} {
				var got map[string]string
				runChild(t, fmt.Sprint(flags), exe, zipPath, "pyc results ", &got, append(flags, "-c", pycCheckSrc)...)
				// Bytecode of the child's level, from the .pyc where the zip has it.
				w := fmt.Sprintf("%d %d %d %d GoFSLoader", b2i(level == 0), b2i(level == 0), b2i(level < 2), b2i(!slices.Contains(levels, level)))
				for _, k := range []string{"optmod", "optpkg"} {
					if got[k] != w {
						t.Errorf("-pyc-optimize %s, child %v, %s: got %q, want %q (D A doc compiled loader)", flagValue, flags, k, got[k], w)
					}
				}
				if got["optimize"] != fmt.Sprint(level) {
					t.Errorf("child %v: sys.flags.optimize %s", flags, got["optimize"])
				}
			}
		})
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// reproFixture is pycFixture plus modules whose .pyc bytes depend on the compiling
// process's state in a stock compileall: generator expressions passed to tuple, all and
// any, which 3.14 compiles twice (a free-threaded build keeps the discarded code object,
// and its references to the constants both share, until a garbage collection), and code
// objects nested in functions and classes, which name the module's file. Its names are
// its own: a dotted name (a qualified name) that a module loaded in the compiling process
// also has changes what marshal writes (an interned string or not).
var reproFixture = map[string]string{
	"genexp.py": `def pythago_fixture_t(xs):
    return tuple(x + 1 for x in xs)


def pythago_fixture_a(xs):
    return all(x > 0 for x in xs) or any(x < 0 for x in xs)
`,
	"tbmod.py": tbmodSrc,
}

// tbmodSrc raises ZeroDivisionError four frames deep from code objects nested in a
// class, a function and a generator expression.
const tbmodSrc = `def pythago_fixture_outer():
    def inner():
        return tuple(1 // y for y in (0,))
    return inner()


class PythagoFixtureK:
    def m(self):
        return pythago_fixture_outer()
`

// canonCheckSrc prints, for every .pyc in the zip argv[1], whether its code names its
// source under the directory argv[2] and, if argv[3] is "bytes", whether its bytes are
// those of marshal.dumps of the source compiled at the .pyc's level, with no garbage
// left from compiling.
const canonCheckSrc = `
import gc, json, marshal, sys, zipfile
zpath, codedir, what = sys.argv[1:4]
out = {"checked": 0, "filename": [], "bytes": []}
pycs = []
with zipfile.ZipFile(zpath) as z:
    for name in sorted(z.namelist()):
        if not name.endswith(".pyc"):
            continue
        head, _, base = name.rpartition("__pycache__/")
        mod, _, rest = base.partition(".")
        level = int(rest.split(".opt-")[1][0]) if ".opt-" in rest else 0
        src = head + mod + ".py"
        pyc = z.read(name)
        filename = codedir + "/" + src
        if what == "bytes":
            gc.collect()
            code = compile(z.read(src), filename, "exec", dont_inherit=True, optimize=level)
            gc.collect()
            if marshal.dumps(code) != pyc[16:]:
                out["bytes"].append(name)
            del code
        out["checked"] += 1
        pycs.append((name, pyc, filename))
# Loaded after every compile: marshal.loads leaves strings behind that change what
# marshal writes for later code.
for name, pyc, filename in pycs:
    if marshal.loads(pyc[16:]).co_filename != filename:
        out["filename"].append(name)
print("canon results " + json.dumps(out))
`

type canonResults struct {
	Checked         int
	Filename, Bytes []string
}

// checkReproducible packs lib twice, in work directories of different paths, and
// requires identical zips whose every .pyc names its module under stdlibCodeDir. With
// checkBytes, every .pyc must also hold what marshal writes, in another process, for the
// module's code with no garbage alive (a stock compileall's .pyc on a free-threaded build
// depends on when its garbage collector last ran). That holds only for modules that share
// no qualified name with a module loaded in either process (see reproFixture), so not for
// every stdlib module.
func checkReproducible(t *testing.T, exe, lib string, levels []int, meta pbsMeta, checkBytes bool) {
	t.Helper()
	dir := t.TempDir()
	zips := []string{
		pack(t, exe, lib, filepath.Join(dir, "a"), levels, meta),
		pack(t, exe, lib, filepath.Join(dir, "work-b", "deeper"), levels, meta),
	}
	var entries [2]map[string][]byte
	for i, z := range zips {
		zr, err := zip.OpenReader(z)
		if err != nil {
			t.Fatal(err)
		}
		entries[i] = map[string][]byte{}
		for _, f := range zr.File {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			entries[i][f.Name], err = io.ReadAll(r)
			r.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		zr.Close()
	}
	var differ []string
	for name, data := range entries[0] {
		if other, ok := entries[1][name]; !ok || !bytes.Equal(data, other) {
			differ = append(differ, name)
		}
	}
	slices.Sort(differ)
	a, _ := os.ReadFile(zips[0])
	b, _ := os.ReadFile(zips[1])
	if len(differ) > 0 || !bytes.Equal(a, b) {
		t.Errorf("the stdlib zips of two work directories differ (%d and %d bytes) in %d of %d entries: %s",
			len(a), len(b), len(differ), len(entries[0]), strings.Join(differ, " "))
	}

	var got canonResults
	what := "names"
	if checkBytes {
		what = "bytes"
	}
	runChild(t, "canonCheck", exe, "", "canon results ", &got, "-I", "-c", canonCheckSrc, zips[0], stdlibCodeDir(meta), what)
	if got.Checked == 0 {
		t.Fatalf("no .pyc files in %s", zips[0])
	}
	if len(got.Filename) > 0 {
		t.Errorf("%d of %d .pyc files do not name their module under %s: %s", len(got.Filename), got.Checked, stdlibCodeDir(meta), strings.Join(got.Filename, " "))
	}
	if len(got.Bytes) > 0 {
		t.Errorf("%d of %d .pyc files are not marshal.dumps of their code with no garbage alive (marshal's FLAG_REF bits): %s", len(got.Bytes), got.Checked, strings.Join(got.Bytes, " "))
	}
}

// TestPackStdlibReproducible requires the same stdlib zip from the same tree whatever the
// work directory, for a fixture at every level.
func TestPackStdlibReproducible(t *testing.T) {
	exe, meta, _ := testPython(t)
	lib := filepath.Join(t.TempDir(), "lib")
	writeTree(t, lib, pycFixture)
	writeTree(t, lib, reproFixture)
	checkReproducible(t, exe, lib, []int{0, 1, 2}, meta, true)
}

// realStdlibSrc copies the source files of the registered stdlib (the test image's) to
// the directory argv[1], at their paths in the stdlib, and prints their number.
const realStdlibSrc = `
import importlib.util, os, sys
import _pythago_fs as fs

dst, n = sys.argv[1], 0


def walk(d, rel):
    global n
    for name in fs.listdir(d):
        if fs.stat(d + "/" + name) == 2:
            if name != "__pycache__":
                walk(d + "/" + name, rel + name + "/")
        elif name.endswith(".py"):
            os.makedirs(os.path.join(dst, rel), exist_ok=True)
            with open(os.path.join(dst, rel, name), "wb") as f:
                f.write(fs.read(d + "/" + name))
            n += 1


walk(os.path.dirname(importlib.util.find_spec("typing").origin), "")
print("real results %d" % n)
`

// TestPackRealStdlibReproducible is TestPackStdlibReproducible for the real stdlib, taken
// from the test image, without the comparison with another process's marshal. Without
// compileallDriver's collection, two packs on a free-threaded build differ in a module
// or two most of the time, not always.
func TestPackRealStdlibReproducible(t *testing.T) {
	exe, meta, _ := testPython(t)
	lib := filepath.Join(t.TempDir(), "lib")
	var n int
	runChild(t, "realStdlib", exe, "", "real results ", &n, "-I", "-c", realStdlibSrc, lib)
	if n < 500 {
		t.Fatalf("the test image's stdlib has %d source files", n)
	}
	checkReproducible(t, exe, lib, []int{0}, meta, false)
}

// independentModules are real stdlib modules whose .pyc a pack must write the same with or
// without the others: compiled after pydoc.py in the same process, 3.15's webbrowser.py
// stops sharing its two {"http", "https"} constants (compileallDriver). Four, in lexical
// order: compileall -j0 alone would compile them in one worker, in that order.
var independentModules = []string{"pydoc.py", "typing.py", "weakref.py", "webbrowser.py"}

// TestPackStdlibModuleIndependent packs independentModules from the test image's stdlib
// together, and each one alone: each module's .pyc must be the same in both, whatever else
// its worker compiled.
func TestPackStdlibModuleIndependent(t *testing.T) {
	exe, meta, tag := testPython(t)
	all := filepath.Join(t.TempDir(), "all")
	var n int
	runChild(t, "realStdlib", exe, "", "real results ", &n, "-I", "-c", realStdlibSrc, all)
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	for _, m := range independentModules {
		data, err := os.ReadFile(filepath.Join(all, m))
		if err != nil {
			t.Fatal(err)
		}
		writeTree(t, lib, map[string]string{m: string(data)})
		writeTree(t, filepath.Join(dir, "alone-"+m), map[string]string{m: string(data)})
	}
	together := zipEntries(t, pack(t, exe, lib, filepath.Join(dir, "work"), []int{0}, meta))
	for _, m := range independentModules {
		pyc := "__pycache__/" + strings.TrimSuffix(m, ".py") + "." + tag + ".pyc"
		alone := zipEntries(t, pack(t, exe, filepath.Join(dir, "alone-"+m), filepath.Join(dir, "work-"+m), []int{0}, meta))
		if a, b := together[pyc], alone[pyc]; len(a) == 0 || !bytes.Equal(a, b) {
			t.Errorf("%s: %d bytes packed with %v, %d bytes alone", pyc, len(a), independentModules, len(b))
		}
	}
}

// zipEntries reads the zip at path: its entries by name.
func zipEntries(t *testing.T, path string) map[string][]byte {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	entries := map[string][]byte{}
	for _, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		entries[f.Name], err = io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return entries
}

// codeNamesSrc imports tbmod from Config.Files and some of the stdlib, and prints, as
// JSON: tbmod's __file__, whether py's importer compiled it rather than reading its .pyc,
// its nested code objects that name another file, the files and lines of a traceback
// through it, the same for a traceback from json, and the stdlib functions loaded by
// GoFSLoader whose code names another file than their module's __file__.
const codeNamesSrc = `
import builtins, json, sys, traceback, types
compiled = set()
_compile = builtins.compile


def compile(source, filename, *args, **kwargs):
    if isinstance(filename, str):
        compiled.add(filename)
    return _compile(source, filename, *args, **kwargs)


builtins.compile = compile
import tbmod
import email.message, pathlib, typing, unittest

builtins.compile = _compile


def codes(c):
    yield c
    for k in c.co_consts:
        if isinstance(k, types.CodeType):
            yield from codes(k)


def frames(f, *args):
    try:
        f(*args)
    except Exception as e:
        return [[x.filename, x.line] for x in traceback.extract_tb(e.__traceback__)[1:]]


out = {
    "file": tbmod.__file__,
    "compiled": tbmod.__file__ in compiled,
    "badcode": [c.co_qualname for f in (tbmod.pythago_fixture_outer, tbmod.PythagoFixtureK.m)
                for c in codes(f.__code__) if c.co_filename != tbmod.__file__],
    "tb": frames(tbmod.PythagoFixtureK().m),
    "jsonfiles": [json.__file__, json.decoder.__file__],
    "jsontb": frames(json.loads, "{"),
}
bad, n = [], 0
for name, m in list(sys.modules.items()):
    if type(getattr(m, "__loader__", None)).__name__ != "GoFSLoader":
        continue
    for v in list(vars(m).values()):
        fs = [v] + (list(vars(v).values()) if isinstance(v, type) else [])
        for f in fs:
            c = getattr(f, "__code__", None)
            # Functions defined in the module: not decorator wrappers from others, nor
            # code that exec made (dataclasses' methods, named "<string>").
            if not isinstance(c, types.CodeType) or getattr(f, "__globals__", None) is not vars(m):
                continue
            for k in codes(c):
                if k.co_filename.startswith("<"):
                    continue
                n += 1
                if k.co_filename != m.__file__:
                    bad.append("%s %s %s" % (name, k.co_qualname, k.co_filename))
out["stdlibcodes"] = n
out["stdlibbad"] = bad[:10]
print("names results " + json.dumps(out))
`

// TestPackedCodeNames checks the file names Python sees at run time for code from a
// packed tree (served as Config.Files) and from the registered stdlib: __file__, the
// co_filename of every nested code object, and traceback entries with their source lines,
// all of them the module's path under /pythago-fs, whatever directory the .pyc files were
// compiled in or name.
func TestPackedCodeNames(t *testing.T) {
	exe, meta, _ := testPython(t)
	lib := filepath.Join(t.TempDir(), "lib")
	writeTree(t, lib, reproFixture)
	zipPath := pack(t, exe, lib, filepath.Join(t.TempDir(), "work"), []int{0}, meta)

	var got struct {
		File        string
		Compiled    bool
		Badcode     []string
		Tb          [][2]string
		Jsonfiles   []string
		Jsontb      [][2]string
		Stdlibcodes int
		Stdlibbad   []string
	}
	runChild(t, "codeNames", exe, zipPath, "names results ", &got, "-c", codeNamesSrc)
	const file = "/pythago-fs/app/tbmod.py"
	if got.File != file || got.Compiled {
		t.Errorf("tbmod: __file__ %q, compiled %v; want %q from its .pyc", got.File, got.Compiled, file)
	}
	if len(got.Badcode) > 0 {
		t.Errorf("tbmod code objects naming another file than %s: %v", file, got.Badcode)
	}
	wantTb := [][2]string{{file, "return pythago_fixture_outer()"}, {file, "return inner()"},
		{file, "return tuple(1 // y for y in (0,))"}, {file, "return tuple(1 // y for y in (0,))"}}
	if !slices.Equal(got.Tb, wantTb) {
		t.Errorf("tbmod traceback:\n\t%v\nwant\n\t%v", got.Tb, wantTb)
	}
	if len(got.Jsonfiles) != 2 || len(got.Jsontb) < 2 || !strings.HasPrefix(got.Jsonfiles[0], "/pythago-fs/lib/python") ||
		got.Jsontb[0][0] != got.Jsonfiles[0] || got.Jsontb[len(got.Jsontb)-1][0] != got.Jsonfiles[1] || got.Jsontb[0][1] == "" {
		t.Errorf("json traceback %v; want json/__init__.py first and json/decoder.py last of %v, with source lines", got.Jsontb, got.Jsonfiles)
	}
	if got.Stdlibcodes < 1000 || len(got.Stdlibbad) > 0 {
		t.Errorf("code objects of the modules py loaded: %d, naming another file than their module's: %v", got.Stdlibcodes, got.Stdlibbad)
	}
}

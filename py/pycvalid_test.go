package py_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/moriyoshi/pythago/py"
)

// A module's __pycache__ .pyc in a Go file system is used only when it is valid for its
// source, as CPython's SourceLoader.get_code decides (py/fsimport.go, GoFSLoader.get_code
// and sourceStats): a timestamp-based one when the source's mtime, in whole seconds, and
// size match its header; a hash-based one when it is unchecked or its hash matches the
// source's, per _imp.check_hash_based_pycs. A file system without mtimes (a zero
// ModTime, as embed.FS gives) has only the size checked.
//
// The fixture is a directory of modules whose .pyc headers py_compile wrote for their
// sources, with the bytecode replaced by that of a variant whose V is "pycode": a module
// whose V is "pycode" was imported from its .pyc, any other value from its source. The
// test binary runs as sys.executable with PYTHAGO_TEST_FILES set, and filesOverride
// serves the fixture as Config.Files from that child: os.DirFS ("dir") or a copy in an
// fstest.MapFS without ModTime ("nomtime"). A third child imports the same directory
// from sys.path, through stock CPython's FileFinder.

const filesEnv = "PYTHAGO_TEST_FILES"

// filesOverride applies PYTHAGO_TEST_FILES (mode:directory) to a sys.executable child's
// configuration.
func filesOverride(cfg *py.Config) error {
	v := os.Getenv(filesEnv)
	if v == "" {
		return nil
	}
	mode, dir, _ := strings.Cut(v, ":")
	switch mode {
	case "dir":
		cfg.Files = os.DirFS(dir)
	case "nomtime":
		m := fstest.MapFS{}
		src := os.DirFS(dir)
		err := fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := fs.ReadFile(src, p)
			m[p] = &fstest.MapFile{Data: data} // a zero ModTime, as embed.FS gives
			return err
		})
		if err != nil {
			return err
		}
		cfg.Files = m
	default:
		return fmt.Errorf("%s=%q", filesEnv, v)
	}
	return nil
}

// pycModules are the fixture's modules, each with what makes its .pyc valid or not.
var pycModules = []string{
	"pyc_fresh",    // timestamp: the source as compiled, mtime T.7 (the header holds T)
	"pyc_subsec",   // timestamp: the source's mtime moved within the same second
	"pyc_stale",    // timestamp: the source's mtime moved 10 s on
	"pyc_sized",    // timestamp: a byte added to the source, mtime restored
	"pyc_chk",      // checked hash: the source edited
	"pyc_chkok",    // checked hash: the source as compiled
	"pyc_unchk",    // unchecked hash: the source edited
	"pyc_badflags", // timestamp header with the undefined flag 0b100
	"pyc_trunc",    // the .pyc cut to 10 bytes
	"pyc_badmagic", // the .pyc's magic number altered
}

// pycFixtureSrc writes the fixture into D.
const pycFixtureSrc = `
import importlib.util, marshal, os, py_compile
from py_compile import PycInvalidationMode as M

T = 1_700_000_000
SRC = "V = %r\nF = __import__('sys')._getframe().f_code.co_filename\n"


def make(name, mode, edit=None, head=lambda h: h, trim=None):
    p = os.path.join(D, name + ".py")
    with open(p, "w") as f:
        f.write(SRC % "source")
    ns = T * 10**9 + 700_000_000
    os.utime(p, ns=(ns, ns))
    c = importlib.util.cache_from_source(p)
    py_compile.compile(p, cfile=c, doraise=True, invalidation_mode=mode)
    with open(c, "rb") as f:
        h = f.read(16)
    body = marshal.dumps(compile(SRC % "pycode", "/elsewhere/%s.py" % name, "exec"))
    data = head(h) + body
    with open(c, "wb") as f:
        f.write(data[:trim])
    if edit:
        edit(p, ns)


def touch(delta):
    return lambda p, ns: os.utime(p, ns=(ns + delta, ns + delta))


def grow(p, ns):
    with open(p, "a") as f:
        f.write("\n")
    os.utime(p, ns=(ns, ns))


def edit(p, ns):
    with open(p, "w") as f:
        f.write(SRC % "edited")


make("pyc_fresh", M.TIMESTAMP)
make("pyc_subsec", M.TIMESTAMP, touch(-600_000_000))
make("pyc_stale", M.TIMESTAMP, touch(10 * 10**9))
make("pyc_sized", M.TIMESTAMP, grow)
make("pyc_chk", M.CHECKED_HASH, edit)
make("pyc_chkok", M.CHECKED_HASH)
make("pyc_unchk", M.UNCHECKED_HASH, edit)
make("pyc_badflags", M.TIMESTAMP, head=lambda h: h[:4] + (4).to_bytes(4, "little") + h[8:])
make("pyc_trunc", M.TIMESTAMP, trim=10)
make("pyc_badmagic", M.TIMESTAMP, head=lambda h: bytes([h[0] ^ 1]) + h[1:])
`

// pycCheckSrc imports the fixture's modules under each _imp.check_hash_based_pycs mode
// and prints {mode: {module: V}} as JSON; with SUB, it also runs in a subinterpreter,
// which must find the same. A module's code must name its own file, as
// _imp._fix_co_filename makes it; where it names another, V is followed by "@" and that
// name.
const pycCheckSrc = `
import json, sys
NAMES = %s
SUB = %s
CHECK = r'''
import _imp, importlib, sys


def run():
    out = {}
    for mode in ("default", "always", "never"):
        _imp.check_hash_based_pycs = mode
        for n in NAMES:
            sys.modules.pop(n, None)
        importlib.invalidate_caches()
        out[mode] = r = {}
        for n in NAMES:
            m = importlib.import_module(n)
            r[n] = m.V if m.F == m.__file__ else m.V + "@" + m.F
    _imp.check_hash_based_pycs = "default"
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

// runPycChild runs the check in a sys.executable child: files is PYTHAGO_TEST_FILES,
// or "" to import dir from sys.path through CPython's own finder (without writing
// bytecode).
func runPycChild(t *testing.T, files, dir string) map[string]map[string]string {
	t.Helper()
	names, _ := json.Marshal(pycModules)
	src := fmt.Sprintf(pycCheckSrc, names, "True")
	if files == "" {
		src = fmt.Sprintf("import sys\nsys.dont_write_bytecode = True\nsys.path.insert(0, %q)\n", dir) +
			fmt.Sprintf(pycCheckSrc, names, "False")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-c", src)
	cmd.Env = append(os.Environ(), py.ExecutableEnv+"="+exe, filesEnv+"="+files)
	out, err := cmd.CombinedOutput()
	_, res, ok := strings.Cut(string(out), "pyc results ")
	var got map[string]map[string]string
	if err != nil || !ok || json.Unmarshal([]byte(strings.TrimSpace(res)), &got) != nil {
		t.Fatalf("child %q: %v\n%s", files, err, out)
	}
	return got
}

// wantPyc is what each mode finds: "pycode" where the .pyc is used, else "source" or
// "edited" (the source, as edited after compiling). nomtime is the file system without
// mtimes, where only a timestamp .pyc's size is checked.
func wantPyc(nomtime bool) map[string]map[string]string {
	base := map[string]string{
		"pyc_fresh": "pycode", "pyc_subsec": "pycode", "pyc_stale": "source", "pyc_sized": "source",
		"pyc_chk": "edited", "pyc_chkok": "pycode", "pyc_unchk": "pycode",
		"pyc_badflags": "source", "pyc_trunc": "source", "pyc_badmagic": "source",
	}
	if nomtime {
		base["pyc_stale"] = "pycode"
	}
	want := map[string]map[string]string{}
	for _, mode := range []string{"default", "always", "never"} {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		want[mode] = m
	}
	want["always"]["pyc_unchk"] = "edited"
	want["never"]["pyc_chk"] = "pycode"
	return want
}

func TestFilesPycValidation(t *testing.T) {
	dir := t.TempDir()
	do(t, func() error { return py.Exec(fmt.Sprintf("D = %q\n", dir) + pycFixtureSrc) })
	before := dirDigest(t, dir)

	stock := runPycChild(t, "", dir)
	if d := pycDiff(stock, wantPyc(false)); d != "" {
		t.Fatalf("stock CPython differs from what the test expects:%s", d)
	}
	if d := pycDiff(runPycChild(t, "dir:"+dir, dir), stock); d != "" {
		t.Errorf("os.DirFS differs from stock CPython:%s", d)
	}
	if d := pycDiff(runPycChild(t, "nomtime:"+dir, dir), wantPyc(true)); d != "" {
		t.Errorf("a file system without mtimes differs:%s", d)
	}
	if after := dirDigest(t, dir); after != before {
		t.Errorf("the fixture changed:\nbefore %s\nafter  %s", before, after)
	}
}

// pycDiff lists where got and want differ, one "mode module: got X, want Y" a line.
func pycDiff(got, want map[string]map[string]string) string {
	if reflect.DeepEqual(got, want) {
		return ""
	}
	var b strings.Builder
	for _, mode := range []string{"default", "always", "never"} {
		for _, n := range pycModules {
			if g, w := got[mode][n], want[mode][n]; g != w {
				fmt.Fprintf(&b, "\n\t%s %s: got %q, want %q", mode, n, g, w)
			}
		}
	}
	if b.Len() == 0 {
		fmt.Fprintf(&b, "\n\tgot %v, want %v", got, want)
	}
	return b.String()
}

// dirDigest lists dir's files with their sizes, mtimes and contents' hashes, and its
// directories by path only: a directory's mtime moves with its entries, and on Windows
// a DirEntry's (FindNextFile's, from the parent's index, which NTFS updates lazily) may
// still show it as before its last entry was added. A file is stat'ed by path, which
// Windows answers from the file itself.
func dirDigest(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	fsys := os.DirFS(dir)
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if err == nil {
				fmt.Fprintf(&b, "%s/ ", p)
			}
			return err
		}
		fi, err := fs.Stat(fsys, p)
		if err != nil {
			return err
		}
		data, err := fs.ReadFile(fsys, p)
		if err == nil {
			fmt.Fprintf(&b, "%s:%d:%d:%x ", p, fi.Size(), fi.ModTime().UnixNano(), sha256.Sum256(data))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

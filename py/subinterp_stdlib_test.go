package py_test

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/moriyoshi/pythago/py"
)

// The standard library reaches the fs.FS importer in three shapes (py/fsimport.go,
// snapshot): the stored entries of a registered zip, served in place from the zip; its
// deflated entries, inflated into an arena of copies; and a Config.Stdlib mount, whose
// files are all copied into an arena. Every blob is also frozen data, which a
// subinterpreter's Python _pythago_fs reads through its index. The test binary's own Init
// covers only the first shape (the test image's zip stores every entry), so the tests
// below run this test binary as sys.executable with PYTHAGO_TEST_STDLIB set, and
// stdlibOverride gives that child a different stdlib before py.Main initializes it:
//
//   - deflate: the test image's zip with json/ and a fixture package (deflatedPkg)
//     re-written with zip.Deflate, the rest stored as before, registered with
//     RegisterStdlibZip;
//   - mount: the test image's stdlib plus a fixture package (mountedPkg) as an
//     fstest.MapFS in Config.Stdlib.

const (
	stdlibEnv   = "PYTHAGO_TEST_STDLIB"
	deflatedPkg = "pythago_deflated"
	mountedPkg  = "pythago_mounted"
)

// stdlibOverride applies PYTHAGO_TEST_STDLIB to a sys.executable child's configuration.
func stdlibOverride(cfg *py.Config) error {
	mode := os.Getenv(stdlibEnv)
	if mode == "" {
		return nil
	}
	base := py.RegisteredStdlibZip()
	if base == nil {
		return errors.New("the registered stdlib is not a zip")
	}
	switch mode {
	case "deflate":
		z, err := deflatedStdlibZip(base, newStdlibFixture(deflatedPkg))
		if err != nil {
			return err
		}
		py.RegisterStdlibZip(z)
	case "mount":
		m, err := mountedStdlibFS(base, newStdlibFixture(mountedPkg))
		if err != nil {
			return err
		}
		cfg.Stdlib = m
	default:
		return fmt.Errorf("%s=%q", stdlibEnv, mode)
	}
	return nil
}

// stdlibFixture is a package added at the root of a stdlib tree: files are its paths
// relative to that root, and n and total what its VALUES and total() hold.
type stdlibFixture struct {
	pkg      string
	files    map[string][]byte
	n, total int
}

// newStdlibFixture makes the fixture package pkg, the same in the parent and the child:
// a generated __init__.py of some 60 KB, a helper module, a 512 KiB data file (random
// and constant runs, so that deflate shrinks it but not to nothing) and an empty file.
func newStdlibFixture(pkg string) stdlibFixture {
	fx := stdlibFixture{pkg: pkg, files: map[string][]byte{}, n: 3000}
	var src strings.Builder
	fmt.Fprintf(&src, "%q\n\nVALUES = {\n", "fixture package "+pkg)
	for i := range fx.n {
		v := i * i % 9973
		fx.total += v
		fmt.Fprintf(&src, "    \"k%04d\": %d,\n", i, v)
	}
	src.WriteString("}\n\n\ndef total():\n    return sum(VALUES.values())\n")
	data := make([]byte, 512<<10)
	x := uint32(1)
	for i := range data {
		if i%4096 < 2048 {
			x = x*1664525 + 1013904223
			data[i] = byte(x >> 24)
		} else {
			data[i] = byte(i / 4096)
		}
	}
	fx.files[pkg+"/__init__.py"] = []byte(src.String())
	fx.files[pkg+"/helper.py"] = []byte(strings.Repeat("# a helper module, long enough to deflate\n", 4) +
		fmt.Sprintf("X = %q\n", "helper of "+pkg))
	fx.files[pkg+"/data.bin"] = data
	fx.files[pkg+"/empty.txt"] = []byte{}
	return fx
}

// names returns the fixture's paths, sorted.
func (fx stdlibFixture) names() []string {
	names := make([]string, 0, len(fx.files))
	for n := range fx.files {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// deflatedEntry reports whether deflatedStdlibZip deflates the entry name.
func deflatedEntry(fx stdlibFixture, name string) bool {
	_, ok := fx.files[name]
	return ok || strings.HasPrefix(name, "json/")
}

// deflatedStdlibZip re-writes the zip base with json/ deflated, adds the fixture deflated,
// and copies every other entry as it is (stored, in the test image).
func deflatedStdlibZip(base []byte, fx stdlibFixture) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(base), int64(len(base)))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zw.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(w, flate.BestSpeed)
	})
	deflate := func(name string, data []byte) error {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err == nil {
			_, err = w.Write(data)
		}
		return err
	}
	for _, f := range zr.File {
		if !deflatedEntry(fx, f.Name) {
			if err := zw.Copy(f); err != nil {
				return nil, err
			}
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err == nil {
			err = deflate(f.Name, data)
		}
		if err != nil {
			return nil, err
		}
	}
	for _, name := range fx.names() {
		if err := deflate(name, fx.files[name]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// mountedStdlibFS returns the files of the zip base and of the fixture as a MapFS.
func mountedStdlibFS(base []byte, fx stdlibFixture) (fstest.MapFS, error) {
	zr, err := zip.NewReader(bytes.NewReader(base), int64(len(base)))
	if err != nil {
		return nil, err
	}
	m := fstest.MapFS{}
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		data, err := fs.ReadFile(zr, f.Name)
		if err != nil {
			return nil, err
		}
		m[f.Name] = &fstest.MapFile{Data: data}
	}
	for name, data := range fx.files {
		m[name] = &fstest.MapFile{Data: data}
	}
	return m, nil
}

// stdlibCheckSrc runs in the child's main interpreter and in subinterpreters of both
// configurations, after a prelude that sets MODE, PKG, WANT and SUB (whether this is a
// subinterpreter). It checks every fixture file's bytes through _pythago_fs, then the
// package through the import system (source, data through pkgutil and
// importlib.resources, the empty file, a submodule) and json, all from the stdlib tree.
// In a subinterpreter it also checks, through the Python _pythago_fs's index, that the
// fixture and json live in an arena of copies: in deflate mode, beside os.py stored in
// place in the zip; in mount mode, with no zip among the blobs at all.
const stdlibCheckSrc = `
import hashlib, importlib, importlib.resources, pkgutil, sys
from pathlib import PurePath
import _pythago_fs as fs

where = "%s subinterpreter" % MODE if SUB else "%s main interpreter" % MODE


# p in _pythago_fs's form: from its anchor, which a Windows subinterpreter's paths have as
# a drive (Z:\pythago-fs\...), with forward slashes.
def norm(p):
    p = PurePath(p)
    return "/" + p.relative_to(p.anchor).as_posix()


lib = [norm(p) for p in sys.path if norm(p).startswith("/pythago-fs/lib/")]  # (os is frozen: no __file__)
assert len(lib) == 1, (where, sys.path)
lib = lib[0]


def sha(b):
    return hashlib.sha256(b).hexdigest()


for name, digest in WANT["sha256"].items():
    got = fs.read(lib + "/" + name)
    assert got is not None and sha(got) == digest, (where, name, got if got is None else (len(got), got[:16]))
pkg = importlib.import_module(PKG)
assert norm(pkg.__file__) == lib + "/" + PKG + "/__init__.py", (where, pkg.__file__)
assert type(pkg.__loader__).__name__ == "GoFSLoader", (where, pkg.__loader__)
assert sha(pkg.__loader__.get_source(PKG).encode()) == WANT["sha256"][PKG + "/__init__.py"], where
assert len(pkg.VALUES) == WANT["n"] and pkg.total() == WANT["total"], (where, len(pkg.VALUES), pkg.total())
data = pkgutil.get_data(PKG, "data.bin")
assert sha(data) == WANT["sha256"][PKG + "/data.bin"], (where, len(data))
assert importlib.resources.files(PKG).joinpath("data.bin").read_bytes() == data, where
assert pkgutil.get_data(PKG, "empty.txt") == b"", where
helper = importlib.import_module(PKG + ".helper")
assert helper.X == "helper of " + PKG, (where, helper.X)
json = importlib.import_module("json")  # (after the fixture: json is deflated too)
assert norm(json.__file__) == lib + "/json/__init__.py", (where, json.__file__)
assert json.loads(json.dumps({"a": [1, 2.5, None]})) == {"a": [1, 2.5, None]}, where
if SUB:
    assert type(fs.stat).__name__ == "function", (where, fs)  # the Python _pythago_fs

    def blob(name):
        b, off, size = fs._index[lib + "/" + name]
        return b, bytes(fs._blobs[b][:4]), size

    zipped = blob("os.py")
    copied = [n for n in WANT["sha256"] if not n.endswith("empty.txt")] + ["json/__init__.py", "json/decoder.py"]
    for name in copied:
        b = blob(name)
        assert b[0] != zipped[0] or MODE == "mount", (where, name, b, zipped)
        assert b[1][:1] == b"\x01" and b[2] > 0, (where, "not in an arena", name, b)
    assert fs._index[lib + "/" + PKG + "/empty.txt"][2] == 0, where
    if MODE == "deflate":
        assert zipped[1] == b"PK\x03\x04", (where, "os.py is not in the zip", zipped)
    else:
        assert not any(bytes(b[:4]) == b"PK\x03\x04" for b in fs._blobs), (where, "a zip among the blobs")
`

// stdlibDriverSrc runs stdlibCheckSrc (with its prelude) in an isolated and a legacy
// subinterpreter and in the main interpreter, and reports every one that fails.
const stdlibDriverSrc = `
import _interpreters, sys, traceback

PRELUDE, CHECK = %q, %q
failed = []
for config in ("isolated", "legacy"):
    iid = _interpreters.create(config)
    try:
        exc = _interpreters.exec(iid, PRELUDE + "SUB = True\n" + CHECK)
    finally:
        _interpreters.destroy(iid)
    if exc is not None:
        failed.append("%%s subinterpreter failed:\n%%s" %% (config, getattr(exc, "errdisplay", None) or exc.formatted))
try:
    exec(compile(PRELUDE + "SUB = False\n" + CHECK, "<stdlib check>", "exec"), {})
except Exception:
    failed.append("main interpreter failed:\n" + traceback.format_exc())
if failed:
    sys.exit("\n".join(failed))
print("stdlib child ok")
`

// runStdlibChild runs the checks in a child with PYTHAGO_TEST_STDLIB=mode.
func runStdlibChild(t *testing.T, mode string, fx stdlibFixture) {
	t.Helper()
	var want strings.Builder
	fmt.Fprintf(&want, "MODE = %q\nPKG = %q\nWANT = {\"n\": %d, \"total\": %d, \"sha256\": {", mode, fx.pkg, fx.n, fx.total)
	for _, name := range fx.names() {
		sum := sha256.Sum256(fx.files[name])
		fmt.Fprintf(&want, "%q: %q, ", name, hex.EncodeToString(sum[:]))
	}
	want.WriteString("}}\n")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-c", fmt.Sprintf(stdlibDriverSrc, want.String(), stdlibCheckSrc))
	// PYTHONHOME would take the stdlib from disk instead of the registered zip.
	cmd.Env = append(os.Environ(), py.ExecutableEnv+"="+exe, stdlibEnv+"="+mode, "PYTHONHOME=")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "stdlib child ok") {
		t.Fatalf("%s child: %v\n%s", mode, err, out)
	}
}

// A subinterpreter imports from deflated entries of the registered stdlib zip: the
// fixture package and json, inflated into an arena, beside stored entries served from
// the zip in place; the bytes, the modules' behaviour and where the index points are
// checked in both configurations and in the main interpreter.
func TestSubinterpreterDeflatedStdlib(t *testing.T) {
	base := py.RegisteredStdlibZip()
	if base == nil {
		t.Skip("the registered stdlib is not a zip")
	}
	fx := newStdlibFixture(deflatedPkg)
	z, err := deflatedStdlibZip(base, fx)
	if err != nil {
		t.Fatal(err)
	}
	// The child builds the same zip: the entries the checks read are deflated (and really
	// compressed, so that serving them in place would give other bytes), os.py stored.
	zr, err := zip.NewReader(bytes.NewReader(z), int64(len(z)))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range zr.File {
		seen[f.Name] = true
		switch {
		case deflatedEntry(fx, f.Name):
			if f.Method != zip.Deflate || f.UncompressedSize64 > 0 && f.CompressedSize64 >= f.UncompressedSize64 {
				t.Fatalf("%s: method %d, %d of %d bytes", f.Name, f.Method, f.CompressedSize64, f.UncompressedSize64)
			}
		case f.Name == "os.py" && f.Method != zip.Store:
			t.Fatalf("os.py: method %d, not stored", f.Method)
		}
	}
	for _, name := range append(fx.names(), "os.py", "json/__init__.py", "json/decoder.py") {
		if !seen[name] {
			t.Fatalf("%s is not in the zip", name)
		}
	}
	runStdlibChild(t, "deflate", fx)
}

// A subinterpreter imports from a Config.Stdlib mount (an fstest.MapFS: the test image's
// stdlib plus the fixture package), whose files are all copied into an arena.
func TestSubinterpreterStdlibMount(t *testing.T) {
	if py.RegisteredStdlibZip() == nil {
		t.Skip("the registered stdlib is not a zip")
	}
	runStdlibChild(t, "mount", newStdlibFixture(mountedPkg))
}

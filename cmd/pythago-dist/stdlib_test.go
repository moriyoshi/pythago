package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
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
	// The default image's command line is the one before -pyc-optimize, plus "-o 0",
	// which names the same files (compileall's default level is the interpreter's own,
	// 0 under -I).
	levels, _ := parsePycOptimize(defaultPycOptimize)
	got := strings.Join(compileallArgs(levels, "D"), " ")
	if want := "-I -m compileall -q -j0 --invalidation-mode unchecked-hash -o 0 D"; got != want {
		t.Errorf("default compileall arguments: %s, want %s", got, want)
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
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(pythonExecutableEnv, exe) // inherited by packStdlib's children
	out, err := exec.Command(exe, "-I", "-c", "import sys; print('%d.%d' % sys.version_info[:2], sys.implementation.cache_tag)").CombinedOutput()
	version, tag, ok := strings.Cut(strings.TrimSpace(string(out)), " ")
	if err != nil || !ok {
		t.Fatalf("python version: %v\n%s", err, out)
	}

	lib := filepath.Join(t.TempDir(), "lib")
	for name, src := range pycFixture {
		p := filepath.Join(lib, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, flagValue := range []string{defaultPycOptimize, "0,1,2", "2,1"} {
		t.Run(flagValue, func(t *testing.T) {
			levels, err := parsePycOptimize(flagValue)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			o := &options{work: filepath.Join(dir, "work"), out: filepath.Join(dir, "out"), goos: runtime.GOOS, goarch: runtime.GOARCH,
				pycPython: exe, pycLevels: levels}
			if err := os.MkdirAll(o.out, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := packStdlib(o, lib, "", pbsMeta{version: version}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(o.pycCompiled, levels) {
				t.Errorf("pycCompiled = %v, want %v", o.pycCompiled, levels)
			}

			zipPath := filepath.Join(o.out, "stdlib_"+runtime.GOOS+"_"+runtime.GOARCH+".zip")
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
				cmd := exec.Command(exe, append(flags, "-c", pycCheckSrc)...)
				cmd.Env = append(os.Environ(), distFilesEnv+"="+zipPath)
				out, err := cmd.CombinedOutput()
				_, res, ok := strings.Cut(string(out), "pyc results ")
				var got map[string]string
				if err != nil || !ok || json.Unmarshal([]byte(strings.TrimSpace(res)), &got) != nil {
					t.Fatalf("child %v: %v\n%s", flags, err, out)
				}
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

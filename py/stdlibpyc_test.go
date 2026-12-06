package py_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// pycOptimizeEnv lists the optimization levels the test image's stdlib has .pyc files
// for, as pythago-dist's -pyc-optimize took them; unset, the default image's: 0 only.
const pycOptimizeEnv = "PYTHAGO_TEST_PYC_OPTIMIZE"

// stdlibPycCheckSrc imports modules a plain start has not imported and prints, as JSON,
// the files of the stdlib modules that this import loaded from the Go file system, and
// those of them py's importer compiled from source (builtins.compile) instead of reading
// their .pyc.
const stdlibPycCheckSrc = `
import builtins, sys
before = set(sys.modules)
compiled = set()
_compile = builtins.compile


def compile(source, filename, *args, **kwargs):
    if isinstance(filename, str):
        compiled.add(filename)
    return _compile(source, filename, *args, **kwargs)


builtins.compile = compile
import json, asyncio, email.message, http.client
builtins.compile = _compile
loaded = sorted(m.__file__ for n, m in sys.modules.items()
                if n not in before and type(getattr(m, "__loader__", None)).__name__ == "GoFSLoader")
print("stdlib pyc " + json.dumps({"optimize": sys.flags.optimize, "loaded": loaded,
                                  "compiled": sorted(compiled.intersection(loaded))}))
`

// TestStdlibPycOptimize checks the registered (embedded) stdlib's .pyc files: every
// module compiled at one level is compiled at the others the image has, those levels are
// the ones pycOptimizeEnv expects, and a child at each optimization level imports modules
// from the .pyc files of its level without compiling, or compiles every one where the
// image has none of that level (py's importer never falls back to another level's .pyc).
func TestStdlibPycOptimize(t *testing.T) {
	z := py.RegisteredStdlibZip()
	if z == nil || os.Getenv("PYTHONHOME") != "" {
		t.Skip("the stdlib is not the test image's embedded zip")
	}
	var tag string
	do(t, func() error {
		o, err := py.Eval("__import__('sys').implementation.cache_tag")
		if err == nil {
			tag, err = o.GoString()
		}
		return err
	})
	zr, err := zip.NewReader(bytes.NewReader(z), int64(len(z)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	// with[l] are the sources with a .pyc at level l.
	var with [3][]string
	for n := range names {
		src, ok := strings.CutSuffix(n, ".py")
		if !ok {
			continue
		}
		dir, base := "", src
		if i := strings.LastIndexByte(src, '/'); i >= 0 {
			dir, base = src[:i+1], src[i+1:]
		}
		for l := range with {
			opt := ""
			if l > 0 {
				opt = fmt.Sprintf(".opt-%d", l)
			}
			if names[dir+"__pycache__/"+base+"."+tag+opt+".pyc"] {
				with[l] = append(with[l], n)
			}
		}
	}
	var levels []string
	var all []string
	for l := range with {
		if len(with[l]) > 0 {
			levels = append(levels, fmt.Sprint(l))
			all = append(all, with[l]...)
		}
	}
	slices.Sort(all)
	all = slices.Compact(all)
	for l := range with {
		if len(with[l]) > 0 && len(with[l]) != len(all) {
			t.Errorf("level %d: %d of the %d modules with a .pyc have one", l, len(with[l]), len(all))
		}
	}
	want := os.Getenv(pycOptimizeEnv)
	if want == "" {
		want = "0"
	}
	if got := strings.Join(levels, ","); got != want {
		t.Errorf("the stdlib has .pyc files at levels %q (%d modules), want %q (%s)", got, len(all), want, pycOptimizeEnv)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for level, flags := range [][]string{nil, {"-O"}, {"-OO"}} {
		t.Run(fmt.Sprintf("O%d", level), func(t *testing.T) {
			cmd := exec.Command(exe, append(flags, "-c", stdlibPycCheckSrc)...)
			// PYTHONHOME would take the stdlib from disk instead of the registered zip.
			cmd.Env = append(os.Environ(), py.ExecutableEnv+"="+exe, "PYTHONHOME=")
			out, err := cmd.CombinedOutput()
			_, res, ok := strings.Cut(string(out), "stdlib pyc ")
			var got struct {
				Optimize         int
				Loaded, Compiled []string
			}
			if err != nil || !ok || json.Unmarshal([]byte(strings.TrimSpace(res)), &got) != nil {
				t.Fatalf("child %v: %v\n%s", flags, err, out)
			}
			if got.Optimize != level || len(got.Loaded) < 10 {
				t.Fatalf("child %v: sys.flags.optimize %d, %d modules loaded from the stdlib zip", flags, got.Optimize, len(got.Loaded))
			}
			if len(with[level]) > 0 {
				if len(got.Compiled) > 0 {
					t.Errorf("level %d, which the image has .pyc files for: %d of %d modules compiled from source: %v", level, len(got.Compiled), len(got.Loaded), got.Compiled)
				}
			} else if !slices.Equal(got.Compiled, got.Loaded) {
				t.Errorf("level %d, which the image has no .pyc files for: %d of %d modules compiled; want all (no other level's .pyc is read)", level, len(got.Compiled), len(got.Loaded))
			}
			t.Logf("level %d: %d modules loaded, %d compiled", level, len(got.Loaded), len(got.Compiled))
		})
	}
}

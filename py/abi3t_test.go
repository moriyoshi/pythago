package py_test

import (
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/moriyoshi/pythago/internal/testwheels"
	"github.com/moriyoshi/pythago/py"
)

// abi3tScript imports bcrypt's abi3t build (PEP 803: built with Py_TARGET_ABI3T, cp315-abi3.abi3t
// wheels, PyModExport__bcrypt and no PyInit) from the wheel site, then hashes and checks a
// password through it. On Windows the extension imports python3t.dll, which the image keeps
// next to python3XY.dll (PBS's 3.15 GIL build has both python3.dll and python3t.dll, its 3.15t
// build python3t.dll only); the script checks the loaded python3t.dll is that one.
// SITE, GOOS and WHEEL come first.
const abi3tScript = `
import os, sys, sysconfig
FT = bool(sysconfig.get_config_var("Py_GIL_DISABLED"))
gil_before = sys._is_gil_enabled()
sys.path.insert(0, SITE)
try:
    import bcrypt, bcrypt._bcrypt as ext
finally:
    sys.path.remove(SITE)

def under_site(path):
    return os.path.realpath(path).startswith(os.path.realpath(SITE) + os.sep)
assert under_site(ext.__file__), ("bcrypt._bcrypt is not the wheel's", ext.__file__, SITE)
name = os.path.basename(ext.__file__)
if GOOS == "windows":
    assert name == "_bcrypt.pyd", name
else:  # the abi3t suffix, which both 3.15 builds list in EXTENSION_SUFFIXES
    assert name.startswith("_bcrypt.abi3t"), (name, WHEEL)

pw = b"pythago"
h = bcrypt.hashpw(pw, bcrypt.gensalt(4))
assert h.startswith(b"$2b$04$"), h
assert bcrypt.checkpw(pw, h)
assert not bcrypt.checkpw(b"not " + pw, h)

# Like stock 3.15t, the import leaves the GIL off: the module declares it does not need it.
assert sys._is_gil_enabled() == gil_before, ("the GIL changed on import", gil_before, FT)

if GOOS == "windows":
    import ctypes
    from ctypes import wintypes
    k32 = ctypes.WinDLL("kernel32", use_last_error=True)
    k32.GetModuleHandleW.argtypes = [wintypes.LPCWSTR]
    k32.GetModuleHandleW.restype = wintypes.HMODULE
    k32.GetModuleFileNameW.argtypes = [wintypes.HMODULE, wintypes.LPWSTR, wintypes.DWORD]
    k32.GetModuleFileNameW.restype = wintypes.DWORD
    def module_path(dll):
        h = k32.GetModuleHandleW(dll)
        assert h, (dll, "is not loaded", ctypes.get_last_error())
        buf = ctypes.create_unicode_buffer(32768)
        n = k32.GetModuleFileNameW(h, buf, len(buf))
        assert n, (dll, ctypes.get_last_error())
        return buf.value
    abi3t = module_path("python3t.dll")
    core = module_path("python3%d%s.dll" % (sys.version_info[1], "t" if FT else ""))
    assert os.path.normcase(os.path.dirname(abi3t)) == os.path.normcase(os.path.dirname(core)), (abi3t, core)
`

// TestAbi3tExtension imports a stable-ABI extension for free-threaded builds (abi3t, PEP 803)
// from a real wheel (bcrypt, ci/test-wheels.txt) on CPython 3.15 and 3.15t: the image must
// find its PyModExport_ entry point and, on Windows, resolve python3t.dll from the image.
func TestAbi3tExtension(t *testing.T) {
	minor := eval(t, "__import__('sys').version_info[1]").(int64)
	if minor < 15 {
		t.Skipf("abi3t extensions (PEP 803) need CPython 3.15 or later; this image is 3.%d", minor)
	}
	site := testwheels.Skip(t)
	wheel := ""
	for _, w := range testwheels.Wheels() {
		if strings.HasPrefix(w, "bcrypt-") {
			wheel = w
		}
	}
	if wheel == "" {
		if runtime.GOOS == "darwin" && runtime.GOARCH == "amd64" {
			t.Skip("bcrypt publishes no macOS x86_64 wheel, and no other abi3t wheel on PyPI has one (ci/test-wheels.txt)")
		}
		t.Fatalf("no bcrypt wheel in %s (%v): ci/test-wheels.txt pins one for CPython 3.15 and later", testwheels.Env, testwheels.Wheels())
	}
	// The abi3t build, not cp39-abi3's (which a GIL build could load as well).
	if !strings.Contains(wheel, "-cp315-abi3.abi3t-") {
		t.Fatalf("%s: not the cp315-abi3.abi3t wheel", wheel)
	}
	script := "SITE = " + strconv.Quote(site) + "\nGOOS = " + strconv.Quote(runtime.GOOS) +
		"\nWHEEL = " + strconv.Quote(wheel) + "\n" + abi3tScript
	if err := py.Do(func() error { return py.Exec(script) }); err != nil {
		var pe *py.Error
		if errors.As(err, &pe) {
			t.Fatalf("%s: %v\n%s", wheel, err, pe.Traceback)
		}
		t.Fatalf("%s: %v", wheel, err)
	}
}

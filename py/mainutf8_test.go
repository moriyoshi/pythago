package py_test

import (
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// TestMainUTF8Mode runs py.Main (sys.executable children) with -X utf8 options and
// PYTHONUTF8 under several locales. From CPython 3.15 Main preinitializes as stock
// python -I does: the command line decides UTF-8 mode (-X utf8=0 turns it off; an invalid
// value fails), the LC_CTYPE locale comes from the environment and a C locale without
// LC_ALL is coerced to C.UTF-8 (PEP 538, which sets LC_CTYPE in the environment), while
// PYTHONUTF8 is ignored. Before 3.15 UTF-8 mode stays forced and the locale "C", as for
// Init (TestUTF8Mode). The expected values are stock python3.15 -I's (PBS 3.15.2, Linux).
// In every case the fs.FS importer (appmod), Config.Modules and a str through Go work.
// The locale's encodings are checked on Linux only; the C.UTF-8 cases need that locale.
func TestMainUTF8Mode(t *testing.T) {
	do(t, func() error {
		return py.Exec(`
import json, os, subprocess, sys
v315 = sys.version_info >= (3, 15)
linux = sys.platform == "linux"
probe = r"""
import json, locale, os, sys
ctype = locale.setlocale(locale.LC_CTYPE)
try:
    locale.setlocale(locale.LC_CTYPE, "C.UTF-8")
    cutf8 = True
except locale.Error:
    cutf8 = False
locale.setlocale(locale.LC_CTYPE, ctype)
import appmod, gocfg
print(json.dumps({
    "utf8": sys.flags.utf8_mode, "pref": locale.getpreferredencoding(False),
    "fs": sys.getfilesystemencoding(), "ctype": ctype, "cutf8": cutf8,
    "lc_ctype": os.environ.get("LC_CTYPE"), "argv": sys.argv[1:],
    "app": appmod.greet("\xe9"), "echo": gocfg.echo("\xe9\u2713"),
}))
"""
base = {k: v for k, v in os.environ.items()
        if not (k.startswith("LC_") or k in ("LANG", "LANGUAGE", "PYTHONUTF8", "PYTHONCOERCECLOCALE"))}
failures = []

def run(name, env, *args):
    r = subprocess.run([sys.executable, *args, "-c", probe, "\xe9"], env=dict(base, **env),
                       capture_output=True, timeout=60)
    if r.returncode != 0:
        failures.append((name, "exit status %d" % r.returncode, r.stdout, r.stderr))
        return None
    got = json.loads(r.stdout)
    expect(name, got, app="hello \xe9", echo="\xe9\u2713")
    return got

def expect(name, got, **want):
    if got is None:
        return
    bad = {k: (got[k], w) for k, w in want.items() if got[k] != w}
    if bad:
        failures.append((name, "got, want:", bad))

ascii_locale = dict(utf8=0, pref="ANSI_X3.4-1968", fs="ascii", argv=["\udcc3\udca9"])
utf8_mode = dict(utf8=1, pref="utf-8", fs="utf-8", argv=["\xe9"])

got = run("no option, LC_ALL=C", {"LC_ALL": "C"})
expect("no option, LC_ALL=C", got, **utf8_mode, **(dict(ctype="C") if linux else {}))

got = run("-X utf8=0, LC_ALL=C", {"LC_ALL": "C"}, "-X", "utf8=0")
if not v315:
    expect("-X utf8=0, LC_ALL=C (before 3.15)", got, **utf8_mode)
elif linux:
    expect("-X utf8=0, LC_ALL=C", got, **ascii_locale)
else:
    expect("-X utf8=0, LC_ALL=C", got, utf8=0)

got = run("PYTHONUTF8=0, LC_ALL=C", {"LC_ALL": "C", "PYTHONUTF8": "0"})
expect("PYTHONUTF8=0 (ignored, as in python -I)", got, **utf8_mode)

got = run("-X utf8, LC_ALL=C", {"LC_ALL": "C"}, "-X", "utf8")
expect("-X utf8, LC_ALL=C", got, **utf8_mode)

if v315:
    r = subprocess.run([sys.executable, "-X", "utf8=x", "-c", "pass"], env=base,
                       capture_output=True, text=True, timeout=60)
    want = "py: preinitialization: invalid -X utf8 option value"
    if r.returncode != 1 or want not in r.stderr:
        failures.append(("-X utf8=x", r.returncode, r.stderr, "want exit status 1 and " + repr(want)))

if linux:
    got = run("-X utf8=0, LC_ALL=C.UTF-8", {"LC_ALL": "C.UTF-8"}, "-X", "utf8=0")
    if got is not None and got["cutf8"]:
        if v315:
            expect("-X utf8=0, LC_ALL=C.UTF-8", got, utf8=0, ctype="C.UTF-8", pref="UTF-8",
                   fs="utf-8", argv=["\xe9"])
        else:
            expect("-X utf8=0, LC_ALL=C.UTF-8 (before 3.15)", got, ctype="C", **utf8_mode)
    got = run("no option, LANG=C", {"LANG": "C"})
    if got is not None and got["cutf8"]:
        if v315:  # the C locale coerced (PEP 538)
            expect("no option, LANG=C", got, ctype="C.UTF-8", lc_ctype="C.UTF-8", **utf8_mode)
        else:
            expect("no option, LANG=C (before 3.15)", got, ctype="C", lc_ctype=None, **utf8_mode)

assert not failures, "\n".join(map(repr, failures))
`)
	})
}

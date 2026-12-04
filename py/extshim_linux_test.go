package py_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// linkMapNames sets names to the names of the loaded objects, from dl_iterate_phdr, which
// reports the link map's l_name, the field gdb reads.
const linkMapNames = `
import ctypes

class Info(ctypes.Structure):
    _fields_ = [("addr", ctypes.c_void_p), ("name", ctypes.c_char_p)]

names = []
Callback = ctypes.CFUNCTYPE(ctypes.c_int, ctypes.POINTER(Info), ctypes.c_size_t, ctypes.c_void_p)
def collect(info, size, data):
    names.append((info.contents.name or b"").decode())
    return 0
libc = ctypes.CDLL(None)
libc.dl_iterate_phdr.argtypes = [Callback, ctypes.c_void_p]
libc.dl_iterate_phdr(Callback(collect), None)
`

// By default the extension shim must not appear in the link map as /proc/self/fd/N: gdb
// opens every loaded object by its name in its own process, where N is often one of its
// pipes, and blocks reading it forever with the program stopped.
func TestExtensionShimLinkMapName(t *testing.T) {
	do(t, func() error {
		return py.Exec(linkMapNames + `
proc = [n for n in names if n.startswith("/proc/self/")]
assert not proc, f"objects loaded under /proc/self paths: {proc}; all: {names}"
shim = [n for n in names if n.endswith("/libpython-pythago.so")]
assert len(shim) == 1, f"want one libpython-pythago.so in the link map, got {names}"
`)
	})
}

// Config.ExtensionShimDir and Config.ExtensionShimMemfd choose where the shim is loaded
// from. Each case runs in a process started from sys.executable with testConfig's
// environment variables; the child prints the shim's link-map name after checking that
// the C API resolves from the global scope, which only the shim provides.
func TestExtensionShimSource(t *testing.T) {
	do(t, func() error {
		return py.Exec(`
import os, re, subprocess, sys, tempfile
probe = ` + "'''" + linkMapNames + `
assert hasattr(libc, "PyLong_FromLong"), "the C API is not in the global scope"
shim = [n for n in names if n.endswith("libpython-pythago.so") or n.startswith("/proc/")]
assert len(shim) == 1, names
import fcntl, os
print(os.getpid(), shim[0], sep="\\n")
if shim[0].startswith("/proc/"):
    fd = int(shim[0].rsplit("/", 1)[1])
    print(os.readlink(shim[0]), hex(fcntl.fcntl(fd, 1034)), sep="\\n")  # F_GET_SEALS
` + "'''" + `
def child(**env):
    e = {k: v for k, v in os.environ.items() if not k.startswith("PYTHAGO_TEST_EXTSHIM_")}
    e.update(env)
    return subprocess.run([sys.executable, "-c", probe], capture_output=True, text=True,
                          timeout=60, env=e)

with tempfile.TemporaryDirectory() as d:
    r = child(PYTHAGO_TEST_EXTSHIM_DIR=d)
    assert r.returncode == 0, r.stderr
    name = r.stdout.splitlines()[1]
    assert re.fullmatch(re.escape(d) + r"/pythago-shim-[^/]+/libpython-pythago\.so", name), name
    assert not os.path.exists(os.path.dirname(name)), f"{name}'s directory was left behind"
    assert os.listdir(d) == [], os.listdir(d)

# A memfd is loaded as /proc/<pid>/fd/N, a name gdb can open from its own process, and
# stays open and sealed (F_SEAL_SEAL|SHRINK|GROW|WRITE) while the process runs.
r = child(PYTHAGO_TEST_EXTSHIM_MEMFD="1")
assert r.returncode == 0, r.stderr
pid, name, link, seals = r.stdout.splitlines()
assert re.fullmatch(r"/proc/%s/fd/\d+" % pid, name), r.stdout
assert link.startswith("/memfd:libpython-pythago.so"), r.stdout
assert seals == "0xf", r.stdout

# A directory that was asked for and cannot be used is an error, not a fallback to a memfd.
with tempfile.TemporaryDirectory() as d:
    r = child(PYTHAGO_TEST_EXTSHIM_DIR=os.path.join(d, "missing"))
assert r.returncode != 0 and "extension shim" in r.stderr and "missing" in r.stderr, (r.returncode, r.stdout, r.stderr)

# A directory another user could change (here world-writable and not sticky) is refused:
# an error when asked for, a memfd by default (os.TempDir, $TMPDIR).
with tempfile.TemporaryDirectory() as d:
    shared = os.path.join(d, "shared")
    os.mkdir(shared)
    os.chmod(shared, 0o777)
    r = child(PYTHAGO_TEST_EXTSHIM_DIR=shared)
    assert r.returncode != 0 and "extension shim" in r.stderr and shared + " is writable by other users and not sticky" in r.stderr, (r.returncode, r.stdout, r.stderr)
    r = child(TMPDIR=shared)
    assert r.returncode == 0, r.stderr
    pid, name = r.stdout.splitlines()[:2]
    assert re.fullmatch(r"/proc/%s/fd/\d+" % pid, name), r.stdout
    assert os.listdir(shared) == [], os.listdir(shared)

with tempfile.TemporaryDirectory() as d:
    r = child(PYTHAGO_TEST_EXTSHIM_DIR=d, PYTHAGO_TEST_EXTSHIM_MEMFD="1")
assert r.returncode != 0 and "both a directory and a memfd" in r.stderr, (r.returncode, r.stdout, r.stderr)
`)
	})
}

// Only the interpreter's C API is in the global scope: ^_?Py and PY_TIMEOUT_MAX, libpython's
// one export outside ^_?Py (a data symbol, LLONG_MAX / 1000 with POSIX threads, as stock
// CPython's ctypes.pythonapi finds it), not the glue's pythago_* functions, which the image
// also lists.
func TestExtensionShimExports(t *testing.T) {
	do(t, func() error {
		return py.Exec(`
import ctypes
g = ctypes.CDLL(None)
for name in ("PyLong_FromLong", "_Py_NoneStruct", "PyExc_SystemError", "_PyRuntime", "Py_IsInitialized"):
    assert hasattr(g, name), f"{name} is not in the global scope"
assert ctypes.c_longlong.in_dll(g, "PY_TIMEOUT_MAX").value == (2**63 - 1) // 1000
assert ctypes.c_longlong.in_dll(ctypes.pythonapi, "PY_TIMEOUT_MAX").value == (2**63 - 1) // 1000
for name in ("pythago_py_abi", "pythago_py_call", "pythago_symtab"):
    assert not hasattr(g, name), f"{name} is in the global scope"
`)
	})
}

// gdbShimSrc runs in a sys.executable child whose shim was loaded from a memfd, with the
// mode as its argument: "self" has gdb attach to the child; "fork" to a child it forks;
// "orphan" to a child it forks and then exits, before gdb attaches. The process to attach
// to lets any process trace it (Yama's ptrace_scope 1 allows only ancestors), prints
// "attach <pid> <the shim's link-map name, read in that process>" and sleeps.
const gdbShimSrc = linkMapNames + `
import os, sys, time
mode = sys.argv[1]
if mode != "self":
    r, w = os.pipe()
    if os.fork() != 0:
        os.close(w)
        os.read(r, 1)
        if mode == "orphan":
            os._exit(0)
        time.sleep(120)
        os._exit(0)
    os.close(r)
    names.clear()
    libc.dl_iterate_phdr(Callback(collect), None)
shim = [n for n in names if n.endswith("/libpython-pythago.so") or n.startswith("/proc/")]
libc.prctl(0x59616d61, ctypes.c_ulong(2**64 - 1), ctypes.c_ulong(0), ctypes.c_ulong(0), ctypes.c_ulong(0))  # PR_SET_PTRACER_ANY
print("attach", os.getpid(), *shim, flush=True)
if mode == "self":
    time.sleep(120)
    sys.exit()
# A forked child of a pythago program must not finalize the interpreter (it would wait for
# Go forever) or hold the test's pipes once the child has exited.
null = os.open(os.devnull, os.O_WRONLY)
os.dup2(null, 1)
os.dup2(null, 2)
os.write(w, b"x")
time.sleep(120)
os._exit(0)
`

// gdb opens every loaded object by its link-map name, in its own process. A shim loaded
// from a memfd as /proc/self/fd/N made gdb open its own descriptor N, often a pipe, and
// block reading it forever with the program stopped. As /proc/<pid>/fd/N it must attach,
// read the shim's symbols from the program's descriptor, and finish; in a forked child the
// name still names the parent's descriptor, which gdb reads while the parent lives and
// cannot open once it has exited, and must then go on without it.
func TestExtensionShimGDB(t *testing.T) {
	gdb, err := exec.LookPath("gdb")
	if err != nil {
		t.Skip("no gdb")
	}
	if os.Getenv("QEMU_LD_PREFIX") != "" {
		t.Skip("under qemu-user gdb attaches to the emulator, not to the program's link map")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var env []string // testConfig's environment with only the memfd option, for the child
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PYTHAGO_TEST_EXTSHIM_") {
			env = append(env, kv)
		}
	}
	env = append(env, py.ExecutableEnv+"="+exe, "PYTHAGO_TEST_EXTSHIM_MEMFD=1")
	var gdbEnv []string // gdb's own Python must not see the test's
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PYTHON") && !strings.HasPrefix(kv, "PYTHAGO_") {
			gdbEnv = append(gdbEnv, kv)
		}
	}
	for _, mode := range []string{"self", "fork", "orphan"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(exe, "-W", "ignore::DeprecationWarning", "-c", gdbShimSrc, mode)
			cmd.Env = env
			cmd.WaitDelay = 5 * time.Second
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pids := []int{cmd.Process.Pid}
			defer func() {
				for _, pid := range pids { // stopped too, if gdb left them so
					syscall.Kill(pid, syscall.SIGKILL)
				}
				cmd.Wait()
			}()
			lines := make(chan string, 1)
			go func() {
				line, _ := bufio.NewReader(stdout).ReadString('\n')
				lines <- line
			}()
			var line string
			select {
			case line = <-lines:
			case <-time.After(60 * time.Second):
			}
			f := strings.Fields(line)
			if len(f) != 3 || f[0] != "attach" {
				t.Fatalf("child: %q\n%s", line, stderr.String())
			}
			pid, err := strconv.Atoi(f[1])
			if err != nil {
				t.Fatal(err)
			}
			pids = append(pids, pid)
			name := f[2]
			if mode == "orphan" {
				if err := cmd.Wait(); err != nil {
					t.Fatalf("child: %v\n%s", err, stderr.String())
				}
			}

			const limit = 60 * time.Second
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			g := exec.CommandContext(ctx, gdb, "-nx", "-batch",
				"-iex", "set debuginfod enabled off", "-iex", "set auto-load off",
				"-p", strconv.Itoa(pid),
				"-ex", "info sharedlibrary "+name,
				"-ex", "maint print msymbols -objfile "+name)
			g.Env = gdbEnv
			g.WaitDelay = 5 * time.Second
			start := time.Now()
			out, err := g.CombinedOutput()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("gdb did not finish attaching to a program whose shim is %s in %v: it hung (gdb opens that name in its own process)\n%s", name, limit, out)
			}
			if bytes.Contains(out, []byte("ptrace: Operation not permitted")) {
				t.Skipf("gdb may not attach here:\n%s", out)
			}
			if err != nil {
				t.Fatalf("gdb: %v\n%s", err, out)
			}
			t.Logf("gdb attached to %d in %v", pid, time.Since(start).Round(time.Millisecond))
			owner := pid // the process whose descriptor the name should name
			if mode != "self" {
				owner = cmd.Process.Pid
			}
			if !regexp.MustCompile(fmt.Sprintf(`^/proc/%d/fd/\d+$`, owner)).MatchString(name) {
				t.Fatalf("the shim is %s in process %d's link map, want /proc/%d/fd/N", name, pid, owner)
			}
			read := regexp.MustCompile(`(?m)\s(Yes|No)( \(\*\))?\s+` + regexp.QuoteMeta(name) + `$`).FindSubmatch(out)
			if read == nil {
				t.Fatalf("gdb listed no %s:\n%s", name, out)
			}
			_, syms, _ := bytes.Cut(out, []byte("Object file "+name+":"))
			if mode == "orphan" {
				// The parent is gone, and its descriptor with it.
				if string(read[1]) != "No" {
					t.Fatalf("gdb read %s, whose process has exited:\n%s", name, out)
				}
				return
			}
			if string(read[1]) != "Yes" || !regexp.MustCompile(`(?m) PyLong_FromLong section \*ABS\*`).Match(syms) {
				t.Fatalf("gdb did not read the shim's symbols from %s:\n%s", name, out)
			}
		})
	}
}

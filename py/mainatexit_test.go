package py_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// mainAtexitEnv makes the test binary run mainAtexitMain instead of the tests: from init,
// before TestMain, which would initialize the interpreter itself.
const mainAtexitEnv = "PYTHAGO_TEST_MAIN_ATEXIT"

func init() {
	if os.Getenv(mainAtexitEnv) == "1" {
		os.Exit(mainAtexitMain())
	}
}

// mainAtexitThreads is how many Do threads end during py.Main's atexit phase.
const mainAtexitThreads = 4

// mainAtexitScript parks mainAtexitThreads Do threads, each with a Slow object in its
// thread state's context, and has its atexit callback end them: each OS thread exits, and
// the glue's key destructor (owned_delete) attaches its thread state and clears it, which
// runs Slow.__del__. The callback returns once every __del__ has started, that is once
// every thread has passed owned_delete's checks, and __del__ then sleeps, detached, while
// py.Main goes on: into py's atexit hook, which must wait for them, or, without it, into
// finalization, after which they can never attach again.
const mainAtexitScript = `
import atexit, contextvars, queue, time, _mainatexit
cv = contextvars.ContextVar("cv")
entered = queue.SimpleQueue()
class Slow:
    def __del__(self):
        entered.put(None)
        time.sleep(1)
_mainatexit.start()
def release():
    _mainatexit.release()
    n = 0
    try:
        for _ in range(_mainatexit.threads):
            entered.get(timeout=30)
            n += 1
    finally:
        _mainatexit.entered(n)
atexit.register(release)
`

// mainAtexitMain runs mainAtexitScript with py.Main and checks, as soon as Main returns,
// that every one of its Do threads deleted its thread state: one still inside
// owned_delete is hung (or about to be) on a finalized runtime. Its __del__ sleeps for a
// second, so the check comes before those threads wake up to touch the freed runtime.
func mainAtexitMain() int {
	var (
		release = make(chan struct{})
		ready   sync.WaitGroup
		doErr   = make(chan error, mainAtexitThreads)
		base    int64 // ThreadStatesDeleted when the threads were released
		entered int64 = -1
	)
	cfg := testConfig()
	cfg.Modules["_mainatexit"] = map[string]any{
		"threads": mainAtexitThreads,
		"start": py.Func(func([]*py.Object, py.Kwargs) (any, error) {
			for range mainAtexitThreads {
				ready.Add(1)
				go func() {
					runtime.LockOSThread() // never unlocked: the OS thread ends with the goroutine
					if err := py.Do(func() error { return py.Exec("cv.set(Slow())") }); err != nil {
						doErr <- err
					}
					ready.Done()
					<-release
				}()
			}
			py.Release(ready.Wait)
			select {
			case err := <-doErr:
				return nil, err
			default:
				return nil, nil
			}
		}),
		"release": py.Func(func([]*py.Object, py.Kwargs) (any, error) {
			base = py.ReadStats().ThreadStatesDeleted
			close(release)
			return nil, nil
		}),
		"entered": py.Func(func(args []*py.Object, _ py.Kwargs) (any, error) {
			var err error
			entered, err = args[0].Int64()
			return nil, err
		}),
	}
	exe, _ := os.Executable()
	rc := py.Main(cfg, []string{exe, "-c", mainAtexitScript})
	deleted := py.ReadStats().ThreadStatesDeleted - base
	switch {
	case rc != 0:
		fmt.Printf("mainatexit: py.Main returned %d\n", rc)
		return 1
	case entered != mainAtexitThreads:
		fmt.Printf("mainatexit: %d of %d Do threads reached Slow.__del__ in the atexit callback\n", entered, mainAtexitThreads)
		return 1
	case deleted != mainAtexitThreads:
		fmt.Printf("mainatexit: FAIL: py.Main returned with %d of %d Do threads still inside owned_delete "+
			"(their OS threads exited during the atexit phase; the runtime finalized under them)\n",
			mainAtexitThreads-deleted, mainAtexitThreads)
		return 3
	}
	fmt.Println("mainatexit: ok")
	return 0
}

// Under py.Main, Py_RunMain finalizes on its own. A Do thread whose OS thread exits during
// its atexit phase must finish deleting its thread state before the runtime is marked
// finalizing: py's atexit hook (installMainStop) stops py's bookkeeping and waits for it,
// as Finalize does. Without the hook the thread attaches after finalization began and
// hangs forever (3.13, 3.14t, 3.15t).
//
// The path is the same on every OS: a goroutine that returns locked to its thread makes
// the runtime end that thread (gdestroy, then mexit), which exits on Linux and, from its
// pthread start routine (darwin) or CreateThread procedure (Windows) returning, on darwin
// and Windows, and the thread's exit runs the glue's key destructor: a pthread key's on
// Linux and darwin, a fiber-local slot's callback (FlsAlloc) on Windows.
func TestMainAtexitWaitsForOwnedDelete(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	cmd.Env = append(os.Environ(), mainAtexitEnv+"=1")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("the py.Main child did not exit in 90 s (hung):\n%s", out)
	}
	if err != nil || !strings.Contains(string(out), "mainatexit: ok") {
		t.Fatalf("the py.Main child failed (%v):\n%s", err, out)
	}
}

// A forked child of a py.Main process runs no Go: its atexit callbacks must not include
// py's hook, whose Go function would raise there.
func TestMainAtexitHookNotInForkedChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no fork on Windows")
	}
	do(t, func() error {
		return py.Exec(`
import subprocess, sys
code = """
import atexit, os
pid = os.fork()
if pid == 0:
    atexit._run_exitfuncs()  # prints what a callback raises
    os._exit(0)
_, status = os.waitpid(pid, 0)
assert os.waitstatus_to_exitcode(status) == 0, status
"""
r = subprocess.run([sys.executable, "-c", code], capture_output=True, text=True, timeout=60)
assert r.returncode == 0 and "Exception ignored" not in r.stderr, (r.returncode, r.stderr)
`)
	})
}

package py_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// flsReaperChildEnv makes TestFlsReaperChild run; TestFlsReaperNoDeadlock sets it on the
// re-executed test binary.
const flsReaperChildEnv = "PYTHAGO_TEST_FLS_REAPER_CHILD"

// flsReaperSrc: _spawn starts raw threads with the GIL held (_beginthreadex takes the
// loader lock); a _Probe left in an exiting Do thread's context is dropped when its
// thread state is cleared, and records what PyGILState sees there: 1 when
// PyGILState_Check holds and PyGILState_Ensure/Release work, 0 when the GILState slot
// does not name the attached thread state (Ensure would then abort the process). The
// ctypes functions are looked up here, once, so that a __del__ needs no loader lock.
const flsReaperSrc = `
import _thread, contextvars, ctypes
_api = ctypes.pythonapi
_check, _ensure, _release = _api.PyGILState_Check, _api.PyGILState_Ensure, _api.PyGILState_Release
_ensure.restype = ctypes.c_int
_release.argtypes = [ctypes.c_int]
_cv = contextvars.ContextVar("flsreaper")
_seen = []
class _Probe:
    def __del__(self):
        if not _check():
            _seen.append(0)
            return
        _release(_ensure())
        _seen.append(1)
def _spawn(n):
    for _ in range(n):
        _thread.start_new_thread(lambda: None, ())
`

// TestFlsReaperNoDeadlock: an OS thread that ran Do and exits deletes its thread state in
// a fiber-local slot callback. Wine runs those callbacks holding a process-wide lock
// (fls_section) that every new thread's loader init takes while holding the loader lock,
// so a callback that waited for the GIL deadlocked with a GIL holder that needs the
// loader lock (here _thread.start_new_thread: _beginthreadex's GetModuleHandleExW); the
// glue now hands the thread state to a reaper thread (Windows, GIL builds). The reaper
// clears every queued thread state before deleting any, since deleting one clears the
// calling thread's GILState slot: a __del__ run there must still see PyGILState_Check
// and be able to call PyGILState_Ensure. A deadlock wedges the whole process, Go's
// timers included, so the work runs in a child that this test kills.
//
// Free-threaded builds keep the blocking callback, and under Wine the same cycle closes
// through a stop-the-world (the attached thread blocked on the loader lock never parks),
// so there the test is skipped: TODO "Windows FLS reaper, follow-ups".
func TestFlsReaperNoDeadlock(t *testing.T) {
	var ft bool
	do(t, func() error {
		o, err := py.Eval(`bool(__import__("sysconfig").get_config_var("Py_GIL_DISABLED"))`)
		if err != nil {
			return err
		}
		defer o.Close()
		ft, err = o.Truth()
		return err
	})
	if ft && underWine() {
		t.Skip("free-threaded under Wine: the blocking FLS callback still deadlocks there (TODO)")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run", "^TestFlsReaperChild$", "-test.v", "-test.timeout", "70s")
	// Init marks this process's children as sys.executable ones; this child is the test
	// binary.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PYTHAGO_PYTHON_EXECUTABLE=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, flsReaperChildEnv+"=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	start := time.Now()
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("deadlock: the child did not finish in %v (exiting Do threads' thread states vs a GIL holder that starts threads; under Wine, fls_section and the loader lock):\n%s",
			time.Since(start).Round(time.Second), out.Bytes())
	}
	if err != nil || !strings.Contains(out.String(), "--- PASS: TestFlsReaperChild") {
		t.Fatalf("child: %v\n%s", err, out.Bytes())
	}
}

// TestFlsReaperChild is TestFlsReaperNoDeadlock's child.
func TestFlsReaperChild(t *testing.T) {
	if os.Getenv(flsReaperChildEnv) != "1" {
		t.Skip("run by TestFlsReaperNoDeadlock")
	}
	const rounds, exiters, spawns = 20, 16, 200
	do(t, func() error { return py.Exec(flsReaperSrc) })
	var probes int // _Probes left in threads that exited
	var mu sync.Mutex
	for r := 0; r < rounds; r++ {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { // the GIL holder, starting raw threads
			defer wg.Done()
			if err := py.Do(func() error { _, err := py.Eval(fmt.Sprintf("_spawn(%d)", spawns)); return err }); err != nil {
				t.Error(err)
			}
		}()
		for i := 0; i < exiters; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runtime.LockOSThread() // never unlocked: the OS thread exits with the goroutine
				if threadID() == mainThreadID {
					runtime.UnlockOSThread() // Go wedges the main thread instead of ending it
					return
				}
				if err := py.Do(func() error { return py.Exec("_cv.set(_Probe())") }); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				probes++
				mu.Unlock()
			}()
		}
		wg.Wait()
	}
	// Every exited thread's _Probe is dropped once its thread state is deleted.
	var seen, zeros int64
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		do(t, func() error {
			o, err := py.Eval("(len(_seen), _seen.count(0))")
			if err != nil {
				return err
			}
			defer o.Close()
			n, err := o.Item(0)
			if err != nil {
				return err
			}
			defer n.Close()
			z, err := o.Item(1)
			if err != nil {
				return err
			}
			defer z.Close()
			if seen, err = n.Int64(); err != nil {
				return err
			}
			zeros, err = z.Int64()
			return err
		})
		if seen >= int64(probes) || time.Since(start) > 20*time.Second {
			break
		}
	}
	if seen < int64(probes) {
		t.Fatalf("%d of %d exited threads' context values were released after 20 s", seen, probes)
	}
	t.Logf("%d exited threads' context values released (%d rounds)", seen, rounds)
	if zeros != 0 {
		t.Fatalf("%d of %d __del__ calls for exited threads ran where PyGILState_Check failed (the GILState slot cleared by deleting another thread state first)", zeros, seen)
	}
}

// underWine reports whether the process runs under Wine, whose ntdll exports
// wine_get_version.
func underWine() bool {
	return syscall.NewLazyDLL("ntdll.dll").NewProc("wine_get_version").Find() == nil
}

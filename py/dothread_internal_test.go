package py

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// daemonsSrc reports, on the thread it runs on, the daemon flags that threading gives:
// the current thread (a _DummyThread on a thread threading did not start), a thread
// started from it, one started with daemon=True, and the dummy of a raw
// _thread.start_new_thread thread started from it.
const daemonsSrc = `
def _daemons():
    import threading, _thread
    cur = threading.current_thread()
    raw = []
    done = threading.Event()
    def f():
        raw.append(threading.current_thread().daemon)
        done.set()
    _thread.start_new_thread(f, ())
    done.wait(10)
    return "%s %s %s %s %s" % (type(cur).__name__, cur.daemon,
                               threading.Thread(target=None).daemon,
                               threading.Thread(target=None, daemon=True).daemon, raw)
`

// daemons runs daemonsSrc on the calling goroutine's thread; it returns the error text
// instead of failing, since it runs on goroutines of its own.
func daemons() string {
	var out string
	err := Do(func() error {
		g, err := result(call0(cDictNew))
		if err != nil {
			return err
		}
		defer g.Close()
		if err := ExecIn(daemonsSrc, g); err != nil {
			return err
		}
		f, err := g.Item("_daemons")
		if err != nil {
			return err
		}
		defer f.Close()
		r, err := f.Call()
		if err != nil {
			return err
		}
		defer r.Close()
		out, err = r.GoString()
		return err
	})
	if err != nil {
		return "error: " + err.Error()
	}
	return out
}

// TestDoThreadsAreNotDaemon: a Do thread's threading identity is non-daemon, as a stock
// program's main thread is, so that a thread started inside Do defaults to non-daemon
// and Finalize joins it (doThreadsSrc). Other threads that threading did not start keep
// stock CPython's daemon dummies: a C thread attached with PyGILState_Ensure, as a C
// extension's own thread is, and a raw _thread.start_new_thread thread.
func TestDoThreadsAreNotDaemon(t *testing.T) {
	// Stock, through a sys.executable child: the main thread starts non-daemon threads,
	// and a raw _thread thread's dummy is a daemon.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-I", "-c", daemonsSrc+`
import threading
print(threading.Thread(target=None).daemon, _daemons().split()[-1])`)
	cmd.Env = append(os.Environ(), executableEnv+"="+exe)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("stock child: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "False [True]" {
		t.Fatalf("stock: a thread started from the main thread, and a raw _thread thread's dummy: %q; want \"False [True]\"", got)
	}

	// A Do thread, on an OS thread of its own.
	got := make(chan string, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		got <- daemons()
	}()
	if g, want := <-got, "_DummyThread False False True [True]"; g != want {
		t.Errorf("a Do thread: %q; want %q (its dummy, a thread started from it and one with daemon=True, a raw _thread thread's dummy)", g, want)
	}

	// A C extension's thread: an OS thread that never ran Python attaches with
	// PyGILState_Ensure, then runs Python (Do nests in the attached thread state).
	ensure, release := symbol("PyGILState_Ensure"), symbol("PyGILState_Release")
	if ensure == 0 || release == 0 {
		t.Fatal("PyGILState_Ensure or PyGILState_Release missing")
	}
	var fresh func()
	fresh = func() {
		runtime.LockOSThread()                       // never unlocked: the thread exits with the goroutine
		if call0(cGILStateGetThisThreadState) != 0 { // Do left a thread state here
			go fresh()
			return
		}
		st := call0(ensure)
		out := daemons()
		call1(release, st)
		got <- out
	}
	go fresh()
	if g, want := <-got, "_DummyThread True True True [True]"; g != want {
		t.Errorf("a PyGILState_Ensure thread: %q; want %q, as stock CPython's dummies", g, want)
	}
}

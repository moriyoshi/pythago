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
// Free-threaded builds keep the blocking callback (TestFtThreadStateClearedBeforeTebReuse
// says why), and under Wine the cycle closes there too, through a stop-the-world that a
// thread creating a thread state requests (to grow QSBR's array, holding its lock) and
// the attached thread blocked on the loader lock never joins: the exiting thread waits
// for it to end in its attach, or for the QSBR lock in PyThreadState_DeleteCurrent. So
// under Wine the test is skipped on free-threaded builds.
func TestFlsReaperNoDeadlock(t *testing.T) {
	if freeThreaded(t) && underWine() {
		t.Skip("free-threaded under Wine: the exiting thread's FLS callback still deletes its thread state, and Wine's fls_section closes the cycle")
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

// freeThreaded reports whether the image is a free-threaded build.
func freeThreaded(t *testing.T) bool {
	_, ft, err := py.ImageInfo()
	if err != nil {
		t.Fatal(err)
	}
	return ft
}

// tebReuseSrc: _arrive records the calling thread's TEB address, which free-threaded
// CPython uses as its thread id (_Py_ThreadId: biased reference counts' ob_tid, mimalloc's
// segment thread_id), and counts arrivals on the TEB of an exited Do thread (_reuses) and
// on one whose thread state is not cleared yet (_hits: the _Owner in its context is not
// released yet). _do_thread checks that premise: a new object's ob_tid is the TEB address.
// _Owner's finalizer is slow, as finalizers can be, so that a thread state cleared after
// its thread exits stays uncleared for a while. The ctypes functions are looked up here,
// once.
const tebReuseSrc = `
import _thread, contextvars, ctypes, time
_query = ctypes.WinDLL("ntdll").NtQueryInformationThread
_query.argtypes = [ctypes.c_void_p, ctypes.c_int, ctypes.c_void_p, ctypes.c_ulong, ctypes.c_void_p]
_query.restype = ctypes.c_long
_self = ctypes.WinDLL("kernel32").GetCurrentThread
_self.restype = ctypes.c_void_p
def _teb():
    b = (ctypes.c_void_p * 6)()  # THREAD_BASIC_INFORMATION; TebBaseAddress is b[1]
    if _query(_self(), 0, b, ctypes.sizeof(b), None) != 0:
        raise OSError("NtQueryInformationThread failed")
    return b[1]
_exited, _uncleared, _hits, _reuses = set(), set(), [], []
class _Owner:
    def __init__(self, teb):
        self.teb = teb
    def __del__(self):
        time.sleep(0.005)
        _uncleared.discard(self.teb)
_cv = contextvars.ContextVar("tebreuse")
def _arrive():
    t = _teb()
    if t in _uncleared:
        _hits.append(t)
    if t in _exited:
        _reuses.append(t)
    return t
_premise = []  # objects whose ob_tid (the first word of a free-threaded PyObject) is not _teb()
def _do_thread():
    t = _arrive()
    o = [t]
    if ctypes.c_void_p.from_address(id(o)).value != t:
        _premise.append(t)
    _exited.add(t)
    _uncleared.add(t)
    _cv.set(_Owner(t))
def _spawn(n):
    for _ in range(n):
        _thread.start_new_thread(_arrive, ())
`

// TestFtThreadStateClearedBeforeTebReuse: on free-threaded builds an exiting thread's FLS
// callback clears and deletes its thread state on that thread, not on a reaper as GIL
// builds do. Free-threaded CPython keys what a thread owns on its TEB address
// (_Py_ThreadId): objects' ob_tid (biased reference counting) and mimalloc segments'
// thread_id. PyThreadState_Clear gives them up (_Py_brc_remove_thread,
// _PyThreadState_ClearMimallocHeaps), and it must do so before the TEB can go to a new
// thread, which then takes the old owner's objects and pages for its own: Windows reuses
// TEBs, and a reaper's clear would race the new thread's unsynchronized fast paths. So no
// thread may run Python on an exited Do thread's TEB while that thread's state is not
// cleared. Not under Wine, where the blocking callback deadlocks with thread creation
// (TestFlsReaperNoDeadlock).
func TestFtThreadStateClearedBeforeTebReuse(t *testing.T) {
	if !freeThreaded(t) {
		t.Skip("GIL builds: no TEB-keyed ownership; an exited thread's state goes to a reaper")
	}
	if underWine() {
		t.Skip("free-threaded under Wine: the blocking FLS callback deadlocks with thread creation")
	}
	const rounds, exiters, spawns = 20, 16, 50
	do(t, func() error { return py.Exec(tebReuseSrc) })
	for r := 0; r < rounds; r++ {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { // new Python threads, which may get exited Do threads' TEBs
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
				if err := py.Do(func() error { return py.Exec("_do_thread()") }); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	}
	time.Sleep(200 * time.Millisecond) // the last spawned threads
	var premise, hits, reuses, exited int64
	do(t, func() error {
		var err error
		if premise, err = evalInt64("len(_premise)"); err != nil {
			return err
		}
		if hits, err = evalInt64("len(_hits)"); err != nil {
			return err
		}
		if reuses, err = evalInt64("len(_reuses)"); err != nil {
			return err
		}
		exited, err = evalInt64("len(_exited)")
		return err
	})
	if premise != 0 {
		t.Fatalf("%d objects created on a Do thread have an ob_tid other than the thread's TEB address: the test's premise does not hold", premise)
	}
	t.Logf("%d distinct TEBs of exited Do threads; %d arrivals on one, %d of them before its thread state was cleared", exited, reuses, hits)
	if hits != 0 {
		t.Fatalf("%d threads ran Python on the TEB of an exited Do thread whose thread state was not cleared yet (of %d arrivals on an exited Do thread's TEB): the exited thread's objects and mimalloc pages were still keyed on that TEB", hits, reuses)
	}
	if reuses == 0 {
		t.Fatalf("no thread started on an exited Do thread's TEB (%d of them): the test did not exercise TEB reuse", exited)
	}
}

// evalInt64 evaluates expr to an int; attached.
func evalInt64(expr string) (int64, error) {
	o, err := py.Eval(expr)
	if err != nil {
		return 0, err
	}
	defer o.Close()
	return o.Int64()
}

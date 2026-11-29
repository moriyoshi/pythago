package py_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// threadWaitEnv makes the test binary run threadWaitMain instead of the tests.
const threadWaitEnv = "PYTHAGO_TEST_THREAD_WAIT"

// threadWaitMain is a program whose only Go activity, once Init and one Do have
// returned, is waiting for a Python thread that calls Go later: the main goroutine waits
// on a channel and no goroutine is in a system call or has a timer. It runs from TestMain
// before m.Run, so that the testing package's own goroutines and its -test.timeout
// timer, which would keep the Go runtime's deadlock check from firing, do not exist.
// On Windows the thread is one CPython started, and its call is its process's first call
// into Go from a thread Go did not create (see holdDeadlockDetector).
func threadWaitMain() int {
	got := make(chan string, 1)
	cfg := py.Config{Modules: map[string]map[string]any{
		"_threadwait": {
			"done": py.Func(func(args []*py.Object, _ py.Kwargs) (any, error) {
				s, err := args[0].GoString()
				got <- s
				return nil, err
			}),
		},
	}}
	if err := py.Init(cfg); err != nil {
		fmt.Println("Init:", err)
		return 1
	}
	// The thread sleeps first (releasing the GIL), so that Do has returned and the main
	// goroutine waits before the thread calls Go. daemon=False, which Py_FinalizeEx joins:
	// a thread started in Do is a daemon by default (it takes the daemon flag of the Do
	// thread's _DummyThread), and one still ending when Finalize stops the world is parked
	// for good, maybe holding threading's _active_limbo_lock in Thread._delete. Clearing
	// the Do thread's state then runs _DeleteDummyThreadOnDel.__del__, which waits for that
	// lock forever (3.14t, about 1 run in 160).
	err := py.Do(func() error {
		return py.Exec("import threading, time, _threadwait\n" +
			"def _run():\n" +
			"    time.sleep(0.5)\n" +
			"    _threadwait.done('called')\n" +
			"threading.Thread(target=_run, daemon=False).start()\n")
	})
	if err != nil {
		fmt.Println("Do:", err)
		return 1
	}
	fmt.Println("thread wait:", <-got)
	if err := py.Finalize(); err != nil {
		fmt.Println("Finalize:", err)
		return 1
	}
	return 0
}

// TestOnlyPythonThreadsLeft runs threadWaitMain: the process must wait for the Python
// thread's call, not end with "fatal error: all goroutines are asleep - deadlock!" as
// the Go runtime's deadlock check made it on Windows (holdDeadlockDetector).
func TestOnlyPythonThreadsLeft(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for i := range 3 { // the deadlock was certain, but the check runs at scheduler events
		cmd := exec.CommandContext(ctx, exe, "-test.run=^$")
		cmd.Env = append(os.Environ(), threadWaitEnv+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "thread wait: called") {
			t.Fatalf("run %d: %v\n%s", i, err, out)
		}
	}
}

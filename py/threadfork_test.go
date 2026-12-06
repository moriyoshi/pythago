package py_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// threadForkInitEnv makes the test binary run threadForkScript with py.Init and py.Do,
// from init, before TestMain, which would initialize the interpreter itself.
// threadForkModeEnv is the child's mode, which the script reads.
const (
	threadForkInitEnv = "PYTHAGO_TEST_THREAD_FORK_INIT"
	threadForkModeEnv = "PYTHAGO_TEST_THREAD_FORK_MODE"
)

func init() {
	if os.Getenv(threadForkInitEnv) == "1" {
		os.Exit(threadForkInit())
	}
}

func threadForkInit() int {
	if err := py.Init(testConfig()); err != nil {
		fmt.Fprintln(os.Stderr, "Init:", err)
		return 1
	}
	rc := 0
	if err := py.Do(func() error { return py.Exec(threadForkScript) }); err != nil {
		fmt.Fprintln(os.Stderr, "Exec:", err)
		rc = 1
	}
	if err := py.Finalize(); err != nil {
		fmt.Fprintln(os.Stderr, "Finalize:", err)
		rc = 1
	}
	return rc
}

// threadForkScript forks a child from a threading.Thread; the child's thread function
// then ends as the mode says: "return" returns, "exit3" calls sys.exit(3) (SystemExit
// ends a thread silently), "raise" raises ValueError, "outlive" starts a thread that
// writes a line 0.5 s later and returns, "cstdio" leaves a line in C's stdout buffer
// (printf, through ctypes) and returns. Each child registers an atexit callback and
// leaves a line in sys.stdout's buffer: neither shows, because nothing finalizes Python
// in the child. The parent prints the child's exit status, or "status hung" after
// killing a child that has not exited in 30 s.
const threadForkScript = `
import atexit, os, signal, sys, threading, time, warnings
warnings.simplefilter("ignore", DeprecationWarning)
mode = os.environ["` + threadForkModeEnv + `"]
def run():
    sys.stdout.flush()
    pid = os.fork()
    if pid == 0:
        atexit.register(print, "child atexit")
        sys.stdout.write("child out\n")  # left in the buffer: nothing flushes it
        os.write(1, b"child ran\n")
        if mode == "exit3":
            sys.exit(3)
        if mode == "raise":
            raise ValueError("boom")
        if mode == "outlive":
            def late():
                time.sleep(0.5)
                os.write(1, b"late thread done\n")
            threading.Thread(target=late).start()
        if mode == "cstdio":
            import ctypes
            ctypes.CDLL(None).printf(b"c stdio\n")  # flushed by exit, not by Python
        return
    deadline = time.monotonic() + 30
    while True:
        p, st = os.waitpid(pid, os.WNOHANG)
        if p:
            print("status", os.waitstatus_to_exitcode(st))
            break
        if time.monotonic() > deadline:
            os.kill(pid, signal.SIGKILL)
            os.waitpid(pid, 0)
            print("status hung")
            break
        time.sleep(0.01)
t = threading.Thread(target=run)
t.start()
t.join()
`

// A child forked from a Python thread, whose thread function then returns, must end as
// stock python's does: as a libc thread whose start routine returns, the last thread
// exits the process with status 0 (C's atexit handlers and stdio run; Python is not
// finalized), and other threads of the child's run on until they end. Its thread was
// goroutine-backed, and pythago_py_thread_main waited in C for a join or detach that
// nothing in the child would make: the child hung forever. It cannot return into Go
// either, which cannot run in a forked child (forked_thread_exit, glue/pythago_py.c).
// The glue is the same under py.Main ("main": the test binary as sys.executable) and
// under py.Init ("init": dispatched from init). The expected output and statuses are
// stock python3.13 -I's, python3.14t -I's and python3.15t -I's (PBS 20261110, Linux)
// for this script; "raise"'s traceback is compared at its ends, its middle lines being
// the standard library's.
func TestThreadForkedChildExits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no fork on Windows")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mode, out, errHead, errTail string
	}{
		{"return", "child ran\n", "", ""},
		{"exit3", "child ran\n", "", ""},
		{"raise", "child ran\n", "Exception in thread Thread-1 (run):\nTraceback (most recent call last):\n", "\nValueError: boom\n"},
		{"outlive", "child ran\nlate thread done\n", "", ""},
		{"cstdio", "child ran\nc stdio\n", "", ""},
	} {
		for _, from := range []string{"main", "init"} {
			t.Run(from+"/"+c.mode, func(t *testing.T) {
				if c.mode == "outlive" && runtime.GOOS == "linux" && procNumThreads() == 0 {
					t.Skip("/proc/self/stat reads 0 threads (qemu-user's emulation): the child exits when the forking thread returns")
				}
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				defer cancel()
				var cmd *exec.Cmd
				if from == "main" {
					cmd = exec.CommandContext(ctx, exe, "-c", threadForkScript)
					cmd.Env = append(os.Environ(), py.ExecutableEnv+"="+exe)
				} else {
					cmd = exec.CommandContext(ctx, exe)
					cmd.Env = append(os.Environ(), threadForkInitEnv+"=1")
				}
				cmd.Env = append(cmd.Env, threadForkModeEnv+"="+c.mode)
				cmd.WaitDelay = 5 * time.Second
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				err := cmd.Run()
				if ctx.Err() != nil {
					t.Fatalf("the parent process did not exit in 90 s (hung)\nstdout:\n%s\nstderr:\n%s", &stdout, &stderr)
				}
				if err != nil {
					t.Fatalf("the parent process failed (%v)\nstdout:\n%s\nstderr:\n%s", err, &stdout, &stderr)
				}
				out := stdout.String()
				if strings.HasSuffix(out, "status hung\n") {
					t.Fatalf("FAIL: the child forked from a thread did not exit in 30 s after its thread function returned (hung, killed)\nstdout:\n%s\nstderr:\n%s", out, &stderr)
				}
				if want := c.out + "status 0\n"; out != want {
					t.Errorf("stdout differs from stock python's\ngot:\n%s\nwant:\n%s\nstderr:\n%s", out, want, &stderr)
				}
				got := mainForkQemuNoise.ReplaceAllString(stderr.String(), "")
				if c.errHead == "" && got != "" || !strings.HasPrefix(got, c.errHead) || !strings.HasSuffix(got, c.errTail) {
					t.Errorf("stderr differs from stock python's\ngot:\n%q\nwant %q ... %q", got, c.errHead, c.errTail)
				}
			})
		}
	}
}

// procNumThreads returns /proc/self/stat's num_threads (its 20th field), or -1. The glue
// waits for the forked child's other threads by it; qemu-user (8.2) emulates the file
// with 0 there.
func procNumThreads() int {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return -1
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:]) // from field 3, state
	if len(f) < 18 {
		return -1
	}
	n, err := strconv.Atoi(f[17])
	if err != nil {
		return -1
	}
	return n
}

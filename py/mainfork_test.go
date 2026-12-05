package py_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// mainForkEnv makes the test binary run mainForkScript with py.Main, its value being the
// child's mode: from init, before TestMain, which would initialize the interpreter itself.
const mainForkEnv = "PYTHAGO_TEST_MAIN_FORK"

func init() {
	if mode := os.Getenv(mainForkEnv); mode != "" {
		exe, _ := os.Executable()
		os.Exit(py.Main(testConfig(), []string{exe, "-c", mainForkScript, mode}))
	}
}

// mainForkScript forks a child that ends as sys.argv[1] says: "return" falls off the end
// of the script, "exit3" calls sys.exit(3), "exitstr" sys.exit("bye"), "raise" raises
// ValueError. Each child registers an atexit callback and leaves a line in sys.stdout's
// buffer, so its output shows that it finalized. The parent prints the child's exit
// status, or "status hung" after killing a child that has not exited in 30 s.
//
// pythago's process is multi-threaded (Go's threads), so os.fork warns about it with a
// DeprecationWarning that stock python, single-threaded, does not print.
const mainForkScript = `
import atexit, os, signal, sys, time, warnings
warnings.simplefilter("ignore", DeprecationWarning)
mode = sys.argv[1]
sys.stdout.flush()
pid = os.fork()
if pid == 0:
    atexit.register(print, "child atexit")
    sys.stdout.write("child out\n")  # left in the buffer: finalization flushes it
    if mode == "exit3":
        sys.exit(3)
    if mode == "exitstr":
        sys.exit("bye")
    if mode == "raise":
        raise ValueError("boom")
else:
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
`

// mainForkQemuNoise matches the lines a child prints under ci's qemu-user (ci/lib.sh
// run_arch): the loader's for the /proc/self/maps shim in LD_PRELOAD, and the shim's own.
var mainForkQemuNoise = regexp.MustCompile(`(?m)^(ERROR: ld\.so: object '[^']*nomaps\.so' from LD_PRELOAD .*|nomaps: .*)\n`)

// A child that a py.Main command line forks, and that finalizes instead of ending with
// os._exit, must exit as stock python's does: Py_RunMain finalizes it (its atexit
// callbacks run, sys.stdout is flushed, an uncaught exception is printed) and returns
// its status, and the child exits with it (runMain, mainfork.go). Back in Go, where
// nothing can run in a forked child, it hung forever when Main's OS thread was the
// process's main thread ("main": py.Main called from TestMain, as a program's main
// calls it, here as sys.executable), and exited with status 0 whatever its own when it
// was another ("init": py.Main called from init, where the main goroutine holds the main
// thread). The expected output and statuses are stock python3.13 -I's, python3.14t -I's
// and python3.15t -I's (PBS 20261110, Linux) for this script.
//
// Under ci's qemu-user the loader and the /proc/self/maps shim print lines of their own
// (mainForkQemuNoise), which are not compared.
func TestMainForkedChildFinalizes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no fork on Windows")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mode, status, stderr string
	}{
		{"return", "0", ""},
		{"exit3", "3", ""},
		{"exitstr", "1", "bye\n"},
		{"raise", "1", "Traceback (most recent call last):\n" +
			"  File \"<string>\", line 15, in <module>\n" +
			"    raise ValueError(\"boom\")\n" +
			"ValueError: boom\n"},
	} {
		for _, from := range []string{"main", "init"} {
			t.Run(from+"/"+c.mode, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				defer cancel()
				var cmd *exec.Cmd
				if from == "main" {
					cmd = exec.CommandContext(ctx, exe, "-c", mainForkScript, c.mode)
					cmd.Env = append(os.Environ(), py.ExecutableEnv+"="+exe)
				} else {
					cmd = exec.CommandContext(ctx, exe)
					cmd.Env = append(os.Environ(), mainForkEnv+"="+c.mode)
				}
				cmd.WaitDelay = 5 * time.Second
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				err := cmd.Run()
				if ctx.Err() != nil {
					t.Fatalf("the py.Main process did not exit in 90 s (hung)\nstdout:\n%s\nstderr:\n%s", &stdout, &stderr)
				}
				if err != nil {
					t.Fatalf("the py.Main process failed (%v)\nstdout:\n%s\nstderr:\n%s", err, &stdout, &stderr)
				}
				out := stdout.String()
				if strings.HasSuffix(out, "status hung\n") {
					t.Fatalf("FAIL: the forked child did not exit in 30 s after finalizing (hung, killed)\nstdout:\n%s\nstderr:\n%s", out, &stderr)
				}
				if want := "child out\nchild atexit\nstatus " + c.status + "\n"; out != want {
					t.Errorf("stdout differs from stock python's\ngot:\n%s\nwant:\n%s\nstderr:\n%s", out, want, &stderr)
				}
				if got := mainForkQemuNoise.ReplaceAllString(stderr.String(), ""); got != c.stderr {
					t.Errorf("stderr differs from stock python's\ngot:\n%q\nwant:\n%q", got, c.stderr)
				}
			})
		}
	}
}

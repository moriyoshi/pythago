//go:build !windows

package workers_test

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/workers"
	"golang.org/x/sys/unix"
)

// alive reports whether process pid is running.
func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// TestSpawnKeepsListenerNonblocking: starting a worker leaves the shared listening
// socket non-blocking. O_NONBLOCK belongs to the open file description, which the
// supervisor and every worker share; os/exec's Fd() on a net listener's File() made it
// blocking at each start, and a worker could then block in accept(2) past its SIGTERM.
// The worker here (sleep) never sets the flag back, as a real worker's FileListener did,
// which hid the problem except in races.
func TestSpawnKeepsListenerNonblocking(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- workers.Spawn(ctx, l, 1, workers.Options{Grace: 5 * time.Second,
			Command: func(int) *exec.Cmd { return exec.Command("/bin/sleep", "30") }})
	}()
	time.Sleep(500 * time.Millisecond) // the worker has started
	rc, err := l.(*net.TCPListener).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var nonblocking bool
	rc.Control(func(fd uintptr) {
		var flags int
		flags, err = unix.FcntlInt(fd, unix.F_GETFL, 0)
		nonblocking = flags&unix.O_NONBLOCK != 0
	})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !nonblocking {
		t.Error("the listener is in blocking mode after a worker started")
	}
}

// TestForceSignalsGenericWorker: on Unix, Spawn forces with a SIGINT after the stop's
// SIGTERM too, for a worker that does not watch the stop pipe and takes a second signal
// as a force (uvicorn's); here a shell that reports both and exits at the SIGINT.
func TestForceSignalsGenericWorker(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	force := make(chan struct{})
	ev := &events{}
	done := make(chan error, 1)
	go func() {
		done <- workers.Spawn(ctx, l, 1, workers.Options{Grace: grace, Force: force, Command: func(int) *exec.Cmd {
			cmd := exec.Command("/bin/sh", "-c", `trap 'echo term' TERM; trap 'echo int; exit 0' INT; echo ready; while :; do sleep 0.05; done`)
			cmd.Stdout = ev
			return cmd
		}})
	}()
	ev.wait(t, "ready", "after it started")
	cancel()
	ev.wait(t, "term", "after Spawn's ctx was cancelled")
	ev.none(t, "int", 300*time.Millisecond, "after a stop alone")
	close(force)
	ev.wait(t, "int", "after Options.Force was closed")
	returned(t, done, 10*time.Second, "after the force")
}

// TestSignalsForce: in a worker, a SIGINT after an earlier SIGINT or SIGTERM closes
// Forced's channel (a second Ctrl+C); a SIGTERM never does, nor does a first SIGINT.
func TestSignalsForce(t *testing.T) {
	for _, c := range []struct {
		name   string
		before []syscall.Signal // none of which forces
	}{
		{"int-int", []syscall.Signal{syscall.SIGINT}},
		{"term-int", []syscall.Signal{syscall.SIGTERM}},
		{"term-term-int", []syscall.Signal{syscall.SIGTERM, syscall.SIGTERM}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The worker exits at the force and Spawn restarts it; closing end then stops
			// Spawn, and forces the new worker.
			end := make(chan struct{})
			defer close(end)
			ev, _ := spawnReporter(t, context.Background(), "report", end, grace)
			pid, _ := strconv.Atoi(strings.TrimPrefix(ev.line("ready"), "ready "))
			for i, sig := range c.before {
				if err := syscall.Kill(pid, sig); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					ev.wait(t, "stop", "after a "+sig.String())
				}
				ev.none(t, "force", 300*time.Millisecond, "after "+c.name[:strings.LastIndex(c.name, "-")])
			}
			if err := syscall.Kill(pid, syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			if got := ev.wait(t, "force", "after the SIGINT that followed"); got != "force stopped=true" {
				t.Errorf("the worker printed %q; want \"force stopped=true\"", got)
			}
		})
	}
}

// TestPipeStopThenInterrupt: the stop pipe's stop byte is a stop, and a SIGINT after it
// is a first signal, not a force; only a second SIGINT forces. That is what a Windows
// worker needs, where one console Ctrl+C reaches it both directly and through the pipe,
// in either order. The worker is started by hand, as Spawn would, so that the stop byte
// comes without a SIGTERM.
func TestPipeStopThenInterrupt(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	lf, err := l.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "PYTHAGO_WORKER=0", modeEnv+"=report")
	cmd.ExtraFiles = []*os.File{lf, r}
	cmd.Stdout = ev
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		cmd.Process.Kill()
		if t.Failed() {
			t.Logf("the worker printed: %s", ev)
		}
	})
	ev.wait(t, "ready", "after it started")
	if _, err := w.Write([]byte{'s'}); err != nil {
		t.Fatal(err)
	}
	ev.wait(t, "stop", "after the stop byte")
	cmd.Process.Signal(syscall.SIGINT)
	ev.none(t, "force", 300*time.Millisecond, "after the stop byte and one SIGINT")
	cmd.Process.Signal(syscall.SIGINT)
	if got := ev.wait(t, "force", "after a second SIGINT"); got != "force stopped=true" {
		t.Errorf("the worker printed %q; want \"force stopped=true\"", got)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("the worker exited with %v; want 0", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the worker still running 10 s after the force")
	}
}

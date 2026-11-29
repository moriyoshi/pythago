package workers_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/workers"
)

// modeEnv makes a worker of this binary a reporter (reporter), in the mode it names.
const modeEnv = "WORKERS_TEST_MODE"

// supervisorEnv makes this binary a supervisor of one reporter (superviseReporter), in
// the mode it names.
const supervisorEnv = "WORKERS_TEST_SUPERVISOR"

// reporter is a worker that prints what it is asked: "ready <pid>" once it watches,
// "stop" when NotifyContext's context is done, and "force stopped=<ctx done>" when
// Forced is closed. It ignores the stop, as a worker with a request that never ends
// does, and exits 0 at the force, except in mode "deaf", which ignores that too (only
// SIGKILL ends it). Mode "nosigint" ignores SIGINT, so that on Unix only the stop pipe
// can tell it of a force. Mode "console" also prints "interrupt" for each os.Interrupt
// that reaches it, so that a test can tell a console's Ctrl+C reached it directly.
func reporter(mode string) {
	ctx, stop := workers.NotifyContext(context.Background())
	defer stop()
	if mode == "nosigint" {
		signal.Ignore(os.Interrupt)
	}
	if mode == "console" {
		sigs := make(chan os.Signal, 4)
		signal.Notify(sigs, os.Interrupt)
		go func() {
			for range sigs {
				fmt.Println("interrupt")
			}
		}()
	}
	fmt.Printf("ready %d\n", os.Getpid())
	go func() {
		<-ctx.Done()
		fmt.Println("stop")
	}()
	<-workers.Forced()
	select { // a force is a stop too: the context is done by now, or about to be
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
	fmt.Printf("force stopped=%v\n", ctx.Err() != nil)
	if mode == "deaf" {
		select {}
	}
	os.Exit(0)
}

// superviseReporter runs Spawn with one reporter whose output is this process's own
// stdout; it prints "supervising" first. In mode "notify" it supervises as wsgiserve
// does: a signal stops the worker (NotifyContext) and a second SIGINT forces it
// (Options.Force is Forced), and the reporter is in mode "console". Otherwise it runs
// until it is killed.
func superviseReporter(mode string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	ctx, opts, worker := context.Background(), workers.Options{}, "report"
	if mode == "notify" {
		var stop context.CancelFunc
		ctx, stop = workers.NotifyContext(ctx)
		defer stop()
		opts.Force, worker = workers.Forced(), "console"
	}
	fmt.Println("supervising")
	exe, _ := os.Executable()
	opts.Command = func(int) *exec.Cmd {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), modeEnv+"="+worker, supervisorEnv+"=")
		return cmd
	}
	err = workers.Spawn(ctx, l, 1, opts)
	fmt.Println("Spawn:", err)
	if mode == "notify" && err == nil {
		os.Exit(0)
	}
	os.Exit(1)
}

// events collects a process's output lines.
type events struct {
	mu    sync.Mutex
	part  string
	lines []string
}

func (e *events) Write(b []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	all := strings.Split(e.part+strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	e.lines = append(e.lines, all[:len(all)-1]...)
	e.part = all[len(all)-1]
	return len(b), nil
}

// line returns the first line that begins with prefix, or "".
func (e *events) line(prefix string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, l := range e.lines {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

func (e *events) String() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.lines, " | ")
}

// wait waits up to 10 s for a line that begins with prefix, and returns it.
func (e *events) wait(t *testing.T, prefix, why string) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if l := e.line(prefix); l != "" {
			return l
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q from the worker within 10 s %s; it printed: %s", prefix, why, e)
		}
	}
}

// none checks that no line begins with prefix for d.
func (e *events) none(t *testing.T, prefix string, d time.Duration, why string) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if l := e.line(prefix); l != "" {
			t.Fatalf("the worker printed %q %s", l, why)
		}
	}
}

// spawnReporter runs Spawn on one reporter in mode, with Force force and Grace grace;
// the channel gets Spawn's result.
func spawnReporter(t *testing.T, ctx context.Context, mode string, force <-chan struct{}, grace time.Duration) (*events, <-chan error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	ev := &events{}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	done, fin := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(fin)
		done <- workers.Spawn(ctx, l, 1, workers.Options{Grace: grace, Force: force, Command: func(int) *exec.Cmd {
			cmd := exec.Command(exe)
			cmd.Env = append(os.Environ(), modeEnv+"="+mode)
			cmd.Stdout = ev
			return cmd
		}})
	}()
	t.Cleanup(func() {
		select {
		case <-fin:
		case <-time.After(grace + 30*time.Second):
			t.Error("Spawn still running at the end of the test")
		}
		if t.Failed() {
			t.Logf("the worker printed: %s", ev)
		}
	})
	ev.wait(t, "ready", "after it started")
	return ev, done
}

// returned waits for Spawn's result within d.
func returned(t *testing.T, done <-chan error, d time.Duration, why string) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
	case <-time.After(d):
		t.Fatalf("Spawn still running %v %s", d, why)
	}
}

// grace is long enough that a worker gone well within it was not killed at its end.
const grace = 60 * time.Second

// TestForceAfterStop: Options.Force, after the stop, forces a worker that ignores the
// stop: it sees the stop, then (and only then) the force, and exits at once.
func TestForceAfterStop(t *testing.T) {
	for _, mode := range []string{"report", "nosigint"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			force := make(chan struct{})
			ev, done := spawnReporter(t, ctx, mode, force, grace)
			cancel()
			ev.wait(t, "stop", "after Spawn's ctx was cancelled")
			ev.none(t, "force", 500*time.Millisecond, "after a stop alone")
			select {
			case err := <-done:
				t.Fatalf("Spawn returned (%v) before the force, while its worker ignores the stop", err)
			default:
			}
			close(force)
			if got := ev.wait(t, "force", "after Options.Force was closed"); got != "force stopped=true" {
				t.Errorf("the worker printed %q at the force; want \"force stopped=true\"", got)
			}
			returned(t, done, 10*time.Second, "after the force (the worker exits at it)")
		})
	}
}

// TestForceWithoutStop: Options.Force with Spawn's ctx never done begins the stop
// itself: the worker sees the force, and its NotifyContext context is done with it (it
// exits at the force, maybe before its "stop" line).
// On Unix the stop's SIGTERM and the force's SIGINT reach the worker together, in
// either order; mode nosigint shows that the stop pipe alone carries the force.
func TestForceWithoutStop(t *testing.T) {
	for _, mode := range []string{"report", "nosigint"} {
		t.Run(mode, func(t *testing.T) {
			force := make(chan struct{})
			ev, done := spawnReporter(t, context.Background(), mode, force, grace)
			close(force)
			if got := ev.wait(t, "force", "after Options.Force was closed"); got != "force stopped=true" {
				t.Errorf("the worker printed %q at the force; want \"force stopped=true\" (its NotifyContext context done)", got)
			}
			returned(t, done, 10*time.Second, "after the force")
		})
	}
}

// TestGraceKillsForced: a worker that ignores the stop and the force too is killed
// once Grace has passed, as before forces existed.
func TestGraceKillsForced(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	force := make(chan struct{})
	const grace = 2 * time.Second
	ev, done := spawnReporter(t, ctx, "deaf", force, grace)
	pid, _ := strconv.Atoi(strings.TrimPrefix(ev.line("ready"), "ready "))
	began := time.Now()
	cancel()
	close(force)
	ev.wait(t, "force", "after Options.Force was closed")
	returned(t, done, grace+10*time.Second, "after Grace, with a worker that ignores the force")
	if d := time.Since(began); d < grace {
		t.Errorf("Spawn returned %v after the stop, before Grace (%v) ended", d.Round(time.Millisecond), grace)
	}
	if alive(pid) {
		t.Errorf("worker %d still running after Spawn returned", pid)
	}
}

// TestSupervisorExitIsPolite: a supervisor that dies (SIGKILL, TerminateProcess) closes
// its workers' stop pipes, and gets them SIGTERM on Unix: a stop, never a force.
func TestSupervisorExitIsPolite(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	sup := exec.Command(exe)
	sup.Env = append(os.Environ(), supervisorEnv+"=1")
	sup.Stdout, sup.Stderr = w, w // the worker inherits them, and outlives the supervisor
	if err := sup.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	ev := &events{}
	go func() {
		buf := make([]byte, 512)
		for {
			n, err := r.Read(buf)
			ev.Write(buf[:n])
			if err != nil {
				return
			}
		}
	}()
	pid := 0
	t.Cleanup(func() {
		sup.Process.Kill()
		sup.Wait()
		if p, err := os.FindProcess(pid); pid != 0 && err == nil {
			p.Kill()
		}
		if t.Failed() {
			t.Logf("the supervisor and its worker printed: %s", ev)
		}
	})
	ev.wait(t, "supervising", "from the supervisor")
	pid, _ = strconv.Atoi(strings.TrimPrefix(ev.wait(t, "ready", "after it started"), "ready "))
	if err := sup.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	sup.Wait()
	ev.wait(t, "stop", "after its supervisor was killed")
	ev.none(t, "force", time.Second, "after its supervisor was killed: that is a stop, not a force")
	if !alive(pid) {
		t.Errorf("the worker exited after its supervisor did; it ignores a stop and should be running")
	}
}

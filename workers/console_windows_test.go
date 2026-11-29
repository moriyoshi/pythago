package workers_test

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ctrlCEnv makes this binary send a console Ctrl+C (CTRL_C_EVENT) to every process
// attached to the console of the process it names, and exit.
const ctrlCEnv = "WORKERS_TEST_CTRL_C"

var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procFreeConsole              = kernel32.NewProc("FreeConsole")
	procAttachConsole            = kernel32.NewProc("AttachConsole")
	procSetConsoleCtrlHandler    = kernel32.NewProc("SetConsoleCtrlHandler")
	procGenerateConsoleCtrlEvent = kernel32.NewProc("GenerateConsoleCtrlEvent")
)

func init() {
	if v := os.Getenv(ctrlCEnv); v != "" {
		os.Exit(sendCtrlC(v))
	}
	if os.Getenv(supervisorEnv) == "notify" || os.Getenv(modeEnv) == "console" {
		// A process started with CREATE_NEW_PROCESS_GROUP, and every process it starts
		// after it, ignores Ctrl+C; the test may run under one (sshd, a CI runner). The
		// supervisor and the console-mode worker take it again, as a console's own
		// processes do (a worker inherits its supervisor's).
		procSetConsoleCtrlHandler.Call(0, 0)
	}
}

// sendCtrlC attaches to the console of the process pid and sends it CTRL_C_EVENT, as a
// Ctrl+C typed there: every process attached to it gets one.
func sendCtrlC(pid string) int {
	p, err := strconv.Atoi(pid)
	if err != nil {
		fmt.Println(err)
		return 2
	}
	procFreeConsole.Call()
	if r, _, err := procAttachConsole.Call(uintptr(p)); r == 0 {
		fmt.Println("AttachConsole:", err)
		return 1
	}
	procSetConsoleCtrlHandler.Call(0, 1) // this process ignores the Ctrl+C it sends
	const ctrlCEvent = 0
	if r, _, err := procGenerateConsoleCtrlEvent.Call(ctrlCEvent, 0); r == 0 {
		fmt.Println("GenerateConsoleCtrlEvent:", err)
		return 1
	}
	return 0
}

// ctrlC types a Ctrl+C in the console of the process pid.
func ctrlC(t *testing.T, pid int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), ctrlCEnv+"="+strconv.Itoa(pid))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sending a Ctrl+C to the console of %d: %v %s", pid, err, out)
	}
}

// count returns how many lines begin with prefix.
func (e *events) count(prefix string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, l := range e.lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// TestConsoleCtrlC: a Ctrl+C in a console reaches the supervisor and its workers alike,
// as they share it. A worker gets it directly and as the stop pipe's stop byte, in
// either order, and that is one stop, not a force; a second Ctrl+C forces it. The
// supervisor runs in a console of its own (hidden), with wsgiserve's handling of
// signals (superviseReporter's "notify").
func TestConsoleCtrlC(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	sup := exec.Command(exe)
	sup.Env = append(os.Environ(), supervisorEnv+"=notify")
	sup.Stdout = ev
	const createNewConsole = 0x10
	sup.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewConsole, HideWindow: true}
	if err := sup.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- sup.Wait() }()
	var worker int
	t.Cleanup(func() {
		sup.Process.Kill()
		if worker != 0 {
			if p, err := os.FindProcess(worker); err == nil {
				p.Kill()
				p.Release()
			}
		}
		if t.Failed() {
			t.Logf("the supervisor and its worker printed: %s", ev)
		}
	})
	ev.wait(t, "supervising", "after the supervisor started")
	worker, _ = strconv.Atoi(strings.TrimPrefix(ev.wait(t, "ready", "after the worker started"), "ready "))

	ctrlC(t, sup.Process.Pid)
	// The worker must see the Ctrl+C directly ("interrupt"; without it, this test would
	// not see it arrive together with the stop byte) and stop, and not be forced. A
	// forced worker exits at once, perhaps before it prints either, so the force is
	// looked for first.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if l := ev.line("force"); l != "" {
			t.Fatalf("the worker printed %q after one Ctrl+C; want a stop only (it got the Ctrl+C directly and as the stop byte)", l)
		}
		if ev.line("interrupt") != "" && ev.line("stop") != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no \"interrupt\" and \"stop\" from the worker within 10 s after a Ctrl+C; it printed: %s", ev)
		}
	}
	ev.none(t, "force", 500*time.Millisecond, "after one Ctrl+C")
	if n := ev.count("interrupt"); n != 1 {
		t.Fatalf("the worker got %d interrupts from one Ctrl+C; want 1", n)
	}

	ctrlC(t, sup.Process.Pid)
	if got := ev.wait(t, "force", "after a second Ctrl+C"); got != "force stopped=true" {
		t.Errorf("the worker printed %q; want \"force stopped=true\"", got)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("the supervisor exited with %v; want 0", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the supervisor still running 10 s after the force")
	}
	if got := ev.line("Spawn:"); got != "Spawn: <nil>" {
		t.Errorf("the supervisor printed %q; want \"Spawn: <nil>\"", got)
	}
}

// inheritable returns an inheritable duplicate of the handle h.
func inheritable(t *testing.T, h syscall.Handle) syscall.Handle {
	t.Helper()
	p, _ := syscall.GetCurrentProcess()
	var d syscall.Handle
	if err := syscall.DuplicateHandle(p, h, p, &d, 0, true, syscall.DUPLICATE_SAME_ACCESS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.CloseHandle(d) })
	return d
}

// TestConsolePipeStopThenCtrlC: the stop pipe's stop byte is a stop, and a console Ctrl+C
// after it is a first signal, not a force; only a second Ctrl+C forces. TestConsoleCtrlC
// can't choose the order in which the two reach a worker, and the stop byte seldom comes
// first; here the worker, started by hand as Spawn would, has a console of its own, so
// the stop byte comes alone and the Ctrl+C after it. The counterpart of the Unix
// TestPipeStopThenInterrupt, with a real console's Ctrl+C.
func TestConsolePipeStopThenCtrlC(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	rc, err := l.(*net.TCPListener).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var lh syscall.Handle
	rc.Control(func(fd uintptr) { lh = inheritable(t, syscall.Handle(fd)) })
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	rh := inheritable(t, syscall.Handle(r.Fd()))
	r.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	cmd := exec.Command(exe)
	// The worker's side of Spawn's protocol (workers_windows.go: passFiles, handlesEnv).
	cmd.Env = append(os.Environ(), "PYTHAGO_WORKER=0", fmt.Sprintf("PYTHAGO_WORKER_HANDLES=%d,%d", lh, rh),
		modeEnv+"=console", supervisorEnv+"=")
	cmd.Stdout = ev
	const createNewConsole = 0x10
	cmd.SysProcAttr = &syscall.SysProcAttr{
		AdditionalInheritedHandles: []syscall.Handle{lh, rh},
		CreationFlags:              createNewConsole,
		HideWindow:                 true,
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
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
	if l := ev.line("interrupt"); l != "" {
		t.Fatalf("the worker printed %q before any Ctrl+C", l)
	}
	ctrlC(t, cmd.Process.Pid)
	for deadline := time.Now().Add(10 * time.Second); ev.line("interrupt") == ""; time.Sleep(5 * time.Millisecond) {
		if l := ev.line("force"); l != "" {
			t.Fatalf("the worker printed %q after the stop byte and one Ctrl+C; want a first signal only", l)
		}
		if time.Now().After(deadline) {
			t.Fatalf("no \"interrupt\" from the worker within 10 s after a Ctrl+C in its console; it printed: %s", ev)
		}
	}
	ev.none(t, "force", 500*time.Millisecond, "after the stop byte and one Ctrl+C")
	ctrlC(t, cmd.Process.Pid)
	if got := ev.wait(t, "force", "after a second Ctrl+C"); got != "force stopped=true" {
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

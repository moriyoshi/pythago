//go:build !windows

package main

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// beforeMain runs before main in the process under test.
func beforeMain() {}

// procAttr puts the process under test in a process group of its own, which group
// signals reach as a terminal's Ctrl+C.
func procAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

// killAtEnd kills the process p and its process group when the test ends.
func killAtEnd(t *testing.T, p *os.Process) {
	t.Cleanup(func() { syscall.Kill(-p.Pid, syscall.SIGKILL) })
}

// signal sends sig to the process, or to its process group (a terminal's Ctrl+C).
func (s *server) signal(t *testing.T, sig syscall.Signal, group bool) {
	t.Helper()
	pid := s.cmd.Process.Pid
	if group {
		pid = -pid
	}
	if err := syscall.Kill(pid, sig); err != nil {
		t.Fatal(err)
	}
}

// TestForceOnSecondInterrupt: the first SIGINT shuts down gracefully (the WebSocket is
// closed with 1012 and its application gets websocket.disconnect 1012; the process waits
// for its task, which never returns), the second forces: the task and the HTTP request
// still running are cancelled, the lifespan shutdown is skipped, and asgiserve exits 0.
func TestForceOnSecondInterrupt(t *testing.T) {
	s := start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c, slept := clients(t, ctx, s, "30")
	s.signal(t, syscall.SIGINT, false)
	s.waitOutput(t, "ws websocket.disconnect 1012", 1)
	wantClose1012(t, ctx, c)
	s.running(t, 500*time.Millisecond, "after one SIGINT, with a task that never returns")
	s.signal(t, syscall.SIGINT, false)
	s.exited(t, "after the second SIGINT")
	out := s.output()
	for _, want := range []string{"forcing the shutdown", "ws cancelled", "http cancelled"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in asgiserve's output", want)
		}
	}
	if strings.Contains(out, "lifespan.shutdown") {
		t.Errorf("the lifespan shutdown ran; a forced shutdown skips it")
	}
	got := <-slept
	t.Logf("the HTTP request running at the force: %s", got)
	if got == "200 slept" {
		t.Errorf("the HTTP request running at the force: %q; want it cut off or 500", got)
	}
}

// TestSecondTermDoesNotForce: SIGTERM never forces, as uvicorn's (only a second SIGINT
// does): after two SIGTERMs asgiserve still waits; a SIGINT then forces.
func TestSecondTermDoesNotForce(t *testing.T) {
	s := start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c, _ := clients(t, ctx, s, "30")
	s.signal(t, syscall.SIGTERM, false)
	s.waitOutput(t, "ws websocket.disconnect 1012", 1)
	wantClose1012(t, ctx, c)
	s.signal(t, syscall.SIGTERM, false)
	s.running(t, 500*time.Millisecond, "after two SIGTERMs")
	s.signal(t, syscall.SIGINT, false)
	s.exited(t, "after a SIGINT that followed")
}

// TestForceWorkersOnSecondCtrlC: with -processes 2, a terminal's Ctrl+C (SIGINT to the
// process group) reaches each worker directly and again from the supervisor (SIGTERM).
// The first must not force: the HTTP request running then completes (200), and the
// worker with the WebSocket keeps waiting for its task. The second Ctrl+C forces that
// worker, and everything exits 0.
func TestForceWorkersOnSecondCtrlC(t *testing.T) {
	s := start(t, "-processes", "2")
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c, slept := clients(t, ctx, s, "1")
	s.signal(t, syscall.SIGINT, true)
	s.waitOutput(t, "ws websocket.disconnect 1012", 1)
	wantClose1012(t, ctx, c)
	select {
	case got := <-slept:
		if got != "200 slept" {
			t.Errorf("the HTTP request running at the first Ctrl+C: %q; want 200 (a graceful shutdown)", got)
		}
	case <-time.After(lostAfter):
		t.Fatalf("the HTTP request running at the first Ctrl+C got no answer within %v", lostAfter)
	}
	s.running(t, 500*time.Millisecond, "after one Ctrl+C, with a worker whose task never returns")
	if strings.Contains(s.output(), "forcing") {
		t.Fatalf("one Ctrl+C forced the shutdown (its SIGINT and the supervisor's SIGTERM counted twice)")
	}
	s.signal(t, syscall.SIGINT, true)
	s.exited(t, "after the second Ctrl+C")
	if !strings.Contains(s.output(), "ws cancelled") {
		t.Errorf("no \"ws cancelled\" in asgiserve's output")
	}
}

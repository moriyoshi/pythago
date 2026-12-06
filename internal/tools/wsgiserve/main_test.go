//go:build !windows

package main

import (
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

// TestForce: the first signal shuts down gracefully, which waits for the response
// still streaming (no limit); a SIGINT after it forces: the connection is cut, the
// stream ends and wsgiserve exits 0. A second SIGTERM does not force. With -processes 2,
// the signals go to the supervisor alone, which forwards the force to its workers, as
// gunicorn's arbiter does, or, as a terminal sends them, to the whole process group.
func TestForce(t *testing.T) {
	for _, c := range []struct {
		name   string
		args   []string
		group  bool
		before []syscall.Signal
	}{
		{"int-int", nil, false, []syscall.Signal{syscall.SIGINT}},
		{"term-term-int", nil, false, []syscall.Signal{syscall.SIGTERM, syscall.SIGTERM}},
		{"processes/int-int", []string{"-processes", "2"}, false, []syscall.Signal{syscall.SIGINT}},
		{"processes/term-term-int", []string{"-processes", "2"}, false, []syscall.Signal{syscall.SIGTERM, syscall.SIGTERM}},
		{"processes/ctrl-c-twice", []string{"-processes", "2"}, true, []syscall.Signal{syscall.SIGINT}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := start(t, c.args...)
			s.stream(t)
			for _, sig := range c.before {
				s.signal(t, sig, c.group)
				s.running(t, 500*time.Millisecond, "with a response streaming, after "+sig.String())
			}
			if strings.Contains(s.output(), "forcing") {
				t.Fatalf("forced before the SIGINT that follows the first signal")
			}
			s.signal(t, syscall.SIGINT, c.group)
			s.exited(t, "after the SIGINT that followed")
			s.streamEnded(t)
			if !strings.Contains(s.output(), "wsgiserve: forcing the shutdown") {
				t.Errorf("no \"wsgiserve: forcing the shutdown\" in wsgiserve's output")
			}
		})
	}
}

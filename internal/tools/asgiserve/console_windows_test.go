package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/internal/consoletest"
)

// beforeMain makes the process under test, and the workers it starts, take Ctrl+C, which
// a test run from sshd or a CI runner may have inherited ignored (consoletest.TakeCtrlC).
func beforeMain() { consoletest.TakeCtrlC() }

// procAttr gives the process under test a console of its own (hidden), which its
// -processes workers share, as a terminal's processes do.
func procAttr() *syscall.SysProcAttr { return consoletest.Attr() }

// killAtEnd kills the process p and the workers it starts when the test ends.
func killAtEnd(t *testing.T, p *os.Process) { consoletest.Kill(t, p) }

// ctrlC types a Ctrl+C into the server's console: the server and its workers get it.
func (s *server) ctrlC(t *testing.T) {
	t.Helper()
	consoletest.CtrlC(t, s.cmd.Process.Pid)
}

// ready waits until n processes have run their lifespan startup, and a little more: a
// worker that has not reached workers.NotifyContext yet (asgiserve's main calls it right
// after asgi.New, which runs the startup) would die of a Ctrl+C, the default handling.
// start returns once one process serves, which with -processes 2 says nothing of the
// other.
func (s *server) ready(t *testing.T, n int) {
	t.Helper()
	s.waitOutput(t, "lifespan.startup", n)
	time.Sleep(300 * time.Millisecond)
}

// get starts GET path and waits until the application has printed want n times; the
// channel gets the outcome, "<status> <body>" or "error".
func (s *server) get(t *testing.T, path, want string, n int) <-chan string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		resp, err := (&http.Client{Transport: &http.Transport{}}).Get("http://" + s.addr + path)
		if err != nil {
			got <- "error"
			return
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			got <- "error"
			return
		}
		got <- fmt.Sprintf("%d %s", resp.StatusCode, b)
	}()
	s.waitOutput(t, want, n)
	return got
}

// consoleCases are the console tests' servers: one process, and a supervisor with two
// workers, which all get each Ctrl+C directly from the console they share (the
// supervisor's stop request reaches the workers too, and must count once with it).
var consoleCases = []struct {
	name      string
	args      []string
	processes int
}{
	{"single", nil, 1},
	{"processes", []string{"-processes", "2"}, 2},
}

// TestConsoleCtrlCGraceful: one Ctrl+C in asgiserve's console shuts it down gracefully,
// as uvicorn's first Ctrl+C: the HTTP request running then completes (200), each
// process runs its lifespan shutdown, and asgiserve exits 0 without a second Ctrl+C.
func TestConsoleCtrlCGraceful(t *testing.T) {
	for _, c := range consoleCases {
		t.Run(c.name, func(t *testing.T) {
			s := start(t, c.args...)
			s.ready(t, c.processes)
			slept := s.get(t, "/sleep?2", "http start /sleep", 1)
			s.ctrlC(t)
			select {
			case got := <-slept:
				if got != "200 slept" {
					t.Errorf("the HTTP request running at the Ctrl+C: %q; want \"200 slept\" (a graceful shutdown)", got)
				}
			case <-time.After(lostAfter):
				t.Fatalf("the HTTP request running at the Ctrl+C got no answer within %v", lostAfter)
			}
			s.exited(t, "after one Ctrl+C, with nothing left running")
			out := s.output()
			if strings.Contains(out, "forcing") {
				t.Errorf("one Ctrl+C forced the shutdown")
			}
			if n := strings.Count(out, "lifespan.shutdown"); n != c.processes {
				t.Errorf("%d lifespan shutdowns; want %d, one per process serving", n, c.processes)
			}
		})
	}
}

// TestConsoleCtrlCForce: the first Ctrl+C in asgiserve's console shuts it down
// gracefully (the WebSocket is closed with 1012; asgiserve waits for its task, which
// never returns, and for an HTTP request that sleeps 30 s); the second forces, as
// uvicorn's: the task and the request are cancelled (the request answered 500 or cut
// off) and asgiserve exits 0. With -processes 2 the supervisor ignores the second Ctrl+C,
// as uvicorn's does, and each worker forces itself on the Ctrl+C it gets directly.
func TestConsoleCtrlCForce(t *testing.T) {
	for _, c := range consoleCases {
		t.Run(c.name, func(t *testing.T) {
			s := start(t, c.args...)
			s.ready(t, c.processes)
			ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
			defer cancel()
			ws, slept := clients(t, ctx, s, "30")
			s.ctrlC(t)
			s.waitOutput(t, "ws websocket.disconnect 1012", 1)
			wantClose1012(t, ctx, ws)
			s.running(t, 500*time.Millisecond, "after one Ctrl+C, with a task that never returns")
			if strings.Contains(s.output(), "forcing") {
				t.Fatalf("one Ctrl+C forced the shutdown")
			}
			s.ctrlC(t)
			s.exited(t, "after the second Ctrl+C")
			out := s.output()
			for _, want := range []string{"asgiserve: forcing the shutdown", "ws cancelled", "http cancelled"} {
				if !strings.Contains(out, want) {
					t.Errorf("no %q in asgiserve's output", want)
				}
			}
			if c.processes == 1 && strings.Contains(out, "lifespan.shutdown") {
				t.Errorf("the lifespan shutdown ran; a forced shutdown skips it")
			}
			select {
			case got := <-slept:
				t.Logf("the HTTP request running at the force: %s", got)
				if got == "200 slept" {
					t.Errorf("the HTTP request running at the force: %q; want it cut off or 500", got)
				}
			case <-time.After(lostAfter):
				t.Errorf("the HTTP request running at the force got no answer within %v", lostAfter)
			}
		})
	}
}

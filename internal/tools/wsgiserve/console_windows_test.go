package main

import (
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

// ready waits until n processes have imported the application, and a little more: a
// worker that has not reached workers.NotifyContext yet (wsgiserve's main calls it right
// after wsgi.New, which imports the application) would die of a Ctrl+C, the default
// handling. start returns once one process serves, which with -processes 2 says nothing
// of the other.
func (s *server) ready(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(lostAfter); strings.Count(s.output(), "imported") < n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("fewer than %d processes imported the application within %v", n, lostAfter)
		}
	}
	time.Sleep(300 * time.Millisecond)
}

// sleep starts GET /sleep?secs and returns once the application runs it; the channel
// gets the outcome, "<status> <body>" or "error".
func (s *server) sleep(t *testing.T, secs string) <-chan string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		resp, err := (&http.Client{Transport: &http.Transport{}}).Get("http://" + s.addr + "/sleep?" + secs)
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
	for deadline := time.Now().Add(lostAfter); !strings.Contains(s.output(), "sleep start"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the /sleep request did not reach the application within %v", lostAfter)
		}
	}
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

// TestConsoleCtrlCGraceful: one Ctrl+C in wsgiserve's console shuts it down gracefully:
// the request running then completes (200) and wsgiserve exits 0 without a second
// Ctrl+C.
func TestConsoleCtrlCGraceful(t *testing.T) {
	for _, c := range consoleCases {
		t.Run(c.name, func(t *testing.T) {
			s := start(t, c.args...)
			s.ready(t, c.processes)
			slept := s.sleep(t, "2")
			s.ctrlC(t)
			select {
			case got := <-slept:
				if got != "200 slept" {
					t.Errorf("the request running at the Ctrl+C: %q; want \"200 slept\" (a graceful shutdown)", got)
				}
			case <-time.After(lostAfter):
				t.Fatalf("the request running at the Ctrl+C got no answer within %v", lostAfter)
			}
			s.exited(t, "after one Ctrl+C, with nothing left running")
			if strings.Contains(s.output(), "forcing") {
				t.Errorf("one Ctrl+C forced the shutdown")
			}
		})
	}
}

// TestConsoleCtrlCForce: the first Ctrl+C in wsgiserve's console shuts it down
// gracefully, which waits for the response still streaming (no limit); the second
// forces, as gunicorn's quick shutdown: the connection is cut, the stream ends and
// wsgiserve exits 0. With -processes 2 the workers get the second Ctrl+C directly, and
// the supervisor forwards it to them as a force too.
func TestConsoleCtrlCForce(t *testing.T) {
	for _, c := range consoleCases {
		t.Run(c.name, func(t *testing.T) {
			s := start(t, c.args...)
			s.ready(t, c.processes)
			s.stream(t)
			s.ctrlC(t)
			s.running(t, 500*time.Millisecond, "with a response streaming, after one Ctrl+C")
			if strings.Contains(s.output(), "forcing") {
				t.Fatalf("one Ctrl+C forced the shutdown")
			}
			s.ctrlC(t)
			s.exited(t, "after the second Ctrl+C")
			s.streamEnded(t)
			if !strings.Contains(s.output(), "wsgiserve: forcing the shutdown") {
				t.Errorf("no \"wsgiserve: forcing the shutdown\" in wsgiserve's output")
			}
		})
	}
}

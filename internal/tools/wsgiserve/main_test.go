//go:build !windows

package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The test binary is wsgiserve too: with wsgiserveEnv set, it runs main (and Spawn's
// workers, which inherit the environment, do the same).
const wsgiserveEnv = "WSGISERVE_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(wsgiserveEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// app streams /stream forever, a line every 50 ms, and prints when that ends.
const app = `
import os, time

def app(environ, start_response):
    start_response("200 OK", [("Content-Type", "text/plain")])
    if environ["PATH_INFO"] != "/stream":
        return [b"ok"]
    def stream():
        print("APP", os.getpid(), "stream start", flush=True)
        try:
            while True:
                yield b"x\n"
                time.sleep(0.05)
        finally:
            print("APP", os.getpid(), "stream end", flush=True)
    return stream()
`

// lostAfter bounds every wait for something that should happen.
const lostAfter = 10 * time.Second

// server is a wsgiserve process serving app, in its own process group.
type server struct {
	cmd  *exec.Cmd
	addr string
	mu   sync.Mutex
	out  strings.Builder
	done chan error
}

func start(t *testing.T, args ...string) *server {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte(app), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	s := &server{addr: addr, done: make(chan error, 1)}
	s.cmd = exec.Command(os.Args[0], append(append([]string{"-addr", addr, "-app-dir", dir}, args...), "app:app")...)
	s.cmd.Env = append(os.Environ(), wsgiserveEnv+"=1")
	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pr, pw := io.Pipe()
	s.cmd.Stdout, s.cmd.Stderr = pw, pw
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			s.mu.Lock()
			s.out.WriteString(sc.Text() + "\n")
			s.mu.Unlock()
		}
	}()
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { err := s.cmd.Wait(); pw.Close(); s.done <- err }()
	t.Cleanup(func() {
		syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		if t.Failed() {
			t.Logf("wsgiserve output:\n%s", s.output())
		}
	})
	for deadline := time.Now().Add(lostAfter); ; time.Sleep(20 * time.Millisecond) {
		resp, err := http.Get("http://" + addr + "/")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("wsgiserve not serving within %v: %v", lostAfter, err)
		}
		select {
		case err := <-s.done:
			s.done <- err
			t.Fatalf("wsgiserve exited (%v) before it served:\n%s", err, s.output())
		default:
		}
	}
	return s
}

func (s *server) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

// stream starts GET /stream and returns once its first line has arrived.
func (s *server) stream(t *testing.T) {
	t.Helper()
	resp, err := http.Get("http://" + s.addr + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	go io.Copy(io.Discard, resp.Body)
	for deadline := time.Now().Add(lostAfter); !strings.Contains(s.output(), "stream start"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the stream did not start within %v", lostAfter)
		}
	}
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

// running checks that the process has not exited within d.
func (s *server) running(t *testing.T, d time.Duration, why string) {
	t.Helper()
	select {
	case err := <-s.done:
		s.done <- err
		t.Fatalf("wsgiserve exited (%v) %s", err, why)
	case <-time.After(d):
	}
}

// exited waits for the process to exit, and checks that it exited 0 and that the
// stream ended.
func (s *server) exited(t *testing.T, why string) {
	t.Helper()
	select {
	case err := <-s.done:
		if err != nil {
			t.Errorf("wsgiserve exited with %v; want 0", err)
		}
	case <-time.After(lostAfter):
		t.Fatalf("wsgiserve still running %v %s", lostAfter, why)
	}
	if !strings.Contains(s.output(), "stream end") {
		t.Errorf("no \"stream end\" in wsgiserve's output: the streaming request never ended")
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
			if !strings.Contains(s.output(), "wsgiserve: forcing the shutdown") {
				t.Errorf("no \"wsgiserve: forcing the shutdown\" in wsgiserve's output")
			}
		})
	}
}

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
	"testing"
	"time"
)

// The test binary is wsgiserve too: with wsgiserveEnv set, it runs main (and Spawn's
// workers, which inherit the environment, do the same). The tests that signal it are
// main_test.go's (Unix) and console_windows_test.go's (a console's Ctrl+C on Windows).
const wsgiserveEnv = "WSGISERVE_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(wsgiserveEnv) == "1" {
		beforeMain()
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// app streams /stream forever, a line every 50 ms, and prints when that ends; /sleep
// sleeps QUERY_STRING seconds before it answers. Each process prints "imported" as it
// imports it.
const app = `
import os, time

print("APP", os.getpid(), "imported", flush=True)

def app(environ, start_response):
    start_response("200 OK", [("Content-Type", "text/plain")])
    if environ["PATH_INFO"] == "/sleep":
        print("APP", os.getpid(), "sleep start", flush=True)
        time.sleep(float(environ["QUERY_STRING"] or 0))
        return [b"slept"]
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

// server is a wsgiserve process serving app, in its own process group (Unix) or console
// (Windows).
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
	s.cmd = exec.Command(executable(t), append(append([]string{"-addr", addr, "-app-dir", dir}, args...), "app:app")...)
	s.cmd.Env = append(os.Environ(), wsgiserveEnv+"=1")
	s.cmd.SysProcAttr = procAttr()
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
	killAtEnd(t, s.cmd.Process)
	t.Cleanup(func() {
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

// executable is the test binary's path, which also runs wsgiserve (wsgiserveEnv).
func executable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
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

// exited waits for the process to exit, and checks that it exited 0.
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
}

// streamEnded checks that the streaming request ended.
func (s *server) streamEnded(t *testing.T) {
	t.Helper()
	if !strings.Contains(s.output(), "stream end") {
		t.Errorf("no \"stream end\" in wsgiserve's output: the streaming request never ended")
	}
}

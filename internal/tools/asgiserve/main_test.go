//go:build !windows

package main

import (
	"bufio"
	"context"
	"fmt"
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

	"github.com/coder/websocket"

	"github.com/moriyoshi/pythago/workers"
)

// The test binary is asgiserve too: with asgiserveEnv set, it runs main (and Spawn's
// workers, which inherit the environment, do the same).
const asgiserveEnv = "ASGISERVE_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(asgiserveEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// app prints each step to stdout: the lifespan shutdown, and what its WebSocket (/rude,
// which ignores websocket.disconnect) and HTTP requests (/sleep?s) see.
const app = `
import asyncio, os

def say(*a):
    print("APP", os.getpid(), *a, flush=True)

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                await send({"type": "lifespan.startup.complete"})
            else:
                say("lifespan.shutdown")
                await send({"type": "lifespan.shutdown.complete"})
                return
    if scope["type"] == "http":
        say("http start", scope["path"])
        try:
            await asyncio.sleep(float(scope["query_string"] or 0))
        except asyncio.CancelledError:
            say("http cancelled")
            raise
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"slept"})
        return
    assert (await receive())["type"] == "websocket.connect"
    await send({"type": "websocket.accept"})
    m = await receive()
    say("ws", m["type"], m.get("code"))
    try:
        await asyncio.Event().wait()
    except asyncio.CancelledError:
        say("ws cancelled")
        raise
`

// errStartFailed begins startApp's failure when asgiserve exits before it serves.
const errStartFailed = "start failed"

// lostAfter bounds every wait for something that should happen.
const lostAfter = 10 * time.Second

// server is an asgiserve process serving app.
type server struct {
	cmd  *exec.Cmd
	addr string
	mu   sync.Mutex
	out  strings.Builder
	done chan error
}

func start(t *testing.T, args ...string) *server {
	t.Helper()
	return startApp(t, app, nil, args...)
}

// startApp is start serving src as app.py, with env added to the environment. It fails
// the test with errStartFailed's message if the process exits before it serves.
func startApp(t *testing.T, src string, env []string, args ...string) *server {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	s := &server{addr: addr, done: make(chan error, 1)}
	// One event loop per process: each has its own lifespan, and an idle one's shutdown
	// runs (and prints) at the first signal.
	s.cmd = exec.Command(os.Args[0], append(append([]string{"-addr", addr, "-app-dir", dir, "-workers", "1"}, args...), "app:app")...)
	s.cmd.Env = append(append(os.Environ(), asgiserveEnv+"=1"), env...)
	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // signalled as a group (group)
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
			t.Logf("asgiserve output:\n%s", s.output())
		}
	})
	deadline := time.Now().Add(lostAfter)
	for {
		resp, err := http.Get("http://" + addr + "/")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("asgiserve not serving within %v: %v", lostAfter, err)
		}
		select {
		case err := <-s.done:
			s.done <- err
			t.Fatalf("%s: asgiserve exited (%v) before it served:\n%s", errStartFailed, err, s.output())
		case <-time.After(20 * time.Millisecond):
		}
	}
	return s
}

// Write adds to the output, for a process whose output is not piped (spawnWorkers).
func (s *server) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.Write(b)
}

func (s *server) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

// waitOutput waits for want in the output, n times.
func (s *server) waitOutput(t *testing.T, want string, n int) {
	t.Helper()
	deadline := time.Now().Add(lostAfter)
	for strings.Count(s.output(), want) < n {
		if time.Now().After(deadline) {
			t.Fatalf("no %q (x%d) in asgiserve's output within %v", want, n, lostAfter)
		}
		time.Sleep(5 * time.Millisecond)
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
		t.Fatalf("asgiserve exited (%v) %s", err, why)
	case <-time.After(d):
	}
}

// exited waits for the process to exit, and checks that it exited 0.
func (s *server) exited(t *testing.T, why string) {
	t.Helper()
	select {
	case err := <-s.done:
		if err != nil {
			t.Errorf("asgiserve exited with %v; want 0", err)
		}
	case <-time.After(lostAfter):
		t.Fatalf("asgiserve still running %v %s", lostAfter, why)
	}
}

// clients opens /rude and starts GET /sleep?secs; the channel gets the HTTP outcome.
func clients(t *testing.T, ctx context.Context, s *server, secs string) (*websocket.Conn, <-chan string) {
	t.Helper()
	c, _, err := websocket.Dial(ctx, "ws://"+s.addr+"/rude", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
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
	s.waitOutput(t, "http start /sleep", 1) // the request reached the application
	return c, got
}

func wantClose1012(t *testing.T, ctx context.Context, c *websocket.Conn) {
	t.Helper()
	_, _, err := c.Read(ctx)
	if code := websocket.CloseStatus(err); code != websocket.StatusServiceRestart {
		t.Errorf("the WebSocket at the first signal: %v (%v); want close 1012", code, err)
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

// TestSpawnForce: a supervisor of asgiserve workers (here the test itself, with Spawn)
// forces them through workers.Options.Force. After the stop, the WebSocket is closed
// with 1012 and the workers keep waiting for their tasks, which never return; the force
// makes each worker Close: the task and the HTTP request still running are cancelled,
// and Spawn returns well within its Grace (the workers exited, they were not killed).
func TestSpawnForce(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte(app), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s := &server{addr: l.Addr().String()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	force := make(chan struct{})
	const grace = 60 * time.Second
	done, fin := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(fin)
		done <- workers.Spawn(ctx, l, 2, workers.Options{Grace: grace, Force: force, Command: func(int) *exec.Cmd {
			cmd := exec.Command(os.Args[0], "-app-dir", dir, "-workers", "1", "app:app")
			cmd.Env = append(os.Environ(), asgiserveEnv+"=1")
			cmd.Stdout, cmd.Stderr = s, s
			return cmd
		}})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-force:
		default:
			close(force)
		}
		<-fin
		if t.Failed() {
			t.Logf("asgiserve workers' output:\n%s", s.output())
		}
	})
	for deadline := time.Now().Add(lostAfter); ; time.Sleep(20 * time.Millisecond) {
		resp, err := http.Get("http://" + s.addr + "/")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("asgiserve workers not serving within %v: %v", lostAfter, err)
		}
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer ccancel()
	c, slept := clients(t, cctx, s, "30")
	cancel()
	s.waitOutput(t, "ws websocket.disconnect 1012", 1)
	wantClose1012(t, cctx, c)
	select {
	case err := <-done:
		t.Fatalf("Spawn returned (%v) after the stop alone, with a worker whose task never returns", err)
	case <-time.After(500 * time.Millisecond):
	}
	if strings.Contains(s.output(), "forcing") {
		t.Fatalf("a worker forced its shutdown at the stop alone")
	}
	close(force)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(lostAfter):
		t.Fatalf("Spawn still running %v after the force", lostAfter)
	}
	out := s.output()
	for _, want := range []string{"asgiserve: forcing the shutdown", "ws cancelled", "http cancelled"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in the workers' output", want)
		}
	}
	got := <-slept
	t.Logf("the HTTP request running at the force: %s", got)
	if got == "200 slept" {
		t.Errorf("the HTTP request running at the force: %q; want it cut off or 500", got)
	}
}

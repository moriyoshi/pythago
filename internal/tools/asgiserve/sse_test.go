//go:build !windows

package main

import (
	"bufio"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// sseApp is a real sse-starlette stream (EventSourceResponse, an event every 50 ms, no
// ping) under Starlette, and the stop hook its documentation suggests.
const sseApp = `
import asyncio
from sse_starlette.sse import AppStatus, EventSourceResponse
from starlette.applications import Starlette
from starlette.responses import PlainTextResponse
from starlette.routing import Route

async def events():
    i = 0
    while True:
        i += 1
        yield {"data": str(i)}
        await asyncio.sleep(0.05)

async def ess(request):
    return EventSourceResponse(events(), ping=3600)

async def root(request):
    return PlainTextResponse("ok")

app = Starlette(routes=[Route("/", root), Route("/ess", ess)])

def stopping():
    AppStatus.should_exit = True
`

// sseVenv is an environment with sse-starlette for this test image's Python:
// $PYTHAGO_SSE_VENV, or the CI's venv-vllm-gil. The test is skipped without one, and
// when the environment is for another Python (the free-threaded image).
func sseVenv(t *testing.T) string {
	t.Helper()
	v := os.Getenv("PYTHAGO_SSE_VENV")
	if v == "" {
		home, _ := os.UserHomeDir()
		v = filepath.Join(home, ".cache", "pythago-ci", "venv-vllm-gil")
	}
	if m, _ := filepath.Glob(filepath.Join(v, "lib", "python*", "site-packages", "sse_starlette")); len(m) == 0 {
		t.Skipf("no sse-starlette environment at %s (PYTHAGO_SSE_VENV)", v)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-c", "import sse_starlette, starlette")
	cmd.Env = append(os.Environ(), asgiserveEnv+"=1", "PYTHAGO_PYTHON_EXECUTABLE="+exe, "PYRUN_ENV="+v)
	out, err := cmd.CombinedOutput()
	switch {
	case err == nil:
		return v
	case strings.Contains(string(out), "wrong Python version or ABI") || strings.Contains(string(out), "was created for Python"):
		t.Skipf("%s is for another Python than this image's: %s", v, out)
	}
	t.Fatalf("importing sse_starlette from %s: %v\n%s", v, err, out)
	return ""
}

// TestSSEStopHook: under asgiserve, the first SIGINT ends a real sse-starlette stream
// promptly with -stop-hook (its AppStatus.should_exit), as uvicorn's first Ctrl+C does,
// and asgiserve exits 0 with no second signal. Without the hook, the stream goes on
// and holds the graceful shutdown (sse-starlette hooks only uvicorn's signal handling)
// until a second SIGINT forces it.
func TestSSEStopHook(t *testing.T) {
	venv := sseVenv(t)
	for _, hook := range []bool{true, false} {
		name := "without hook"
		args := []string{}
		if hook {
			name = "with hook"
			args = append(args, "-stop-hook", "app:stopping")
		}
		t.Run(name, func(t *testing.T) {
			s := startApp(t, sseApp, []string{"PYRUN_ENV=" + venv, "PYTHONDONTWRITEBYTECODE=1"}, args...)
			c := &http.Client{Transport: &http.Transport{}}
			resp, err := c.Get("http://" + s.addr + "/ess")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			lines := make(chan string, 1024)
			go func() {
				defer close(lines)
				sc := bufio.NewScanner(resp.Body)
				for sc.Scan() {
					lines <- sc.Text()
				}
			}()
			for n := 0; n < 3; {
				select {
				case l, ok := <-lines:
					if !ok {
						t.Fatal("the stream ended before 3 events")
					}
					if strings.HasPrefix(l, "data: ") {
						n++
					}
				case <-time.After(lostAfter):
					t.Fatal("no events")
				}
			}
			sigint := time.Now()
			s.signal(t, syscall.SIGINT, false)
			ended := func(within time.Duration) (time.Duration, bool) {
				timeout := time.After(within)
				for {
					select {
					case _, ok := <-lines:
						if !ok {
							return time.Since(sigint), true
						}
					case <-timeout:
						return 0, false
					}
				}
			}
			if hook {
				took, ok := ended(3 * time.Second)
				if !ok {
					t.Fatalf("the stream still runs 3 s after SIGINT, with -stop-hook")
				}
				t.Logf("the stream ended %v after SIGINT", took)
				s.exited(t, "after one SIGINT, with -stop-hook")
				return
			}
			if _, ok := ended(2 * time.Second); ok {
				t.Fatalf("the stream ended after SIGINT without -stop-hook: did sse-starlette learn of the stop? (the control is wrong)")
			}
			s.running(t, 100*time.Millisecond, "after one SIGINT, without -stop-hook")
			s.signal(t, syscall.SIGINT, false)
			if _, ok := ended(lostAfter); !ok {
				t.Errorf("the stream still runs after the second SIGINT")
			}
			s.exited(t, "after the second SIGINT")
		})
	}
}

// TestTimeoutGracefulShutdown: -timeout-graceful-shutdown bounds the graceful shutdown,
// as uvicorn's flag does: a task that never returns is cancelled after it, and
// asgiserve exits 0 with no second signal. 0 cancels at once.
func TestTimeoutGracefulShutdown(t *testing.T) {
	for _, secs := range []string{"1", "0"} {
		t.Run(secs, func(t *testing.T) {
			s := start(t, "-timeout-graceful-shutdown", secs)
			ctx := t.Context()
			c, _ := clients(t, ctx, s, "30")
			defer c.CloseNow()
			sigint := time.Now()
			s.signal(t, syscall.SIGINT, false)
			s.exited(t, "after one SIGINT, with -timeout-graceful-shutdown "+secs)
			took := time.Since(sigint)
			t.Logf("exited %v after SIGINT", took)
			min := map[string]time.Duration{"1": time.Second, "0": 0}[secs]
			if took < min || took > min+5*time.Second {
				t.Errorf("exited %v after SIGINT; want about %ss", took, secs)
			}
			out := s.output()
			// Both tasks: the WebSocket's (with no grace it may be cancelled before it
			// receives its websocket.disconnect) and the HTTP request's.
			for _, want := range []string{"Cancel 2 running task(s), timeout graceful shutdown exceeded", "http cancelled"} {
				if !strings.Contains(out, want) {
					t.Errorf("no %q in asgiserve's output", want)
				}
			}
		})
	}
}

package asgi_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/moriyoshi/pythago/asgi"
	"github.com/moriyoshi/pythago/py"
)

// closeapp serves the loop-close tests. /linger accepts a WebSocket and waits, ignoring
// websocket.disconnect; cancelled (by Shutdown's drain, then by asyncio.run cancelling the
// loop's tasks once the worker stops), it counts the cancellations in state["cancels"]
// and keeps the loop open until a late handshake's task has answered (state["late"]),
// then lets the cancellation through. /late-accept accepts and waits, /late-deny starts
// a denial response (its head and a first body chunk reach Go, which holds them in its
// buffer) and waits; neither ever ends. HTTP /late-http reads its body and waits for
// the disconnect, forever; other HTTP requests are answered "ok " and their body.
//
// watch and collected observe the garbage collection of what a closed loop left
// (collectedOutlived).
const closeapp = `
import asyncio, gc, logging, sys

state = {}
log = []

class Capture(logging.Handler):
    def emit(self, record):
        exc = record.exc_info[1] if record.exc_info else None
        log.append("%s: %s%s" % (record.name, record.getMessage(),
                                 "" if exc is None else " [%s]" % type(exc).__name__))

capture = Capture()
_loggers = ("pythago.asgi", "asyncio")

def _unraisable(u):
    log.append("unraisable: %r in %r" % (u.exc_value, u.object))

def watch():
    log.clear()
    for name in _loggers:
        logging.getLogger(name).addHandler(capture)
    state["hook"] = sys.unraisablehook
    sys.unraisablehook = _unraisable

def collected():
    # state["late"], an Event bound to the closed loop, would keep the loop alive, and
    # through its handlers the worker and the pending task.
    state.pop("late", None)
    gc.collect()
    for name in _loggers:
        logging.getLogger(name).removeHandler(capture)
    sys.unraisablehook = state.pop("hook")
    return "\x1e".join(log)

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                await send({"type": "lifespan.startup.complete"})
            else:
                await send({"type": "lifespan.shutdown.complete"})
                return
    if scope["type"] == "http":
        if scope["path"] == "/late-http":
            await receive()  # the (empty) body
            state["late"].set()
            await receive()  # waits for a disconnect that never comes
        body = b""
        while True:
            m = await receive()
            body += m.get("body", b"")
            if not m.get("more_body"):
                break
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"ok " + body})
        return
    assert (await receive())["type"] == "websocket.connect"
    path = scope["path"]
    if path == "/linger":
        late = state["late"] = asyncio.Event()
        state["cancels"] = 0
        await send({"type": "websocket.accept"})
        try:
            await asyncio.Event().wait()
        except asyncio.CancelledError:
            pass
        state["cancels"] = 1
        while not late.is_set():
            try:
                await late.wait()
            except asyncio.CancelledError:
                state["cancels"] += 1
        raise asyncio.CancelledError
    elif path == "/late-accept":
        await send({"type": "websocket.accept"})
        state["late"].set()
        while (await receive())["type"] != "websocket.disconnect":
            pass
    elif path == "/late-deny":
        await send({"type": "websocket.http.response.start", "status": 401, "headers": []})
        await send({"type": "websocket.http.response.body", "body": b"denied", "more_body": True})
        state["late"].set()
        await asyncio.Event().wait()
`

// TestWebSocketOutlivesLoop closes a server while a WebSocket's task outlives its loop:
// asyncio.run cancels the tasks it finds once the worker stops, and the loop delivers a
// handshake while it does (held at its post, past the shutdown check, until asyncio.run
// has cancelled /linger, the second time: Shutdown's drain, with no grace, cancelled it
// first), so the task the handshake starts is never cancelled and is still pending when
// the loop closes. Python never ends that connection:
//
//   - accepted: Go must close it with 1012 (Service Restart) at detach, as uvicorn's
//     shutdown does, and the handler must return;
//   - denied (a denial response started, its head and first chunk queued to Go): the
//     response cannot be completed, and the connection must be cut. Python holds the
//     head of a denial until its first body, so one that sent only its start has sent
//     Go nothing, and is answered 503 as a handshake the loop never took;
//   - http-request: an HTTP request instead, its response not started: Go answers it 503
//     at detach.
//
// /linger must be closed by Python with 1012 too, when Shutdown begins (drain). Then the
// pending task is collected (collectedOutlived).
func TestWebSocketOutlivesLoop(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		accepted   bool
		http       bool
	}{
		{name: "accepted", path: "/late-accept", accepted: true},
		{name: "denied", path: "/late-deny"},
		{name: "http-request", path: "/late-http", http: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := asgi.New("closeapp:app", asgi.Options{Workers: 1, LoopThread: loopThreadMode(), ShutdownGrace: -1})
			if err != nil {
				t.Fatal(err)
			}
			hold := asgi.HoldPass(s, false) // the first request: the late one
			ts := httptest.NewServer(s)
			t.Cleanup(func() { s.Shutdown(context.Background()) })
			t.Cleanup(ts.Close)
			t.Cleanup(hold.Release) // nothing stays held when a check fails
			ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
			t.Cleanup(cancel)
			wait := func(what string, ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(lostAfter):
					t.Fatalf("waited %v for %s", lostAfter, what)
				}
			}

			type dialed struct {
				c      *websocket.Conn
				resp   *http.Response
				status int // an HTTP request's
				err    error
			}
			late := make(chan dialed, 1)
			go func() {
				if tc.http {
					req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+tc.path, nil)
					resp, err := ts.Client().Do(req)
					if err != nil {
						late <- dialed{err: err}
						return
					}
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					late <- dialed{status: resp.StatusCode}
					return
				}
				c, resp, err := websocket.Dial(ctx, wsURL(ts, tc.path), nil)
				late <- dialed{c: c, resp: resp, err: err}
			}()
			wait("the late request to be held", hold.Held)
			linger, _, err := websocket.Dial(ctx, wsURL(ts, "/linger"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer linger.CloseNow()

			collect := watchCollection(t)
			closed := make(chan error, 1)
			go func() { closed <- s.Shutdown(context.Background()) }()
			if _, _, err := linger.Read(ctx); websocket.CloseStatus(err) != websocket.StatusServiceRestart {
				t.Errorf("/linger, at shutdown: %v; want close 1012 (Service Restart)", err)
			}
			for closeappCancels(t) < 2 { // asyncio.run's cancellation has begun
				if ctx.Err() != nil {
					t.Fatalf("/linger was cancelled %d times within %v; want 2 (drain, asyncio.run)", closeappCancels(t), lostAfter)
				}
				time.Sleep(100 * time.Microsecond)
			}
			hold.Release() // its task starts while asyncio.run cancels the others
			wait("the late request to be posted", hold.Passed)

			d := <-late // bounded: ctx
			switch {
			case tc.http:
				if d.err != nil {
					t.Fatalf("the late request: %v", d.err)
				}
				if d.status != http.StatusServiceUnavailable {
					t.Errorf("the request whose task outlived its loop got status %d; want 503", d.status)
				}
			case tc.accepted:
				if d.err != nil {
					t.Fatalf("the late handshake: %v", d.err)
				}
				defer d.c.CloseNow()
				_, _, err := d.c.Read(ctx)
				if ctx.Err() != nil {
					t.Fatalf("no close within %v: the WebSocket whose task outlived its loop is left open (%v)", lostAfter, err)
				}
				if websocket.CloseStatus(err) != websocket.StatusServiceRestart {
					t.Errorf("the WebSocket whose task outlived its loop: %v; want close 1012 (Service Restart)", err)
				}
			default:
				switch {
				case d.err == nil:
					d.c.CloseNow()
					t.Fatal("the denied handshake was accepted")
				case ctx.Err() != nil:
					t.Fatalf("no answer within %v: the denial whose task outlived its loop is left hanging (%v)", lostAfter, d.err)
				case d.resp != nil:
					t.Errorf("the denial whose task outlived its loop got status %d; want the connection cut", d.resp.StatusCode)
				}
			}

			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
			case <-time.After(lostAfter):
				t.Fatalf("Shutdown did not return within %v", lostAfter)
			}
			deadline := time.Now().Add(lostAfter)
			for asgi.Requests(s) != 0 {
				if time.Now().After(deadline) {
					t.Fatalf("%d requests still served %v after Shutdown: a handler did not return", asgi.Requests(s), lostAfter)
				}
				time.Sleep(100 * time.Microsecond)
			}
			coro := "_Worker.run_websocket()"
			if tc.http {
				coro = "_Worker.run()"
			}
			collectedOutlived(t, collect(), coro)
		})
	}
}

// watchCollection installs closeapp's watch on the "pythago.asgi" and "asyncio" loggers
// and sys.unraisablehook. The function it returns runs gc.collect(), uninstalls the
// watch, and returns what it got; the cleanup uninstalls it if the test never calls it.
func watchCollection(t *testing.T) func() []string {
	t.Helper()
	if err := py.Do(func() error { return py.Exec("import closeapp\ncloseapp.watch()") }); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	var out []string
	collect := func() []string {
		once.Do(func() {
			err := py.Do(func() error {
				r, err := py.Eval(`__import__("closeapp").collected()`)
				if err != nil {
					return err
				}
				defer r.Close()
				s, err := r.GoString()
				if s != "" {
					out = strings.Split(s, "\x1e")
				}
				return err
			})
			if err != nil {
				t.Error(err)
			}
		})
		return out
	}
	t.Cleanup(func() { collect() })
	return collect
}

// collectedOutlived checks what was logged from Shutdown until a collection that
// followed it, once the task (of coroutine coro) left pending by its closed loop was
// collected: the garbage collector closes its coroutine, which raises GeneratorExit in
// it. asyncio says "Task was destroyed but it is pending!" (stock uvicorn's tasks get
// the same); that line must be there, or no pending task was collected and nothing was
// tested. Go answered the request at detach, so the task must neither log
// GeneratorExit as the application's error nor call into the closed loop (a future
// resolved then raises "Event loop is closed" out of the coroutine, reported as
// unraisable). The only errors logged are /linger's cancellation, as uvicorn logs a task
// cancelled at shutdown, and the grace's end before it.
func collectedOutlived(t *testing.T, log []string, coro string) {
	t.Helper()
	if len(matching(matching(log, "Task was destroyed but it is pending"), coro)) == 0 {
		t.Fatalf("logged %q: no pending %s task was collected (the test left none, or the watch missed it)", log, coro)
	}
	for _, l := range matching(log, "pythago.asgi:", "unraisable:") {
		if strings.HasPrefix(l, "pythago.asgi: Cancel 1 running task(s)") { // /linger's, at once (no grace)
			continue
		}
		if !strings.HasPrefix(l, "pythago.asgi: Exception in ASGI application") || !strings.HasSuffix(l, " [CancelledError]") {
			t.Errorf("logged %q: the task collected after its loop closed must log nothing (Go answered it)", l)
		}
	}
}

// closeappCancels returns closeapp's state["cancels"]: how many times /linger was
// cancelled.
func closeappCancels(t *testing.T) int {
	t.Helper()
	n := -1
	err := py.Do(func() error {
		r, err := py.Eval(`__import__("closeapp").state.get("cancels", 0)`)
		if err != nil {
			return err
		}
		defer r.Close()
		v, err := r.Int64()
		n = int(v)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestDroppedPost makes the poll that takes a request's post to its loop thread fail to
// convert it (BreakPost), before the conversion reached the post's leases (early) or
// after it reached all of them. No value of that poll reaches Python, and the failure
// ends the worker; its detach, where the walk answers what the loop never took, is held
// meanwhile. The client must be answered 500 at once, from the post's Drop, not when
// detach's walk comes (503) or when it leaves; then the request must be released.
//
// "r" posts are LoopThread's (inline requests are submitted, not posted); a WebSocket's
// "w" post is made in both modes.
func TestDroppedPost(t *testing.T) {
	loopThread := loopThreadMode()
	for _, tc := range []struct {
		name  string
		ws    bool
		early bool
		body  string
	}{
		{name: "request-early", early: true},
		{name: "request-late", body: "a body"},
		{name: "websocket-early", ws: true, early: true},
		{name: "websocket-late", ws: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.ws && !loopThread {
				t.Skip("inline requests are not posted (PYTHAGO_ASGI_LOOP_THREAD=1 runs this)")
			}
			s, err := asgi.New("closeapp:app", asgi.Options{Workers: 1, LoopThread: loopThread})
			if err != nil {
				t.Fatal(err)
			}
			asgi.BreakPost(s, tc.early)
			hold := asgi.HoldPass(s, false)
			hold.Release() // not held: Referenced only
			detaching, detach := asgi.HoldDetach(s)
			ts := httptest.NewServer(s)
			client := &http.Client{Transport: &http.Transport{}}
			t.Cleanup(func() { s.Shutdown(context.Background()) })
			t.Cleanup(ts.Close)
			t.Cleanup(client.CloseIdleConnections)
			t.Cleanup(detach)
			ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
			t.Cleanup(cancel)

			type result struct {
				status int
				body   string
				err    error
			}
			got := make(chan result, 1)
			go func() {
				if tc.ws {
					c, resp, err := websocket.Dial(ctx, wsURL(ts, "/late-accept"), nil)
					if err == nil {
						c.CloseNow()
						got <- result{status: http.StatusSwitchingProtocols}
						return
					}
					if resp == nil {
						got <- result{err: err}
						return
					}
					b, _ := io.ReadAll(resp.Body)
					got <- result{status: resp.StatusCode, body: string(b)}
					return
				}
				method := "GET"
				var body io.Reader
				if tc.body != "" {
					method, body = "POST", strings.NewReader(tc.body)
				}
				req, _ := http.NewRequestWithContext(ctx, method, ts.URL+"/dropped", body)
				resp, err := client.Do(req)
				if err != nil {
					got <- result{err: err}
					return
				}
				b, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				got <- result{status: resp.StatusCode, body: string(b), err: err}
			}()
			r := <-got // bounded: ctx
			if r.err != nil {
				if ctx.Err() != nil {
					select {
					case <-detaching:
						t.Fatalf("no answer within %v while the failed worker's detach is held: the dropped post's request waits for detach's walk (%v)", lostAfter, r.err)
					default:
						t.Fatalf("no answer within %v, and the worker did not fail: the post was not broken (%v)", lostAfter, r.err)
					}
				}
				t.Fatal(r.err)
			}
			const want = "Internal Server Error\n"
			if r.status != http.StatusInternalServerError || r.body != want {
				t.Errorf("status %d, body %q; want %d, %q", r.status, r.body, http.StatusInternalServerError, want)
			}
			select {
			case <-detaching: // the failed poll ended the worker
			case <-time.After(lostAfter):
				t.Fatalf("the worker did not detach within %v of its failed poll", lostAfter)
			}
			deadline := time.Now().Add(lostAfter)
			for asgi.Requests(s) != 0 || hold.Referenced() {
				if time.Now().After(deadline) {
					t.Fatalf("after %v, %d requests still served, referenced %v", lostAfter, asgi.Requests(s), hold.Referenced())
				}
				time.Sleep(100 * time.Microsecond)
			}
			detach()
			closed := make(chan error, 1)
			go func() { closed <- s.Shutdown(context.Background()) }()
			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
			case <-time.After(lostAfter):
				t.Fatalf("Shutdown did not return within %v", lostAfter)
			}
		})
	}
}

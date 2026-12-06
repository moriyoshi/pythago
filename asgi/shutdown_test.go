package asgi_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/moriyoshi/pythago/asgi"
	"github.com/moriyoshi/pythago/py"
)

// shutdownapp serves the Shutdown and Close tests. Each step it observes is appended to
// events, in order, lifespan shutdown included. log collects what the "pythago.asgi"
// logger says while a test has installed it (shutdownLog).
//
//   - /polite returns once it receives websocket.disconnect;
//   - /rude receives websocket.disconnect, then waits forever (until cancelled);
//   - /stubborn ignores websocket.disconnect, and returns once state["go"] is set;
//   - /slowpolite, once it receives websocket.disconnect, takes 30 s to return;
//   - /slowaccept accepts only once state["accept"] is set, and ignores cancellation
//     until then;
//   - a WebSocket whose accept raises ClientDisconnected (its handshake was answered
//     500) records it and the message receive returns next, then sends, which raises
//     ClientDisconnected again, and lets that through;
//   - HTTP /sleep?s sleeps s seconds, then answers "slept";
//   - while state["hang"] is set, the lifespan shutdown never completes.
const shutdownapp = `
import asyncio, logging
from pythago_asgi import ClientDisconnected

events = []
state = {}
log = []

class Capture(logging.Handler):
    def emit(self, record):
        log.append(record.getMessage())

capture = Capture()

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                await send({"type": "lifespan.startup.complete"})
            else:
                events.append("lifespan.shutdown")
                if state.get("hang"):
                    await asyncio.Event().wait()
                await send({"type": "lifespan.shutdown.complete"})
                return
    path = scope["path"]
    if scope["type"] == "http":
        events.append("http started")
        try:
            await asyncio.sleep(float(scope["query_string"]))
        except asyncio.CancelledError:
            events.append("http cancelled")
            raise
        events.append("http slept")
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"slept"})
        return
    assert (await receive())["type"] == "websocket.connect"
    name = path[1:]
    try:
        if name == "slowaccept":
            events.append("slowaccept connect")
            while not state.get("accept"):
                try:
                    await asyncio.sleep(0.005)
                except asyncio.CancelledError:
                    events.append("slowaccept cancelled")
        try:
            await send({"type": "websocket.accept"})
        except ClientDisconnected:
            events.append(name + " accept: ClientDisconnected")
            m = await receive()
            events.append("%s %s %s" % (name, m["type"], m.get("code")))
            await send({"type": "websocket.send", "text": "late"})
            events.append(name + " sent after the 500")
            return
        while True:
            m = await receive()
            if m["type"] == "websocket.receive":
                await send({"type": "websocket.send", "text": m["text"]})
                continue
            events.append("%s disconnect %s" % (name, m.get("code")))
            break
        if name == "rude":
            await asyncio.Event().wait()
        elif name == "stubborn":
            while not state.get("go"):
                await asyncio.sleep(0.005)
        elif name == "slowpolite":
            await asyncio.sleep(30)
        events.append(name + " returned")
    except asyncio.CancelledError:
        events.append(name + " cancelled")
        raise
`

// shutdownEvents returns shutdownapp's events, and clears them when reset.
func shutdownEvents(t *testing.T, reset bool) []string {
	t.Helper()
	var out []string
	err := py.Do(func() error {
		r, err := py.Eval(`"\n".join(__import__("shutdownapp").events)`)
		if err != nil {
			return err
		}
		defer r.Close()
		s, err := r.GoString()
		if s != "" {
			out = strings.Split(s, "\n")
		}
		if err == nil && reset {
			err = py.Exec("import shutdownapp\nshutdownapp.events.clear()\nshutdownapp.state.clear()")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// shutdownLog installs shutdownapp's capture on the "pythago.asgi" logger for the rest
// of the test, and returns what it captured so far.
func shutdownLog(t *testing.T) func() []string {
	t.Helper()
	run := func(code string) {
		t.Helper()
		if err := py.Do(func() error { return py.Exec(code) }); err != nil {
			t.Fatal(err)
		}
	}
	// INFO too (the logger's own level, NOTSET, would leave the root's WARNING).
	run(`import logging, shutdownapp
shutdownapp.log.clear()
_l = logging.getLogger('pythago.asgi')
shutdownapp.level = _l.level
_l.setLevel(logging.INFO)
_l.addHandler(shutdownapp.capture)`)
	t.Cleanup(func() {
		run(`import logging, shutdownapp
_l = logging.getLogger('pythago.asgi')
_l.removeHandler(shutdownapp.capture)
_l.setLevel(shutdownapp.level)`)
	})
	return func() []string {
		var out []string
		err := py.Do(func() error {
			r, err := py.Eval(`"\n".join(__import__("shutdownapp").log)`)
			if err != nil {
				return err
			}
			defer r.Close()
			s, err := r.GoString()
			if s != "" {
				out = strings.Split(s, "\n")
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

// waitEvent waits up to lostAfter for shutdownapp to record want.
func waitEvent(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(lostAfter)
	for !slices.Contains(shutdownEvents(t, false), want) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q within %v; events %q", want, lostAfter, shutdownEvents(t, false))
		}
		time.Sleep(time.Millisecond)
	}
}

// shutdownServer starts shutdownapp with one worker and grace, and an httptest server
// in front of it. The test stops the Server itself; the cleanup stops it otherwise.
func shutdownServer(t *testing.T, grace time.Duration) (*asgi.Server, *httptest.Server) {
	t.Helper()
	shutdownEvents(t, true)
	s, err := asgi.New("shutdownapp:app", asgi.Options{Workers: 1, LoopThread: loopThreadMode(), ShutdownGrace: grace})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
		defer cancel()
		s.Shutdown(ctx)
		// A test that failed may leave its application waiting: let it go, and stop the
		// worker before the next test, which shares shutdownapp's events and state.
		shutdownSet(t, `go=True, accept=True`)
		select {
		case <-asyncClose(s):
		case <-time.After(lostAfter):
			t.Errorf("the cleanup's Close did not return within %v: an application still runs", lostAfter)
		}
	})
	t.Cleanup(ts.Close)
	return s, ts
}

// openWS dials path and makes sure the application runs it (an echo).
func openWS(t *testing.T, ctx context.Context, ts *httptest.Server, path string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctx, wsURL(ts, path), nil)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	t.Cleanup(func() { c.CloseNow() })
	if err := c.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if _, data, err := c.Read(ctx); err != nil || string(data) != "hi" {
		t.Fatalf("%s: echo %q %v", path, data, err)
	}
	return c
}

// wantClose reads from c until it ends, and checks that the server closed it with 1012
// (Service Restart).
//
// The tests call it only once the application has received websocket.disconnect
// (waitEvent): a client that reads answers the server's close frame, and Go's reader
// then reports that close (code 1012, the client's echo) to the application on its
// own, so a test that read first could not tell whether Shutdown delivered the disconnect.
// A client that does not read sends nothing, and Go's reader reports nothing before
// coder/websocket's close handshake gives up on it (5 s), and then not 1012.
func wantClose(t *testing.T, ctx context.Context, c *websocket.Conn, what string) {
	t.Helper()
	_, _, err := c.Read(ctx)
	if ctx.Err() != nil {
		t.Fatalf("%s: not closed within %v (%v)", what, lostAfter, err)
	}
	if code := websocket.CloseStatus(err); code != websocket.StatusServiceRestart {
		t.Errorf("%s: closed with %v (%v); want 1012 (Service Restart)", what, code, err)
	}
}

// stopResult is what a Shutdown or Close returned, and how long it took.
type stopResult struct {
	what string
	err  error
	took time.Duration
}

// async runs stop (named what) on a goroutine; the channel gets its result.
func async(what string, stop func() error) <-chan stopResult {
	ch := make(chan stopResult, 1)
	start := time.Now()
	go func() {
		err := stop()
		ch <- stopResult{what, err, time.Since(start)}
	}()
	return ch
}

// asyncShutdown runs s.Shutdown(ctx) on a goroutine.
func asyncShutdown(ctx context.Context, s *asgi.Server) <-chan stopResult {
	return async("Shutdown", func() error { return s.Shutdown(ctx) })
}

// asyncClose runs s.Close() on a goroutine.
func asyncClose(s *asgi.Server) <-chan stopResult { return async("Close", s.Close) }

// waitClose waits up to limit for a Shutdown's or Close's result.
func waitClose(t *testing.T, ch <-chan stopResult, limit time.Duration, why string) stopResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(limit):
		t.Fatalf("the stop did not return within %v: %s", limit, why)
	}
	panic("unreachable")
}

// wantNil checks that a stop returned nil.
func wantNil(t *testing.T, r stopResult) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("%s: %v after %v; want nil", r.what, r.err, r.took)
	}
}

// matching returns the lines of log that contain any of bad.
func matching(log []string, bad ...string) []string {
	var out []string
	for _, l := range log {
		for _, b := range bad {
			if strings.Contains(l, b) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// TestShutdownPoliteWebSocket: Shutdown closes an open WebSocket with 1012 and delivers
// websocket.disconnect (code 1012) to its application, which returns on its own within
// the grace, as under uvicorn's shutdown: nothing is cancelled or logged as an error, the
// lifespan shutdown runs after the application returned, and Shutdown returns without
// waiting for the grace to end. An HTTP request running at Shutdown is let finish (200)
// within the grace too.
func TestShutdownPoliteWebSocket(t *testing.T) {
	const grace = lostAfter
	log := shutdownLog(t)
	s, ts := shutdownServer(t, grace)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c := openWS(t, ctx, ts, "/polite")

	type reply struct {
		status int
		body   string
		err    error
	}
	got := make(chan reply, 1)
	go func() {
		resp, err := ts.Client().Get(ts.URL + "/sleep?0.3")
		if err != nil {
			got <- reply{err: err}
			return
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		got <- reply{resp.StatusCode, string(b), err}
	}()
	deadline := time.Now().Add(lostAfter)
	for asgi.Requests(s) < 2 { // the WebSocket and the HTTP request
		if time.Now().After(deadline) {
			t.Fatalf("the HTTP request did not reach the server within %v", lostAfter)
		}
		time.Sleep(time.Millisecond)
	}

	closed := asyncShutdown(context.Background(), s)
	waitEvent(t, "polite disconnect 1012")
	wantClose(t, ctx, c, "/polite")
	r := waitClose(t, closed, grace+lostAfter, "the grace was not bounded")
	if r.err != nil {
		t.Fatalf("Shutdown: %v", r.err)
	}
	if r.took >= grace {
		t.Errorf("Shutdown took %v, the whole grace (%v): it waited for tasks that had returned", r.took, grace)
	}
	if h := <-got; h.err != nil || h.status != http.StatusOK || h.body != "slept" {
		t.Errorf("the HTTP request running at Shutdown: %d %q %v; want 200 \"slept\" (let finish within the grace)", h.status, h.body, h.err)
	}
	ev := shutdownEvents(t, false)
	want := []string{"polite disconnect 1012", "polite returned"}
	if i := slices.Index(ev, want[0]); i < 0 || !slices.Contains(ev[i:], want[1]) {
		t.Errorf("events %q; want %q in order: the application must receive websocket.disconnect (1012) and return on its own", ev, want)
	}
	if !slices.Contains(ev, "http slept") {
		t.Errorf("events %q; want \"http slept\"", ev)
	}
	if len(ev) == 0 || ev[len(ev)-1] != "lifespan.shutdown" {
		t.Errorf("events %q; want the lifespan shutdown last, after the tasks returned", ev)
	}
	if bad := matching(log(), "Exception in ASGI application", "Cancel ", "cancelled"); len(bad) > 0 {
		t.Errorf("logged %q; a task that returns within the grace is not cancelled", bad)
	}
	if bad := matching(ev, "cancelled"); len(bad) > 0 {
		t.Errorf("events %q: cancelled within the grace", bad)
	}
}

// TestShutdownRudeWebSocket: an application that ignores websocket.disconnect is
// cancelled once the grace ends (uvicorn's "Cancel 1 running task(s), timeout graceful
// shutdown exceeded"), then the lifespan shutdown runs; the client saw 1012 when Shutdown
// began, and Shutdown is held for the grace, not longer.
func TestShutdownRudeWebSocket(t *testing.T) {
	const grace = 300 * time.Millisecond
	log := shutdownLog(t)
	s, ts := shutdownServer(t, grace)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c := openWS(t, ctx, ts, "/rude")

	closed := asyncShutdown(context.Background(), s)
	waitEvent(t, "rude disconnect 1012")
	wantClose(t, ctx, c, "/rude")
	r := waitClose(t, closed, grace+lostAfter, "the grace was not bounded")
	if r.err != nil {
		t.Fatalf("Shutdown: %v", r.err)
	}
	if r.took < grace {
		t.Errorf("Shutdown took %v, less than the grace (%v): the task was not given it", r.took, grace)
	}
	ev := shutdownEvents(t, false)
	want := []string{"rude disconnect 1012", "rude cancelled", "lifespan.shutdown"}
	if !slices.Equal(ev, want) {
		t.Errorf("events %q; want %q", ev, want)
	}
	lg := log()
	if len(matching(lg, "Cancel 1 running task(s), timeout graceful shutdown exceeded")) != 1 {
		t.Errorf("logged %q; want the grace's end logged once", lg)
	}
	if len(matching(lg, "Exception in ASGI application")) != 1 {
		t.Errorf("logged %q; want the cancelled task logged once, as uvicorn does", lg)
	}
}

// TestShutdownCutByContext: with no limit on the grace (the default), a task that never
// returns holds Shutdown until its ctx ends; Shutdown then returns ctx.Err() and the
// grace is cut: the task is cancelled, the lifespan shutdown runs and the worker stops,
// without another Shutdown.
func TestShutdownCutByContext(t *testing.T) {
	before := workerThreads(t)
	s, ts := shutdownServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c := openWS(t, ctx, ts, "/rude")
	if workerThreads(t) != before+1 {
		t.Fatalf("worker threads: %d, want %d", workerThreads(t), before+1)
	}

	const limit = 300 * time.Millisecond
	cctx, ccancel := context.WithTimeout(context.Background(), limit)
	defer ccancel()
	closed := asyncShutdown(cctx, s)
	waitEvent(t, "rude disconnect 1012")
	wantClose(t, ctx, c, "/rude")
	r := waitClose(t, closed, limit+lostAfter, "its ctx ended")
	if !errors.Is(r.err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown: %v after %v; want context.DeadlineExceeded", r.err, r.took)
	}
	// Windows reads its monotonic clock from the interrupt time, which moves a tick at a
	// time (up to 15.6 ms): a wait that ended at the deadline can measure a little short.
	if slack := 16 * time.Millisecond; r.took < limit-slack {
		t.Errorf("Shutdown returned after %v, before its ctx ended (%v)", r.took, limit)
	}
	waitEvent(t, "rude cancelled") // the cut: not left to wait forever
	waitEvent(t, "lifespan.shutdown")
	deadline := time.Now().Add(lostAfter)
	for workerThreads(t) != before {
		if time.Now().After(deadline) {
			t.Fatalf("the worker thread is still running %v after the cut", lostAfter)
		}
		time.Sleep(time.Millisecond)
	}
	ev := shutdownEvents(t, false)
	if want := []string{"rude disconnect 1012", "rude cancelled", "lifespan.shutdown"}; !slices.Equal(ev, want) {
		t.Errorf("events %q; want %q", ev, want)
	}
}

// handshake is what a WebSocket dial got: the connection, or the status and body of the
// answer that refused it.
type handshake struct {
	c      *websocket.Conn
	status int
	body   string
	err    error
}

// dialAsync dials path on a goroutine; the channel gets what the handshake got.
func dialAsync(ctx context.Context, ts *httptest.Server, path string) <-chan handshake {
	ch := make(chan handshake, 1)
	go func() {
		c, resp, err := websocket.Dial(ctx, wsURL(ts, path), nil)
		h := handshake{c: c, err: err}
		if c == nil && resp != nil {
			h.status = resp.StatusCode
			if resp.Body != nil {
				b, _ := io.ReadAll(resp.Body) // coder/websocket read it already
				h.body = string(b)
			}
		}
		ch <- h
	}()
	return ch
}

// want500 waits up to limit for a handshake's answer, and checks that it is uvicorn's
// 500 for a handshake still waiting for its accept when the stop begins.
func want500(t *testing.T, ch <-chan handshake, limit time.Duration, what string) {
	t.Helper()
	select {
	case h := <-ch:
		if h.c != nil {
			h.c.CloseNow()
			t.Fatalf("%s was accepted; want 500 (the stop answers a handshake not accepted yet)", what)
		}
		if h.status != http.StatusInternalServerError || h.body != "Internal Server Error" {
			t.Fatalf("%s: status %d, body %q (%v); want 500 \"Internal Server Error\"", what, h.status, h.body, h.err)
		}
	case <-time.After(limit):
		t.Fatalf("%s got no answer within %v; want a 500 at once", what, limit)
	}
}

// wantLateAccept checks what shutdownapp recorded for name, a WebSocket whose handshake
// the stop answered 500: its websocket.accept raised ClientDisconnected and receive
// returned websocket.disconnect (1006), as under uvicorn, and the send that followed
// raised ClientDisconnected again (the application let it through: logged nowhere,
// as uvicorn's run_asgi takes it).
func wantLateAccept(t *testing.T, name string) {
	t.Helper()
	waitEvent(t, name+" websocket.disconnect 1006")
	ev := shutdownEvents(t, false)
	want := []string{name + " accept: ClientDisconnected", name + " websocket.disconnect 1006"}
	if i := slices.Index(ev, want[0]); i < 0 || !slices.Contains(ev[i:], want[1]) {
		t.Errorf("events %q; want %q in order", ev, want)
	}
	if slices.Contains(ev, name+" sent after the 500") {
		t.Errorf("events %q: a send after the 500 did not raise ClientDisconnected", ev)
	}
}

// TestShutdownLateAccept: a handshake that reaches the worker during the grace (it was
// past the shutdown check, held at its post until the grace had begun) is answered 500
// at once, as uvicorn's shutdown answers one not accepted yet; stock accepts none
// during the grace (it closes its listeners and shuts every connection down first). The
// application's accept raises ClientDisconnected and receive returns
// websocket.disconnect (1006); the ClientDisconnected it lets through is not logged.
// Shutdown waits for /stubborn, which returns once told to.
func TestShutdownLateAccept(t *testing.T) {
	log := shutdownLog(t)
	s, ts := shutdownServer(t, 0)
	hold := asgi.HoldPass(s, false) // the first request: the late handshake
	t.Cleanup(hold.Release)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	late := dialAsync(ctx, ts, "/late")
	select {
	case <-hold.Held:
	case <-time.After(lostAfter):
		t.Fatalf("the late handshake was not held within %v", lostAfter)
	}
	c := openWS(t, ctx, ts, "/stubborn")

	closed := asyncShutdown(context.Background(), s)
	waitEvent(t, "stubborn disconnect 1012")
	wantClose(t, ctx, c, "/stubborn")
	hold.Release()
	want500(t, late, lostAfter, "the handshake that reached the worker during the grace")
	wantLateAccept(t, "late")
	stillWaiting(t, closed, 50*time.Millisecond, "while /stubborn still ran")
	shutdownSet(t, `go=True`)
	wantNil(t, waitClose(t, closed, lostAfter, "/stubborn returned"))
	ev := shutdownEvents(t, false)
	if !slices.Contains(ev, "stubborn returned") {
		t.Errorf("events %q; want \"stubborn returned\"", ev)
	}
	if bad := matching(ev, "cancelled"); len(bad) > 0 {
		t.Errorf("events %q: cancelled within the grace", bad)
	}
	if bad := matching(log(), "Exception in ASGI application"); len(bad) > 0 {
		t.Errorf("logged %q; the ClientDisconnected the application let through is not an error", bad)
	}
}

// TestShutdownConnectingWebSocket: a handshake still waiting for its accept when Shutdown
// begins is answered 500 at once, as uvicorn's shutdown does (its WebSocket protocols'
// shutdown), not when the application acts; Shutdown then waits for its task (no limit
// on the grace). The application's accept, once it comes, raises ClientDisconnected and
// receive returns websocket.disconnect (1006); it returns (the ClientDisconnected it lets
// through is not logged), and the lifespan shutdown runs last.
func TestShutdownConnectingWebSocket(t *testing.T) {
	log := shutdownLog(t)
	s, ts := shutdownServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	late := dialAsync(ctx, ts, "/slowaccept")
	waitEvent(t, "slowaccept connect")

	closed := asyncShutdown(context.Background(), s)
	want500(t, late, lostAfter, "the handshake CONNECTING at Shutdown")
	stillWaiting(t, closed, 100*time.Millisecond, "while the application still ran")
	if ev := shutdownEvents(t, false); !slices.Equal(ev, []string{"slowaccept connect"}) {
		t.Fatalf("events %q before the application accepted; want only its connect", ev)
	}
	shutdownSet(t, `accept=True`)
	wantLateAccept(t, "slowaccept")
	wantNil(t, waitClose(t, closed, lostAfter, "the application returned"))
	ev := shutdownEvents(t, false)
	if len(ev) == 0 || ev[len(ev)-1] != "lifespan.shutdown" {
		t.Errorf("events %q; want the lifespan shutdown last", ev)
	}
	if bad := matching(ev, "cancelled"); len(bad) > 0 {
		t.Errorf("events %q: cancelled with no limit on the grace", bad)
	}
	if bad := matching(log(), "Exception in ASGI application"); len(bad) > 0 {
		t.Errorf("logged %q; the ClientDisconnected the application let through is not an error", bad)
	}
}

// TestCloseConnectingWebSocket: Close with no Shutdown answers a handshake still waiting
// for its accept 500 at once too (Close shuts the WebSockets down as Shutdown does), not
// when its task ends: /slowaccept ignores asyncio.run's cancellation until it is told to
// accept, and the client has its 500 meanwhile. Its accept then raises
// ClientDisconnected, and Close returns nil once it has returned, with no lifespan
// shutdown.
func TestCloseConnectingWebSocket(t *testing.T) {
	s, ts := shutdownServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	late := dialAsync(ctx, ts, "/slowaccept")
	waitEvent(t, "slowaccept connect")

	closed := asyncClose(s)
	want500(t, late, lostAfter, "the handshake CONNECTING at Close")
	waitEvent(t, "slowaccept cancelled") // asyncio.run's, ignored
	stillWaiting(t, closed, 50*time.Millisecond, "while the application ignored its cancellation")
	shutdownSet(t, `accept=True`)
	wantLateAccept(t, "slowaccept")
	wantNil(t, waitClose(t, closed, lostAfter, "the application returned"))
	if ev := shutdownEvents(t, false); slices.Contains(ev, "lifespan.shutdown") {
		t.Errorf("events %q: the lifespan shutdown ran; Close skips it", ev)
	}
}

// shutdownSet sets shutdownapp's state (a Python expression for each key).
func shutdownSet(t *testing.T, kv string) {
	t.Helper()
	if err := py.Do(func() error { return py.Exec("import shutdownapp\nshutdownapp.state.update(" + kv + ")") }); err != nil {
		t.Fatal(err)
	}
}

// startSleep sends GET /sleep?s and waits until the server has registered it (want
// requests in all) and the application has begun it; the channel gets the status and
// body. Registered is not begun: with Options.LoopThread the request reaches the loop
// later, and a stop that began in between would not count its task yet.
func startSleep(t *testing.T, s *asgi.Server, ts *httptest.Server, secs string, want int) <-chan string {
	t.Helper()
	began := httpStarted(t)
	got := make(chan string, 1)
	go func() {
		resp, err := ts.Client().Get(ts.URL + "/sleep?" + secs)
		if err != nil {
			got <- err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got <- fmt.Sprintf("%d %s", resp.StatusCode, b)
	}()
	deadline := time.Now().Add(lostAfter)
	for asgi.Requests(s) < want {
		if time.Now().After(deadline) {
			t.Fatalf("the HTTP request did not reach the server within %v", lostAfter)
		}
		time.Sleep(time.Millisecond)
	}
	for httpStarted(t) == began {
		if time.Now().After(deadline) {
			t.Fatalf("the application did not begin the HTTP request within %v; events %q", lostAfter, shutdownEvents(t, false))
		}
		time.Sleep(time.Millisecond)
	}
	return got
}

// httpStarted is how many HTTP requests the application has begun.
func httpStarted(t *testing.T) int {
	t.Helper()
	n := 0
	for _, e := range shutdownEvents(t, false) {
		if e == "http started" {
			n++
		}
	}
	return n
}

// stillWaiting checks that the stop has not returned within d.
func stillWaiting(t *testing.T, closed <-chan stopResult, d time.Duration, why string) {
	t.Helper()
	select {
	case r := <-closed:
		t.Fatalf("%s returned (%v after %v) %s", r.what, r.err, r.took, why)
	case <-time.After(d):
	}
}

// waitThreads waits up to lostAfter for the asgi worker threads to be back to n.
func waitThreads(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(lostAfter)
	for workerThreads(t) != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d asgi worker threads %v later; want %d", workerThreads(t), lostAfter, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// threadsNow checks, at once, that the asgi worker threads are back to n: a stop that
// returned must have waited for them.
func threadsNow(t *testing.T, n int, what string) {
	t.Helper()
	if got := workerThreads(t); got != n {
		t.Fatalf("%d asgi worker threads when %s returned; want %d: it returned before they exited", got, what, n)
	}
}

// promptly runs stop and fails unless it returns nil within a second: a stop of a
// server already stopped is a no-op.
func promptly(t *testing.T, what string, stop func() error) {
	t.Helper()
	r := waitClose(t, async(what, stop), time.Second, what+" of a stopped server waits")
	wantNil(t, r)
}

// TestCloseDuringShutdown: Close during a Shutdown with no limit on the grace, as
// uvicorn's second Ctrl+C, ends the wait at once. The WebSocket (its client saw 1012 when
// Shutdown began) and the HTTP request still running are cancelled as the worker stops
// (500 for the request), with no "Cancel N" line (no grace ran out) and no lifespan
// shutdown. Close and the Shutdown both return nil, once the worker's thread has exited;
// Close again returns nil at once.
func TestCloseDuringShutdown(t *testing.T) {
	threads := workerThreads(t)
	log := shutdownLog(t)
	s, ts := shutdownServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c := openWS(t, ctx, ts, "/rude")
	slept := startSleep(t, s, ts, "30", 2)

	shut := asyncShutdown(context.Background(), s)
	waitEvent(t, "rude disconnect 1012")
	wantClose(t, ctx, c, "/rude")
	stillWaiting(t, shut, 200*time.Millisecond, "before Close, with no limit on the grace")
	r := waitClose(t, asyncClose(s), lostAfter, "Close did not force the Shutdown")
	wantNil(t, r)
	threadsNow(t, threads, "Close")
	t.Logf("Close returned after %v", r.took)
	wantNil(t, waitClose(t, shut, lostAfter, "Close did not end the Shutdown"))
	promptly(t, "Close", s.Close)
	if got := <-slept; got != "500 Internal Server Error" {
		t.Errorf("the HTTP request running at Close: %q; want 500 (cancelled)", got)
	}
	ev := shutdownEvents(t, false)
	for _, want := range []string{"rude cancelled", "http cancelled"} {
		if !slices.Contains(ev, want) {
			t.Errorf("events %q; want %q", ev, want)
		}
	}
	if slices.Contains(ev, "lifespan.shutdown") {
		t.Errorf("events %q: the lifespan shutdown ran; Close skips it", ev)
	}
	lg := log()
	if bad := matching(lg, "Cancel "); len(bad) > 0 {
		t.Errorf("logged %q; Close cancels no tasks itself (asyncio.run does)", bad)
	}
	if len(matching(lg, "Waiting for 2 running task(s) to complete")) != 1 {
		t.Errorf("logged %q; want the wait logged once", lg)
	}
	if len(matching(lg, "Exception in ASGI application")) != 2 {
		t.Errorf("logged %q; want both cancelled tasks logged", lg)
	}
	if bad := matching(lg, "Exception in ASGI lifespan"); len(bad) > 0 {
		t.Errorf("logged %q; the lifespan's cancellation at Close is not an error", bad)
	}
}

// TestCloseWithoutShutdown: Close with no Shutdown stops the server at once: a rude
// WebSocket is closed with 1012 and its task cancelled, an HTTP request running is
// cancelled (500), no grace is given and no lifespan shutdown runs; Close returns nil
// once the worker's thread has exited; a request after it gets 503; Close again, and a
// Shutdown after it, return nil at once.
func TestCloseWithoutShutdown(t *testing.T) {
	threads := workerThreads(t)
	log := shutdownLog(t)
	s, ts := shutdownServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c := openWS(t, ctx, ts, "/rude")
	slept := startSleep(t, s, ts, "30", 2)

	wantNil(t, waitClose(t, asyncClose(s), lostAfter, "Close gave a grace"))
	threadsNow(t, threads, "Close")
	wantClose(t, ctx, c, "/rude")
	if got := <-slept; got != "500 Internal Server Error" {
		t.Errorf("the HTTP request running at Close: %q; want 500 (cancelled)", got)
	}
	ev := shutdownEvents(t, false)
	for _, want := range []string{"rude cancelled", "http cancelled"} {
		if !slices.Contains(ev, want) {
			t.Errorf("events %q; want %q", ev, want)
		}
	}
	if slices.Contains(ev, "lifespan.shutdown") {
		t.Errorf("events %q: the lifespan shutdown ran; Close skips it", ev)
	}
	if bad := matching(log(), "Cancel "); len(bad) > 0 {
		t.Errorf("logged %q; Close cancels no tasks itself (asyncio.run does)", bad)
	}
	resp, err := ts.Client().Get(ts.URL + "/sleep?0")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a request after Close: %d; want 503", resp.StatusCode)
	}
	promptly(t, "Close", s.Close)
	promptly(t, "Shutdown", func() error { return s.Shutdown(context.Background()) })
}

// TestCloseWhileReturning: Close while an application is returning on its own (it
// received websocket.disconnect from a Shutdown and is cleaning up) cancels it, as
// anything still running; both return nil, without the lifespan shutdown.
func TestCloseWhileReturning(t *testing.T) {
	s, ts := shutdownServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c := openWS(t, ctx, ts, "/slowpolite")
	shut := asyncShutdown(context.Background(), s)
	waitEvent(t, "slowpolite disconnect 1012")
	wantClose(t, ctx, c, "/slowpolite")
	stillWaiting(t, shut, 100*time.Millisecond, "while /slowpolite was returning")
	wantNil(t, waitClose(t, asyncClose(s), lostAfter, "Close did not force the Shutdown"))
	wantNil(t, waitClose(t, shut, lostAfter, "Close did not end the Shutdown"))
	ev := shutdownEvents(t, false)
	if want := []string{"slowpolite disconnect 1012", "slowpolite cancelled"}; !slices.Equal(ev, want) {
		t.Errorf("events %q; want %q", ev, want)
	}
}

// TestCloseAbandonsLifespanShutdown: a lifespan shutdown that never completes holds
// Shutdown, as an application task can; Close abandons it (its task is cancelled, logged
// at INFO, not as an error), and both return nil.
func TestCloseAbandonsLifespanShutdown(t *testing.T) {
	threads := workerThreads(t)
	log := shutdownLog(t)
	s, _ := shutdownServer(t, 0)
	shutdownSet(t, `hang=True`)
	shut := asyncShutdown(context.Background(), s)
	waitEvent(t, "lifespan.shutdown")
	stillWaiting(t, shut, 200*time.Millisecond, "while the lifespan shutdown hung")
	wantNil(t, waitClose(t, asyncClose(s), lostAfter, "Close did not abandon the lifespan shutdown"))
	threadsNow(t, threads, "Close")
	wantNil(t, waitClose(t, shut, lostAfter, "Close did not end the Shutdown"))
	lg := log()
	if len(matching(lg, "ASGI lifespan cancelled: forced shutdown")) != 1 || len(matching(lg, "Exception in ASGI lifespan")) != 0 {
		t.Errorf("logged %q; want the lifespan's cancellation once, at INFO", lg)
	}
}

// TestCloseAfterShutdownCut: once Shutdown's ctx ended (it returned ctx.Err(), and the
// worker goes on in the background: the task is cancelled, the lifespan shutdown runs,
// here never completing), Close still stops the worker, and returns nil once its thread
// has exited.
func TestCloseAfterShutdownCut(t *testing.T) {
	threads := workerThreads(t)
	s, ts := shutdownServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c := openWS(t, ctx, ts, "/rude")
	shutdownSet(t, `hang=True`)
	cctx, ccancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer ccancel()
	r := waitClose(t, asyncShutdown(cctx, s), lostAfter, "its ctx ended")
	if !errors.Is(r.err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown: %v; want context.DeadlineExceeded", r.err)
	}
	wantClose(t, ctx, c, "/rude")
	waitEvent(t, "rude cancelled")
	waitEvent(t, "lifespan.shutdown")
	time.Sleep(100 * time.Millisecond)
	if n := workerThreads(t); n != threads+1 {
		t.Fatalf("%d asgi worker threads with the lifespan shutdown hung; want %d", n, threads+1)
	}
	wantNil(t, waitClose(t, asyncClose(s), lostAfter, "Close did not stop the worker Shutdown left"))
	threadsNow(t, threads, "Close")
	promptly(t, "Close", s.Close)
}

// TestCloseAfterShutdown: Close after a Shutdown that returned nil (defer srv.Close()
// next to an explicit Shutdown) is a no-op: it returns nil at once, and so do a second
// Close and a second Shutdown. The Shutdown ran the lifespan shutdown.
func TestCloseAfterShutdown(t *testing.T) {
	threads := workerThreads(t)
	s, _ := shutdownServer(t, 0)
	wantNil(t, waitClose(t, asyncShutdown(context.Background(), s), lostAfter, "nothing ran"))
	threadsNow(t, threads, "Shutdown")
	promptly(t, "Close", s.Close)
	promptly(t, "Close", s.Close)
	promptly(t, "Shutdown", func() error { return s.Shutdown(context.Background()) })
	if ev := shutdownEvents(t, false); !slices.Equal(ev, []string{"lifespan.shutdown"}) {
		t.Errorf("events %q; want the lifespan shutdown once", ev)
	}
}

// TestCloseTwice: two Closes at once during a Shutdown, and a third after them: each
// returns nil, and only once the worker's thread has exited.
func TestCloseTwice(t *testing.T) {
	threads := workerThreads(t)
	s, ts := shutdownServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
	defer cancel()
	c := openWS(t, ctx, ts, "/rude")
	shut := asyncShutdown(context.Background(), s)
	waitEvent(t, "rude disconnect 1012")
	wantClose(t, ctx, c, "/rude")
	first, second := asyncClose(s), asyncClose(s)
	for _, ch := range []<-chan stopResult{first, second} {
		wantNil(t, waitClose(t, ch, lostAfter, "Close did not force the Shutdown"))
		threadsNow(t, threads, "a Close")
	}
	wantNil(t, waitClose(t, shut, lostAfter, "Close did not end the Shutdown"))
	promptly(t, "Close", s.Close)
}

package asgi_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/moriyoshi/pythago/asgi"
	"github.com/moriyoshi/pythago/py"
)

// sseapp serves the tests of what streaming responses need: send() raising
// ClientDisconnected once the client left (and what is logged then), Options.StopHook,
// and Options.HeadFlush. Steps are appended to events; log collects what the
// "pythago.asgi" logger says while a test has installed capture (sseLog), each record
// with the name of its exception's type.
//
// HTTP routes, ?name=N names the request in events and state:
//
//   - /raw streams an event every 10 ms until send() raises, and lets that through;
//   - /starlette is /raw inside Starlette's StreamingResponse translation (except
//     OSError: raise ClientDisconnect()), and /fromnone the same "from None";
//   - /handler raises ValueError while handling that translation;
//   - /unrelated catches ClientDisconnected, then raises KeyError outside the handler;
//   - /group translates in a TaskGroup child (an ExceptionGroup of ClientDisconnect),
//     and /mixed raises a group of that and a sibling's ValueError raised once the
//     client left;
//   - /drain sends 64 KiB chunks until send() raises, recording which send raised and
//     the index of the one in flight (state[N+"_inflight"]);
//   - /until-exit streams until state["exit"], then completes;
//   - /delayed?d=s[&pre=p] (sleeps p first,) starts, sleeps s, and sends one body; /now starts and sends one body
//     without a content-length, at once; /badhead?d=s starts with an invalid header
//     value, sleeps s, then sends a body; /failhead?d=s starts, sleeps s, raises;
//   - /trailers?d=s starts with trailers, sleeps s, sends a body and trailers;
//   - /file?path=&cl=1&d=s starts (with the file's content-length if cl), sleeps s, and
//     pathsends the file;
//   - /over?name=N[&first=1] starts (and, with first, sends a body), sets
//     state[N+"_started"], then blocks its loop (time.sleep, no await) until
//     state[N+"_go"], and sends a body, recording whether that raised or returned.
//
// The WebSocket route accepts, and records the websocket.disconnect it receives; at
// /ws-over it sets state["ws_started"], blocks its loop until state["ws_go"] as /over
// does, and sends a message, recording whether that raised or returned. The
// hooks (Options.StopHook) record their calls: hook, ahook (awaits state["hook_sleep"]
// seconds), badhook (raises), abadhook (raises after awaiting).
const sseapp = `
import asyncio, logging, threading, time
from urllib.parse import parse_qs
from pythago_asgi import ClientDisconnected

events = []
state = {}
log = []
tasks = {}

class Capture(logging.Handler):
    def emit(self, record):
        exc = record.exc_info[0].__name__ if record.exc_info else "-"
        log.append("%s | %s" % (record.getMessage(), exc))

capture = Capture()

class ClientDisconnect(Exception):  # as starlette.requests.ClientDisconnect
    pass

EVENT = {"type": "http.response.start", "status": 200,
         "headers": [(b"content-type", b"text/event-stream")]}
CHUNK = b"x" * 65536

async def stream(send, name, until_exit=False):
    await send(EVENT)
    i = 0
    try:
        while not (until_exit and state.get("exit")):
            i += 1
            state[name] = i
            await send({"type": "http.response.body", "body": b"data: %d\n\n" % i, "more_body": True})
            await asyncio.sleep(0.01)
    except BaseException as e:
        events.append("%s raised %s at %d" % (name, type(e).__name__, i))
        raise
    await send({"type": "http.response.body", "body": b""})
    events.append(name + " returned")

async def starlette_like(send, name):
    try:
        await stream(send, name)
    except OSError:
        raise ClientDisconnect()

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                await send({"type": "lifespan.startup.complete"})
            else:
                events.append("lifespan.shutdown")
                await send({"type": "lifespan.shutdown.complete"})
                return
    if scope["type"] == "websocket":
        await receive()
        await send({"type": "websocket.accept"})
        if scope["path"] == "/ws-over":
            await block_then(lambda: send({"type": "websocket.send", "text": "late"}), "ws")
            return
        m = await receive()
        events.append("ws %s %s" % (m["type"], m.get("code")))
        return
    q = {k: v[0] for k, v in parse_qs(scope["query_string"].decode()).items()}
    name = q.get("name", "x")
    tasks[name] = asyncio.current_task()
    path = scope["path"]
    d = float(q.get("d", "0"))
    if path == "/raw":
        await stream(send, name)
    elif path == "/starlette":
        await starlette_like(send, name)
    elif path == "/fromnone":
        try:
            await stream(send, name)
        except OSError:
            raise ClientDisconnect() from None
    elif path == "/handler":
        try:
            await starlette_like(send, name)
        except ClientDisconnect:
            raise ValueError("cleanup failed")
    elif path == "/unrelated":
        try:
            await stream(send, name)
        except ClientDisconnected:
            pass
        raise KeyError("after the disconnect")
    elif path == "/group":
        async with asyncio.TaskGroup() as tg:
            tg.create_task(starlette_like(send, name))
    elif path == "/mixed":
        async def sibling():
            while not state.get(name + "_gone"):
                await asyncio.sleep(0.005)
            raise ValueError("sibling failed")
        async def child():
            try:
                await starlette_like(send, name)
            finally:
                state[name + "_gone"] = True
        raise ExceptionGroup("mixed", await asyncio.gather(child(), sibling(), return_exceptions=True))
    elif path == "/drain":
        await send(EVENT)
        i = 0
        while True:
            i += 1
            # _since before _inflight: a waiting check on another thread (in parallel on
            # 3.14t) reads _since once it sees _inflight set.
            state[name + "_since"] = time.monotonic()
            state[name + "_inflight"] = i
            try:
                await send({"type": "http.response.body", "body": CHUNK, "more_body": True})
            except BaseException as e:
                events.append("%s raised %s at %d" % (name, type(e).__name__, i))
                raise
            state[name + "_inflight"] = 0
    elif path == "/over":
        await asyncio.sleep(0.001)  # on the loop thread, also inline: ServeHTTP goes on
        await send(EVENT)
        if "first" in q:
            await send({"type": "http.response.body", "body": b"data: 1\n\n", "more_body": True})
        await block_then(lambda: send({"type": "http.response.body", "body": b"data: 2\n\n",
                                       "more_body": True}), name)
    elif path == "/until-exit":
        await stream(send, name, until_exit=True)
    elif path == "/delayed":
        if "pre" in q:  # start on the loop thread, also inline
            await asyncio.sleep(float(q["pre"]))
        await send(EVENT)
        await asyncio.sleep(d)
        await send({"type": "http.response.body", "body": b"late"})
    elif path == "/now":
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"at once"})
    elif path == "/badhead":
        await send({"type": "http.response.start", "status": 200, "headers": [(b"x-bad", b"a\nb")]})
        await asyncio.sleep(d)
        try:
            await send({"type": "http.response.body", "body": b"never"})
        except Exception as e:
            events.append("%s body raised %s" % (name, type(e).__name__))
            raise
    elif path == "/failhead":
        await send(EVENT)
        await asyncio.sleep(d)
        raise ValueError("failed after start")
    elif path == "/trailers":
        await send({"type": "http.response.start", "status": 200, "trailers": True,
                    "headers": [(b"content-type", b"text/plain")]})
        await asyncio.sleep(d)
        await send({"type": "http.response.body", "body": b"with trailers"})
        await send({"type": "http.response.trailers", "headers": [(b"x-check", b"ok")]})
    elif path == "/file":
        import os
        p = q["path"]
        headers = [(b"content-type", b"application/octet-stream")]
        if "cl" in q:
            headers.append((b"content-length", q["cl"].encode()))
        await send({"type": "http.response.start", "status": 200, "headers": headers})
        await asyncio.sleep(d)
        await send({"type": "http.response.pathsend", "path": p})
    else:
        await send({"type": "http.response.start", "status": 404, "headers": []})
        await send({"type": "http.response.body", "body": b""})

async def block_then(send_late, name):
    # Blocks the loop thread, which delivers nothing meanwhile, as an application whose
    # sends never wait would (bounded, should the test fail to say go).
    state[name + "_started"] = True
    deadline = time.monotonic() + 30
    while not state.get(name + "_go") and time.monotonic() < deadline:
        time.sleep(0.002)
    try:
        await send_late()
    except BaseException as e:
        events.append("%s raised %s" % (name, type(e).__name__))
        raise
    events.append(name + " returned")

def _record(what):
    events.append("%s %d" % (what, threading.get_ident()))

def hook():
    _record("hook")
    state["exit"] = True

async def ahook():
    _record("ahook start")
    try:
        await asyncio.sleep(state.get("hook_sleep", 0.1))
    except asyncio.CancelledError:
        events.append("ahook cancelled")
        raise
    events.append("ahook done")
    state["exit"] = True

def badhook():
    _record("badhook")
    state["exit"] = True
    raise ValueError("hook failed")

async def abadhook():
    await asyncio.sleep(0.01)
    events.append("abadhook raising")
    state["exit"] = True
    raise ValueError("hook failed late")
`

// ssePy runs code (statements) in sseapp's namespace, or, with eval, evaluates an
// expression there, and returns its str().
func ssePy(t *testing.T, code string, eval bool) string {
	t.Helper()
	var out string
	err := py.Do(func() error {
		if !eval {
			return py.Exec("from sseapp import *\nimport sseapp\n" + code)
		}
		r, err := py.Eval(`str(__import__("sseapp").__dict__["_ev"](` + strconv.Quote(code) + `))`)
		if err != nil {
			return err
		}
		defer r.Close()
		out, err = r.GoString()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// sseEval evaluates expr in sseapp's namespace.
func sseEval(t *testing.T, expr string) string { return ssePy(t, expr, true) }

// sseReset clears sseapp's events, state, log and tasks, and installs the evaluator.
func sseReset(t *testing.T) {
	t.Helper()
	ssePy(t, `sseapp._ev = lambda e: eval(e, sseapp.__dict__)
events.clear(); state.clear(); log.clear(); tasks.clear()`, false)
}

func sseEvents(t *testing.T) []string {
	t.Helper()
	s := sseEval(t, `"\n".join(events)`)
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// sseLog installs sseapp's capture on the "pythago.asgi" logger (INFO and up) for the
// rest of the test, and returns what it captured so far.
func sseLog(t *testing.T) func() []string {
	t.Helper()
	ssePy(t, `import logging
_l = logging.getLogger('pythago.asgi')
sseapp.level = _l.level
_l.setLevel(logging.INFO)
_l.addHandler(capture)`, false)
	t.Cleanup(func() {
		ssePy(t, `import logging
_l = logging.getLogger('pythago.asgi')
_l.removeHandler(capture)
_l.setLevel(sseapp.level)`, false)
	})
	return func() []string {
		s := sseEval(t, `"\n".join(log)`)
		if s == "" {
			return nil
		}
		return strings.Split(s, "\n")
	}
}

// sseWait waits up to lostAfter for cond (a Python expression) to be true.
func sseWait(t *testing.T, cond, what string) {
	t.Helper()
	deadline := time.Now().Add(lostAfter)
	for sseEval(t, cond) != "True" {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v (%s); events %q", what, lostAfter, cond, sseEvents(t))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// sseServer starts sseapp with opts (one worker, unless set) behind an httptest server,
// stopped (Close) at the cleanup unless the test stopped it.
func sseServer(t *testing.T, opts asgi.Options) (*asgi.Server, *httptest.Server) {
	t.Helper()
	sseReset(t)
	if opts.Workers == 0 {
		opts.Workers = 1
	}
	s, err := asgi.New("sseapp:app", opts)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(func() {
		ssePy(t, `state["exit"] = True`, false)
		ts.Close()
		select {
		case <-asyncClose(s):
		case <-time.After(lostAfter):
			t.Errorf("the cleanup's Close did not return within %v", lostAfter)
		}
	})
	return s, ts
}

// readEvents opens url and reads n SSE events, then closes the connection.
func readEvents(t *testing.T, url string, n int) {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{}}
	defer c.CloseIdleConnections()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(resp.Body)
	for got := 0; got < n; {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("after %d events: %v", got, err)
		}
		if strings.HasPrefix(line, "data: ") {
			got++
		}
	}
	resp.Body.Close() // before the end: the connection closes
}

// TestSendAfterDisconnect: once the client leaves a stream, the next send() raises
// ClientDisconnected (ASGI 2.4), so the stream stops, and what that caused is not
// logged: ClientDisconnected itself, a translation raised in direct response to it
// (Starlette's ClientDisconnect, also "from None"), and an exception group of such. A
// genuine error is logged: one raised while the translation is handled, one raised
// after ClientDisconnected was caught, and a group with one.
func TestSendAfterDisconnect(t *testing.T) {
	for _, lt := range []bool{false, true} {
		t.Run(fmt.Sprintf("LoopThread=%v", lt), func(t *testing.T) {
			_, ts := sseServer(t, asgi.Options{LoopThread: lt})
			log := sseLog(t)
			for _, c := range []struct {
				route, raised, logged string // logged: the exception type logged, or ""
			}{
				{"raw", "ClientDisconnected", ""},
				{"starlette", "ClientDisconnected", ""},
				{"fromnone", "ClientDisconnected", ""},
				{"group", "ClientDisconnected", ""},
				{"handler", "ClientDisconnected", "ValueError"},
				{"unrelated", "ClientDisconnected", "KeyError"},
				{"mixed", "ClientDisconnected", "ExceptionGroup"},
			} {
				before := len(log())
				name := c.route
				readEvents(t, ts.URL+"/"+c.route+"?name="+name, 3)
				sseWait(t, `"`+name+`" in tasks and tasks["`+name+`"].done()`, c.route+"'s task")
				ev := sseEvents(t)
				var raised string
				for _, e := range ev {
					if strings.HasPrefix(e, name+" raised ") {
						raised = e
					}
				}
				if !strings.HasPrefix(raised, name+" raised "+c.raised+" at ") {
					t.Errorf("%s: send() after the disconnect: %q; want %s (events %q)", c.route, raised, c.raised, ev)
				}
				// The stream stopped at the first send after the client left: a few
				// events were in flight (10 ms apart), not seconds' worth.
				if n, _ := strconv.Atoi(raised[strings.LastIndex(raised, " ")+1:]); n > 100 {
					t.Errorf("%s: %d events sent before send() raised", c.route, n)
				}
				got := log()[before:]
				var errs []string
				for _, l := range got {
					if strings.Contains(l, "Exception in ASGI application") {
						errs = append(errs, l)
					}
				}
				switch {
				case c.logged == "" && len(errs) > 0:
					t.Errorf("%s: logged %q; what the disconnect caused is not an application error", c.route, errs)
				case c.logged != "" && (len(errs) != 1 || !strings.HasSuffix(errs[0], "| "+c.logged)):
					t.Errorf("%s: logged %q; want the application's %s", c.route, errs, c.logged)
				}
			}
		})
	}
}

// TestSendWaitingForDrainRaises: a send() waiting for the client to drain the queued
// body (past HighWater) raises ClientDisconnected when the client leaves meanwhile: the
// send in flight then is the one that raises, not the next. Except where the system
// reports the write it held back as done when the reset comes (Windows Server 2025,
// GitHub's windows-2025: the write fails only after it): that is a drain, and the send
// after it raises.
func TestSendWaitingForDrainRaises(t *testing.T) {
	for _, lt := range []bool{false, true} {
		t.Run(fmt.Sprintf("LoopThread=%v", lt), func(t *testing.T) {
			_, ts := sseServer(t, asgi.Options{LoopThread: lt})
			log := sseLog(t)
			conn, err := net.Dial("tcp", ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := io.WriteString(conn, "GET /drain?name=d HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			// Nothing is read: the socket buffers fill, and a send waits for the drain.
			sseWait(t, `state.get("d_inflight", 0) > 0 and time.monotonic() - state.get("d_since", time.monotonic()) > 0.3`,
				"a send() waiting for the client")
			inflight := sseEval(t, `state["d_inflight"]`)
			conn.(*net.TCPConn).SetLinger(0) // a reset: the server's next write fails
			conn.Close()
			sseWait(t, `tasks["d"].done()`, "the /drain task")
			want := "d raised ClientDisconnected at " + inflight
			n, _ := strconv.Atoi(inflight)
			next := fmt.Sprintf("d raised ClientDisconnected at %d", n+1)
			switch ev := sseEvents(t); {
			case slices.Contains(ev, want):
			case runtime.GOOS == "windows" && slices.Contains(ev, next):
				t.Logf("events %q: the write held back went at the reset, and the next send raised", ev)
			default:
				t.Errorf("events %q; want %q (the send waiting at the disconnect)", ev, want)
			}
			if l := matching(log(), "Exception in ASGI application"); len(l) > 0 {
				t.Errorf("logged %q", l)
			}
		})
	}
}

// TestSendAfterRequestOver: a send() that reaches Go after Go is done with the request
// (the client left) raises ClientDisconnected although the loop has not delivered the
// disconnect: an application whose sends never wait never lets the loop run, and would
// otherwise send on forever into a request that discards it (under Wine, /drain's loop
// did, and kept its task's critical section, so that tasks["d"].done() never returned).
// The late send is a body (first), the held head with its first body (respond), or a
// WebSocket message.
func TestSendAfterRequestOver(t *testing.T) {
	for _, lt := range []bool{false, true} {
		t.Run(fmt.Sprintf("LoopThread=%v", lt), func(t *testing.T) {
			s, ts := sseServer(t, asgi.Options{LoopThread: lt})
			log := sseLog(t)
			for _, route := range []string{"first", "respond", "ws"} {
				name := route
				before := len(log())
				if route == "ws" {
					ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
					c, _, err := websocket.Dial(ctx, wsURL(ts, "/ws-over"), nil)
					cancel()
					if err != nil {
						t.Fatal(err)
					}
					sseWait(t, `state.get("ws_started", False)`, "the WebSocket's accept")
					c.CloseNow() // no close frame: the connection just ends
				} else {
					conn, err := net.Dial("tcp", ts.Listener.Addr().String())
					if err != nil {
						t.Fatal(err)
					}
					target := "/over?name=" + name
					if route == "first" {
						target += "&first=1"
					}
					if _, err := io.WriteString(conn, "GET "+target+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
					sseWait(t, `state.get("`+name+`_started", False)`, route+": the response's start")
					if route == "first" { // the head and the first body reached the client
						conn.SetReadDeadline(time.Now().Add(lostAfter))
						if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
							t.Fatalf("%s: reading the response: %v", route, err)
						}
					}
					conn.(*net.TCPConn).SetLinger(0)
					conn.Close()
				}
				// Go is done with it (ServeHTTP returned) while the loop is blocked.
				for deadline := time.Now().Add(lostAfter); asgi.Requests(s) != 0; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("%s: the request still registered after %v", route, lostAfter)
					}
				}
				ssePy(t, `state["`+name+`_go"] = True`, false)
				waitSSEEvent(t, name+" r")
				ev := sseEvents(t)
				if want := name + " raised ClientDisconnected"; !slices.Contains(ev, want) {
					t.Errorf("%s: events %q; want %q", route, ev, want)
				}
				if l := matching(log()[before:], "Exception in ASGI application", "without completing"); len(l) > 0 {
					t.Errorf("%s: logged %q", route, l)
				}
			}
		})
	}
}

// waitEvents waits up to lostAfter for an event with prefix want.
func waitSSEEvent(t *testing.T, want string) string {
	t.Helper()
	deadline := time.Now().Add(lostAfter)
	for {
		for _, e := range sseEvents(t) {
			if strings.HasPrefix(e, want) {
				return e
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q within %v; events %q", want, lostAfter, sseEvents(t))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// startStream opens /until-exit and waits until it has received an event; the channel
// gets how the stream ended ("eof": completed; else the error).
func startStream(t *testing.T, ts *httptest.Server, name string) <-chan string {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{}}
	resp, err := c.Get(ts.URL + "/until-exit?name=" + name)
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(resp.Body)
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	ended := make(chan string, 1)
	go func() {
		defer resp.Body.Close()
		_, err := io.Copy(io.Discard, r)
		if err != nil {
			ended <- err.Error()
			return
		}
		ended <- "eof"
	}()
	t.Cleanup(c.CloseIdleConnections)
	return ended
}

// eventIndex is the index of the first event with prefix p, or -1.
func eventIndex(ev []string, p string) int {
	return slices.IndexFunc(ev, func(e string) bool { return strings.HasPrefix(e, p) })
}

// TestStopHook: Options.StopHook is called on each worker's loop thread once, as
// Shutdown begins, before the WebSockets are closed (1012) and before any task is
// waited for. A stream that ends when the hook says so (sse-starlette's
// AppStatus.should_exit) completes, and Shutdown returns without a grace limit; the
// lifespan shutdown follows.
func TestStopHook(t *testing.T) {
	for _, lt := range []bool{false, true} {
		t.Run(fmt.Sprintf("LoopThread=%v", lt), func(t *testing.T) {
			s, ts := sseServer(t, asgi.Options{Workers: 2, LoopThread: lt, StopHook: "sseapp:hook"})
			log := sseLog(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
			defer cancel()
			c, _, err := websocket.Dial(ctx, wsURL(ts, "/ws"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			ended := startStream(t, ts, "s")
			done := asyncShutdown(ctx, s)
			r := waitClose(t, done, lostAfter, "a stream that ends at the hook's word")
			wantNil(t, r)
			if got := <-ended; got != "eof" {
				t.Errorf("the stream: %s; want it completed", got)
			}
			ev := sseEvents(t)
			var threads []string
			for _, e := range ev {
				if strings.HasPrefix(e, "hook ") {
					threads = append(threads, strings.TrimPrefix(e, "hook "))
				}
			}
			if len(threads) != 2 || threads[0] == threads[1] {
				t.Errorf("hook calls on threads %q; want one on each of the 2 workers' loops", threads)
			}
			hook, ws, ret, life := eventIndex(ev, "hook "), eventIndex(ev, "ws websocket.disconnect 1012"),
				eventIndex(ev, "s returned"), eventIndex(ev, "lifespan.shutdown")
			// The last lifespan shutdown: the stream's worker's (the other may stop first).
			for i, e := range ev {
				if e == "lifespan.shutdown" {
					life = i
				}
			}
			if hook < 0 || ws < 0 || ret < 0 || life < 0 || !(hook < ws && hook < ret && ret < life) {
				t.Errorf("events %q; want the hook first, then the WebSocket's 1012 and the stream's end, then the lifespan shutdown", ev)
			}
			if l := matching(log(), "Cancel", "Exception"); len(l) > 0 {
				t.Errorf("logged %q", l)
			}
		})
	}
}

// TestStopHookAwaitable: a hook that returns an awaitable is awaited within the grace
// before the WebSockets are closed; one that outlasts the grace is cancelled, and the
// tasks with it.
func TestStopHookAwaitable(t *testing.T) {
	t.Run("awaited", func(t *testing.T) {
		s, ts := sseServer(t, asgi.Options{LoopThread: loopThreadMode(), StopHook: "sseapp:ahook"})
		ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
		defer cancel()
		c, _, err := websocket.Dial(ctx, wsURL(ts, "/ws"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		ssePy(t, `state["hook_sleep"] = 0.3`, false)
		ended := startStream(t, ts, "a")
		wantNil(t, waitClose(t, asyncShutdown(ctx, s), lostAfter, "the hook's awaitable and the stream"))
		if got := <-ended; got != "eof" {
			t.Errorf("the stream: %s; want it completed", got)
		}
		ev := sseEvents(t)
		start, done, ws := eventIndex(ev, "ahook start"), eventIndex(ev, "ahook done"), eventIndex(ev, "ws websocket.disconnect 1012")
		if start < 0 || done < 0 || ws < 0 || !(start < done && done < ws) {
			t.Errorf("events %q; want the awaitable done before the WebSocket is closed", ev)
		}
	})
	t.Run("past the grace", func(t *testing.T) {
		const grace = 300 * time.Millisecond
		s, ts := sseServer(t, asgi.Options{LoopThread: loopThreadMode(), StopHook: "sseapp:ahook", ShutdownGrace: grace})
		ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
		defer cancel()
		ssePy(t, `state["hook_sleep"] = 60`, false)
		ended := startStream(t, ts, "g")
		r := waitClose(t, asyncShutdown(ctx, s), lostAfter, "the grace bounds the hook")
		wantNil(t, r)
		if r.took < grace || r.took > grace+3*time.Second {
			t.Errorf("Shutdown took %v; want about the grace, %v", r.took, grace)
		}
		<-ended
		// At the grace's end: before the lifespan shutdown, not by asyncio.run's teardown.
		ev := sseEvents(t)
		hook, life := eventIndex(ev, "ahook cancelled"), eventIndex(ev, "lifespan.shutdown")
		if hook < 0 || life < 0 || hook > life || eventIndex(ev, "g raised CancelledError") < 0 {
			t.Errorf("events %q; want the hook and the stream cancelled at the grace's end, before the lifespan shutdown", ev)
		}
	})
}

// TestStopHookRaises: what a hook raises, at once or from its awaitable, is logged, and
// the stop goes on: the stream ends (the hook set the flag before it raised), and the
// lifespan shutdown runs.
func TestStopHookRaises(t *testing.T) {
	for _, hook := range []string{"badhook", "abadhook"} {
		t.Run(hook, func(t *testing.T) {
			s, ts := sseServer(t, asgi.Options{LoopThread: loopThreadMode(), StopHook: "sseapp:" + hook})
			log := sseLog(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*lostAfter)
			defer cancel()
			ended := startStream(t, ts, "r")
			wantNil(t, waitClose(t, asyncShutdown(ctx, s), lostAfter, "a hook that raised"))
			if got := <-ended; got != "eof" {
				t.Errorf("the stream: %s; want it completed", got)
			}
			if l := matching(log(), "Exception in the ASGI stop hook | ValueError"); len(l) != 1 {
				t.Errorf("logged %q; want the hook's ValueError once", log())
			}
			if ev := sseEvents(t); eventIndex(ev, "lifespan.shutdown") < 0 {
				t.Errorf("events %q; want the lifespan shutdown", ev)
			}
		})
	}
}

// TestStopHookClose: Close without Shutdown calls the hook too, but does not wait for
// its awaitable, which is cancelled with the tasks.
func TestStopHookClose(t *testing.T) {
	s, ts := sseServer(t, asgi.Options{LoopThread: loopThreadMode(), StopHook: "sseapp:ahook"})
	ssePy(t, `state["hook_sleep"] = 60`, false)
	ended := startStream(t, ts, "c")
	promptly(t, "Close", s.Close)
	<-ended
	ev := sseEvents(t)
	if eventIndex(ev, "ahook start") < 0 || eventIndex(ev, "ahook cancelled") < 0 || eventIndex(ev, "ahook done") >= 0 {
		t.Errorf("events %q; want the hook called and its awaitable cancelled", ev)
	}
}

// TestStopHookOptions: a hook that cannot be imported fails New, as the application
// does; one not named "module:attribute" is refused.
func TestStopHookOptions(t *testing.T) {
	if s, err := asgi.New("sseapp:app", asgi.Options{Workers: 1, StopHook: "sseapp:nosuch"}); err == nil ||
		!strings.Contains(err.Error(), "nosuch") {
		if s != nil {
			s.Close()
		}
		t.Errorf("New with a missing hook: %v; want its AttributeError", err)
	}
	if _, err := asgi.New("sseapp:app", asgi.Options{Workers: 1, StopHook: "sseapp"}); err == nil {
		t.Errorf("New with StopHook \"sseapp\": no error")
	}
	if _, err := asgi.New("sseapp:app", asgi.Options{Workers: 1, HeadFlush: "never"}); err == nil {
		t.Errorf("New with HeadFlush \"never\": no error")
	}
}

var headFlushModes = []string{"first-body", "suspend", "immediate"}

// headClients are the protocols the HeadFlush tests run over.
func headClients(t *testing.T, s *asgi.Server) map[string]func() (string, *http.Client) {
	h1 := httptest.NewServer(s)
	t.Cleanup(h1.Close)
	h2 := httptest.NewUnstartedServer(s)
	h2.EnableHTTP2 = true
	h2.StartTLS()
	t.Cleanup(h2.Close)
	return map[string]func() (string, *http.Client){
		"HTTP/1.1": func() (string, *http.Client) { return h1.URL, &http.Client{Transport: &http.Transport{}} },
		"HTTP/2": func() (string, *http.Client) {
			tr := h2.Client().Transport.(*http.Transport).Clone()
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
			return h2.URL, &http.Client{Transport: tr}
		},
	}
}

// headServer starts sseapp with HeadFlush mode (and lt), the cleanup closing it.
func headServer(t *testing.T, mode string, lt bool) *asgi.Server {
	t.Helper()
	sseReset(t)
	s, err := asgi.New("sseapp:app", asgi.Options{Workers: 1, LoopThread: lt, HeadFlush: mode})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// TestHeadFlushTiming: with a delay of d between http.response.start and the first
// body, the headers reach the client with the body under "first-body", and at once
// under "suspend" and "immediate" (the task suspends right after start); the body is
// the same. A response that sends its body without suspending goes in one piece under
// "first-body" and "suspend" (net/http computes its Content-Length), and with its head
// first under "immediate" (chunked on HTTP/1.1, as uvicorn's).
func TestHeadFlushTiming(t *testing.T) {
	const d = 800 * time.Millisecond
	for _, mode := range headFlushModes {
		for _, lt := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/LoopThread=%v", mode, lt), func(t *testing.T) {
				s := headServer(t, mode, lt)
				for proto, client := range headClients(t, s) {
					base, c := client()
					for _, pre := range []string{"", "&pre=0.05"} {
						start := time.Now()
						resp, err := c.Get(base + "/delayed?d=" + strconv.FormatFloat(d.Seconds(), 'f', 3, 64) + pre)
						if err != nil {
							t.Fatal(err)
						}
						head := time.Since(start)
						body, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						total := time.Since(start)
						t.Logf("%s%s: headers after %v, body after %v", proto, pre, head, total)
						if err != nil || string(body) != "late" || resp.Header.Get("Content-Type") != "text/event-stream" {
							t.Errorf("%s%s: %q %v %v", proto, pre, body, err, resp.Header)
						}
						if total < d {
							t.Errorf("%s%s: the body came after %v, before the app's %v delay", proto, pre, total, d)
						}
						early := head < d/2
						if want := mode != "first-body"; early != want {
							t.Errorf("%s%s: headers after %v (delay %v); want them early: %v", proto, pre, head, d, want)
						}
					}

					resp, err := c.Get(base + "/now")
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil || string(body) != "at once" {
						t.Errorf("%s /now: %q %v", proto, body, err)
					}
					if whole := resp.ContentLength == int64(len(body)); whole != (mode != "immediate") {
						t.Errorf("%s /now: Content-Length %d (transfer encoding %v); want the head sent with the body: %v",
							proto, resp.ContentLength, resp.TransferEncoding, mode != "immediate")
					}
					c.CloseIdleConnections()
				}
			})
		}
	}
}

// TestHeadFlushFailures: an invalid head is still answered 500 in every mode (under
// "suspend" it stays held, and the first body raises the error, as under
// "first-body"; under "immediate" start raises it). A failure after a valid start cuts
// the response off in every mode, as uvicorn does once it has started a response; the
// headers reached the client first under "suspend" and "immediate".
func TestHeadFlushFailures(t *testing.T) {
	for _, mode := range headFlushModes {
		for _, lt := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/LoopThread=%v", mode, lt), func(t *testing.T) {
				s := headServer(t, mode, lt)
				log := sseLog(t)
				for proto, client := range headClients(t, s) {
					base, c := client()
					resp, err := c.Get(base + "/badhead?d=0.2&name=b")
					if err != nil {
						t.Fatalf("%s /badhead: %v", proto, err)
					}
					body, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode != 500 || string(body) != "Internal Server Error" {
						t.Errorf("%s /badhead: %d %q; want 500", proto, resp.StatusCode, body)
					}
					resp, err = c.Get(base + "/failhead?d=0.2")
					if mode == "first-body" {
						if err == nil {
							body, _ := io.ReadAll(resp.Body)
							resp.Body.Close()
							t.Errorf("%s /failhead: %d %q; want the connection cut", proto, resp.StatusCode, body)
						}
					} else {
						if err != nil {
							t.Fatalf("%s /failhead: %v; want the head first", proto, err)
						}
						_, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						if resp.StatusCode != 200 || err == nil {
							t.Errorf("%s /failhead: %d, body read %v; want 200 cut off", proto, resp.StatusCode, err)
						}
					}
					c.CloseIdleConnections()
				}
				if mode != "immediate" {
					if ev := sseEvents(t); eventIndex(ev, "b body raised") < 0 {
						t.Errorf("events %q; want the first body to raise the head's error", ev)
					}
				}
				if n := len(matching(log(), "Exception in ASGI application")); n != 4 {
					t.Errorf("logged %d application errors; want 4: %q", n, log())
				}
			})
		}
	}
}

// TestHeadFlushTrailers: trailers follow a head sent early, over HTTP/1.1 (chunked) and
// HTTP/2.
func TestHeadFlushTrailers(t *testing.T) {
	for _, mode := range headFlushModes {
		t.Run(mode, func(t *testing.T) {
			s := headServer(t, mode, loopThreadMode())
			for proto, client := range headClients(t, s) {
				base, c := client()
				resp, body, err := getTE(t, c, base+"/trailers?d=0.05", true)
				if err != nil || body != "with trailers" || resp.Trailer.Get("X-Check") != "ok" {
					t.Errorf("%s: %q %v trailers %v", proto, body, err, resp.Trailer)
				}
				c.CloseIdleConnections()
			}
		})
	}
}

// TestHeadFlushPathSend: a pathsend after a head sent early sends the file, with the
// application's Content-Length or chunked without one; a Content-Length that does not
// match the file cuts the response off. HEAD gets the head alone.
func TestHeadFlushPathSend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.bin")
	data := []byte(strings.Repeat("0123456789", 10000))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, mode := range headFlushModes {
		t.Run(mode, func(t *testing.T) {
			s := headServer(t, mode, loopThreadMode())
			for proto, client := range headClients(t, s) {
				base, c := client()
				for _, q := range []string{"", "&cl=100000", "&d=0.05", "&cl=100000&d=0.05"} {
					resp, err := c.Get(base + "/file?path=" + path + q)
					if err != nil {
						t.Fatalf("%s %s: %v", proto, q, err)
					}
					body, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil || string(body) != string(data) {
						t.Errorf("%s %s: %d bytes, %v", proto, q, len(body), err)
					}
				}
				resp, err := c.Get(base + "/file?path=" + path + "&cl=5&d=0.05")
				if err == nil {
					_, err = io.ReadAll(resp.Body)
					resp.Body.Close()
				}
				if err == nil && resp.StatusCode == 200 {
					t.Errorf("%s: a Content-Length that does not match the file: 200, read in full", proto)
				}
				req, _ := http.NewRequest("HEAD", base+"/file?path="+path+"&cl=100000&d=0.05", nil)
				resp, err = c.Do(req)
				if err != nil || resp.StatusCode != 200 || resp.ContentLength != int64(len(data)) {
					t.Errorf("%s HEAD: %v %v", proto, err, resp)
				} else {
					resp.Body.Close()
				}
				c.CloseIdleConnections()
			}
		})
	}
}

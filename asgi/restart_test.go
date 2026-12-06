package asgi_test

import (
	"context"
	"fmt"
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

// restartapp serves the restart tests. Each lifespan startup numbers its worker (the
// lifespan state, which every request's scope copies), or fails while fail_starts is
// set; while start_delay is set, it first counts itself in in_start and sleeps that
// long. Each lifespan shutdown counts itself in shutdowns. HTTP requests are answered
// "ok <body> w<worker>"; a WebSocket at /echo echoes each message.
const restartapp = `
import asyncio

state = {"starts": 0, "fail_starts": False, "start_delay": 0, "in_start": 0, "shutdowns": 0}

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                if state["start_delay"]:
                    state["in_start"] += 1
                    await asyncio.sleep(state["start_delay"])
                if state["fail_starts"]:
                    await send({"type": "lifespan.startup.failed", "message": "fail_starts is set"})
                    return
                state["starts"] += 1
                scope["state"]["worker"] = state["starts"]
                await send({"type": "lifespan.startup.complete"})
            else:
                state["shutdowns"] += 1
                await send({"type": "lifespan.shutdown.complete"})
                return
    if scope["type"] == "http":
        body = b""
        while True:
            m = await receive()
            body += m.get("body", b"")
            if not m.get("more_body"):
                break
        w = scope["state"]["worker"]
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"ok %s w%d" % (body, w)})
        return
    assert (await receive())["type"] == "websocket.connect"
    await send({"type": "websocket.accept"})
    while True:
        m = await receive()
        if m["type"] == "websocket.disconnect":
            return
        await send({"type": "websocket.send", "text": m.get("text")})
`

// restartappSet sets restartapp's state (a Python expression for each key).
func restartappSet(t *testing.T, kv string) {
	t.Helper()
	if err := py.Do(func() error { return py.Exec("import restartapp\nrestartapp.state.update(" + kv + ")") }); err != nil {
		t.Fatal(err)
	}
}

// restartappGet returns restartapp's state[key], an int.
func restartappGet(t *testing.T, key string) int {
	t.Helper()
	n := -1
	err := py.Do(func() error {
		r, err := py.Eval(`__import__("restartapp").state["` + key + `"]`)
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

// workerThreads returns the names of the live asgi worker threads (all servers').
func workerThreads(t *testing.T) int {
	t.Helper()
	n := -1
	err := py.Do(func() error {
		r, err := py.Eval(`sum(1 for t in __import__("threading").enumerate() if t.name.startswith("asgi-worker-"))`)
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

type reply struct {
	status int
	body   string
	err    error
}

// send sends one request, bounded by lostAfter.
func send(client *http.Client, ts *httptest.Server, method, path, body string) reply {
	ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
	defer cancel()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequestWithContext(ctx, method, ts.URL+path, rd)
	resp, err := client.Do(req)
	if err != nil {
		return reply{err: err}
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	return reply{status: resp.StatusCode, body: string(b), err: err}
}

// dialReply opens a WebSocket at path, bounded by lostAfter: a refused handshake's status
// and body, or the connection.
func dialReply(ts *httptest.Server, path string) (*websocket.Conn, reply) {
	ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, wsURL(ts, path), nil)
	if err == nil {
		return c, reply{status: http.StatusSwitchingProtocols}
	}
	if resp == nil {
		return nil, reply{err: err}
	}
	b, _ := io.ReadAll(resp.Body)
	return nil, reply{status: resp.StatusCode, body: string(b)}
}

// failPoll makes a poll of one of s's workers fail (BreakPost, before the headers' lease):
// a posted request with PYTHAGO_ASGI_LOOP_THREAD=1 and ws false, a WebSocket handshake
// otherwise. Its client must get 500.
func failPoll(t *testing.T, s *asgi.Server, client *http.Client, ts *httptest.Server, ws bool) {
	t.Helper()
	asgi.BreakPost(s, true)
	var r reply
	if ws {
		var c *websocket.Conn
		if c, r = dialReply(ts, "/echo"); c != nil {
			c.CloseNow()
		}
	} else {
		r = send(client, ts, "GET", "/broken", "")
	}
	if r.err != nil {
		t.Fatalf("the broken post's request: %v", r.err)
	}
	if want := "Internal Server Error\n"; r.status != http.StatusInternalServerError || r.body != want {
		t.Fatalf("the broken post's request: status %d, body %q; want %d, %q", r.status, r.body, http.StatusInternalServerError, want)
	}
}

// closeBounded is a test's last Shutdown, bounded by lostAfter: a worker thread that
// never stops fails the test (closeWithin) rather than hanging it.
func closeBounded(s *asgi.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
	defer cancel()
	s.Shutdown(ctx)
}

// closeWithin shuts s down and fails unless Shutdown returns nil within d.
func closeWithin(t *testing.T, s *asgi.Server, d time.Duration) time.Duration {
	t.Helper()
	return stopWithin(t, "Shutdown", func() error { return s.Shutdown(context.Background()) }, d)
}

// stopWithin runs stop (Shutdown or Close, named what) and fails unless it returns nil
// within d; it returns how long it took.
func stopWithin(t *testing.T, what string, stop func() error, d time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- stop() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
	}
	return time.Since(start)
}

// TestRestartAfterFailedPoll makes a worker's poll fail (a post py.From cannot convert):
// the exception ends the worker's asyncio.run, and the server must restart it, on a new
// loop with its own lifespan startup, and go on serving. The broken request gets 500;
// then every one of sequentialRequests requests must get 200 from a worker that serves
// (none 503: the crashed worker's slot is not shutting down), and the restarted worker
// must serve: with one worker, every request after the failure; with two, the
// restarted one and the survivor both, once it is back. A WebSocket must work
// afterwards, and Shutdown must return with every worker thread gone.
func TestRestartAfterFailedPoll(t *testing.T) {
	loopThread := loopThreadMode()
	const sequentialRequests = 20
	for _, tc := range []struct {
		name    string
		ws      bool
		workers int
	}{
		{name: "request-1", workers: 1},
		{name: "request-2", workers: 2},
		{name: "websocket-1", ws: true, workers: 1},
		{name: "websocket-2", ws: true, workers: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.ws && !loopThread {
				t.Skip("inline requests are not posted (PYTHAGO_ASGI_LOOP_THREAD=1 runs this)")
			}
			threads := workerThreads(t)
			restartappSet(t, `starts=0, fail_starts=False`)
			s, err := asgi.New("restartapp:app", asgi.Options{Workers: tc.workers, LoopThread: loopThread})
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var restarts []int
			asgi.OnRestart(s, func(i int, _ time.Duration) {
				mu.Lock()
				restarts = append(restarts, i)
				mu.Unlock()
			})
			ts := httptest.NewServer(s)
			client := &http.Client{Transport: &http.Transport{}}
			t.Cleanup(func() { closeBounded(s) })
			t.Cleanup(ts.Close)
			t.Cleanup(client.CloseIdleConnections)

			failPoll(t, s, client, ts, tc.ws)

			// At once, before the restart is done: nothing waits for it to be tried.
			seen := map[string]int{}
			for i := range sequentialRequests {
				body := fmt.Sprintf("req %d", i)
				r := send(client, ts, "POST", "/seq", body)
				if r.err != nil {
					t.Fatalf("request %d after the failed poll: %v", i, r.err)
				}
				if r.status != http.StatusOK || !strings.HasPrefix(r.body, "ok "+body+" w") {
					t.Fatalf("request %d after the failed poll: status %d, body %q; want 200, \"ok %s w<worker>\"", i, r.status, r.body, body)
				}
				seen[strings.TrimPrefix(r.body, "ok "+body+" ")]++
			}
			// With two workers, the survivor may have served them all before the crashed
			// one's teardown got to its restart.
			deadline := time.Now().Add(lostAfter)
			var got []int
			for len(got) == 0 && time.Now().Before(deadline) {
				mu.Lock()
				got = append([]int(nil), restarts...)
				mu.Unlock()
				time.Sleep(time.Millisecond)
			}
			if len(got) != 1 {
				t.Fatalf("restarts %v after one failed poll; want one", got)
			}
			// The worker numbers: 1..workers at New, workers+1 the restarted one.
			restarted := fmt.Sprintf("w%d", tc.workers+1)
			if tc.workers == 1 {
				if len(seen) != 1 || seen[restarted] != sequentialRequests {
					t.Fatalf("workers that served after the failed poll: %v; want %s only (the restarted one)", seen, restarted)
				}
			} else {
				// The survivor may have taken all of these while the other restarted.
				// Once it is back, turns alternate: both must serve.
				deadline = time.Now().Add(lostAfter)
				both := map[string]int{}
				for len(both) < 2 && time.Now().Before(deadline) {
					r := send(client, ts, "GET", "/turn", "")
					if r.err != nil || r.status != http.StatusOK {
						t.Fatalf("a request after the restart: status %d, body %q, %v; want 200", r.status, r.body, r.err)
					}
					both[strings.TrimPrefix(r.body, "ok  ")]++
				}
				if both[restarted] == 0 {
					t.Fatalf("workers that served once the restart was done: %v; the restarted %s never did", both, restarted)
				}
			}

			c, r := dialReply(ts, "/echo")
			if c == nil {
				t.Fatalf("a WebSocket after the failed poll: status %d, body %q, %v; want 101", r.status, r.body, r.err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
			defer cancel()
			if err := c.Write(ctx, websocket.MessageText, []byte("echo me")); err != nil {
				t.Fatalf("WebSocket write: %v", err)
			}
			if typ, b, err := c.Read(ctx); err != nil || typ != websocket.MessageText || string(b) != "echo me" {
				t.Fatalf("WebSocket read: %v %q %v; want text \"echo me\"", typ, b, err)
			}
			c.Close(websocket.StatusNormalClosure, "")

			client.CloseIdleConnections()
			closeWithin(t, s, lostAfter)
			if n := workerThreads(t); n != threads {
				t.Fatalf("%d asgi worker threads alive after Shutdown; want %d, as before New", n, threads)
			}
		})
	}
}

// TestRestartBackoff makes every restart fail (the lifespan startup refuses), after a
// failed poll ended the only worker. The slot must not spin: each restart waits twice as
// long as the last. A request meanwhile, with no worker serving, must get 503 without
// the shutdown's text once a restart fails. Once startups succeed again, the next
// restart serves, and a request waiting for it gets 200. Shutdown, in a long backoff, must
// return at once, with the slot's thread gone.
func TestRestartBackoff(t *testing.T) {
	loopThread := loopThreadMode()
	threads := workerThreads(t)
	restartappSet(t, `starts=0, fail_starts=False`)
	t.Cleanup(func() { restartappSet(t, `fail_starts=False`) })
	s, err := asgi.New("restartapp:app", asgi.Options{Workers: 1, LoopThread: loopThread})
	if err != nil {
		t.Fatal(err)
	}
	type restart struct {
		at    time.Time
		delay time.Duration
	}
	var mu sync.Mutex
	var restarts []restart
	waiting := make(chan time.Duration, 64)
	asgi.OnRestart(s, func(_ int, d time.Duration) {
		mu.Lock()
		restarts = append(restarts, restart{time.Now(), d})
		mu.Unlock()
		waiting <- d
	})
	ts := httptest.NewServer(s)
	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(func() { closeBounded(s) })
	t.Cleanup(ts.Close)
	t.Cleanup(client.CloseIdleConnections)

	restartappSet(t, `fail_starts=True`)
	failPoll(t, s, client, ts, true)
	next := func() time.Duration {
		t.Helper()
		select {
		case d := <-waiting:
			return d
		case <-time.After(lostAfter):
			t.Fatalf("no restart within %v", lostAfter)
			return 0
		}
	}
	// The crash's restart, then failed ones: the backoff doubles.
	for want := 10 * time.Millisecond; want <= 80*time.Millisecond; want *= 2 {
		if d := next(); d != want {
			mu.Lock()
			var delays []time.Duration
			for _, r := range restarts {
				delays = append(delays, r.delay)
			}
			mu.Unlock()
			t.Fatalf("restart backoff %v; want %v (backoffs so far %v)", d, want, delays)
		}
	}
	mu.Lock()
	first, last := restarts[0], restarts[len(restarts)-1]
	n := len(restarts)
	mu.Unlock()
	if span := last.at.Sub(first.at); span < 10*time.Millisecond+20*time.Millisecond+40*time.Millisecond {
		t.Fatalf("%d restarts in %v: they did not wait their backoff", n, span)
	}

	// No worker serves, and a restart is failing: 503, not the shutdown's.
	r := send(client, ts, "GET", "/none", "")
	if r.err != nil {
		t.Fatalf("a request with no worker serving: %v (it waits for a worker that never comes)", r.err)
	}
	if want := "no worker is available\n"; r.status != http.StatusServiceUnavailable || r.body != want {
		t.Fatalf("a request with no worker serving: status %d, body %q; want %d, %q", r.status, r.body, http.StatusServiceUnavailable, want)
	}

	// Startups succeed again: a request sent now waits for the next restart and gets 200.
	// A restart already starting may have read the flag before: it fails, and ends the
	// wait of a request sent meanwhile with the 503 above; the next one must succeed.
	restartappSet(t, `fail_starts=False`)
	r = send(client, ts, "POST", "/back", "back")
	if r.err == nil && r.status == http.StatusServiceUnavailable && r.body == "no worker is available\n" {
		r = send(client, ts, "POST", "/back", "back")
	}
	if r.err != nil || r.status != http.StatusOK || !strings.HasPrefix(r.body, "ok back w") {
		t.Fatalf("a request once startups succeed again: status %d, body %q, %v; want 200 \"ok back w<worker>\"", r.status, r.body, r.err)
	}
	for len(waiting) > 0 { // the restarts until then
		<-waiting
	}

	// Fail again, into a long backoff; Shutdown must not wait it out.
	restartappSet(t, `fail_starts=True`)
	failPoll(t, s, client, ts, true)
	var long time.Duration
	for long < 160*time.Millisecond {
		long = next()
	}
	client.CloseIdleConnections()
	if took := closeWithin(t, s, lostAfter); took >= long {
		t.Fatalf("Shutdown took %v during a restart backoff of %v: it waited the backoff out", took, long)
	}
	if n := workerThreads(t); n != threads {
		t.Fatalf("%d asgi worker threads alive after Shutdown; want %d, as before New", n, threads)
	}
}

// TestShutdownDuringRestart begins Shutdown while a crashed worker's restart runs its
// lifespan startup: Shutdown cannot stop that worker (it has not attached), so it must
// stop as it attaches, run its lifespan shutdown, and Shutdown must return with its
// thread gone.
func TestShutdownDuringRestart(t *testing.T) { testStopDuringRestart(t, false) }

// TestCloseDuringRestart is TestShutdownDuringRestart with Close: the worker that
// attaches during it must stop at once, without its lifespan shutdown.
func TestCloseDuringRestart(t *testing.T) { testStopDuringRestart(t, true) }

func testStopDuringRestart(t *testing.T, force bool) {
	loopThread := loopThreadMode()
	threads := workerThreads(t)
	restartappSet(t, `starts=0, fail_starts=False, start_delay=0, in_start=0, shutdowns=0`)
	t.Cleanup(func() { restartappSet(t, `start_delay=0`) })
	s, err := asgi.New("restartapp:app", asgi.Options{Workers: 1, LoopThread: loopThread})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(func() { closeBounded(s) })
	t.Cleanup(ts.Close)
	t.Cleanup(client.CloseIdleConnections)

	restartappSet(t, `start_delay=0.3`)
	failPoll(t, s, client, ts, true)
	deadline := time.Now().Add(lostAfter)
	for restartappGet(t, "in_start") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no restart reached its lifespan startup within %v", lostAfter)
		}
		time.Sleep(time.Millisecond)
	}
	client.CloseIdleConnections()
	var took time.Duration
	if force {
		took = stopWithin(t, "Close", s.Close, lostAfter)
	} else {
		took = closeWithin(t, s, lostAfter)
	}
	// The crashed worker's lifespan shutdown never runs (asyncio.run cancelled it, as
	// uvicorn's crashed process does); the restarted one's runs unless forced.
	if n, want := restartappGet(t, "shutdowns"), map[bool]int{false: 1, true: 0}[force]; n != want {
		t.Fatalf("%d lifespan shutdowns ran; want %d (Close: %v)", n, want, force)
	}
	if n := restartappGet(t, "starts"); n != 2 {
		t.Fatalf("%d lifespan startups completed; want 2 (New's and the restart's, which the stop let finish)", n)
	}
	if took < 200*time.Millisecond {
		t.Fatalf("the stop returned after %v, before the restart's startup (0.3 s) could have finished", took)
	}
	if n := workerThreads(t); n != threads {
		t.Fatalf("%d asgi worker threads alive after the stop; want %d, as before New", n, threads)
	}
}

// TestFailedPollUnderLoad makes a worker's poll fail while clients keep sending requests
// to two workers: none may hang or get 503 (no stop began). A request the crashed
// worker had taken may get 500 (its task cancelled, or its post dropped); every other one
// gets 200 from the survivor, or from the restarted worker once it is back.
func TestFailedPollUnderLoad(t *testing.T) {
	loopThread := loopThreadMode()
	restartappSet(t, `starts=0, fail_starts=False, start_delay=0`)
	s, err := asgi.New("restartapp:app", asgi.Options{Workers: 2, LoopThread: loopThread})
	if err != nil {
		t.Fatal(err)
	}
	restarted := make(chan struct{}, 1)
	asgi.OnRestart(s, func(int, time.Duration) { restarted <- struct{}{} })
	ts := httptest.NewServer(s)
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}}
	t.Cleanup(func() { closeBounded(s) })
	t.Cleanup(ts.Close)
	t.Cleanup(client.CloseIdleConnections)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	counts := map[int]int{}
	var bad []string
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				body := fmt.Sprintf("g%d-%d", g, i)
				r := send(client, ts, "POST", "/load", body)
				mu.Lock()
				switch {
				case r.err != nil:
					bad = append(bad, fmt.Sprintf("%s: %v", body, r.err))
				case r.status == http.StatusOK && strings.HasPrefix(r.body, "ok "+body+" w"):
				case r.status == http.StatusInternalServerError:
				default:
					bad = append(bad, fmt.Sprintf("%s: status %d, body %q", body, r.status, r.body))
				}
				counts[r.status]++
				mu.Unlock()
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	// The next post breaks: this handshake's inline; with PYTHAGO_ASGI_LOOP_THREAD=1, it
	// may be one of the requests' (which then gets 500).
	asgi.BreakPost(s, true)
	if c, _ := dialReply(ts, "/echo"); c != nil {
		c.CloseNow()
	}
	select {
	case <-restarted:
	case <-time.After(lostAfter):
		t.Fatalf("no restart within %v of the failed poll", lostAfter)
	}
	time.Sleep(100 * time.Millisecond) // the restarted worker serves its turns
	close(stop)
	wg.Wait()
	if len(bad) > 0 {
		t.Fatalf("%d requests failed around the failed poll (statuses %v), first: %s", len(bad), counts, bad[0])
	}
	if counts[http.StatusOK] == 0 {
		t.Fatalf("no request succeeded: %v", counts)
	}
	t.Logf("statuses %v", counts)
	for i := range 20 {
		body := fmt.Sprintf("after %d", i)
		if r := send(client, ts, "POST", "/after", body); r.err != nil || r.status != http.StatusOK {
			t.Fatalf("request %d once the restart was done: status %d, body %q, %v; want 200", i, r.status, r.body, r.err)
		}
	}
	client.CloseIdleConnections()
	closeWithin(t, s, lostAfter)
}

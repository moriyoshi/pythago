package asgi_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/moriyoshi/pythago/asgi"
)

// TestLateRequest passes a request to a worker whose loop has closed: its ServeHTTP got
// past the shutdown check before Server.Close began, and reaches its worker (submit
// inline, the post with PYTHAGO_ASGI_LOOP_THREAD=1) only after the loop closed. Nobody
// would ever run it: the client must get the shutdown answer (503) at once, ServeHTTP
// must return, and nothing may keep a reference to the request.
//
//   - unregistered: the request is held right past the shutdown check, and registered
//     and passed to its worker once Shutdown has returned (the worker detached);
//   - registered: it is registered before Shutdown, and passed to its worker after Shutdown
//     returned;
//   - queued: registered before Shutdown, and passed while the loop thread is in detach,
//     its loop closed but the worker not yet detached: inline, it queues in pending,
//     which the loop thread holds and never runs again; posted, aio discards the post
//     (and drops its lease);
//   - websocket-*: a handshake (always posted), unregistered, registered or queued.
func TestLateRequest(t *testing.T) {
	loopThread := loopThreadMode()
	for _, tc := range []struct {
		name   string
		early  bool // held before it is registered
		queued bool // passed to the worker during detach, not after it
		ws     bool
	}{
		{name: "unregistered", early: true},
		{name: "registered"},
		{name: "queued", queued: true},
		{name: "websocket-unregistered", early: true, ws: true},
		{name: "websocket-registered", ws: true},
		{name: "websocket-queued", queued: true, ws: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := asgi.New("recycleapp:app", asgi.Options{Workers: 1, LoopThread: loopThread})
			if err != nil {
				t.Fatal(err)
			}
			hold := asgi.HoldPass(s, tc.early)
			pass := hold.Release
			detaching, detach := make(<-chan struct{}), func() {}
			if tc.queued {
				detaching, detach = asgi.HoldDetach(s)
			}
			ts := httptest.NewServer(s)
			client := &http.Client{Transport: &http.Transport{}}
			t.Cleanup(func() { s.Shutdown(context.Background()) })
			t.Cleanup(ts.Close)
			t.Cleanup(client.CloseIdleConnections)
			t.Cleanup(detach) // first: nothing stays held when a check fails
			t.Cleanup(pass)

			wait := func(what string, ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(lostAfter):
					t.Fatalf("waited %v for %s", lostAfter, what)
				}
			}
			waitFor := func(what string, cond func() bool) {
				t.Helper()
				deadline := time.Now().Add(lostAfter)
				for !cond() {
					if time.Now().After(deadline) {
						t.Fatalf("%s after %v", what, lostAfter)
					}
					time.Sleep(100 * time.Microsecond)
				}
			}

			type result struct {
				status int
				body   string
				err    error
			}
			got := make(chan result, 1)
			ctx, cancel := context.WithTimeout(context.Background(), lostAfter)
			t.Cleanup(cancel)
			go func() {
				if tc.ws {
					c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws", nil)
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
				req, _ := http.NewRequestWithContext(ctx, "POST", ts.URL+"/fast?late", strings.NewReader("late body"))
				resp, err := client.Do(req)
				if err != nil {
					got <- result{err: err}
					return
				}
				b, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				got <- result{status: resp.StatusCode, body: string(b), err: err}
			}()
			wait("the request to be held", hold.Held)
			if n, want := asgi.Requests(s), map[bool]int{true: 0, false: 1}[tc.early]; n != want {
				t.Fatalf("%d requests registered while one is held; want %d", n, want)
			}

			closed := make(chan error, 1)
			go func() { closed <- s.Shutdown(context.Background()) }()
			if tc.queued {
				wait("the worker to detach", detaching)
				pass()
				wait("the request to be passed", hold.Passed)
				if !loopThread && !tc.ws {
					if n := asgi.Queued(s); n != 1 {
						t.Fatalf("%d requests queued after the late one was submitted; want 1 (the race was not forced)", n)
					}
				}
				detach()
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
			case <-time.After(lostAfter):
				t.Fatalf("Shutdown did not return within %v", lostAfter)
			}
			if !tc.queued {
				pass()
			}

			r := <-got // bounded: the client gives up after lostAfter
			if r.err != nil {
				if ctx.Err() != nil {
					t.Fatalf("no response within %v: the request waits forever, passed to a worker whose loop had closed (%v)", lostAfter, r.err)
				}
				t.Fatal(r.err)
			}
			const want = "server is shutting down\n"
			if r.status != http.StatusServiceUnavailable || r.body != want {
				t.Errorf("status %d, body %q; want %d, %q", r.status, r.body, http.StatusServiceUnavailable, want)
			}
			waitFor("ServeHTTP still runs", func() bool { return asgi.Requests(s) == 0 })
			waitFor("the request is still referenced", func() bool { return !hold.Referenced() })
		})
	}
}

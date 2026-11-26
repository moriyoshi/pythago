package asgi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/asgi"
	"github.com/moriyoshi/pythago/internal/fusion"
	"github.com/moriyoshi/pythago/py"
)

// fusedecho answers with the request body's length and SHA-256, and whether every chunk
// was a bytes object.
const fusedecho = `
import hashlib
async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                await send({"type": "lifespan.startup.complete"})
            else:
                await send({"type": "lifespan.shutdown.complete"})
                return
    h, n, kinds = hashlib.sha256(), 0, True
    while True:
        m = await receive()
        b = m["body"]
        kinds = kinds and type(b) is bytes
        h.update(b)
        n += len(b)
        if not m["more_body"]:
            break
    await send({"type": "http.response.start", "status": 200, "headers": []})
    await send({"type": "http.response.body", "body": b"%d %s %s" % (n, h.hexdigest().encode(), str(kinds).encode())})
`

// liveSlots sums the chunks' live counts: slots taken or holding live objects.
func liveSlots() int64 {
	var n int64
	for id := range fusion.Cells() {
		n += fusion.Chunk(id).Live
	}
	return n
}

// With the fusion on, request bodies (first chunks and receive() chunks, of known and
// unknown length, inline and on the loop thread) are read into fused slots and reach the
// application whole; bodies above the largest class are copied as before. Once the
// requests are done, every slot they took is free again.
func TestFusedBodies(t *testing.T) {
	if !fusion.On() {
		t.Skip("PYTHAGO_TEST_FUSION=1 runs it")
	}
	for _, loopThread := range []bool{false, true} {
		s, err := asgi.New("fusedecho:app", asgi.Options{Workers: 2, LoopThread: loopThread})
		if err != nil {
			t.Fatal(err)
		}
		live := liveSlots()
		for _, c := range []struct {
			size  int
			known bool
		}{
			{1, true}, {100, true}, {4096, true}, {16 << 10, true}, {64 << 10, true}, {200000, true},
			{100, false}, {3000, false}, {5000, false}, {20000, false}, {70000, false}, {200000, false},
		} {
			before := fusion.ReadStats()
			payload := make([]byte, c.size)
			for i := range payload {
				payload[i] = byte(i*7 + c.size)
			}
			sum := sha256.Sum256(payload)
			want := fmt.Sprintf("%d %s True", c.size, hex.EncodeToString(sum[:]))
			r := allocRequest()
			r.Method = "POST"
			r.URL, _ = url.Parse("http://127.0.0.1:8000/upload")
			if c.known {
				r.ContentLength = int64(c.size)
				r.Body = io.NopCloser(bytes.NewReader(payload))
			} else {
				r.ContentLength = -1
				r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(payload[:c.size/2]), bytes.NewReader(payload[c.size/2:])))
			}
			w := &countWriter{h: http.Header{}}
			s.ServeHTTP(w, r)
			if w.status != 200 || string(w.body) != want {
				t.Fatalf("LoopThread %v, %d bytes (known %v): status %d, %q; want %q", loopThread, c.size, c.known, w.status, w.body, want)
			}
			after := fusion.ReadStats()
			takes, moves := after.Takes-before.Takes, after.Moves-before.Moves
			t.Logf("LoopThread %v, %d bytes (known %v): %d takes, %d moves", loopThread, c.size, c.known, takes, moves)
			switch {
			case c.size >= 2 && (c.size <= fusion.MaxCap || !c.known) && takes == 0:
				t.Errorf("LoopThread %v, %d bytes (known %v): no fused slot taken", loopThread, c.size, c.known)
			case c.known && c.size > fusion.MaxCap && takes != int64((c.size+fusion.MaxCap-1)/fusion.MaxCap):
				// One slot per BodyChunk (64 KiB) chunk, each of the length left.
				t.Errorf("LoopThread %v, %d bytes: %d takes for its 64 KiB chunks", loopThread, c.size, takes)
			case !c.known && c.size > 4<<10 && moves == 0:
				t.Errorf("LoopThread %v, %d bytes of unknown length: no move to a larger class", loopThread, c.size)
			}
		}
		asgi.WaitIdle(s, 10*time.Second)
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for liveSlots() != live && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got := liveSlots(); got != live {
			t.Errorf("LoopThread %v: %d slots live after the requests, %d before", loopThread, got, live)
		}
	}
}

// dropapp answers with its request body's length. Its lifespan startup gives the loop a
// default executor whose shutdown(wait=False) calls gate, when the test sets it: the
// loop thread is then in loop.close(), past its last poll and before the loop drops the
// events it has not polled (goaio close_loop).
const dropapp = `
import asyncio, concurrent.futures

gate = None

class _Executor(concurrent.futures.ThreadPoolExecutor):
    def shutdown(self, wait=True, **kw):
        super().shutdown(wait, **kw)
        if not wait and gate is not None:
            gate()

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                asyncio.get_running_loop().set_default_executor(_Executor(1))
                await send({"type": "lifespan.startup.complete"})
            else:
                await send({"type": "lifespan.shutdown.complete"})
                return
    m = await receive()
    await send({"type": "http.response.start", "status": 200, "headers": []})
    await send({"type": "http.response.body", "body": b"%d" % len(m["body"])})
`

// setDropGate sets dropapp's gate to fn, run with the thread state released (nil: None).
func setDropGate(t *testing.T, fn func()) {
	t.Helper()
	var v any
	if fn != nil {
		v = py.Func(func([]*py.Object, py.Kwargs) (any, error) {
			py.Release(fn)
			return nil, nil
		})
	}
	err := py.Do(func() error {
		m, err := py.Import("dropapp")
		if err != nil {
			return err
		}
		defer m.Close()
		return m.SetAttr("gate", v)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// gatedBody is a request body whose first Read reports that ServeHTTP reads it
// (started), and which then reads what the test writes to its pipe.
type gatedBody struct {
	started chan struct{}
	once    sync.Once
	r       *io.PipeReader
}

func (b *gatedBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	return b.r.Read(p)
}

func (b *gatedBody) Close() error { return b.r.Close() }

// A request's first body chunk that reaches its loop thread's queue too late is never
// converted: the loop closes without polling it again and drops it, or it is posted
// after the loop closed. Its fused slot (the fusion on) or the reference its lease holds
// on the request (the fusion off) must be released all the same, when the worker
// detaches or at once. The request is held in ServeHTTP, reading its body, while the
// server closes; its body is let through as the loop thread is in loop.close() (gate),
// or once Close has returned.
func TestDroppedBodyPost(t *testing.T) {
	t.Logf("fusion on: %v", fusion.On())
	for _, after := range []bool{false, true} {
		name := "queued as the loop closes"
		if after {
			name = "posted after the loop closed"
		}
		t.Run(name, func(t *testing.T) { testDroppedBodyPost(t, after) })
	}
}

func testDroppedBodyPost(t *testing.T, after bool) {
	const wait = 10 * time.Second
	live := liveSlots()
	s, err := asgi.New("dropapp:app", asgi.Options{Workers: 1, LoopThread: true})
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), 100)
	post := func(body io.ReadCloser) *http.Request {
		r := allocRequest()
		r.Method, r.ContentLength, r.Body = "POST", int64(len(payload)), body
		r.URL, _ = url.Parse("http://127.0.0.1:8000/upload")
		return r
	}
	// Served as usual first: the fused body's lease follows its values.
	w := &countWriter{h: http.Header{}}
	s.ServeHTTP(w, post(io.NopCloser(bytes.NewReader(payload))))
	if w.status != 200 || string(w.body) != "100" {
		t.Fatalf("a request served before the close: status %d, %q", w.status, w.body)
	}

	entered, proceed := make(chan struct{}), make(chan struct{})
	if !after {
		setDropGate(t, func() { close(entered); <-proceed })
		defer setDropGate(t, nil)
	}
	pr, pw := io.Pipe()
	body := &gatedBody{started: make(chan struct{}), r: pr}
	r := post(body)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	r = r.WithContext(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		s.ServeHTTP(&countWriter{h: http.Header{}}, r)
	}()
	select {
	case <-body.started:
	case <-time.After(wait):
		t.Fatal("ServeHTTP never read the body")
	}
	held, ok := asgi.ServingRequest(s)
	if !ok {
		t.Fatalf("%d requests registered, want 1", asgi.Requests(s))
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close(context.Background()) }()
	if after {
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
	} else {
		select {
		case <-entered:
		case <-time.After(wait):
			close(proceed)
			t.Fatal("the loop thread never reached loop.close() (the gate)")
		}
	}
	if _, err := pw.Write(payload); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	if !after {
		// Let the post reach the loop's queue, then let the loop close and drop it.
		deadline := time.Now().Add(wait)
		for asgi.PostedBodies(s) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if asgi.PostedBodies(s) == 0 {
			close(proceed)
			t.Fatal("the body was never posted")
		}
		time.Sleep(20 * time.Millisecond)
		close(proceed)
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
	}
	cancel() // ServeHTTP waits for actions nobody sends any more
	select {
	case <-served:
	case <-time.After(wait):
		t.Fatal("ServeHTTP did not return once its client was gone")
	}
	if n := asgi.PostedBodies(s); n != 0 {
		t.Errorf("%d body posts still tracked after the worker detached", n)
	}
	deadline := time.Now().Add(2 * time.Second)
	for liveSlots() != live && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := liveSlots(); got != live {
		t.Errorf("%d fused slots live after the dropped post, %d before: its slot was never released", got, live)
	}
	if held() {
		t.Errorf("the request is still held after the dropped post and ServeHTTP's return: its lease's reference was never released")
	}
}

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
		if err := s.Shutdown(context.Background()); err != nil {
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

// dropapp answers with its request body's length: the first chunk's, or, at /receive,
// the first two's. At /release, it answers with BODY, a body asgi writes from the object
// itself (above maxCopiedBody). Its lifespan startup gives the loop a default executor
// whose shutdown(wait=False) calls gate, when the test sets it: the loop thread is then
// in loop.close(), past its last poll and before the loop drops the events it has not
// polled (goaio close_loop).
const dropapp = `
import asyncio, concurrent.futures

gate = None
BODY = bytes(8192)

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
    if scope["path"] == "/release":
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": BODY})
        return
    m = await receive()
    n, more = len(m["body"]), m["more_body"]
    del m  # a fused first chunk's slot is free again
    if scope["path"] == "/receive" and more:
        m = await receive()
        n += len(m["body"])
        del m
    await send({"type": "http.response.start", "status": 200, "headers": []})
    await send({"type": "http.response.body", "body": b"%d" % n})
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

// gatedBody is a request body that reads head first, then reports that ServeHTTP reads
// on (started), and then reads what the test writes to its pipe, reporting when it has
// read want bytes of it, or its end (drained): ServeHTTP posts the chunk next.
type gatedBody struct {
	head    []byte
	started chan struct{}
	once    sync.Once
	r       *io.PipeReader

	want, got int
	drained   chan struct{}
	dOnce     sync.Once
}

func newGatedBody(head []byte, r *io.PipeReader, want int) *gatedBody {
	return &gatedBody{head: head, started: make(chan struct{}), r: r, want: want, drained: make(chan struct{})}
}

func (b *gatedBody) Read(p []byte) (int, error) {
	if len(b.head) > 0 {
		n := copy(p, b.head)
		b.head = b.head[n:]
		return n, nil
	}
	b.once.Do(func() { close(b.started) })
	n, err := b.r.Read(p)
	if b.got += n; b.got >= b.want || err != nil {
		b.dOnce.Do(func() { close(b.drained) })
	}
	return n, err
}

func (b *gatedBody) Close() error { return b.r.Close() }

// A request's first body chunk that reaches its loop thread's queue too late is never
// converted: the loop closes without polling it again and drops it, or it is posted
// after the loop closed. Its fused slot (the fusion on) or the reference its lease holds
// on the request (the fusion off) must be released all the same, by aio's Drop
// (aio.Dropper): at close_loop, or at once. The request is held in ServeHTTP, reading its body, while the
// server closes; its body is let through as the loop thread is in loop.close() (gate),
// or once Shutdown has returned.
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
	// Served as usual first.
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
	body := newGatedBody(nil, pr, len(payload))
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
	go func() { closed <- s.Shutdown(context.Background()) }()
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
		select {
		case <-body.drained:
		case <-time.After(wait):
			close(proceed)
			t.Fatal("ServeHTTP never read the body to its end")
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

// A receive() chunk (a body longer than BodyChunk, inline) posted to the loop thread too
// late is dropped as the first chunk is (TestDroppedBodyPost): its fused slot (a "b" post
// of a *fusion.Bytes) or its receive buffer's lease (readPosted) must be released all the
// same. A BodyChunk above fusion.MaxCap makes the
// chunk a lease with the fusion on too. The request is held in ServeHTTP reading its
// second chunk, which the application waits for, while the server closes; with no
// shutdown grace (ShutdownGrace -1), Shutdown cancels it at once, so that the loop closes
// before the chunk arrives.
func TestDroppedReceivePost(t *testing.T) {
	t.Logf("fusion on: %v", fusion.On())
	for _, chunk := range []int{4 << 10, 2 * fusion.MaxCap} {
		for _, after := range []bool{false, true} {
			kind := "a lease"
			if fusion.On() && chunk <= fusion.MaxCap {
				kind = "fused"
			}
			name := fmt.Sprintf("%s chunk of %d bytes ", kind, chunk)
			if after {
				name += "posted after the loop closed"
			} else {
				name += "queued as the loop closes"
			}
			t.Run(name, func(t *testing.T) { testDroppedReceivePost(t, chunk, kind == "fused", after) })
		}
	}
}

func testDroppedReceivePost(t *testing.T, chunk int, fused, after bool) {
	const wait = 10 * time.Second
	live := liveSlots()
	s, err := asgi.New("dropapp:app", asgi.Options{Workers: 1, BodyChunk: chunk, ShutdownGrace: -1})
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), 2*chunk)
	post := func(body io.ReadCloser) *http.Request {
		r := allocRequest()
		r.Method, r.ContentLength, r.Body = "POST", int64(len(payload)), body
		r.URL, _ = url.Parse("http://127.0.0.1:8000/receive")
		return r
	}
	w := &countWriter{h: http.Header{}}
	s.ServeHTTP(w, post(io.NopCloser(bytes.NewReader(payload))))
	if want := fmt.Sprint(len(payload)); w.status != 200 || string(w.body) != want {
		t.Fatalf("a request served before the close: status %d, %q, want %s", w.status, w.body, want)
	}

	entered, proceed := make(chan struct{}), make(chan struct{})
	if !after {
		setDropGate(t, func() { close(entered); <-proceed })
		defer setDropGate(t, nil)
	}
	pr, pw := io.Pipe()
	body := newGatedBody(payload[:chunk], pr, len(payload)-chunk)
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
	case <-body.started: // receive() asked for the second chunk
	case <-time.After(wait):
		t.Fatal("ServeHTTP never read the second chunk")
	}
	held, ok := asgi.ServingRequest(s)
	if !ok {
		t.Fatalf("%d requests registered, want 1", asgi.Requests(s))
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Shutdown(context.Background()) }()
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
	if _, err := pw.Write(payload[chunk:]); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	if !after {
		select {
		case <-body.drained:
		case <-time.After(wait):
			close(proceed)
			t.Fatal("ServeHTTP never read the second chunk to its end")
		}
		time.Sleep(20 * time.Millisecond) // the post reaches the loop's queue
		// The post is the kind meant: a fused chunk's slot is live while it waits.
		if got := liveSlots() > live; got != fused {
			close(proceed)
			t.Fatalf("a fused slot live while the post waits: %v, want %v", got, fused)
		}
		close(proceed)
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	select {
	case <-served:
	case <-time.After(wait):
		t.Fatal("ServeHTTP did not return once its client was gone")
	}
	deadline := time.Now().Add(2 * time.Second)
	for liveSlots() != live && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := liveSlots(); got != live {
		t.Errorf("%d fused slots live after the dropped receive() chunk, %d before: its slot was never released", got, live)
	}
	if held() {
		t.Errorf("the request is still held after the dropped receive() chunk and ServeHTTP's return: its lease's reference was never released")
	}
}

// blockedWriter is a ResponseWriter whose first Write reports that it started (writing)
// and returns once the test lets it (proceed).
type blockedWriter struct {
	countWriter
	writing, proceed chan struct{}
	once             sync.Once
}

func (w *blockedWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.writing); <-w.proceed })
	return w.countWriter.Write(b)
}

// bodyRefs returns the references to dropapp.BODY, plus a constant.
func bodyRefs(t *testing.T) int64 {
	t.Helper()
	var n int64
	err := py.Do(func() error {
		o, err := py.Eval("__import__('sys').getrefcount(__import__('dropapp').BODY)")
		if err != nil {
			return err
		}
		defer o.Close()
		n, err = o.Int64()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A response body written from the Python object itself holds a reference to it until
// ServeHTTP has written it, which the worker's Python thread then drops (worker.release).
// A write that ends after the server closed (Shutdown does not wait for requests) must
// still drop it: no poll (LoopThread) and no holder (inline) comes to do it any more.
func TestReleaseAfterClose(t *testing.T) {
	for _, loopThread := range []bool{false, true} {
		t.Run(fmt.Sprintf("LoopThread=%v", loopThread), func(t *testing.T) {
			const wait = 10 * time.Second
			s, err := asgi.New("dropapp:app", asgi.Options{Workers: 1, LoopThread: loopThread})
			if err != nil {
				t.Fatal(err)
			}
			base := bodyRefs(t)
			r := allocRequest()
			r.URL, _ = url.Parse("http://127.0.0.1:8000/release")
			w := &blockedWriter{countWriter: countWriter{h: http.Header{}},
				writing: make(chan struct{}), proceed: make(chan struct{})}
			served := make(chan struct{})
			go func() {
				defer close(served)
				s.ServeHTTP(w, r)
			}()
			select {
			case <-w.writing:
			case <-time.After(wait):
				t.Fatal("ServeHTTP never wrote the body")
			}
			// The application has returned; the action holds BODY.
			deadline := time.Now().Add(wait)
			for bodyRefs(t) != base+1 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if got := bodyRefs(t); got != base+1 {
				close(w.proceed)
				t.Fatalf("%d references to the body while it is written, want %d", got, base+1)
			}
			if err := s.Shutdown(context.Background()); err != nil {
				close(w.proceed)
				t.Fatal(err)
			}
			close(w.proceed)
			select {
			case <-served:
			case <-time.After(wait):
				t.Fatal("ServeHTTP did not return")
			}
			if w.status != 200 || len(w.body) != 8192 {
				t.Fatalf("status %d, %d bytes", w.status, len(w.body))
			}
			if got := bodyRefs(t); got != base {
				t.Errorf("%d references to the body after its write ended, %d before: the reference was never dropped", got, base)
			}
		})
	}
}

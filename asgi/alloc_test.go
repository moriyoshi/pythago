package asgi_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/asgi"
)

// allocapp answers like the benchmarks' hello application: a fixed head and body, all
// in the first call (inline, nothing awaits).
const allocapp = `
HEAD = {"type": "http.response.start", "status": 200,
        "headers": [(b"content-type", b"text/plain"), (b"content-length", b"13")]}
BODY = {"type": "http.response.body", "body": b"Hello, world!"}

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                await send({"type": "lifespan.startup.complete"})
            else:
                await send({"type": "lifespan.shutdown.complete"})
                return
    await send(HEAD)
    await send(BODY)
`

// discardWriter is an http.ResponseWriter that keeps nothing but the status, so that
// what a request allocates is the server's (Header's map is cleared and reused).
type discardWriter struct {
	h      http.Header
	status int
	n      int
}

func (w *discardWriter) Header() http.Header         { return w.h }
func (w *discardWriter) WriteHeader(status int)      { w.status = status }
func (w *discardWriter) Write(b []byte) (int, error) { w.n += len(b); return len(b), nil }

// allocRequest is a GET as net/http hands it to a handler: a client and a local address,
// a few headers, no body.
func allocRequest() *http.Request {
	r, _ := http.NewRequest("GET", "http://127.0.0.1:8000/hello", nil)
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("User-Agent", "alloc-test")
	r.Header.Set("Accept", "*/*")
	r.Host = "127.0.0.1:8000"
	r.Body = http.NoBody
	local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8000}
	return r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, local))
}

func serveAlloc(t testing.TB, s *asgi.Server, r *http.Request, w *discardWriter) {
	clear(w.h)
	w.status, w.n = 0, 0
	s.ServeHTTP(w, r)
	if w.status != 200 || w.n != 13 {
		t.Fatalf("status %d, %d body bytes; want 200 and 13", w.status, w.n)
	}
}

// maxInlineAllocs is what one inline request allocates in Go (ServeHTTP to the response,
// the application's Python aside), as measured: 2, the response fields (one string and
// the header values). The arguments box nothing since serve_inline is called with
// py.Arg values (CallArgs, 2026-11-29): as an []any they cost 5 more (raw_path, path,
// packed headers, h, the client's address), and 2 more with a query and a body
// (TestInlineAllocsUpload). py's dispatch of respond allocates nothing since its call
// scopes (it was 2, its argument slots, before).
// It was 37 before requests were recycled (request, kick channel, action queue, header
// pairs, body copy), the arguments built in the holder's reused array instead of a scope
// tuple and a slice per request, and the server address cached per worker without
// formatting it.
const maxInlineAllocs = 2

// TestInlineAllocs pins the Go allocations of one inline request.
func TestInlineAllocs(t *testing.T) {
	s, err := asgi.New("allocapp:app", asgi.Options{Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	r := allocRequest()
	w := &discardWriter{h: http.Header{}}
	for range 100 { // warm: the pool, the address cache, map buckets
		serveAlloc(t, s, r, w)
	}
	if err := asgi.WaitIdle(s, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	got := testing.AllocsPerRun(2000, func() { serveAlloc(t, s, r, w) })
	t.Logf("allocations per inline request: %v", got)
	if got > maxInlineAllocs {
		t.Errorf("an inline request allocates %v times, want at most %d (go test -run TestInlineAllocs -memprofile m -memprofilerate 1 shows where)",
			got, maxInlineAllocs)
	}
}

// TestInlineAllocsUpload: a POST with a query string and a 1 KiB body read into the
// request's memory allocates no more than a GET: the query and the body are passed as
// py.Bytes, not boxed (as an []any, 9). With PYTHAGO_TEST_FUSION=1 the body is read into
// a fused slot, which costs 2 of its own: the *fusion.Bytes, and readFusedBody's
// one-byte probe for the end of the body, which escapes into Read (as an []any, 10).
func TestInlineAllocsUpload(t *testing.T) {
	want := float64(maxInlineAllocs)
	if os.Getenv("PYTHAGO_TEST_FUSION") == "1" {
		want += 2
	}
	s, err := asgi.New("allocapp:app", asgi.Options{Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	payload := bytes.Repeat([]byte("x"), 1<<10)
	body := bytes.NewReader(payload)
	r := allocRequest()
	r.Method = "POST"
	r.URL.RawQuery = "a=1&b=2"
	r.ContentLength = int64(len(payload))
	r.Body = io.NopCloser(body)
	w := &discardWriter{h: http.Header{}}
	serve := func() {
		body.Reset(payload)
		serveAlloc(t, s, r, w)
		if body.Len() != 0 {
			t.Fatalf("%d body bytes not read", body.Len())
		}
	}
	for range 100 {
		serve()
	}
	if err := asgi.WaitIdle(s, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	got := testing.AllocsPerRun(2000, serve)
	t.Logf("allocations per inline upload: %v", got)
	if got > want {
		t.Errorf("an inline upload allocates %v times, want at most %v", got, want)
	}
}

// TestInlineAllocsHeadFlush: Options.HeadFlush costs an inline request no allocation in
// "first-body" and "suspend" mode (the head goes with the body, nothing suspends);
// "immediate" sends the head in a call of its own.
func TestInlineAllocsHeadFlush(t *testing.T) {
	for _, mode := range []string{"first-body", "suspend", "immediate"} {
		t.Run(mode, func(t *testing.T) {
			s, err := asgi.New("allocapp:app", asgi.Options{Workers: 1, HeadFlush: mode})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Shutdown(context.Background())
			r := allocRequest()
			w := &discardWriter{h: http.Header{}}
			for range 100 {
				serveAlloc(t, s, r, w)
			}
			if err := asgi.WaitIdle(s, 10*time.Second); err != nil {
				t.Fatal(err)
			}
			got := testing.AllocsPerRun(2000, func() { serveAlloc(t, s, r, w) })
			t.Logf("allocations per inline request: %v", got)
			if mode != "immediate" && got > maxInlineAllocs {
				t.Errorf("an inline request allocates %v times, want at most %d", got, maxInlineAllocs)
			}
		})
	}
}

// BenchmarkInlineRequestHeadFlush is BenchmarkInlineRequest in each Options.HeadFlush
// mode.
func BenchmarkInlineRequestHeadFlush(b *testing.B) {
	for _, lt := range []bool{false, true} {
		for _, mode := range []string{"first-body", "suspend", "immediate"} {
			b.Run(fmt.Sprintf("LoopThread=%v/%s", lt, mode), func(b *testing.B) {
				s, err := asgi.New("allocapp:app", asgi.Options{Workers: 1, LoopThread: lt, HeadFlush: mode})
				if err != nil {
					b.Fatal(err)
				}
				defer s.Shutdown(context.Background())
				r := allocRequest()
				w := &discardWriter{h: http.Header{}}
				serveAlloc(b, s, r, w)
				asgi.WaitIdle(s, 10*time.Second)
				b.ReportAllocs()
				for b.Loop() {
					serveAlloc(b, s, r, w)
				}
			})
		}
	}
}

func BenchmarkInlineRequest(b *testing.B) {
	s, err := asgi.New("allocapp:app", asgi.Options{Workers: 1})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	r := allocRequest()
	w := &discardWriter{h: http.Header{}}
	serveAlloc(b, s, r, w)
	asgi.WaitIdle(s, 10*time.Second)
	b.ReportAllocs()
	for b.Loop() {
		serveAlloc(b, s, r, w)
	}
}

// allocstream streams ?n small SSE events (more_body, 30-odd bytes each, made before the
// request so that Python's own work stays out of the count) and ends; ?burst sends them
// back to back, otherwise it suspends after each one (asyncio.sleep(0)), as a stream of
// events spaced in time does: the response's goroutine writes each before the next.
const allocstream = `
import asyncio
from urllib.parse import parse_qs

HEAD = {"type": "http.response.start", "status": 200,
        "headers": [(b"content-type", b"text/event-stream")]}
END = {"type": "http.response.body", "body": b""}
EVENTS = [{"type": "http.response.body", "body": b"data: %08d 0123456789abcdef\n\n" % i,
           "more_body": True} for i in range(1024)]

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                await send({"type": "lifespan.startup.complete"})
            else:
                await send({"type": "lifespan.shutdown.complete"})
                return
    q = parse_qs(scope["query_string"].decode())
    n = int(q["n"][0])
    burst = "burst" in q
    await send(HEAD)
    for i in range(n):
        await send(EVENTS[i & 1023])
        if not burst:
            await asyncio.sleep(0)
    for i in range(int(q.get("paced", ["0"])[0])):  # then events spaced 5 ms apart
        await asyncio.sleep(0.005)
        await send(EVENTS[i & 1023])
    await send(END)
`

// flushWriter is a discardWriter that can flush, as net/http's writers can: ServeHTTP
// flushes after each more_body chunk. A slow one sleeps every 256 writes, as a client
// that reads slower than the application sends: the queue fills to HighWater, and
// send() waits for it to drain.
type flushWriter struct {
	discardWriter
	slow   bool
	writes int
}

func (w *flushWriter) Flush() {}

func (w *flushWriter) Write(b []byte) (int, error) {
	if w.writes++; w.slow && w.writes%256 == 0 {
		time.Sleep(200 * time.Microsecond)
	}
	return w.discardWriter.Write(b)
}

// streamEvents serves one /?n=n[&burst] of allocstream into w.
func streamEvents(t testing.TB, s *asgi.Server, n int, burst bool, w *flushWriter) {
	r := allocRequest()
	r.URL.RawQuery = "n=" + strconv.Itoa(n)
	if burst {
		r.URL.RawQuery += "&burst=1"
	}
	clear(w.h)
	w.status, w.n = 0, 0
	s.ServeHTTP(w, r)
	if w.status != 200 || w.n != n*len("data: 00000000 0123456789abcdef\n\n") {
		t.Fatalf("status %d, %d body bytes; want 200 and %d events", w.status, w.n, n)
	}
}

// maxEventAllocs is what one small more_body event of a stream allocates in Go, by
// burst, as measured. In a burst, nothing: the chunk is copied into the request's chunk
// ring (it was 1, the chunk's copy). Paced, nothing either: each suspension's loop
// iteration cost 4 (aio's poll converted its result with py.From: the object, its
// cleanup, and the list) until poll built it into a py.ListResult (2026-11-28).
var maxEventAllocs = map[bool]float64{false: 0.1, true: 0.1}

// maxEventBytes bounds the bytes allocated per event in a burst (of 100000 events: the
// queue's two arrays and the chunk ring grow once per response, to about 1.3 MB),
// measured at 10-30. It was about 400: the chunk's copy (48) and, mostly, the queue's
// arrays, grown anew each time the response's goroutine took the queue (a burst queues
// up to HighWater: 2000 actions of these events); the response now keeps both arrays
// while they are used (about 200 when it dropped one at the first small batch, and 13 to
// 120, by how the host scheduled the burst, while it dropped one after 32 small swaps in
// a row: TestStreamArraysDropped). Measured at 5-20 on Linux since (2026-11-29).
const maxEventBytes = 100

// TestStreamEventAllocs pins the Go allocations per event of a stream of small
// more_body events (SSE), inline and on the loop thread, paced and in a burst, to a fast
// client and, in a burst, to a slow one (backpressure: the queue's arrays are reused).
func TestStreamEventAllocs(t *testing.T) {
	const n = 100000
	for _, lt := range []bool{false, true} {
		for _, c := range []struct{ burst, slow bool }{{false, false}, {true, false}, {true, true}} {
			t.Run(fmt.Sprintf("LoopThread=%v/burst=%v/slow=%v", lt, c.burst, c.slow), func(t *testing.T) {
				s, err := asgi.New("allocstream:app", asgi.Options{Workers: 1, LoopThread: lt})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Shutdown(context.Background())
				w := &flushWriter{discardWriter: discardWriter{h: http.Header{}}, slow: c.slow}
				streamEvents(t, s, 2000, c.burst, w) // warm
				got := testing.AllocsPerRun(2, func() { streamEvents(t, s, n, c.burst, w) }) / n
				// Bytes at the test's GOMAXPROCS (AllocsPerRun sets 1): with the
				// response's goroutine and Python running at once, the batches it takes
				// alternate in size, which the queue's arrays must survive.
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				streamEvents(t, s, n, c.burst, w)
				streamEvents(t, s, n, c.burst, w)
				runtime.ReadMemStats(&after)
				bytes := float64(after.TotalAlloc-before.TotalAlloc) / (2 * n)
				t.Logf("allocations per event: %.3f, %.1f bytes (GOMAXPROCS %d)", got, bytes, runtime.GOMAXPROCS(0))
				if got > maxEventAllocs[c.burst] {
					t.Errorf("an event allocates %.3f times, want at most %v (go test -run TestStreamEventAllocs -memprofile m -memprofilerate 1 shows where)",
						got, maxEventAllocs[c.burst])
				}
				if c.burst && bytes > maxEventBytes {
					t.Errorf("an event allocates %.1f bytes, want at most %d (-memprofile shows where)", bytes, maxEventBytes)
				}
			})
		}
	}
}

// TestStreamArraysDropped: a response keeps the queue arrays a burst grew while the
// burst goes on, whatever the scheduler does to the sizes of its batches, and drops them
// once the stream has calmed down (its swaps used little of them for keepQuiet):
// TestStreamEventAllocs's bytes per event are the arrays it grows again. A burst to a
// fast client takes batches of all sizes, mostly small: a count of small swaps in a row
// dropped an array about every 1000 events (a busy host's run of small ones between two
// the scheduler let grow), and the next large batch grew it again. Now each of the two
// arrays is dropped at most once per keepQuiet, which is what the bounds allow, however
// long the host takes.
func TestStreamArraysDropped(t *testing.T) {
	s, err := asgi.New("allocstream:app", asgi.Options{Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	var drops atomic.Int32
	asgi.OnDrop(s, func() { drops.Add(1) })
	maxDrops := func(took, quiet time.Duration) int32 { return 2 * (int32(took/quiet) + 1) }

	quiet := time.Second
	restore := asgi.SetKeepQuiet(quiet)
	defer restore()
	w := &flushWriter{discardWriter: discardWriter{h: http.Header{}}}
	start := time.Now()
	streamEvents(t, s, 100000, true, w)
	took := time.Since(start)
	if n, most := drops.Load(), maxDrops(took, quiet); n > most {
		t.Errorf("a burst of 100000 events to a fast client (%v): %d queue arrays dropped; want at most %d", took, n, most)
	}

	// A burst to a slow client (it queues up to HighWater: the arrays grow), then 500 ms
	// or more of events 5 ms apart, which use little of them.
	quiet = 200 * time.Millisecond
	asgi.SetKeepQuiet(quiet)
	drops.Store(0)
	w.slow = true
	const burst, paced = 20000, 100
	r := allocRequest()
	r.URL.RawQuery = fmt.Sprintf("n=%d&burst=1&paced=%d", burst, paced)
	clear(w.h)
	w.status, w.n = 0, 0
	start = time.Now()
	s.ServeHTTP(w, r)
	took = time.Since(start)
	if w.status != 200 || w.n != (burst+paced)*len("data: 00000000 0123456789abcdef\n\n") {
		t.Fatalf("status %d, %d body bytes; want 200 and %d events", w.status, w.n, burst+paced)
	}
	if n, most := drops.Load(), maxDrops(took, quiet); n < 1 || n > most {
		t.Errorf("a burst, then paced events (%v): %d queue arrays dropped; want the burst's, at most %d", took, n, most)
	}
}

// BenchmarkStreamEvents streams b.N small events in one response; per op is per event.
func BenchmarkStreamEvents(b *testing.B) {
	for _, lt := range []bool{false, true} {
		for _, burst := range []bool{false, true} {
			b.Run(fmt.Sprintf("LoopThread=%v/burst=%v", lt, burst), func(b *testing.B) {
				s, err := asgi.New("allocstream:app", asgi.Options{Workers: 1, LoopThread: lt})
				if err != nil {
					b.Fatal(err)
				}
				defer s.Shutdown(context.Background())
				w := &flushWriter{discardWriter: discardWriter{h: http.Header{}}}
				streamEvents(b, s, 2000, burst, w)
				b.ReportAllocs()
				b.ResetTimer()
				streamEvents(b, s, b.N, burst, w)
			})
		}
	}
}

// Package asgi serves an ASGI application from Go: a Server is an http.Handler, so the
// application runs behind net/http (HTTP/1.1, HTTP/2, TLS, keep-alive and slow clients
// are Go's) and can share a mux with Go handlers.
//
// Each worker is a Python thread running a goaio.GoEventLoop, with its own ASGI lifespan
// (as each uvicorn worker process has). A request's goroutine runs app(scope, receive,
// send) itself, as an eager task of a worker's loop, together with the requests that
// arrive meanwhile; a request that awaits continues on the loop's thread (with
// Options.LoopThread, every request is posted there). send() queues response actions that
// the goroutine performs (the body is written from the bytes objects, without copying),
// and receive() asks the goroutine for more of the request body.
//
//	cfg := py.Config{Environment: venv}
//	asgi.Configure(&cfg)
//	py.Init(cfg)
//	srv, err := asgi.New("myapp:app", asgi.Options{})
//	hs := &http.Server{Addr: ":8000", Handler: srv, ReadHeaderTimeout: 10 * time.Second}
//	hs.ListenAndServe()
//
// Set http.Server timeouts: without ReadHeaderTimeout a client can hold a connection
// open forever by sending its headers slowly.
//
// A Server stops as an http.Server does, and as uvicorn does. Shutdown is the graceful
// stop: after the http.Server's Shutdown (which drains HTTP requests), it closes each
// open WebSocket with 1012 and delivers websocket.disconnect (code 1012) to its
// application, lets running tasks return on their own for Options.ShutdownGrace (no
// limit by default, as uvicorn's --timeout-graceful-shutdown) or until its ctx ends,
// cancels those that have not, and runs the lifespan shutdown. Close is the immediate
// stop, uvicorn's second Ctrl+C: on its own or while a Shutdown runs, it ends the wait,
// skips the lifespan shutdown and leaves what still runs to be cancelled as the workers
// stop. Both return once the workers' threads have exited, so py.Finalize may follow,
// and both may be called again, in any order (defer srv.Close() next to an explicit
// Shutdown is fine).
//
// Go owns the process's signals, so an application that learns of the stop by hooking
// uvicorn's (its Server.handle_exit, or the SIGTERM handler) never does. Options.StopHook
// names a callable each worker calls as the stop begins, before anything is closed or
// waited for. sse-starlette's EventSourceResponse streams, for one, run until the client
// leaves unless sse_starlette.sse.AppStatus.should_exit is set; with
//
//	# app.py
//	from sse_starlette.sse import AppStatus
//
//	def stopping():
//	    AppStatus.should_exit = True
//
// and asgi.Options{StopHook: "app:stopping"}, Shutdown ends them as uvicorn's first Ctrl+C
// does, and their tasks return within the grace.
//
// The scope's spec_version is 2.4: once the client has gone away, send() raises
// pythago_asgi.ClientDisconnected (an OSError), for HTTP as for WebSockets, which is how
// Starlette's StreamingResponse stops its generator; also before the loop has delivered
// the disconnect, which it never would to an application whose sends never wait (they
// never let it run), once Go is done with the request. It is not logged as the
// application's error, nor is an exception raised in direct response to it (its
// __cause__ or __context__), as Starlette's ClientDisconnect is; one raised while that is
// handled is.
package asgi

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/moriyoshi/pythago/aio"
	"github.com/moriyoshi/pythago/internal/arena"
	"github.com/moriyoshi/pythago/internal/fusion"
	"github.com/moriyoshi/pythago/py"
)

//go:embed pythago_asgi.py
var source string

// Configure makes the ASGI support importable in the interpreter cfg configures (it also
// configures package aio). Call it before py.Init.
func Configure(cfg *py.Config) {
	aio.AddSource("pythago_asgi", source)
	aio.Configure(cfg)
	if cfg.Modules == nil {
		cfg.Modules = map[string]map[string]any{}
	}
	cfg.Modules["_pythago_asgi"] = module()
}

// Options configure a Server.
type Options struct {
	// Workers is the number of event loops (Python threads). The default is 1 with the
	// GIL, where more loops only contend for it, and GOMAXPROCS on free-threaded builds.
	Workers int
	// RootPath is the ASGI root_path: the path prefix the application is mounted under.
	RootPath string
	// Lifespan is "auto" (the default: run the lifespan protocol if the application
	// supports it), "on" (it must) or "off".
	Lifespan string
	// BodyChunk is the most request body passed per http.request message (default 64 KiB).
	BodyChunk int
	// HighWater is how much response body may be queued for a request before send()
	// waits for the client (default 64 KiB).
	HighWater int
	// WebSocketMaxMessage limits incoming WebSocket messages (default 16 MiB, as
	// uvicorn); a larger one closes the connection (1009).
	WebSocketMaxMessage int64
	// WebSocketOrigins are host patterns (path.Match; "scheme://host" when the pattern
	// has "://") of browser origins allowed besides the request's own host.
	WebSocketOrigins []string
	// WebSocketAnyOrigin skips the origin check, leaving it to the application.
	// Without one, any web page can open a WebSocket with the user's cookies.
	WebSocketAnyOrigin bool
	// PathSendRoots, if set, confines http.response.pathsend to files under these
	// directories (os.Root: no ".." or symlink escapes). Otherwise any file the process
	// can read may be sent, as the application could read it itself.
	PathSendRoots []string
	// LoopThread hands every HTTP request to the worker's loop thread. By default
	// requests run inline instead: the goroutine serving a request runs the application
	// as an eager task on the worker's event loop, and so do the requests that arrive
	// while it does (flat combining), while the loop thread is kept out. A request that
	// awaits anything the event loop must deliver continues on the loop thread. Inline,
	// application code runs on whichever thread served it, so threading.local and thread
	// identity are per batch, not per request (contextvars are unaffected); LoopThread
	// gives each worker's requests one thread, at a small cost (on one core, CPython 3.13:
	// 56.3k req/s against 58.9k inline). WebSockets always go through the loop thread.
	LoopThread bool
	// ShutdownGrace is how long Shutdown lets the tasks of running requests and WebSockets
	// return on their own before it cancels them, as uvicorn's
	// --timeout-graceful-shutdown. Zero, the default, sets no limit, as uvicorn's default
	// does: Shutdown waits for them until its ctx ends. A negative grace cancels them at
	// once (open WebSockets still get their 1012 close and websocket.disconnect first).
	ShutdownGrace time.Duration
	// StopHook names a Python callable, "module:attribute" as the application is named,
	// that tells the application the server is stopping: each worker imports it as it
	// starts (an import error fails New) and calls it, with no arguments, on its event
	// loop as the stop begins (Shutdown, or Close without one), before anything else:
	// before its WebSockets are closed and before it waits for any task. That is where
	// uvicorn's signal handler would have told the application (see the package doc).
	// The hook runs once per worker, so it must be idempotent when shared state is all
	// it sets. If it returns an awaitable, Shutdown awaits it within ShutdownGrace (or
	// until its ctx ends) and cancels it if it has not completed by then, before it
	// waits for the tasks with what is left of the grace; Close does not wait for it,
	// and it is cancelled with the tasks. What the hook raises is logged, and the stop
	// goes on.
	StopHook string
	// HeadFlush is when the head of an HTTP response (http.response.start) is sent:
	//
	//   - "first-body" (the default): held until the first http.response.body (or
	//     pathsend), and sent with it in one call. An application that fails before its
	//     first body can still be answered 500, but a streaming response's headers reach
	//     the client only with its first chunk: an SSE stream's with its first event.
	//   - "suspend": as "first-body", except that a head still held when the
	//     application's task suspends (awaits something not ready) is sent then; a
	//     response that starts and sends its body without suspending goes in one call as
	//     with "first-body". A worker checks once per batch of inline requests or loop
	//     iteration, not per request. The choice for SSE and other streams; it costs a
	//     few percent of plain-request throughput (more on the loop thread, which takes
	//     an extra loop iteration per batch), which is why it is not the default.
	//   - "immediate": sent at http.response.start, as uvicorn and hypercorn send it.
	//
	// Once the head has been sent, a failure can only cut the response off (as uvicorn
	// cuts it), not answer 500. A pathsend that follows a head already sent has no
	// Content-Length of its own (one the application declared must match the file), so
	// on HTTP/1.1 it is chunked and not sent with sendfile.
	HeadFlush string
}

// headFlushModes maps Options.HeadFlush to pythago_asgi's _HEAD_* values.
var headFlushModes = map[string]int{"": 0, "first-body": 0, "suspend": 1, "immediate": 2}

// Server serves an ASGI application. It is an http.Handler.
//
// A worker whose loop stops on its own (its poll failed: a value posted to it could
// not be converted, or Python ran out of memory) is restarted, on the same Python thread
// with a new loop and its own lifespan startup, after a backoff that grows while restarts
// keep failing (restartDelay). Requests are routed around it meanwhile; one that finds no
// worker serving waits for one to start, and is answered 503 if a restart fails first.
type Server struct {
	id      int64
	opts    Options
	slots   []slot // the workers, by index
	next    atomic.Uint64
	attach  chan error // each slot's first attach, or its failure to start (New)
	detach  chan int   // each slot that ever attached, once, when its thread stops for good
	closing atomic.Bool
	cut     atomic.Bool   // Shutdown's ctx ended: the shutdown grace is over (cutGrace)
	forced  atomic.Bool   // Close was called
	done    chan struct{} // closed once the workers' threads have exited (begin's waiter)
	doneErr error         // set before done is closed

	// wmu guards the slots' lifecycle against the stop (begin): a slot's attach, its stop
	// and its restart decision, and begin's count of the slots it waits for.
	wmu     sync.Mutex
	stop    chan struct{} // closed by begin (under wmu): restart backoffs and waiting requests end
	changed chan struct{} // closed and replaced (under wmu) when a worker attaches or a restart fails
	fails   int64         // restarts that failed to start a worker (under wmu)

	mu   sync.Mutex
	reqs map[int64]*request
	seq  int64

	roots []pathRoot // Options.PathSendRoots

	// onCall, when set (tests only: export_test.go, before the server serves), runs in
	// every _pythago_asgi call that found its request, once it holds the reference.
	onCall func(*request)
	// onServe, when set (tests only: export_test.go), runs in ServeHTTP at three points:
	// right past the shutdown check (stage 0, q nil), right before it passes q to its
	// worker (1: submit, or the post), and once it has (2; not reached when refused).
	onServe func(stage int, q *request)
	// onDetach, when set (tests only: export_test.go), runs in detach on the worker's loop
	// thread, after its loop closed and before the worker detaches (detachWorker).
	onDetach func()
	// onPost, when set (tests only: export_test.go), sees each request's post to its loop
	// thread ("r", "w") right before ServeHTTP posts it, and may change its values.
	onPost func(py.Tuple)
	// onRestart, when set (tests only: export_test.go, before the server serves), runs in
	// detach on the worker's thread when the slot restarts, with the backoff it waits.
	onRestart func(index int, delay time.Duration)
	// onDrop, when set (tests only: export_test.go, before the server serves), runs on a
	// response's goroutine each time it drops a queue array (keepQuiet).
	onDrop func()
	// onPoll, when set (tests only: export_test.go, before the server serves), runs on a
	// loop thread each time awaitPoll has waited for a network poll.
	onPoll func()
}

// slot is a worker index: the worker attached last, and its restarts.
type slot struct {
	w atomic.Pointer[worker] // nil until the first attach; then the latest, live or not

	// Under Server.wmu.
	ever    bool      // a worker attached: the slot's thread signals Server.detach when it stops
	since   time.Time // when the latest worker attached
	crashes int       // restarts in a row, for the backoff (restartDelay)
}

// up reports whether w takes requests: it attached, its loop's poll never failed and its
// loop has not closed.
func (w *worker) up() bool { return w != nil && !w.down.Load() }

type worker struct {
	loop  *aio.Loop
	token int64

	// Inline mode (the default; not Options.LoopThread). Whoever holds the worker (busy)
	// runs its Python: the loop thread while it is not waiting for events, or a request
	// goroutine that combines. Requests queue in pending and run on the holder's thread, in batches.
	serve    *py.Object // _Worker.serve_inline
	mu       sync.Mutex
	busy     bool
	pending  []*request             // inline requests to run, each holding a reference
	loopWait chan struct{}          // the loop thread waits to hold the worker again
	done     []interface{ Close() } // released by goroutines; closed by the holder
	// detached: the loop has closed (closeDone). Nobody holds the worker to close done or
	// to run pending, and a request passed to it from then on is refused (submit,
	// ServeHTTP). Set under mu; read under mu, or (ServeHTTP's posts) without it.
	detached atomic.Bool
	// down: the worker takes no new requests (up): its loop's poll failed (aio's
	// OnPollFailed, on the loop thread, before the poll's posts are dropped), or its loop
	// closed (closeDone).
	down atomic.Bool

	// LoopThread: the loop thread's own (awaitPoll, from respond and body; closeDone).
	barrier   *pollBarrier // started at the first wait
	noBarrier bool         // none can be started: awaitPoll does nothing
	polled    time.Time    // when the last wait returned

	// The holder's own (no lock: one holder at a time).
	spare []*request                // pending's other array, swapped in by Serve
	args  []py.Arg                  // a batch's serve_inline arguments (appendInline)
	addrs map[addrKey][2]*py.Object // server addresses' host and port objects (serverAddr)
}

// release closes c (it needs a thread state) on the worker's Python thread: the loop
// thread at its next poll, or, inline, whoever holds the worker next. Inline requests
// may never wake the loop thread, so their objects must not wait for it. Once the worker
// has detached (closeDone), aio's Release closes c at once.
func (w *worker) release(c interface{ Close() }) {
	if w.serve != nil {
		w.mu.Lock()
		if !w.detached.Load() {
			w.done = append(w.done, c)
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
	}
	w.loop.Release(c)
}

// closeDone closes what release queued for the worker's holder, for the last time: the
// loop has closed (detach, attached on the loop thread), and nobody holds the worker to
// close more. Later releases go to aio's Release, which closes them at once.
//
// Inline, it also closes serve, which keeps the worker's Python state alive. Nobody can
// call it any more: the loop thread, which calls detach, holds the worker (it holds it
// whenever it runs Python, from attach on: Lock takes it back before every return from a
// wait), and it lets go only in Unlock before it waits for events, which a closed loop
// never does again. So busy stays set, and nobody would run what is queued: closeDone
// returns pending (it holds what submit queued until then, each with the queue's
// reference), and submit refuses what comes later (detached). spare holds none: Serve
// clears a batch's entries before it keeps the array. The pointer stays: release and
// ServeHTTP read it, without the lock, as the mode.
func (w *worker) closeDone() (late []*request) {
	w.mu.Lock()
	w.down.Store(true)
	w.detached.Store(true)
	done := w.done
	w.done = nil
	late = w.pending
	w.pending = nil
	w.mu.Unlock()
	for _, c := range done {
		c.Close()
	}
	w.serve.Close()   // nil (LoopThread) does nothing
	w.barrier.close() // nil (inline, or never waited) does nothing
	return late
}

// detachWorker is detach's, on w's loop thread once its loop has closed: every request
// passed to w that its loop never took is answered as lost (Server.lost: 503 as one that
// arrives during shutdown, or 500 when the worker stopped on its own), as is every
// request passed to it from now on (detached: submit, and ServeHTTP before it posts).
// Requests that arrive later go to another worker, or to this slot's restarted one
// (pick, reassign).
//
// Inline, those queued (closeDone's late) are refused, which drops the queue's
// reference. Posted ones (LoopThread, WebSockets) were discarded by aio, whose Drop of
// their headLease answered them already (dropped); each request of w that is still
// registered is told (actUnavailable) all the same, and ServeHTTP answers at the first
// it finds. That reaches those Python never saw, and those whose task never ended:
// asyncio.run cancels the tasks it finds, so the task of a request Python started has
// queued its last action before this one (a response, respond_error, abort, or a
// WebSocket's close), and ServeHTTP returns at it, unless the task was created while
// asyncio.run was cancelling the others (a request delivered then). asyncio.run does not
// cancel that one, and the loop closes with it pending: ServeHTTP cuts off the response
// it started, answers one it did not as lost, and closes its WebSocket with 1012
// (serveWebSocket). A request registered after the walk finds w detached: closeDone set
// it before the walk took s.mu, which newRequest takes after. A request registered with w
// and not passed to it yet is left to ServeHTTP (reassign).
func (s *Server) detachWorker(w *worker) {
	late := w.closeDone()
	for i, q := range late {
		w.refuse(q)
		late[i] = nil
	}
	late = late[:0]
	s.mu.Lock()
	for _, q := range s.reqs {
		// One not passed yet is ServeHTTP's: it sees w detached before it passes it
		// (passed, then detached; here detached, then passed), and passes it to another
		// worker or answers it.
		if q.wk == w && q.passed.Load() {
			q.sc.Retain()
			late = append(late, q)
		}
	}
	s.mu.Unlock()
	kind := s.lost()
	for _, q := range late {
		q.push(action{kind: kind})
		q.unref()
	}
}

// lost is the answer to a request a worker's loop never took or never ended: 503 as one
// that arrives during shutdown while a stop is in progress (actUnavailable), otherwise 500
// (actFailed): the worker stopped on its own, which only a failed poll does (dropped
// says why that is a server error and not a shutdown).
func (s *Server) lost() actionKind {
	if s.closing.Load() {
		return actUnavailable
	}
	return actFailed
}

// refuse answers q, an inline request its worker will never run (detached), as lost
// (Server.lost), and drops what the queue held: its fused body slot, if any, and the
// queue's reference (submit).
func (w *worker) refuse(q *request) {
	if fb := q.in.fused; fb != nil {
		fb.Release()
		q.in.fused = nil
	}
	q.push(action{kind: q.srv.lost()})
	q.unref()
}

// submit queues an inline request (q.in) and, unless someone holds the worker, holds it
// and runs every queued request on this goroutine's thread. The queue holds a reference
// to q until serve_inline has taken its values; the critical section is a pointer append
// to an array the holders reuse.
func (w *worker) submit(q *request) {
	q.sc.Retain()
	w.mu.Lock()
	if w.detached.Load() { // nobody will run it (closeDone)
		w.mu.Unlock()
		w.refuse(q)
		return
	}
	w.pending = append(w.pending, q)
	if w.busy {
		w.mu.Unlock() // the holder runs it
		return
	}
	w.busy = true
	w.mu.Unlock()
	py.Do(func() error {
		w.Unlock()
		return nil
	})
}

// Serve runs the queued requests in batches until none is left. The caller holds the
// worker and is attached.
func (w *worker) Serve() {
	for {
		w.mu.Lock()
		batch, done := w.pending, w.done
		w.pending, w.done, w.spare = w.spare, nil, nil
		w.mu.Unlock()
		for _, c := range done {
			c.Close()
		}
		if len(batch) == 0 {
			w.spare = batch
			return
		}
		args := w.args[:0]
		w.args = nil // in case this is ever reentered
		for _, q := range batch {
			args = w.appendInline(args, q)
		}
		// The values are converted (strings and bytes copied) before serve_inline runs:
		// nothing Python keeps refers to Go memory, and the requests may be recycled.
		// Tagged (py.Arg), none is boxed: as an any, each string, byte slice and int of
		// 256 or more (h, the client's port) was an allocation.
		r, err := w.serve.CallArgs(args...)
		clear(args)
		w.args = args[:0]
		for i, q := range batch {
			if fb := q.in.fused; fb != nil { // a slot the call did not convert goes back
				fb.Release()
				q.in.fused = nil
			}
			q.unref()
			batch[i] = nil
		}
		w.spare = batch[:0]
		if err != nil {
			// serve_inline handles each request's errors; this is the call itself.
			log.Printf("asgi: inline requests failed: %v", err)
			continue
		}
		wake, _ := r.Truth()
		r.Close()
		if wake { // tasks continue on the loop thread, or it has callbacks to run
			w.loop.Wake()
		}
	}
}

// Unlock runs what is queued and lets go of the worker: to the loop thread if it waits
// for it, otherwise to whoever submits next. Attached.
func (w *worker) Unlock() {
	for {
		w.Serve()
		w.mu.Lock()
		if len(w.pending) > 0 { // queued after Serve looked: still ours to run
			w.mu.Unlock()
			continue
		}
		if w.loopWait != nil {
			close(w.loopWait) // busy passes to the loop thread
			w.loopWait = nil
		} else {
			w.busy = false
		}
		w.mu.Unlock()
		return
	}
}

// Lock is the loop thread taking the worker back after it waited for events (thread
// state released); it waits for a combining goroutine to finish.
func (w *worker) Lock() {
	w.mu.Lock()
	if !w.busy {
		w.busy = true
		w.mu.Unlock()
		return
	}
	ch := make(chan struct{})
	w.loopWait = ch
	w.mu.Unlock()
	<-ch
}

// inlineArgs are the values of an inline request that ServeHTTP prepares and the holder
// passes to serve_inline (appendInline). The byte slices share request.buf.
type inlineArgs struct {
	method, version, scheme py.Arg // constants (py.Obj), or a py.Str (constArg)
	rawPath, query, headers []byte
	path                    string
	client                  bool // clientHost and clientPort are set
	clientHost              string
	clientPort              int
	local                   net.Addr // the server's end of the connection, or nil
	body                    []byte
	more                    bool
	fused                   *fusion.Bytes // body's slot, when the fusion took one (body aliases it)
}

// prepare sets q.in from r: hlen is headerSize(r), body and more its first body chunk.
func (q *request) prepare(r *http.Request, hlen int, body []byte, more bool) {
	version, scheme := protocol(r)
	rawPath := r.URL.EscapedPath()
	buf := q.mem.bytes.Take(len(rawPath) + len(r.URL.RawQuery) + hlen)[:0]
	buf = append(buf, rawPath...)
	buf = append(buf, r.URL.RawQuery...)
	buf = packHeaders(buf, r)
	n, m := len(rawPath), len(rawPath)+len(r.URL.RawQuery)
	in := &q.in
	in.method, in.version, in.scheme = constArg(r.Method), constArg(version), constArg(scheme)
	in.rawPath, in.query, in.headers = buf[:n:n], buf[n:m:m], buf[m:]
	in.path = validPath(r.URL.Path)
	in.clientHost, in.clientPort, in.client = splitAddr(r.RemoteAddr)
	in.local, _ = r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	in.body, in.more = body, more
}

// appendInline appends q as serve_inline takes a request: h, method, http_version,
// scheme, raw_path, path, query_string, packed headers, client host and port, server host
// and port, body, more_body, trailers offered. Common strings, empty bytes and the
// server's address are Python objects made once, which saves creating them per request
// (and on free-threaded builds, the strings are immortal and the port is the worker's
// own: no reference counts shared between workers). The holder calls it, attached.
//
// The arguments are py.Arg values, which box nothing: a Str or Bytes refers to q's
// memory (request.buf, the body's chunk) until CallArgs copies it, which the queue's
// reference to q (submit) outlives.
func (w *worker) appendInline(args []py.Arg, q *request) []py.Arg {
	in := &q.in
	var ch, cp py.Arg // None
	if in.client {
		ch, cp = py.Str(in.clientHost), py.Int(int64(in.clientPort))
	}
	sh, sp := w.serverAddr(in.local)
	return append(args, py.Int(q.h), in.method, in.version, in.scheme, py.Bytes(in.rawPath),
		py.Str(in.path), bytesArg(in.query), py.Bytes(in.headers), ch, cp, sh, sp, bodyArg(in),
		py.Bool(in.more), py.Bool(q.offered))
}

// bodyArg is the body's argument: its fused slot, which the conversion makes the bytes
// object in place (py.Any: a pointer, not boxed; From's own conversion), else the body
// (copied).
func bodyArg(in *inlineArgs) py.Arg {
	if in.fused != nil {
		return py.Any(in.fused)
	}
	return bytesArg(in.body)
}

// fusedStart is the first slot's room for a body chunk of unknown length.
const fusedStart = 4 << 10

// readFusedBody reads a chunk of up to limit bytes of a body with n bytes left (-1:
// unknown) into a fused slot (py.Config.FusedBytes), which becomes the bytes object
// without a copy. A known length up to limit takes a slot of that size and is read on to
// its EOF; a longer one takes limit. An unknown length starts at fusedStart: a full slot
// is probed for one more byte and, if the body goes on, the chunk moves to a slot four
// times as large (a copy), up to limit. ok is false if no slot was taken (the fusion is
// off, the chunk is above the largest class, or no memory is left): nothing was read. If
// a move finds no slot, the chunk continues on the heap: fb is nil and data the chunk.
// On an error, nothing is held.
func readFusedBody(body io.Reader, n int64, limit int) (fb *fusion.Bytes, data []byte, more, ok bool, err error) {
	known := n >= 0 && n <= int64(limit)
	room := limit
	switch {
	case known:
		room = int(n)
	case n < 0:
		room = min(limit, fusedStart)
	}
	if fb = fusion.New(room); fb == nil {
		return nil, nil, false, false, nil
	}
	buf := fb.Buf()
	got := 0
	for {
		for got < len(buf) {
			m, err := body.Read(buf[got:])
			got += m
			switch {
			case errors.Is(err, io.EOF):
				fb.Truncate(got)
				return fb, buf[:got], false, true, nil
			case err != nil:
				fb.Release()
				return nil, nil, false, true, err
			}
		}
		fb.Truncate(got)
		if known {
			// Read on to the body's EOF, as readFirstChunk does.
			var probe [1]byte
			if m, err := body.Read(probe[:]); m > 0 {
				fb.Release()
				return nil, nil, false, true, errors.New("asgi: the request body is longer than its Content-Length")
			} else if err != nil && !errors.Is(err, io.EOF) {
				fb.Release()
				return nil, nil, false, true, err
			}
			return fb, buf, false, true, nil
		}
		if got >= limit || n > int64(limit) {
			return fb, buf, true, true, nil // a full chunk of a longer or unknown body
		}
		// A full slot below the limit: does the body go on?
		var probe [1]byte
		m, perr := 0, error(nil)
		for m == 0 && perr == nil {
			m, perr = body.Read(probe[:])
		}
		if m == 0 {
			if errors.Is(perr, io.EOF) {
				return fb, buf, false, true, nil
			}
			fb.Release()
			return nil, nil, false, true, perr
		}
		nb := fb.Grow(min(len(buf)*4, limit))
		if nb == nil { // no slot for the move: go on on the heap
			data = append(make([]byte, 0, min(limit, 4*len(buf))), buf...)
			data = append(data, probe[0])
			fb.Release()
			if errors.Is(perr, io.EOF) {
				return nil, data, false, true, nil
			}
			data, more, err = readChunkInto(data, body, limit)
			return nil, data, more, true, err
		}
		fb, buf = nb, nb.Buf()
		buf[got] = probe[0]
		got++
		if errors.Is(perr, io.EOF) {
			fb.Truncate(got)
			return fb, buf[:got], false, true, nil
		}
	}
}

// bytesArg is b as an argument: the shared empty bytes object when b is empty.
func bytesArg(b []byte) py.Arg {
	if len(b) == 0 {
		return py.Obj(constants.empty)
	}
	return py.Bytes(b)
}

// constants are Python objects for strings most requests carry (methods, HTTP versions,
// schemes) and empty bytes, made once (newConstants) and never released. The strings are
// interned: free-threaded builds make interned strings immortal, so the requests of all
// workers can share them without contending for their reference counts.
var constants struct {
	mu     sync.Mutex // guards making them; they are read once a server is up
	strs   map[string]*py.Object
	empty  *py.Object
	intern *py.Object // sys.intern
}

func newConstants() error {
	constants.mu.Lock()
	defer constants.mu.Unlock()
	if constants.strs != nil {
		return nil
	}
	sys, err := py.Import("sys")
	if err != nil {
		return err
	}
	defer sys.Close()
	if constants.intern, err = sys.Attr("intern"); err != nil {
		return err
	}
	strs := map[string]*py.Object{}
	for _, v := range []string{"GET", "POST", "PUT", "DELETE", "HEAD", "OPTIONS", "PATCH",
		"1.0", "1.1", "2", "http", "https"} {
		o, err := internString(v)
		if err != nil {
			return err
		}
		strs[v] = o
	}
	empty, err := py.From([]byte{}) // the empty bytes singleton: immortal (3.12+)
	if err != nil {
		return err
	}
	constants.strs, constants.empty = strs, empty
	return nil
}

// internString returns sys.intern(s). Attached; newConstants made constants.intern.
func internString(s string) (*py.Object, error) {
	o, err := py.From(s)
	if err != nil {
		return nil, err
	}
	defer o.Close()
	return constants.intern.Call(o)
}

// constant returns s's constant object, or s.
func constant(s string) any {
	if o := constants.strs[s]; o != nil {
		return o
	}
	return s
}

// constArg is constant as an argument of CallArgs: s's constant object, or s, unboxed.
func constArg(s string) py.Arg {
	if o := constants.strs[s]; o != nil {
		return py.Obj(o)
	}
	return py.Str(s)
}

// addrKey identifies a TCP address without formatting it.
type addrKey struct {
	ip   [16]byte
	n    int // len(IP): a 4-byte and a 16-byte form get entries of their own
	port int
	zone string
}

// maxAddrs bounds a worker's server address cache: a server listens on a few addresses.
const maxAddrs = 64

// serverAddr returns the host and port of the server's address (the scope's "server") as
// objects the worker made once per address: the host interned, the port the worker's own
// (an int cannot be made immortal; one shared by all workers would have its reference
// count contended), as arguments of CallArgs (appendInline): None for none, and the
// address's host and port, unboxed, for one not cached. The holder calls it, attached.
func (w *worker) serverAddr(a net.Addr) (host, port py.Arg) {
	if a == nil {
		return py.Arg{}, py.Arg{}
	}
	ta, ok := a.(*net.TCPAddr)
	var k addrKey
	if ok && len(ta.IP) <= len(k.ip) {
		copy(k.ip[:], ta.IP)
		k.n, k.port, k.zone = len(ta.IP), ta.Port, ta.Zone
		if hp, ok := w.addrs[k]; ok {
			return py.Obj(hp[0]), py.Obj(hp[1])
		}
	} else {
		ok = false
	}
	h, p, valid := splitAddr(a.String())
	if !valid {
		return py.Arg{}, py.Arg{}
	}
	if !ok || len(w.addrs) >= maxAddrs {
		return py.Str(h), py.Int(int64(p))
	}
	ho, err := internString(h)
	if err != nil {
		return py.Str(h), py.Int(int64(p))
	}
	po, err := py.From(p)
	if err != nil {
		ho.Close()
		return py.Str(h), py.Int(int64(p))
	}
	if w.addrs == nil {
		w.addrs = map[addrKey][2]*py.Object{}
	}
	w.addrs[k] = [2]*py.Object{ho, po}
	return py.Obj(ho), py.Obj(po)
}

var (
	serversMu sync.Mutex
	servers   = map[int64]*Server{}
	serverSeq int64
)

// New imports the application ("module:attribute", as uvicorn takes it), starts the
// workers, runs each one's lifespan startup and returns once all of them serve. The
// interpreter must be running, configured with Configure.
func New(app string, opts Options) (*Server, error) {
	if opts.Workers <= 0 {
		opts.Workers = 1
		if py.FreeThreaded() {
			opts.Workers = runtime.GOMAXPROCS(0)
		}
	}
	if opts.Lifespan == "" {
		opts.Lifespan = "auto"
	}
	if opts.BodyChunk <= 0 {
		opts.BodyChunk = 64 << 10
	}
	if opts.HighWater <= 0 {
		opts.HighWater = 64 << 10
	}
	if opts.WebSocketMaxMessage <= 0 {
		opts.WebSocketMaxMessage = 16 << 20
	}
	headFlush, ok := headFlushModes[opts.HeadFlush]
	if !ok {
		return nil, fmt.Errorf("asgi: Options.HeadFlush %q is not \"first-body\", \"suspend\" or \"immediate\"", opts.HeadFlush)
	}
	if opts.StopHook != "" && !strings.Contains(opts.StopHook, ":") {
		return nil, fmt.Errorf("asgi: Options.StopHook %q is not \"module:attribute\"", opts.StopHook)
	}
	roots, err := openRoots(opts.PathSendRoots)
	if err != nil {
		return nil, err
	}
	s := &Server{opts: opts, slots: make([]slot, opts.Workers), reqs: map[int64]*request{},
		attach: make(chan error, opts.Workers), detach: make(chan int, opts.Workers), roots: roots,
		stop: make(chan struct{}), changed: make(chan struct{}), done: make(chan struct{})}
	serversMu.Lock()
	serverSeq++
	s.id = serverSeq
	servers[s.id] = s
	serversMu.Unlock()
	err = py.Do(func() error {
		if err := newConstants(); err != nil {
			return err
		}
		m, err := py.Import("pythago_asgi")
		if err != nil {
			return err
		}
		defer m.Close()
		r, err := m.CallMethod("start", s.id, app, opts.Workers, opts.RootPath, opts.Lifespan,
			opts.StopHook, headFlush)
		r.Close()
		return err
	})
	if err != nil {
		s.unregister()
		return nil, err
	}
	var first error
	for range opts.Workers {
		if err := <-s.attach; err != nil && first == nil {
			first = err
		}
	}
	if first != nil {
		s.Shutdown(context.Background()) // the lifespan shutdown of the workers that started
		return nil, first
	}
	return s, nil
}

func (s *Server) unregister() {
	serversMu.Lock()
	delete(servers, s.id)
	serversMu.Unlock()
}

// Shutdown stops the server gracefully, as uvicorn's shutdown does, and returns once the
// workers' threads have exited (CPython's teardown of their thread states included), so
// py.Finalize may follow at once:
//
//   - Requests that arrive once Shutdown has begun, or that reach a worker after its loop
//     closed (still reading their first body chunk, or queued behind it), are answered
//     503.
//   - Each worker calls Options.StopHook, if set, and awaits what it returns within
//     the grace.
//   - Each open WebSocket is closed with 1012 (Service Restart), and its application
//     receives websocket.disconnect with code 1012. A handshake not accepted yet, or
//     one that reaches its worker during the grace that follows, is answered 500 at
//     once; the application's websocket.accept then raises ClientDisconnected, and
//     receive returns websocket.disconnect with code 1006.
//   - The tasks of running requests and WebSockets are given Options.ShutdownGrace (no
//     limit by default) to return on their own; those still running then, or when ctx
//     ends, are cancelled. A cancelled request is answered 500 or cut off; stop the
//     http.Server first (its Shutdown) to drain HTTP requests without one.
//   - Each worker's lifespan shutdown runs, and the workers stop.
//
// If ctx ends first, Shutdown cuts the grace short and returns ctx.Err(); the workers go
// on with the rest in the background, and Close still stops them. Close, called while
// Shutdown runs, forces it (no more waiting, no lifespan shutdown), and Shutdown then
// returns nil once the threads have exited, as http.Server.Shutdown does when its
// connections are closed under it. Once the server has stopped, by either, Shutdown
// returns at once what the stop returned (nil, or the error of joining the threads).
//
// A worker that is restarting stops too: in its backoff, it starts no new loop; a new
// loop that attaches once the stop has begun is stopped at once (attach), and one that
// fails to start stops its thread (detach). Each slot's thread is waited for once.
func (s *Server) Shutdown(ctx context.Context) error {
	s.begin()
	select {
	case <-s.done:
		return s.doneErr
	case <-ctx.Done():
		s.cutGrace()
		return ctx.Err()
	}
}

// Close stops the server at once, as uvicorn's second Ctrl+C does, and returns once the
// workers' threads have exited, so py.Finalize may follow. With no Shutdown begun, it
// stops accepting requests (503), calls Options.StopHook (without waiting for what it
// returns), closes each open WebSocket with 1012 and answers each handshake not accepted
// yet 500, as Shutdown does (websocket.disconnect, 1012, is
// queued for its application, whose task is cancelled before it can act on it), but
// gives no grace and skips the lifespan shutdown. During a Shutdown (one in progress,
// or one whose ctx ended), it ends that Shutdown's grace at once and skips, or abandons
// if it has begun, the lifespan shutdown. Either way the tasks still running are cancelled as the workers
// stop (asyncio.run's teardown), which answers a running HTTP request 500 or cuts it
// off and logs each.
//
// Close returns nil, or the error of joining the threads; once the server has stopped
// (a Shutdown that returned nil, or an earlier Close), it returns that at once, so
// defer srv.Close() next to Shutdown is harmless. It takes no ctx: an application task
// that suppresses its cancellation and keeps running holds its worker, and so Close,
// with no limit. To bound that wait, call Shutdown with a deadline as well (on another
// goroutine, or after Close was started on one): it returns ctx.Err() when the deadline
// passes, while the stop goes on.
//
// Close does not cut HTTP connections: http.Server.Close does, best once Close (or
// Shutdown) has returned, so that the requests it cancelled are answered 500 first.
func (s *Server) Close() error {
	s.force()
	s.begin()
	<-s.done
	return s.doneErr
}

// begin starts the stop, once: Shutdown's and Close's. It posts each live worker's stop
// (stopMsg: with no grace if Close came first), ends the restart backoffs, and starts the
// waiter, which closes s.done once every slot's thread has stopped and joined. Each slot
// that ever attached is counted under wmu, so a restart that attaches later is stopped
// as it attaches (attached).
func (s *Server) begin() {
	s.wmu.Lock()
	if s.closing.Load() {
		s.wmu.Unlock()
		return
	}
	s.closing.Store(true)
	n := 0
	for i := range s.slots {
		sl := &s.slots[i]
		if !sl.ever { // its thread failed to start a worker and stopped (New)
			continue
		}
		n++
		if w := sl.w.Load(); !w.detached.Load() {
			// Live, or its poll failed and its loop is closing: the post is delivered
			// or dropped, and its detach, seeing closing, stops the thread either way.
			w.loop.Post(w.token, s.stopMsg())
		}
	}
	close(s.stop)
	s.wmu.Unlock()
	go s.wait(n)
}

// wait is begin's waiter: it waits for the n slots' threads to stop, then for CPython's
// teardown of their thread states (a worker still tearing down when Py_FinalizeEx runs
// can have its thread state cleared twice: pythago_asgi.join), and only then
// unregisters the server, which the workers' last calls still look up.
func (s *Server) wait(n int) {
	for range n {
		<-s.detach
	}
	err := py.Do(func() error {
		m, err := py.Import("pythago_asgi")
		if err != nil {
			return err
		}
		defer m.Close()
		r, err := m.CallMethod("join", s.id, nil) // None: no deadline
		if err != nil {
			return err
		}
		r.Close()
		return nil
	})
	s.closeRoots()
	s.unregister()
	s.doneErr = err
	close(s.done)
}

// stopMsg is the post that stops a worker once the stop has begun (begin): ("s", grace,
// forced). grace is the seconds _Worker.drain gives its tasks (Options.ShutdownGrace),
// None for no limit, or 0 for none: a negative ShutdownGrace, Shutdown's ctx has ended
// (cutGrace), or Close was called; forced, whether Close was called (force).
func (s *Server) stopMsg() py.Tuple {
	var grace any // None: no limit
	forced := s.forced.Load()
	switch {
	case forced, s.cut.Load(), s.opts.ShutdownGrace < 0:
		grace = 0.0
	case s.opts.ShutdownGrace > 0:
		grace = s.opts.ShutdownGrace.Seconds()
	}
	return py.Tuple{"s", grace, forced}
}

// force is Close's: a stop begun or still to come (begin) skips its grace and its
// lifespan shutdown. A worker gets ("f",) once the stop has begun, otherwise its stopMsg
// carries it; closing is set, and the posts made, under wmu, so each worker gets one or
// the other.
func (s *Server) force() {
	if s.forced.Swap(true) {
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if !s.closing.Load() {
		return // begin's stopMsg carries it
	}
	for i := range s.slots {
		if w := s.slots[i].w.Load(); w != nil && !w.detached.Load() {
			w.loop.Post(w.token, py.Tuple{"f"})
		}
	}
}

// cutGrace ends the shutdown grace of every worker still live, as Shutdown's ctx has ended:
// ("c",) makes _Worker.drain cancel the tasks it waits for. A worker that attaches later
// gets no grace (stopMsg).
func (s *Server) cutGrace() {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.cut.Store(true)
	for i := range s.slots {
		if w := s.slots[i].w.Load(); w != nil && !w.detached.Load() {
			w.loop.Post(w.token, py.Tuple{"c"})
		}
	}
}

// attached makes w slot i's worker, on w's loop thread once it serves: requests go to it
// from now on (pick), and a slot's first attach is New's. One that attaches once the stop
// has begun stops at once: begin did not see it to stop it (and stopped tells begin's
// waiter when its thread is done).
func (s *Server) attached(i int, w *worker) {
	s.wmu.Lock()
	sl := &s.slots[i]
	first := !sl.ever
	sl.ever, sl.since = true, time.Now()
	sl.w.Store(w)
	if s.closing.Load() {
		w.loop.Post(w.token, s.stopMsg())
	}
	close(s.changed) // wakes the requests waiting for a worker (pick)
	s.changed = make(chan struct{})
	s.wmu.Unlock()
	if first {
		s.attach <- nil
	}
}

// Restart backoff (restartDelay): a slot's first restart waits restartMin, each one that
// follows in a row twice as long as the last, up to restartMax. A worker that served
// restartReset or longer before it stopped starts the row again.
const (
	restartMin   = 10 * time.Millisecond
	restartMax   = 5 * time.Second
	restartReset = 30 * time.Second
)

// restartDelay is the backoff before the restart that follows crashes restarts in a row.
func restartDelay(crashes int) time.Duration {
	d := restartMin
	for range crashes {
		if d >= restartMax/2 {
			return restartMax
		}
		d *= 2
	}
	return d
}

// stopped is detach's decision, on slot i's thread once its worker stopped (its loop
// closed, after it attached, or a restart failed before it did): whether the thread
// starts a new worker. It does, after a backoff (restartDelay), unless the stop has begun
// or begins during it; the thread then stops, and tells the stop's waiter (s.detach),
// once for the slot. A slot that never attached stops without telling: New reported it
// (failed).
//
// A worker stops on its own only when its poll failed (aio's OnPollFailed): the
// exception leaves its loop's select() and ends asyncio.run, so the loop is gone, with the
// completions that poll lost. Its requests were answered (Python's own end for those it
// ran, 500 for the rest: dropped, detachWorker), and later ones go to the other workers
// or wait for this one's restart (pick). Every failure to start bumps s.fails, which ends
// such waits that find no worker.
func (s *Server) stopped(i int, attached bool) bool {
	s.wmu.Lock()
	sl := &s.slots[i]
	if !sl.ever {
		s.wmu.Unlock()
		return false
	}
	if attached { // a worker that served long starts the backoff's row again
		if time.Since(sl.since) >= restartReset {
			sl.crashes = 0
		}
	} else { // a restart failed before it attached
		s.fails++
		close(s.changed)
		s.changed = make(chan struct{})
	}
	if s.closing.Load() {
		s.wmu.Unlock()
		s.detach <- i
		return false
	}
	delay := restartDelay(sl.crashes)
	sl.crashes++
	s.wmu.Unlock()
	log.Printf("asgi: worker %d stopped without Shutdown or Close; restarting in %v", i, delay)
	if s.onRestart != nil {
		s.onRestart(i, delay)
	}
	stop := false
	py.Release(func() {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-s.stop:
			stop = true
		}
	})
	if stop {
		s.detach <- i
		return false
	}
	return true
}

func lookupServer(id int64) *Server {
	serversMu.Lock()
	defer serversMu.Unlock()
	return servers[id]
}

// ---- requests ----

type actionKind int

const (
	actStart actionKind = iota
	actBody
	actRead
	actAbort
	actTrailers
	actWSAccept
	actWSSend
	actWSClose
	actPathSend
	actUnavailable // the worker's loop closed before it took the request (detachWorker)
	actFailed      // the loop's poll failed to convert the request's post (dropped)
)

type action struct {
	kind    actionKind
	status  int
	headers [][2]string // checked: see fields.go
	data    []byte
	obj     *py.Object // the bytes object data aliases; released on the loop thread
	// actBody: more body follows; actTrailers: more trailers follow; actStart: send the
	// head now, without waiting for a body (Options.HeadFlush)
	more     bool
	trailers bool // actStart: the response ends with trailers
	// actBody: data is from the request's chunk ring, which its writer gives back
	// (written) with this token (0: not)
	ring uint32

	file *os.File // actPathSend: the opened file, closed once sent
	size int64

	subprotocol string                // actWSAccept
	msgType     websocket.MessageType // actWSSend
	code        int                   // actWSClose
	reason      string
}

type request struct {
	srv *Server
	h   int64
	wk  *worker

	// sc is the request's scope: the request is its root. Its references count what may
	// still use the request: ServeHTTP until finish, an inline batch until serve_inline
	// took the values (submit), and every _pythago_asgi function running for it
	// (acquire). An HTTP request is recycled when the last is released: by then it is out
	// of srv.reqs, so nothing can take a new reference. A WebSocket's scope is detached
	// (never reused): its reader may outlive the handler.
	sc *arena.Scope[request]
	// mem is what the request borrows for its lifetime, from lanes it keeps across
	// recycling: the packed inline values, the response's header and trailer pairs, its
	// first small body chunk. Takes are lock-free: the goroutines sharing the request
	// (ServeHTTP, the inline holder, _pythago_asgi calls) may take at once.
	mem *requestMem

	mu    sync.Mutex
	queue []action
	// spare is the response's goroutine's: queue's other array, which it swaps in as it
	// takes the queue (Python queues into one array while it performs the other's)
	spare []action
	// quietSince is the response's goroutine's: since when its swaps have used little of
	// their arrays (zero while they do not)
	quietSince time.Time
	ring       chunkRing // small body chunks after the first (bodyAction)
	queued     int       // response bytes queued and not yet written
	draining   bool      // send() waits for queued to fall to the low-water mark
	dead       bool      // the handler returned: Python's actions are dropped
	kick       chan struct{}
	// passed: ServeHTTP is passing the request to wk (submit or the post), and checks
	// whether wk detached only after it set this; before, it may still go to another
	// worker (reassign), and detachWorker's walk leaves it alone.
	passed atomic.Bool

	offered bool // trailers were offered (the scope's http.response.trailers)
	// headLength is the Content-Length of a head sent before any body (Options.HeadFlush),
	// -1 for none, which a pathsend that follows checks (pathFileAction).
	headLength    int64
	trailerFields int // trailer fields and bytes sent so far, against the limits
	trailerSize   int

	subprotocols []string      // WebSocket: the client's offers
	credit       chan struct{} // WebSocket: messages the reader may pass on

	// Kept across recycling, so that a typical request allocates none of them:
	in        inlineArgs // inline: serve_inline's values (its bytes are from mem)
	qbuf      [2]action  // queue's first array
	bodyTaken atomic.Bool
}

// requestMem holds a request's lanes.
type requestMem struct {
	bytes arena.SharedLane[byte]      // inline values and the first body chunk
	pairs arena.SharedLane[[2]string] // response header and trailer fields
	// recv is the buffer receive() chunks are read into, one at a time: busy from the
	// read until the loop thread has copied the chunk (its lease's release). A read that
	// finds it busy (receive() called again before the last chunk was converted) uses
	// memory of its own. Kept across recycling up to BodyChunk; recvIdle counts the
	// lifetimes that did not use it, and it is dropped after keepIdle of them.
	recv     []byte
	recvBusy atomic.Bool
	recvUsed bool
	recvIdle int
}

// recvIdleMax is how many lifetimes in a row may leave the receive buffer unused before
// it is dropped.
const recvIdleMax = 16

// bodyLease lends a request's memory (its first chunk in the bytes lane, or the receive
// buffer) to the loop thread's conversion of a posted value: it holds a reference to
// the request, which the conversion releases once it has copied the bytes
// (lease.Bytes), so that the request is not recycled, and its memory reused, before.
//
// A post the loop never delivers (it closed first, or the poll's conversion failed) is
// released by aio (Drop, aio.Dropper): the request's reference, and the receive buffer.
// A fused body (*fusion.Bytes) is an aio.Dropper of its own, whose Drop gives its slot
// back.
//
// A lease is new with each post, allocated with the post's values (requestPost,
// chunkPost): aio may call Drop after the conversion's ReleaseLease (a conversion that
// failed after it reached the lease), which a lease reused for a later post could not
// tell from a Drop for that post.
type bodyLease struct {
	q    *request
	b    []byte
	recv bool        // the receive buffer: free it on release
	done atomic.Bool // released, by the conversion (ReleaseLease) or by aio (Drop)
}

func (l *bodyLease) LeasedBytes() []byte { return l.b }

// ReleaseLease is the conversion's: it has copied the bytes.
func (l *bodyLease) ReleaseLease() { l.release() }

// Drop is aio's: the post is never delivered.
func (l *bodyLease) Drop() { l.release() }

// release releases the request's reference, the first time only: ReleaseLease and Drop
// may both come (aio.Dropper).
func (l *bodyLease) release() {
	if !l.done.CompareAndSwap(false, true) {
		return
	}
	if l.recv { // after this, the next chunk may take the buffer
		l.q.mem.recvBusy.Store(false)
	}
	l.q.sc.Release()
}

// requestPost is a request's post to its loop thread ("r", scope): its values, with
// room for the body's, its body's lease (lend) and its headers' (lendHead), in one
// allocation.
type requestPost struct {
	vals  [14]any
	lease bodyLease
	head  headLease
}

// headLease lends the packed headers of a request's post to its loop thread ("r", or a
// WebSocket's "w"; lendHead), so that every such post carries an aio.Dropper, whatever
// its body: none, the request's memory (a bodyLease) or a fused slot. py copies them as
// it copies a []byte. Its Drop answers the request (dropped): the loop will never deliver
// the post, and otherwise nothing would answer until detach's walk, once the loop has
// closed.
//
// Unlike a bodyLease, it acts on a Drop that comes after its conversion: aio drops each
// Dropper of a failed poll's values, none of which reaches its callback, so a Drop
// always means that Python never saw the request. It holds no reference to the request:
// dropped finds it by its handle, which no other request ever has, so a Drop for one
// that has finished (and been recycled since) finds nothing. The headers are the post's
// own memory (scope), which the garbage collector reclaims; a lease is new with each
// post (aio.Dropper).
type headLease struct {
	s *Server
	h int64
	b []byte
}

func (l *headLease) LeasedBytes() []byte { return l.b }

// ReleaseLease is the conversion's: the headers are the post's, nothing is released.
func (l *headLease) ReleaseLease() {}

// Drop is aio's: the post is never delivered.
func (l *headLease) Drop() { l.s.dropped(l.h) }

// lendHead puts sc's packed headers (scope) under l, for request sc[1].
func (s *Server) lendHead(l *headLease, sc py.Tuple) {
	*l = headLease{s: s, h: sc[1].(int64), b: sc[8].([]byte)}
	sc[8] = l
}

// dropped answers request h, whose post to its loop thread aio dropped (headLease), if
// it is still served. It runs on the loop thread (a failed poll, close_loop) or on the
// goroutine that posted after the loop closed, and does not block.
//
// The status says why aio dropped it. During a stop (Shutdown, Close), the loop closed
// before it took the post: the shutdown's 503, as detachWorker answers such requests.
// Otherwise the loop's poll failed to convert its batch, which is a server error, not a
// shutdown: 500, as Python answers an application that fails before it responds
// (respond_error), and as uvicorn and gunicorn answer a request that fails in the
// server. The failure ends the worker (the exception leaves the loop's select, and
// asyncio.run with it; the slot then restarts: stopped), and the posts still queued when
// its loop closes are dropped for the same failure: 500 too. A 503 would tell the client
// that the server is going away and to retry later.
func (s *Server) dropped(h int64) {
	q := s.acquire(h)
	if q == nil { // it finished: nothing to answer
		return
	}
	kind := actFailed
	if s.closing.Load() {
		kind = actUnavailable
	}
	q.push(action{kind: kind}) // ServeHTTP answers once: at the first of this and the walk's
	q.unref()
}

// chunkPost is a receive() chunk's post ("b"): its values and its lease (readPosted), in
// one allocation.
type chunkPost struct {
	vals  [4]any
	lease bodyLease
}

// lend returns b as a value to post that holds a reference to q until the loop thread
// has converted it, or aio dropped it: lease, new with the post (bodyLease), and zero.
func (q *request) lend(lease *bodyLease, b []byte, recv bool) any {
	if len(b) == 0 {
		return constants.empty
	}
	q.sc.Retain()
	lease.q, lease.b, lease.recv = q, b, recv
	return lease
}

// readPosted reads a receive() chunk for posting: into the receive buffer, lent with
// lease (lend) until the loop thread has converted it, or into memory of its own if the
// buffer is busy.
func (q *request) readPosted(lease *bodyLease, body io.Reader, size int) (any, bool, error) {
	m := q.mem
	if !m.recvBusy.CompareAndSwap(false, true) {
		data, more, err := readChunk(body, size)
		return data, more, err
	}
	data, more, err := readChunkInto(m.recv[:0], body, size)
	if err != nil {
		m.recvBusy.Store(false)
		return nil, false, err
	}
	if cap(data) <= size+size/2 && cap(data) > cap(m.recv) { // keep what it grew to (append may round up)
		m.recv = data[:0]
	}
	m.recvUsed = true
	if len(data) == 0 {
		m.recvBusy.Store(false)
		return constants.empty, more, nil
	}
	return q.lend(lease, data, true), more, nil
}

// requests are the scopes of HTTP requests. Recycling keeps the kick channel (drained),
// the scope and the lanes (reset). Its queue arrays are not kept: keeping them measured
// no faster (journal "SSE fixes").
var requests = arena.NewPool(func(q *request) {
	select { // a kick nobody took
	case <-q.kick:
	default:
	}
	q.mem.bytes.Reset()
	q.mem.pairs.Reset()
	if m := q.mem; m.recvUsed {
		m.recvUsed, m.recvIdle = false, 0
	} else if m.recv != nil {
		if m.recvIdle++; m.recvIdle >= recvIdleMax {
			m.recv, m.recvIdle = nil, 0
		}
	}
	*q = request{kick: q.kick, sc: q.sc, mem: q.mem}
})

// newRequest registers a request with one reference, ServeHTTP's (finish drops it).
// WebSocket requests are not recycled (pooled false).
func (s *Server) newRequest(wk *worker, offered, pooled bool) *request {
	sc := requests.Get()
	q := &sc.Root
	if q.sc == nil { // a new one
		q.sc, q.kick, q.mem = sc, make(chan struct{}, 1), new(requestMem)
		q.mem.bytes.SetNoZero() // its takers overwrite what they take
	}
	if !pooled {
		sc.Detach()
	}
	q.srv, q.wk, q.offered = s, wk, offered
	// A first body chunk takes up to BodyChunk from the bytes lane (as it grows), next
	// to the inline values: keep a chunk that holds both while requests use it.
	q.mem.bytes.SetKeep(2 * s.opts.BodyChunk)
	q.queue = q.qbuf[:0]
	s.mu.Lock()
	s.seq++
	q.h = s.seq
	s.reqs[q.h] = q
	s.mu.Unlock()
	return q
}

var (
	errClosing  = errors.New("asgi: the server is closing")
	errNoWorker = errors.New("asgi: no worker is available")
)

// pick returns a worker to pass a request to: the next one in turn if it is up, or else
// the first one up after it. When none is (each stopped on its own, its slot
// restarting), it waits for one to attach, and fails with errNoWorker if a restart fails
// first (none may be coming), errClosing once the stop begins, or ctx's error.
func (s *Server) pick(ctx context.Context) (*worker, error) {
	n := uint64(len(s.slots))
	i := s.next.Add(1)
	if w := s.slots[i%n].w.Load(); w.up() {
		return w, nil
	}
	s.wmu.Lock()
	fails := s.fails
	s.wmu.Unlock()
	for {
		s.wmu.Lock()
		changed, failed := s.changed, s.fails != fails
		s.wmu.Unlock()
		for k := range n {
			if w := s.slots[(i+k)%n].w.Load(); w.up() {
				return w, nil
			}
		}
		switch {
		case s.closing.Load():
			return nil, errClosing
		case failed:
			return nil, errNoWorker
		}
		select {
		case <-changed:
		case <-s.stop:
			return nil, errClosing
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// reassign gives q, registered with a worker that is down (up) and not passed to it yet
// (passed), to another one (pick). Nothing answers q for its old worker: the walk leaves
// it alone (detachWorker).
func (s *Server) reassign(q *request, ctx context.Context) (*worker, error) {
	w, err := s.pick(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	q.wk = w
	s.mu.Unlock()
	return w, nil
}

// acquire returns request h with a reference (unref drops it), or nil if it finished.
func (s *Server) acquire(h int64) *request {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.reqs[h]
	if q != nil {
		q.sc.Retain()
	}
	return q
}

// unref drops a reference; the last one recycles an HTTP request (requests). Nothing
// refers to q then: it left srv.reqs in finish (no acquire can find it), its pending
// batch and every _pythago_asgi function that held it are done, and so is ServeHTTP.
// Python never holds it (only h, which no longer resolves), and what serve_inline was
// given was copied.
func (q *request) unref() { q.sc.Release() }

func (q *request) push(a action) {
	q.mu.Lock()
	if q.dead {
		q.mu.Unlock()
		if a.obj != nil {
			a.obj.Close() // called from Python, with a thread state
		}
		if a.file != nil {
			a.file.Close()
		}
		return
	}
	q.queue = append(q.queue, a)
	q.mu.Unlock()
	select {
	case q.kick <- struct{}{}:
	default:
	}
}

// ServeHTTP passes the request to a worker and performs the response it sends.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.closing.Load() {
		unavailable(w)
		return
	}
	if s.onServe != nil {
		s.onServe(0, nil)
	}
	if r.Method == http.MethodConnect && !isWebSocketH2(r) {
		// Proxy tunnels (and other extended CONNECT protocols) are not for ASGI
		// applications.
		http.Error(w, "CONNECT is not supported", http.StatusMethodNotAllowed)
		return
	}
	ws := isWebSocket(r)
	if ws {
		if status, msg := s.checkHandshake(r); status != 0 {
			if status == http.StatusUpgradeRequired {
				w.Header().Set("Sec-WebSocket-Version", "13")
			}
			http.Error(w, msg, status)
			return
		}
	}
	hlen, ok := headerSize(r)
	if !ok {
		http.Error(w, "invalid header value", http.StatusBadRequest)
		return
	}
	// The next worker in turn; one that is down is replaced before the request is passed
	// to it (reassign), once it is registered (newRequest): it waits there for one that
	// is up, and the stop and HoldPass see it.
	wk := s.slots[s.next.Add(1)%uint64(len(s.slots))].w.Load()
	q := s.newRequest(wk, offerTrailers(r), !ws)
	defer s.finish(q)
	var err error

	if ws {
		sc := scope(make(py.Tuple, 0, 12), r, hlen)
		q.subprotocols = subprotocols(r)
		q.credit = make(chan struct{}, wsCredits)
		for range wsCredits {
			q.credit <- struct{}{}
		}
		sc[0], sc[1] = "w", q.h
		if r.TLS != nil {
			sc[4] = "wss"
		} else {
			sc[4] = "ws"
		}
		if s.onServe != nil {
			s.onServe(1, q)
		}
		if !wk.up() { // it went down since: another worker takes the request (reassign)
			if wk, err = s.reassign(q, r.Context()); err != nil {
				refused(w, err)
				return
			}
		}
		q.passed.Store(true)
		if wk.detached.Load() { // its loop closed: the post would be discarded
			lostAnswer(w, s.lost())
			return
		}
		s.lendHead(new(headLease), sc)
		sc = append(sc, q.subprotocols)
		if s.onPost != nil {
			s.onPost(sc)
		}
		wk.loop.Post(wk.token, sc)
		if s.onServe != nil {
			s.onServe(2, q)
		}
		s.serveWebSocket(w, r, q, wk)
		return
	}

	// Most request bodies are small: read the first chunk before posting, so that the
	// first receive() needs no round trip.
	var body []byte
	var fused *fusion.Bytes
	left := int64(-1) // the body's bytes not read yet, while known; -1 unknown
	more := false
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		// With the fusion on, the chunk is read into a fused slot, which becomes the
		// bytes object in place. Otherwise it is read into the request's memory, to its
		// declared length. Inline, the queued batch holds the request until serve_inline
		// has copied it into a bytes object; posted to the loop thread, the posted value
		// holds a reference until the loop thread has (bodyLease), as ServeHTTP may
		// return (the client gone) before.
		var err error
		var ok bool
		if fused, body, more, ok, err = readFusedBody(r.Body, r.ContentLength, s.opts.BodyChunk); !ok {
			body, more, err = readFirstChunk(&q.mem.bytes, r.Body, r.ContentLength, s.opts.BodyChunk)
		}
		if r.ContentLength > 0 {
			left = r.ContentLength - int64(len(body))
		}
		if err != nil {
			http.Error(w, "bad request body", http.StatusBadRequest)
			return
		}
	}
	if s.onServe != nil {
		s.onServe(1, q)
	}
	if !wk.up() { // it went down while the body was read: another worker takes it
		if wk, err = s.reassign(q, r.Context()); err != nil {
			fused.Release() // nil does nothing
			refused(w, err)
			return
		}
	}
	q.passed.Store(true)
	if wk.serve != nil {
		q.prepare(r, hlen, body, more)
		q.in.fused = fused // released after serve_inline unless converted
		wk.submit(q)       // refused (Server.lost) once the worker detached
	} else if wk.detached.Load() { // its loop closed: the post would be discarded
		fused.Release() // nil does nothing
		lostAnswer(w, s.lost())
		return
	} else {
		p := new(requestPost)
		sc := scope(p.vals[:0], r, hlen)
		sc[1] = q.h
		s.lendHead(&p.head, sc) // answers the request if the loop never delivers the post
		// A fused body's slot is not the request's memory: it needs no lease. Either is
		// released by aio if the loop never delivers the post (aio.Dropper).
		var b any = fused
		if fused == nil {
			b = q.lend(&p.lease, body, false)
		}
		sc = append(sc, b, more, q.offered)
		if s.onPost != nil {
			s.onPost(sc)
		}
		wk.loop.Post(wk.token, sc)
	}
	if s.onServe != nil {
		s.onServe(2, q)
	}

	// Request trailers (r.Trailer) are never passed on: ASGI has no place for them, and
	// merging them into the headers is a known smuggling vector.
	ctx := r.Context()
	status := 0
	started := false  // the application started the response
	trailers := false // the final body is followed by trailers
	for {
		select {
		case <-q.kick:
		case <-ctx.Done():
			wk.loop.Post(wk.token, py.Tuple{"x", q.h})
			return
		}
		q.mu.Lock()
		acts := q.queue
		q.queue, q.spare = q.spare, nil // Python queues into the other array meanwhile
		q.mu.Unlock()
		for i, a := range acts {
			switch a.kind {
			case actStart:
				hdr := w.Header()
				vals := make([]string, len(a.headers)) // the new fields' values, one allocation
				for i, kv := range a.headers {
					k := http.CanonicalHeaderKey(kv[0])
					if old := hdr[k]; old != nil {
						hdr[k] = append(old, kv[1])
					} else {
						vals[i] = kv[1]
						hdr[k] = vals[i : i+1 : i+1]
					}
				}
				status = a.status
				trailers = a.trailers
				started = true
				if a.more { // sent now (Options.HeadFlush)
					w.WriteHeader(status)
					status = 0
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
			case actBody:
				if status != 0 {
					w.WriteHeader(status)
					status = 0
					if trailers {
						// Send the head now: with no length known, net/http commits to
						// chunked encoding (HTTP/1.1), which trailers need; otherwise a
						// short body would get a computed Content-Length.
						if f, ok := w.(http.Flusher); ok {
							f.Flush()
						}
					}
				}
				var err error
				if len(a.data) > 0 {
					_, err = w.Write(a.data)
				}
				if a.obj != nil {
					wk.release(a.obj)
				}
				if err != nil {
					// Only the "x": a "d" before it could resume a send() waiting for the
					// drain as if the client had drained, should the loop take it alone,
					// and the send in flight would not be the one that raises.
					q.unqueued(len(a.data), a.ring)
					releaseRest(wk, acts[i+1:])
					wk.loop.Post(wk.token, py.Tuple{"x", q.h})
					return
				}
				q.written(len(a.data), a.ring)
				if !a.more && !trailers {
					releaseRest(wk, acts[i+1:])
					return
				}
				if f, ok := w.(http.Flusher); ok && a.more {
					f.Flush()
				}
			case actTrailers:
				// Set after the head is written, with TrailerPrefix: net/http sends these
				// as trailers (HTTP/1.1 chunked trailer section, HTTP/2 trailing HEADERS).
				hdr := w.Header()
				for _, kv := range a.headers {
					k := http.TrailerPrefix + http.CanonicalHeaderKey(kv[0])
					hdr[k] = append(hdr[k], kv[1])
				}
				if !a.more {
					releaseRest(wk, acts[i+1:])
					return
				}
			case actPathSend:
				if status != 0 {
					w.WriteHeader(status)
					status = 0
				}
				var err error
				if r.Method != http.MethodHead {
					err = sendFile(w, a.file, a.size)
				} else {
					a.file.Close()
				}
				if err != nil {
					releaseRest(wk, acts[i+1:])
					panic(http.ErrAbortHandler) // the declared length cannot be met
				}
				if !trailers {
					releaseRest(wk, acts[i+1:])
					return
				}
			case actRead:
				if fb, data, more, ok, err := readFusedBody(r.Body, left, s.opts.BodyChunk); ok {
					if err != nil {
						wk.loop.Post(wk.token, py.Tuple{"x", q.h})
						releaseRest(wk, acts[i+1:])
						return
					}
					if left >= 0 {
						left -= int64(len(data))
					}
					if fb != nil { // released by aio if never delivered (aio.Dropper)
						wk.loop.Post(wk.token, py.Tuple{"b", q.h, fb, more})
					} else {
						wk.loop.Post(wk.token, py.Tuple{"b", q.h, data, more})
					}
					break
				}
				left = -1 // read past this point unaccounted: no longer tracked
				p := new(chunkPost)
				data, more, err := q.readPosted(&p.lease, r.Body, s.opts.BodyChunk)
				if err != nil {
					wk.loop.Post(wk.token, py.Tuple{"x", q.h})
					releaseRest(wk, acts[i+1:])
					return
				}
				p.vals = [4]any{"b", q.h, data, more}
				wk.loop.Post(wk.token, py.Tuple(p.vals[:]))
			case actAbort:
				releaseRest(wk, acts[i+1:])
				panic(http.ErrAbortHandler)
			case actUnavailable, actFailed:
				// The loop never took the request (or, actUnavailable, its task never
				// ended: detachWorker). Only a response Python started and never ended
				// (it could not queue its end) precedes this: cut it off.
				releaseRest(wk, acts[i+1:])
				if started {
					panic(http.ErrAbortHandler)
				}
				if a.kind == actFailed {
					failed(w)
				} else {
					unavailable(w)
				}
				return
			}
		}
		// All done: the next swap gives this array back to Python. A burst of small
		// chunks grows the two arrays to what it queues between two swaps (up to
		// HighWater's worth), and they are kept while it goes on, also while it
		// alternates large and small batches (backpressure); once its swaps have used
		// little of them for keepQuiet, the stream has calmed down, and it drops them
		// (the other array at its next swap). A count of swaps in a row was no measure
		// of that: a burst's swaps come microseconds apart, and a run of small ones
		// between two that the scheduler let grow (a busy host, Wine) dropped an array
		// that the next large one grew again, its garbage as much as the burst's.
		switch c := cap(acts); {
		case c <= minKeptActions: // kept however little it is used
		case len(acts) >= c/8:
			q.quietSince = time.Time{}
		case q.quietSince.IsZero():
			q.quietSince = time.Now()
		case time.Since(q.quietSince) >= time.Duration(keepQuiet.Load()):
			if s.onDrop != nil {
				s.onDrop()
			}
			continue
		}
		clear(acts)
		q.spare = acts[:0]
	}
}

// A response keeps a queue array of up to minKeptActions however little it uses it, and
// a larger one until its swaps have used less than an eighth of their arrays for
// keepQuiet (nanoseconds; set by the tests).
const minKeptActions = 64

var keepQuiet atomic.Int64

func init() { keepQuiet.Store(int64(time.Second)) }

// unavailable answers a request the server does not serve because it is shutting down.
func unavailable(w http.ResponseWriter) {
	http.Error(w, "server is shutting down", http.StatusServiceUnavailable)
}

// noWorker answers a request no worker serves: they all stopped on their own (a failed
// poll), and a restart failed while it waited for one (pick).
func noWorker(w http.ResponseWriter) {
	http.Error(w, "no worker is available", http.StatusServiceUnavailable)
}

// refused answers a request pick or reassign found no worker for (err): the stop began,
// none is left, or the client went away (nothing to answer).
func refused(w http.ResponseWriter, err error) {
	switch err {
	case errClosing:
		unavailable(w)
	case errNoWorker:
		noWorker(w)
	}
}

// lostAnswer answers a request lost with its worker (Server.lost's kind).
func lostAnswer(w http.ResponseWriter, kind actionKind) {
	if kind == actFailed {
		failed(w)
	} else {
		unavailable(w)
	}
}

// failed answers a request the server could not pass to the application (dropped).
func failed(w http.ResponseWriter) {
	http.Error(w, "Internal Server Error", http.StatusInternalServerError)
}

func releaseRest(wk *worker, acts []action) {
	for _, a := range acts {
		if a.obj != nil {
			wk.release(a.obj)
		}
		if a.file != nil {
			a.file.Close()
		}
	}
}

// finish drops the request: later actions from Python are discarded.
func (s *Server) finish(q *request) {
	q.mu.Lock()
	q.dead = true
	rest := q.queue
	q.queue = nil
	q.mu.Unlock()
	releaseRest(q.wk, rest)
	s.mu.Lock()
	delete(s.reqs, q.h)
	s.mu.Unlock()
	q.unref()
}

// written accounts for body bytes sent, and tells a waiting send() when enough drained;
// ring gives back their room in the chunk ring (action.ring).
func (q *request) written(n int, ring uint32) {
	if q.unqueued(n, ring) {
		q.wk.loop.Post(q.wk.token, py.Tuple{"d", q.h})
	}
}

// unqueued accounts for body bytes that left the queue, and reports whether a waiting
// send() is to be told that enough drained (written).
func (q *request) unqueued(n int, ring uint32) (wake bool) {
	q.mu.Lock()
	if ring != 0 {
		q.ring.give(ring)
	}
	q.queued -= n
	wake = q.draining && q.queued <= q.srv.opts.HighWater/4
	if wake {
		q.draining = false
	}
	q.mu.Unlock()
	return wake
}

// readFirstChunk is readChunk for the request's first chunk, whose length is known when
// declared (n >= 0): a body that fits one chunk is read to its length, where net/http
// ends it, without the buffer growth that seeing its EOF with the rest of the chunk's
// room took; there is no more. The buffer grows as data arrives, as readChunk's does;
// with a lane, its steps are taken from it.
func readFirstChunk(lane *arena.SharedLane[byte], body io.Reader, n int64, size int) ([]byte, bool, error) {
	limit, known := size, n > 0 && n <= int64(size)
	if known {
		limit = int(n)
	}
	grow := func(buf []byte, want int) []byte {
		if lane == nil {
			return slices.Grow(buf, want)
		}
		if len(buf) > 0 { // still the lane's last take: grow it in place
			if more, ok := lane.Extend(buf[:cap(buf)], want); ok {
				return more[:len(buf)]
			}
		}
		next := lane.Take(len(buf) + want)[:len(buf)]
		copy(next, buf)
		return next
	}
	buf := grow(nil, min(limit, 4<<10))
	for len(buf) < limit {
		if len(buf) == cap(buf) {
			buf = grow(buf, min(cap(buf), limit-len(buf)))
		}
		m, err := body.Read(buf[len(buf):min(cap(buf), limit)])
		buf = buf[:len(buf)+m]
		switch {
		case errors.Is(err, io.EOF):
			return buf, false, nil
		case err != nil:
			return nil, false, err
		}
	}
	if known {
		// Read on to the body's EOF, as readChunk does: net/http starts its background
		// read of the connection (which notices a client gone) when a body hits EOF.
		// The probe needs no room in buf: the body ends at its declared length.
		probe := grow(nil, 1)[:1]
		if m, err := body.Read(probe); m > 0 {
			return nil, false, errors.New("asgi: the request body is longer than its Content-Length")
		} else if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		return buf, false, nil
	}
	return buf, true, nil // a full chunk of a longer or unknown body: possibly more
}

// readChunk reads up to size bytes of body, and reports whether there may be more. The
// buffer grows as data arrives, so a client that declares a large body and sends little
// costs little.
func readChunk(body io.Reader, size int) ([]byte, bool, error) {
	return readChunkInto(nil, body, size)
}

// readChunkInto is readChunk reading into buf's array while it has room.
func readChunkInto(buf []byte, body io.Reader, size int) ([]byte, bool, error) {
	if cap(buf) == 0 {
		buf = make([]byte, 0, min(size, 4<<10))
	}
	for len(buf) < size {
		if len(buf) == cap(buf) {
			buf = slices.Grow(buf, min(cap(buf), size-len(buf)))
		}
		n, err := body.Read(buf[len(buf):min(cap(buf), size)])
		buf = buf[:len(buf)+n]
		switch {
		case errors.Is(err, io.EOF):
			return buf, false, nil
		case err != nil:
			return nil, false, err
		}
	}
	return buf, true, nil // possibly more
}

// scope is what the worker builds the ASGI scope from when ServeHTTP posts a request to
// its loop thread (Options.LoopThread, WebSockets):
// ("r", h, method, http_version, scheme, raw_path, path, query_string, packed headers,
// client, server), appended to dst; ServeHTTP sets h and appends body, more_body and
// whether trailers are offered. hlen is headerSize(r).
func scope(dst py.Tuple, r *http.Request, hlen int) py.Tuple {
	version, scheme := protocol(r)
	return append(dst, "r", int64(0), constant(r.Method), constant(version), constant(scheme),
		[]byte(r.URL.EscapedPath()), validPath(r.URL.Path), []byte(r.URL.RawQuery),
		packHeaders(make([]byte, 0, hlen), r), addr(r.RemoteAddr), localAddr(r))
}

// protocol returns the scope's http_version and scheme.
func protocol(r *http.Request) (version, scheme string) {
	version = "1.1"
	switch {
	case r.ProtoMajor == 2:
		version = "2"
	case r.ProtoMajor == 1 && r.ProtoMinor == 0:
		version = "1.0"
	}
	scheme = "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return version, scheme
}

func validPath(path string) string {
	if !utf8.ValidString(path) {
		path = strings.ToValidUTF8(path, "\uFFFD")
	}
	return path
}

// Headers travel as one "name\0value\0..." bytes object (HTTP forbids NUL in both), which
// Python splits in C: far fewer calls than a list of tuples built from Go.

// headerSize returns the size of r's packed headers. It reports false for a header value
// with NUL, which the packing cannot carry (net/http rejects such requests already; this
// does not rely on it), and for a Host field that is not r.Host.
func headerSize(r *http.Request) (int, bool) {
	n := len("host") + 1 + len(r.Host)
	if strings.IndexByte(r.Host, 0) >= 0 {
		return 0, false
	}
	// The host is r.Host, as net/http routes it. HTTP/1.1 moves the Host header there;
	// HTTP/2 leaves a host field in the headers next to :authority, and one that differs
	// from it makes the request malformed (RFC 9113 §8.3.1): refused, rather than handing
	// the application another host than Go routed by.
	for _, h := range r.Header.Values("Host") {
		if h != r.Host {
			return 0, false
		}
	}
	for k, vs := range r.Header {
		if k == "Host" {
			continue
		}
		for _, v := range vs {
			if strings.IndexByte(k, 0) >= 0 || strings.IndexByte(v, 0) >= 0 {
				return 0, false
			}
			n += 2 + len(k) + len(v)
		}
	}
	return n, true
}

// packHeaders appends r's headers, packed (headerSize checked them).
func packHeaders(headers []byte, r *http.Request) []byte {
	headers = append(append(append(headers, "host"...), 0), r.Host...)
	for k, vs := range r.Header {
		if k == "Host" {
			continue
		}
		for _, v := range vs {
			headers = append(headers, 0)
			for i := 0; i < len(k); i++ { // lower-case ASCII, as ASGI wants
				c := k[i]
				if 'A' <= c && c <= 'Z' {
					c += 'a' - 'A'
				}
				headers = append(headers, c)
			}
			headers = append(append(headers, 0), v...)
		}
	}
	return headers
}

// splitAddr splits "host:port"; ok is false if it is not one.
func splitAddr(hostport string) (host string, port int, ok bool) {
	host, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", 0, false
	}
	port, _ = strconv.Atoi(p)
	return host, port, true
}

func addr(hostport string) any {
	host, port, ok := splitAddr(hostport)
	if !ok {
		return nil
	}
	return py.Tuple{host, port}
}

func localAddr(r *http.Request) any {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		return addr(a.String())
	}
	return nil
}

// startAction takes http.response.start: the status, the headers packed by Python as one
// "name\0value\0..." bytes object with their count, and whether trailers follow.
func startAction(q *request, status, headers, count, trailers *py.Object) (action, error) {
	code, err := status.Int64()
	if err != nil {
		return action{}, err
	}
	if code < 200 || code > 599 {
		// 1xx would be an interim response (101 would switch protocols); others make
		// net/http panic.
		return action{}, fmt.Errorf("invalid ASGI response status %d", code)
	}
	t, err := trailers.Truth()
	if err != nil {
		return action{}, err
	}
	if t && !q.offered {
		return action{}, errors.New("trailers were not offered for this request (no http.response.trailers extension)")
	}
	pairs, err := packedFieldsInto(&q.mem.pairs, headers, count, "headers")
	if err != nil {
		return action{}, err
	}
	if err := checkResponseHeaders(pairs, t); err != nil {
		return action{}, err
	}
	return action{kind: actStart, status: int(code), headers: pairs, trailers: t}, nil
}

func packedFields(packed, count *py.Object, what string) ([][2]string, error) {
	return packedFieldsInto(nil, packed, count, what)
}

// packedFieldsInto is packedFields taking the pairs from lane (a request's, if not nil).
func packedFieldsInto(lane *arena.SharedLane[[2]string], packed, count *py.Object, what string) ([][2]string, error) {
	b, err := packed.UnsafeBytes()
	if err != nil {
		return nil, err
	}
	n, err := count.Int64()
	if err != nil {
		return nil, err
	}
	return parseFields(lane, b, n, what)
}

// trailersAction takes http.response.trailers (Python checked the message order).
func trailersAction(q *request, packed, count, more *py.Object) (action, error) {
	pairs, err := packedFieldsInto(&q.mem.pairs, packed, count, "trailers")
	if err != nil {
		return action{}, err
	}
	m, err := more.Truth()
	if err != nil {
		return action{}, err
	}
	q.mu.Lock()
	err = checkTrailers(pairs, &q.trailerFields, &q.trailerSize)
	q.mu.Unlock()
	if err != nil {
		return action{}, err
	}
	return action{kind: actTrailers, headers: pairs, more: m}, nil
}

// bodyAction takes a body chunk; bytes are written from the object itself (no copy).
func bodyAction(q *request, data, more *py.Object) (action, error) {
	m, err := more.Truth()
	if err != nil {
		return action{}, err
	}
	act := action{kind: actBody, more: m}
	if b, err := data.UnsafeBytes(); err == nil {
		switch {
		case len(b) > maxCopiedBody:
			act.data, act.obj = b, data.NewRef()
		case len(b) > 0:
			// Copying a small body is cheaper than holding the object: a reference,
			// a GC cleanup and a release on the worker's thread later. The first chunk
			// is copied into the request's memory; later ones (a stream may send many),
			// which that memory would keep until the request ends, into its chunk ring,
			// which they leave as they are written, or memory of their own if it is
			// full.
			if q.bodyTaken.CompareAndSwap(false, true) {
				act.data = q.mem.bytes.Take(len(b))
			} else {
				q.mu.Lock()
				// Room for all that may be queued, and what wrapping skips.
				buf, end, ok := q.ring.take(len(b), q.srv.opts.HighWater+3*maxCopiedBody)
				q.mu.Unlock()
				if ok {
					act.data, act.ring = buf, end
				} else {
					act.data = make([]byte, len(b))
				}
			}
			copy(act.data, b)
		}
	} else if act.data, err = data.Bytes(); err != nil { // bytearray, memoryview: copied
		return action{}, err
	}
	return act, nil
}

// maxCopiedBody is the largest response body chunk copied rather than written from the
// Python object itself.
const maxCopiedBody = 4 << 10

// queueBody queues a body chunk and reports whether send() should wait for the client.
func (q *request) queueBody(act action) bool {
	q.mu.Lock()
	q.queued += len(act.data)
	wait := act.more && q.queued > q.srv.opts.HighWater
	if wait {
		q.draining = true
	}
	q.mu.Unlock()
	q.push(act)
	return wait
}

// ---- the _pythago_asgi module ----

func module() map[string]any {
	srvOf := func(o *py.Object) *Server {
		id, _ := o.Int64()
		return lookupServer(id)
	}
	// reqOf returns the request with a reference: the caller must unref it.
	reqOf := func(a []*py.Object) *request {
		s := srvOf(a[0])
		if s == nil {
			return nil
		}
		h, _ := a[1].Int64()
		q := s.acquire(h)
		if q != nil && s.onCall != nil {
			s.onCall(q)
		}
		return q
	}
	return map[string]any{
		// attach(server, index, loop_id, token, serve_inline): worker index serves. Called
		// on the worker's loop thread.
		"attach": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			s := srvOf(a[0])
			i, _ := a[1].Int64()
			id, _ := a[2].Int64()
			token, _ := a[3].Int64()
			l := aio.LookupLoop(id)
			if s == nil || l == nil {
				return nil, errors.New("pythago_asgi: unknown server or loop")
			}
			w := &worker{loop: l, token: token}
			if !s.opts.LoopThread {
				w.serve, w.busy = a[4].NewRef(), true // the loop thread holds it until it waits
				l.SetHooks(w)
			}
			l.OnPollFailed(func() { w.down.Store(true) }) // the loop is lost: route around it
			s.attached(int(i), w)
			return nil, nil
		}),
		// failed(server, index, message): the worker could not start.
		"failed": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			if s := srvOf(a[0]); s != nil {
				i, _ := a[1].Int64()
				msg, _ := a[2].GoString()
				s.wmu.Lock()
				restart := s.slots[i].ever
				s.wmu.Unlock()
				if restart { // detach follows, and decides what next
					log.Printf("asgi: worker %d failed to restart: %s", i, msg)
				} else {
					s.attach <- errors.New("asgi: worker failed to start: " + msg)
				}
			}
			return nil, nil
		}),
		// detach(server, index, attached) -> whether to restart: the worker stopped, after
		// it attached or not. Called on the worker's thread, which runs a new worker if
		// this returns True.
		"detach": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			s := srvOf(a[0])
			if s == nil {
				return false, nil
			}
			i, _ := a[1].Int64()
			attached, _ := a[2].Truth()
			if attached {
				if s.onDetach != nil {
					s.onDetach()
				}
				s.detachWorker(s.slots[i].w.Load()) // its loop has closed
			}
			return s.stopped(int(i), attached), nil
		}),
		// start(server, h, status, headers, count, trailers[, flush]): flush sends the
		// head now, before any body (Options.HeadFlush).
		"start": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			st, err := startAction(q, a[2], a[3], a[4], a[5])
			if err != nil {
				return nil, err
			}
			if len(a) > 6 {
				if st.more, err = a[6].Truth(); err != nil {
					return nil, err
				}
				if st.more {
					q.headLength = declaredLength(st.headers)
				}
			}
			q.push(st)
			return nil, nil
		}),
		// body(server, h, data, more) -> whether send() should wait for the client, or
		// None once the request is over (gone): send() raises ClientDisconnected then,
		// although the loop may not have delivered the "x" yet, which it never would to
		// an application whose sends never wait (it never yields to the loop).
		"body": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			b, err := bodyAction(q, a[2], a[3])
			if err != nil {
				return nil, err
			}
			wait := q.queueBody(b)
			if q.wk.serve == nil { // LoopThread: on the loop thread
				q.srv.awaitPoll(q.wk)
			}
			return wait, nil
		}),
		// respond(server, h, status, headers, count, trailers, data, more): start and the
		// first body in one call, which is how most responses go; returns as body does.
		"respond": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			st, err := startAction(q, a[2], a[3], a[4], a[5])
			if err != nil {
				return nil, err
			}
			b, err := bodyAction(q, a[6], a[7])
			if err != nil {
				return nil, err
			}
			q.push(st)
			wait := q.queueBody(b)
			if q.wk.serve == nil { // LoopThread: on the loop thread
				q.srv.awaitPoll(q.wk)
			}
			return wait, nil
		}),
		// trailers(server, h, headers, count, more_trailers)
		"trailers": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			t, err := trailersAction(q, a[2], a[3], a[4])
			if err != nil {
				return nil, err
			}
			q.push(t)
			return nil, nil
		}),
		// ws_accept(server, h, subprotocol, headers, count)
		"ws_accept": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			act, err := wsAcceptAction(q, a[2], a[3], a[4])
			if err != nil {
				return nil, err
			}
			q.push(act)
			return nil, nil
		}),
		// ws_send(server, h, is_text, data) -> whether send() should wait for the client,
		// or None once the connection is over, as body
		"ws_send": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			act, err := wsSendAction(a[2], a[3])
			if err != nil {
				return nil, err
			}
			act.more = true // for queueBody's accounting
			return q.queueBody(act), nil
		}),
		// ws_close(server, h, code, reason); before accept, a 403
		"ws_close": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			act, err := wsCloseAction(a[2], a[3])
			if err != nil {
				return nil, err
			}
			q.push(act)
			return nil, nil
		}),
		// ws_ack(server, h): the application took a message; the reader may read another.
		"ws_ack": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			if q := reqOf(a); q != nil {
				if q.credit != nil {
					select {
					case q.credit <- struct{}{}:
					default:
					}
				}
				q.unref()
			}
			return nil, nil
		}),
		// pathsend(server, h, status, headers, count, trailers, path): the held head and a
		// file as the whole body.
		"pathsend": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			st, ps, err := pathSendActions(q, a)
			if err != nil {
				return nil, err
			}
			q.push(st)
			q.push(ps)
			return nil, nil
		}),
		// pathsend_file(server, h, path): the file at path as the whole body, after a head
		// sent already (Options.HeadFlush).
		"pathsend_file": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			q := reqOf(a)
			if q == nil {
				return nil, nil
			}
			defer q.unref()
			ps, err := pathFileAction(q, a[2])
			if err != nil {
				return nil, err
			}
			q.push(ps)
			return nil, nil
		}),
		// want_body(server, h): read the next request body chunk ("b" follows).
		"want_body": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			if q := reqOf(a); q != nil {
				q.push(action{kind: actRead})
				q.unref()
			}
			return nil, nil
		}),
		// abort(server, h): drop the connection (the response cannot be completed).
		"abort": py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
			if q := reqOf(a); q != nil {
				q.push(action{kind: actAbort})
				q.unref()
			}
			return nil, nil
		}),
	}
}

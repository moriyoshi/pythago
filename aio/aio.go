// Package aio runs asyncio event loops on Go's runtime. Python code imports goaio:
//
//   - goaio.GoEventLoop (proactor): asyncio's own scheduling (ready queue, timers, Tasks,
//     Futures), while goroutines do the I/O with Go's net package, name resolution
//     included (no executor threads), and queue completions for the loop. Pipes
//     (connect_read_pipe, connect_write_pipe) and asyncio subprocesses go through the same
//     goroutines; a child's exit is reaped in Go (wait4). TLS (create_connection and
//     create_server with ssl=) is done by crypto/tls when the ssl.SSLContext maps
//     faithfully, which goaio_tls decides from what the context was configured with (aio's
//     import hook patches ssl.SSLContext to record it as ssl is imported); otherwise, and
//     for start_tls, by asyncio's own SSLProtocol over the Go connection. Verification on
//     the Go path follows the context, not Go's defaults: the trust anchors it loaded
//     (cafile, capath, cadata such as certifi's, the default verify paths), verify_mode,
//     check_hostname with OpenSSL's common-name fallback, and failures raise
//     ssl.SSLCertVerificationError with OpenSSL's verify codes. add_reader and add_writer
//     (zmq.asyncio, for one) watch the fd as GoSelectorEventLoop does, and the readiness
//     comes back in the loop's completion queue; the sock_* methods are asyncio's
//     selector loop's, on those readers and writers (sock_sendfile: the unix selector
//     loop's native os.sendfile on Unix, asyncio's fallback on Windows). loop.sendfile
//     on a TCP transport is the connection's writer goroutine's (sendfile.go): sendfile(2)
//     on Unix; on Windows Go's TransmitFile on server editions, where a cancel aborts the
//     connection as the proactor's does, and a copy through a buffer on client editions.
//     GoEventLoop.set_sendfile_buffered(True) makes it a copy on every Windows edition, so
//     that a cancel leaves the connection usable (it changes nothing on Unix).
//   - goaio.GoSelectorEventLoop: asyncio.SelectorEventLoop over a selector whose
//     registrations are goroutines parked on Go's netpoller. Python makes its own socket
//     calls, so TLS, UDP, pipes and the sock_* APIs work unchanged.
//   - goaio.run(coro, selector=False): asyncio.run with one of them.
//
// A loop waits for Go in a Go function with its thread state released (py.Release): only
// that Python thread's OS thread blocks, as it would in epoll_wait. Goroutines queue their
// results in a mutex-protected batch and wake the loop on an empty→non-empty transition.
package aio

import (
	"context"
	"crypto/tls"
	_ "embed"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/moriyoshi/pythago/py"
)

//go:embed goaio.py
var source string

//go:embed goaio_tls.py
var tlsSource string

// finder makes the modules in _goaio.SOURCES (goaio, and those added with AddSource)
// importable, with their source available to tracebacks (linecache asks the loader).
// It runs in a namespace of its own.
const finder = `
import sys

class _GoaioLoader:
    @classmethod
    def find_spec(cls, name, path=None, target=None):
        import _goaio
        if name in _goaio.SOURCES:
            from importlib.machinery import ModuleSpec
            return ModuleSpec(name, cls, origin="<pythago>/%s.py" % name)

    @staticmethod
    def create_module(spec):
        return None

    @staticmethod
    def exec_module(module):
        module.__file__ = module.__spec__.origin
        exec(compile(_GoaioLoader.get_source(module.__name__), module.__file__, "exec"), module.__dict__)

    @staticmethod
    def get_source(name):
        import _goaio
        return _goaio.SOURCES[name]

sys.meta_path.append(_GoaioLoader)


class _GoaioSSLHook:
    """Records ssl.SSLContext configurations (goaio_tls) from the moment ssl is imported,
    so GoEventLoop can do TLS in Go when a context allows it. Costs nothing until then."""

    @classmethod
    def find_spec(cls, name, path=None, target=None):
        if name != "ssl":
            return None
        for finder in sys.meta_path:
            find = None if finder is cls else getattr(finder, "find_spec", None)
            spec = find(name, path, target) if find is not None else None
            if spec is not None:
                break
        else:
            return None
        loader = spec.loader

        class _Loader:
            @staticmethod
            def create_module(spec):
                return loader.create_module(spec)

            @staticmethod
            def exec_module(module):
                module.__spec__.loader = module.__loader__ = loader
                loader.exec_module(module)
                import goaio_tls
                goaio_tls.record(module)

        spec.loader = _Loader
        return spec


sys.meta_path.insert(0, _GoaioSSLHook)
`

var sources = map[string]string{"goaio": source, "goaio_tls": tlsSource}

// AddSource makes a Python module importable by name from source, through the same import
// hook as goaio. Call it before Configure; packages built on aio (asgi) use it.
func AddSource(name, src string) { sources[name] = src }

// Configure makes goaio importable in the interpreter cfg configures, and in processes
// started from sys.executable (multiprocessing workers). It adds the _goaio module to
// cfg.Modules, and an import hook to cfg.Setup (running after any existing Setup).
// Configuring the same Config twice is harmless.
// Go channels passed to Python become awaitables for goaio.GoEventLoop; their
// buffering, direction and close state are those of the original Go channel.
func Configure(cfg *py.Config) {
	py.RegisterChannelConverter(channelObject)
	if cfg.Modules == nil {
		cfg.Modules = map[string]map[string]any{}
	}
	if _, ok := cfg.Modules["_goaio"]; ok {
		cfg.Modules["_goaio"]["SOURCES"] = sources
		return
	}
	cfg.Modules["_goaio"] = module()
	setup := cfg.Setup
	cfg.Setup = func() error {
		if setup != nil {
			if err := setup(); err != nil {
				return err
			}
		}
		ns, err := py.From(map[string]any{})
		if err != nil {
			return err
		}
		defer ns.Close()
		return py.ExecIn(finder, ns)
	}
}

// ---- argument helpers ----

// Arguments come from goaio.py, so a mistyped one is a bug there: panicking raises
// RuntimeError in Python.
func intArg(a []*py.Object, i int) int64 {
	n, err := a[i].Int64()
	if err != nil {
		panic(err)
	}
	return n
}

func strArg(a []*py.Object, i int) string {
	s, err := a[i].GoString()
	if err != nil {
		panic(err)
	}
	return s
}

// timeoutArg converts a select() timeout: None waits forever (-1).
func timeoutArg(o *py.Object) time.Duration {
	if o.IsNone() {
		return -1
	}
	f, err := o.Float64()
	if err != nil {
		panic(err)
	}
	if f <= 0 {
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

func addrTuple(a net.Addr) any {
	if ta, ok := a.(*net.TCPAddr); ok {
		return py.Tuple{ta.IP.String(), ta.Port}
	}
	return nil
}

// errnoOf maps err to an errno, or to a negative EAI_* code (Linux's values) for a name
// resolution failure, which goaio.py raises as socket.gaierror with this platform's code.
func errnoOf(err error) (int64, string) {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		switch {
		case dnsErr.IsNotFound:
			return -2, dnsErr.Error() // EAI_NONAME
		case dnsErr.IsTemporary || dnsErr.IsTimeout:
			return -3, dnsErr.Error() // EAI_AGAIN
		}
		return -4, dnsErr.Error() // EAI_FAIL
	}
	var en syscall.Errno
	if errors.As(err, &en) {
		return int64(en), en.Error()
	}
	return int64(syscall.EIO), err.Error()
}

// oserror is the (None, errno, message) result goaio.py raises as OSError.
func oserror(err error) py.Tuple {
	errno, msg := errnoOf(err)
	return py.Tuple{nil, errno, msg}
}

// ---- handles ----

var (
	handleMu sync.Mutex
	handles  = map[int64]any{}
	nextH    int64
)

func register(v any) int64 {
	handleMu.Lock()
	defer handleMu.Unlock()
	nextH++
	handles[nextH] = v
	return nextH
}

func lookup[T any](h int64) T {
	handleMu.Lock()
	defer handleMu.Unlock()
	v, _ := handles[h].(T)
	return v
}

func unregister(h int64) {
	handleMu.Lock()
	delete(handles, h)
	handleMu.Unlock()
}

// ---- wakeable batch ----

// batch is a mutex-protected queue that one loop thread drains. Producers wake the loop
// only when the batch goes from empty to non-empty, and block (backpressure) above
// maxBatch until the loop drains. Once closed (close), it queues nothing more.
type batch[T any] struct {
	wake   chan struct{}
	mu     sync.Mutex
	cond   *sync.Cond
	items  []T
	closed bool  // close was called: nobody takes items any more
	hooks  Hooks // set once, on the loop thread (Loop.SetHooks)
	// The loop thread's alone (wait, recycle): the array of the items it took last, which
	// the next wait hands to the producers, and its timer.
	spare []T
	timer *time.Timer
}

const maxBatch = 1 << 16

// keepBatch is the largest array (in items) a batch keeps for reuse (recycle); a larger
// one, from a burst, is left to the garbage collector.
const keepBatch = 256

func newBatch[T any]() *batch[T] {
	b := &batch[T]{wake: make(chan struct{}, 1)}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func kick(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// post queues v. Once the batch is closed it queues nothing, and never blocks: it returns
// false, and v is the caller's to discard.
func (b *batch[T]) post(v T) bool {
	b.mu.Lock()
	for len(b.items) >= maxBatch && !b.closed {
		b.cond.Wait()
	}
	if b.closed {
		b.mu.Unlock()
		return false
	}
	wasEmpty := len(b.items) == 0
	b.items = append(b.items, v)
	b.mu.Unlock()
	if wasEmpty {
		kick(b.wake)
	}
	return true
}

// close closes the batch and returns the items nobody took, for the caller to discard.
// Producers blocked on backpressure return (post, false).
func (b *batch[T]) close() []T {
	b.mu.Lock()
	b.closed = true
	items := b.items
	b.items = nil
	b.cond.Broadcast()
	b.mu.Unlock()
	return items
}

func (b *batch[T]) take() []T { return b.swap(nil) }

// swap takes the queued items and makes spare, empty, the queue's array.
func (b *batch[T]) swap(spare []T) []T {
	b.mu.Lock()
	items := b.items
	b.items = spare
	b.cond.Broadcast()
	b.mu.Unlock()
	return items
}

// recycle hands back the items the last wait returned, once the loop thread is done with
// them: the next wait queues into their array instead of the producers growing a new one
// from nothing. It clears them first, so that the array keeps nothing they held alive.
func (b *batch[T]) recycle(items []T) {
	clear(items)
	if cap(items) <= keepBatch {
		b.spare = items[:0]
	}
}

// wait drains the batch, waiting up to timeout (forever if negative) with the thread
// state released when it is empty. A wake is never discarded unconsumed: wakeup kicks
// without queueing anything (call_soon_threadsafe), so a kick from just before the call
// is the only sign of work. A wake left over from an earlier drain at worst returns early
// with nothing, which asyncio treats as a timeout.
//
// With hooks (Loop.SetHooks), the loop thread serves the hooks' work at every poll, and
// unlocks them before it waits and locks them again, with the thread state released,
// before it returns to Python.
func (b *batch[T]) wait(timeout time.Duration) []T {
	h := b.hooks
	if h != nil {
		h.Serve()
	}
	spare := b.spare
	b.spare = nil
	items := b.swap(spare)
	if len(items) > 0 || timeout == 0 {
		return items
	}
	if h != nil {
		h.Unlock()
	}
	py.Release(func() {
		defer func() {
			if h != nil {
				h.Lock()
			}
		}()
		if timeout < 0 {
			<-b.wake
			return
		}
		// One timer for every wait: since Go 1.23, Stop and Reset leave no stale tick.
		t := b.timer
		if t == nil {
			t = time.NewTimer(timeout)
			b.timer = t
		} else {
			t.Reset(timeout)
		}
		select {
		case <-b.wake:
		case <-t.C:
		}
		t.Stop()
	})
	return b.swap(items) // empty: its array becomes the queue's
}

// ---- proactor loop (GoEventLoop) ----

// Completion kinds; must match goaio.py.
const (
	evConnected = iota
	evData
	evEOF
	evError
	evAccepted
	evResolved
	evDrained
	evClosed
	evFilled // a BufferedProtocol read: n bytes in the protocol's buffer
	evGo     // a Go value for a callback, from Loop.Post
	evExited // a child process exited: n is its exit code
	evReady  // an fd watched for a reader or writer (add_reader) is ready: val is its selEvent
	evSent   // a file was sent (sendfile): n bytes, and val the failure's errno (msg) or nil
)

type completion struct {
	token int64
	kind  int
	val   any // evGo
	n     int64
	data  []byte
	pool  *[]byte
	held  chan struct{} // evData: the connection's credit, handed back by poll
	msg   string
	addrs []string
}

// An aioLoop's batch is closed by close_loop (closeChannelQueue): completions posted from
// then on are discarded at once (post).
type aioLoop struct {
	*batch[completion]
	doneMu     sync.Mutex
	done       []interface{ Close() } // written bytes objects and filled buffers, closed on the loop thread
	doneClosed bool                   // close_loop closed done: release closes at once
	handed     []selEvent             // readiness the last poll returned (evReady), re-armed by the next
	pollFailed func()                 // Loop.OnPollFailed's, set and called on the loop thread
	pollState                         // poll's, reused from one poll to the next
	ownMu      sync.Mutex
	owned      map[int64]any // the loop's connections and listeners by handle (track)
	ownClosed  bool          // close_loop closed them: track tracks nothing more
}

// shutdown is close_loop, on the loop thread, after its pending operations have been
// cancelled: it discards the completions nobody polled, aborts the connections and
// closes the listeners Python left open (closeOwned), and closes what release handed
// over.
func (l *aioLoop) shutdown() {
	l.closeChannelQueue()
	l.closeOwned()
	l.closeDone(true)
}

// track records v, a connection or a listener of l, by its handle h, for close_loop to
// close if Python leaves it open or to bound its flush if Python closed it (its handle is
// unregistered then); untrack forgets it once it is closed. They run once per connection,
// at its open and at its close.
func (l *aioLoop) track(h int64, v any) {
	l.ownMu.Lock()
	if !l.ownClosed { // else a completion close_loop discards (and aborts) carries h
		if l.owned == nil {
			l.owned = map[int64]any{}
		}
		l.owned[h] = v
	}
	l.ownMu.Unlock()
}

func (l *aioLoop) untrack(h int64) {
	l.ownMu.Lock()
	delete(l.owned, h)
	l.ownMu.Unlock()
}

// closeOwned aborts the connections and closes the listeners of l that are still
// registered: those Python neither closed nor aborted. A connection Python closed
// (close) is unregistered but still tracked while its writer flushes what Python wrote
// before; it gets flushGrace to finish (flushBy), then its socket is closed. Their
// handles are unregistered, so later calls on them from Python are no-ops, and what
// their goroutines post the closed batch discards.
func (l *aioLoop) closeOwned() {
	l.ownMu.Lock()
	hs := l.owned
	l.owned, l.ownClosed = nil, true
	l.ownMu.Unlock()
	for h, v := range hs {
		switch v := v.(type) {
		case *aioConn:
			abortConn(h)          // a no-op if Python closed it: unregistered
			v.flushBy(flushGrace) // a no-op if it is aborted (just now, or before)
		case *aioListener:
			closeListener(h)
		}
	}
}

// flushGrace is how long a connection Python closed (close) before close_loop may go on
// flushing what it wrote before the close. Stock asyncio flushes nothing after
// loop.close(): the selector is closed, and the buffered data is dropped when the
// transport is collected. Delivering the rest to a peer that reads is a courtesy, so the
// bound is hard (from close_loop, not from the last progress: a peer reading a byte at a
// time cannot hold the socket and the writer), and it is the 5 s that tls.Conn.Close
// already gives close_notify to a peer that does not read, which it bounds too. An
// application that needs the whole flush waits for connection_lost before it closes the
// loop, as with stock asyncio. A variable so that tests can shorten it.
var flushGrace = 5 * time.Second

// flushBy closes ac's socket after grace unless its writer is done by then (close_loop,
// for a connection Python closed). The writer, blocked on a peer that does not read, then
// fails, releases what is left and exits; over TLS, close_notify fails at once on the
// closed socket. A write deadline would not bound it: tls.Conn.Close sets its own, 5 s,
// over any the connection had. The writer stops the timer when it is done.
func (ac *aioConn) flushBy(grace time.Duration) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.finished || ac.aborted.Load() || ac.flushTimer != nil {
		return
	}
	ac.flushTimer = time.AfterFunc(grace, func() { ac.closeNow() })
}

// post queues c for the loop thread; once the loop has closed, it discards c instead.
func (l *aioLoop) post(c completion) {
	if !l.batch.post(c) {
		discard(c)
	}
}

// discard releases what a completion the loop thread never polls holds: its read buffer,
// a channel operation's leased value, a dialed or accepted connection, which nothing
// else knows of and which is closed, and the Droppers of a value from Loop.Post.
func discard(c completion) {
	if c.pool != nil {
		readBufs.Put(c.pool)
	}
	switch c.kind {
	case evConnected, evAccepted:
		abortConn(c.n)
	case evGo:
		if r, ok := c.val.(channelResult); ok {
			discardChannelValue(r.value)
		} else {
			drop(c.val)
		}
	}
}

// release hands objects and buffers that goroutines are done with to the loop thread,
// which closes them (that needs a thread state) at its next poll, before the completions
// it then returns. Once the loop has closed (no poll comes), release closes them at once,
// attached on the calling goroutine (closeAttached).
func (l *aioLoop) release(objs ...interface{ Close() }) {
	l.doneMu.Lock()
	if !l.doneClosed {
		l.done = append(l.done, objs...)
		l.doneMu.Unlock()
		return
	}
	l.doneMu.Unlock()
	closeAttached(objs)
}

// closeDone closes what release handed over, on the loop thread; final (close_loop): for
// the last time.
func (l *aioLoop) closeDone(final bool) {
	l.doneMu.Lock()
	objs := l.done
	l.done = nil
	if final {
		l.doneClosed = true
	}
	l.doneMu.Unlock()
	for _, o := range objs {
		o.Close()
	}
}

// closeAttached closes objs with a thread state attached to the calling goroutine (py.Do;
// it nests inside Python). Once Python has finalized, nothing may be released any more:
// objs are dropped.
func closeAttached(objs []interface{ Close() }) {
	_ = py.Do(func() error {
		for _, o := range objs {
			o.Close()
		}
		return nil
	})
}

// pollState is what poll reuses, on the loop thread, so that a poll allocates nothing of
// its own: the list it returns (py.ListResult: no *py.Object and GC cleanup per poll),
// the flat items of that list, the read buffers and credits to hand back, and the
// channel results' objects to close.
type pollState struct {
	res     py.ListResult
	out     []any
	pools   []*[]byte
	helds   []chan struct{}
	closers []*py.Object
}

// keepPoll is the largest item array poll keeps for the next (4 items a completion).
const keepPoll = 4 * keepBatch

// poll returns the completions queued for the loop thread, converted for Python, waiting
// up to timeout (goaio poll; GoEventLoop's select). The list is flat, 4 items per
// completion: token, kind, a, b, which saves a tuple (and its Go boxing) per completion.
// A conversion that fails raises, by a panic, once Loop.OnPollFailed's function has run
// and the Droppers of the posted values it took are dropped.
func (l *aioLoop) poll(timeout time.Duration) *py.Object {
	for _, e := range l.handed {
		kick(e.w.rearm[e.dir]) // their callbacks ran: re-check their level
	}
	l.handed = l.handed[:0]
	evs := l.wait(timeout)
	l.closeDone(false)
	out, pools, helds, closers := l.out[:0], l.pools[:0], l.helds[:0], l.closers[:0]
	for _, c := range evs {
		var x, y any
		switch c.kind {
		case evReady:
			e := c.val.(selEvent)
			if e.w.closed.Load() { // unregistered (on this thread) since it was posted
				continue
			}
			l.handed = append(l.handed, e)
			x, y = e.w.fd, 1<<e.dir
		case evData:
			x, y = 0, c.data // copied into a new bytes object
			pools = append(pools, c.pool)
			helds = append(helds, c.held)
		case evError:
			x, y = c.n, c.msg
		case evGo:
			x = c.val
			if r, ok := c.val.(channelResult); ok {
				var o *py.Object
				if x, y, o = r.python(); o != nil {
					closers = append(closers, o)
				}
			}
		case evResolved:
			x = c.addrs
		case evSent:
			x = c.n
			if c.msg != "" {
				y = py.Tuple{c.val, c.msg}
			}
		default:
			x = c.n
		}
		out = append(out, c.token, c.kind, x, y)
	}
	res, err := l.res.Build(out)
	for _, o := range closers { // the list holds their references now, or nothing does
		o.Close()
	}
	for _, p := range pools {
		readBufs.Put(p)
	}
	for _, h := range helds { // copied out: those readers may read again
		<-h
	}
	clear(out) // keep nothing alive until the next poll
	clear(pools)
	clear(helds)
	clear(closers)
	if cap(out) > keepPoll {
		out, pools, helds, closers = nil, nil, nil, nil
	}
	l.out, l.pools, l.helds, l.closers = out, pools, helds, closers
	if err != nil {
		// Nothing this poll took reaches its callback. Release what the completions hold,
		// as discard does, except what the loop above released already: the read buffers
		// and credits, and the channel results, whose python() consumed their leases.
		// That leaves the dialed and accepted connections, which nobody else knows of,
		// and the Droppers of every posted value, including those the conversion reached
		// before it failed (Dropper). Whoever routes work to this loop hears of it first
		// (OnPollFailed): a Drop may answer a client, who may send more at once.
		if f := l.pollFailed; f != nil {
			f()
		}
		for _, c := range evs {
			switch c.kind {
			case evConnected, evAccepted:
				abortConn(c.n)
			case evGo:
				if _, ok := c.val.(channelResult); !ok {
					drop(c.val)
				}
			}
		}
		panic(err)
	}
	l.recycle(evs)
	return res
}

// readReq is a BufferedProtocol read: the protocol's buffer, exported, and its memory.
type readReq struct {
	buf  *py.Buffer
	data []byte
}

var readBufs = sync.Pool{New: func() any { b := make([]byte, 256<<10); return &b }}

// dataInFlight is how many of a connection's EV_DATA events may wait for the loop thread
// at once; the reader then holds the next read until poll has copied one out, and the
// data waits in the socket, where TCP pushes back on the sender. pause_reading alone is
// not enough: Python must run to call it, and with GOMAXPROCS=1 the reader goroutine can
// hold the only P for a whole time slice, queueing about 100 buffers (25 MB) that the
// StreamReader then takes at once (1-core TLS bulk: 1.2 GB/s and 350k page faults per
// GB, as glibc grew and trimmed those megabytes on every round).
var dataInFlight = 1

type aioConn struct {
	loop       *aioLoop
	h          int64 // its handle, tracked by loop until the writer is done
	c          net.Conn
	token      atomic.Int64
	mu         sync.Mutex
	queue      [][]byte
	objs       []*py.Object
	queued     int64
	low        int64
	closing    bool
	eofWanted  bool
	finished   bool        // the writer is done: nothing more is queued (under mu)
	flushTimer *time.Timer // close_loop's bound on the flush of a closed connection (flushBy; under mu)
	wake       chan struct{}
	aborted    atomic.Bool
	paused     atomic.Bool
	resume     chan struct{}
	readerOn   atomic.Bool
	readerDone chan struct{}
	stop       chan struct{}   // closed by the writer when the connection is done
	reads      chan readReq    // BufferedProtocol reads, one at a time
	credits    chan struct{}   // EV_DATA events posted and not yet polled (dataInFlight)
	rbuf       py.Buffer       // reused by every read_into: one read is in flight at a time
	file       *sendFile       // a file to send after the queue (goaio sendfile; under mu)
	rc         syscall.RawConn // the descriptor's, set by newConn (nil for TLS)
	nb         *nbConn         // under a TLS connection, set by newConn
}

func newConn(l *aioLoop, c net.Conn) int64 {
	ac := &aioConn{loop: l, c: c, wake: make(chan struct{}, 1), resume: make(chan struct{}, 1),
		readerDone: make(chan struct{}), stop: make(chan struct{}), reads: make(chan readReq, 1),
		credits: make(chan struct{}, dataInFlight)}
	ac.coalescing()
	h := register(ac)
	ac.h = h
	l.track(h, ac)
	go ac.writer()
	return h
}

func (ac *aioConn) writer() {
	eofDone := false
	for {
		ac.mu.Lock()
		for len(ac.queue) == 0 && ac.file == nil && !ac.closing && !(ac.eofWanted && !eofDone) && !ac.aborted.Load() {
			ac.mu.Unlock()
			<-ac.wake
			ac.mu.Lock()
		}
		if ac.aborted.Load() {
			objs := ac.objs
			ac.queue, ac.objs = nil, nil
			ac.mu.Unlock()
			releaseObjects(ac.loop, objs) // unlocked: once the loop has closed, it attaches
			break
		}
		if len(ac.queue) > 0 {
			bufs := net.Buffers(ac.queue)
			objs := ac.objs
			ac.queue, ac.objs = nil, nil
			ac.mu.Unlock()
			n, err := bufs.WriteTo(ac.c) // writev, straight from the bytes objects
			releaseObjects(ac.loop, objs)
			ac.mu.Lock()
			before := ac.queued
			ac.queued -= n
			after, low := ac.queued, ac.low
			ac.mu.Unlock()
			if err != nil {
				if !ac.aborted.Load() { // after close_loop's flushBy, discarded by the closed batch
					errno, msg := errnoOf(err)
					ac.loop.post(completion{token: ac.token.Load(), kind: evError, n: errno, msg: msg})
				}
				break
			}
			if before > low && after <= low {
				ac.loop.post(completion{token: ac.token.Load(), kind: evDrained, n: after})
			}
			continue
		}
		// A file goes after what Python wrote before it, which went above, and after the
		// end of stream if write_eof came first.
		if sf := ac.file; sf != nil && !(sf.afterEOF && !eofDone) {
			sf.started = true
			ac.mu.Unlock()
			if ac.sendFile(sf) {
				break
			}
			continue
		}
		if ac.eofWanted && !eofDone {
			ac.mu.Unlock()
			eofDone = true
			if cw, ok := ac.c.(interface{ CloseWrite() error }); ok { // TCP, a pipe
				cw.CloseWrite()
			}
			continue
		}
		ac.mu.Unlock()
		break
	}
	if ac.aborted.Load() {
		ac.closeNow() // closed by abortConn already: no close_notify after it
	} else {
		// TLS: close_notify, here on the writer, waiting at most 5 s for room, or less
		// after close_loop: flushBy closes the socket under it, and the alert fails at once.
		ac.c.Close()
	}
	// What Python queued after the batch that failed, and nothing from now on: write
	// queues nothing once the writer is done.
	ac.mu.Lock()
	ac.finished = true
	objs, t, sf := ac.objs, ac.flushTimer, ac.file
	ac.queue, ac.objs, ac.file = nil, nil, nil
	ac.mu.Unlock()
	if t != nil {
		t.Stop()
	}
	if len(objs) > 0 {
		releaseObjects(ac.loop, objs)
	}
	if sf != nil { // never started: the connection failed or was aborted first
		sf.done(ac.loop, 0, net.ErrClosed)
	}
	ac.loop.untrack(ac.h)
	close(ac.stop) // a paused reader, or one waiting for a buffer or a credit, stops too
	if ac.readerOn.Load() {
		<-ac.readerDone
	}
	// Token 0 is no transport's (it is the loop's EV_READY): a connection aborted before
	// Python made a transport for it (a failed poll's) has nobody to tell.
	if token := ac.token.Load(); token != 0 {
		ac.loop.post(completion{token: token, kind: evClosed})
	}
}

// aioListener is a listener of loop (listen, listen_tls), closed by close_listener or,
// if Python leaves it open, by close_loop.
type aioListener struct {
	net.Listener
	loop *aioLoop
}

// newListener registers ln as a listener of l and accepts on it until it is closed,
// handing each connection to serve.
func newListener(l *aioLoop, ln net.Listener, serve func(net.Conn)) int64 {
	al := &aioListener{ln, l}
	h := register(al)
	l.track(h, al)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
			serve(c)
		}
	}()
	return h
}

// closeListener closes listener h and unregisters it (goaio close_listener).
func closeListener(h int64) {
	if ln := lookup[*aioListener](h); ln != nil {
		ln.Close()
		unregister(h)
		ln.loop.untrack(h)
	}
}

// abortConn closes connection h at once and unregisters it (goaio abort, close_loop, a
// failed poll, a discarded completion). On the loop thread it runs attached, so it never
// waits for the network: closeNow.
func abortConn(h int64) {
	ac := lookup[*aioConn](h)
	if ac == nil {
		return
	}
	ac.aborted.Store(true)
	ac.closeNow()
	kick(ac.wake)
	kick(ac.resume)
	unregister(h)
}

// closeNow closes ac's socket without a word to the peer. For TLS that is the socket
// under the tls.Conn: tls.Conn.Close sends close_notify first unless a Write is in flight,
// and with the send buffer full (a peer that does not read) that write waits up to 5 s,
// on the loop thread with its thread state attached (the GIL held on 3.13). asyncio's SSL
// transport aborts the same way: abort is _force_close of the socket, no close_notify.
// The writer and the reader then fail on the closed socket and exit; close() still sends
// close_notify, from the writer.
func (ac *aioConn) closeNow() error {
	if tc, ok := ac.c.(*tls.Conn); ok {
		return tc.NetConn().Close()
	}
	return ac.c.Close()
}

func releaseObjects(l *aioLoop, objs []*py.Object) {
	cs := make([]interface{ Close() }, len(objs))
	for i, o := range objs {
		cs[i] = o
	}
	l.release(cs...)
}

func (ac *aioConn) reader() {
	defer close(ac.readerDone)
	for {
		for ac.paused.Load() && !ac.aborted.Load() {
			select {
			case <-ac.resume:
			case <-ac.stop:
				return
			}
		}
		pb := readBufs.Get().(*[]byte)
		n, err := ac.c.Read(*pb)
		if n >= coalesceMin && err == nil {
			var m int
			m, err = ac.readMore((*pb)[n:])
			n += m
		}
		if n > 0 {
			select {
			case ac.credits <- struct{}{}:
			case <-ac.stop:
				readBufs.Put(pb)
				return
			}
			ac.loop.post(completion{token: ac.token.Load(), kind: evData, data: (*pb)[:n], pool: pb, held: ac.credits})
		} else {
			readBufs.Put(pb)
		}
		if err != nil {
			ac.mu.Lock()
			closing := ac.closing
			ac.mu.Unlock()
			switch {
			case errors.Is(err, io.EOF):
				ac.loop.post(completion{token: ac.token.Load(), kind: evEOF})
			case closing || ac.aborted.Load():
			default:
				errno, msg := errnoOf(err)
				ac.loop.post(completion{token: ac.token.Load(), kind: evError, n: errno, msg: msg})
			}
			return
		}
	}
}

// bufferedReader serves a BufferedProtocol: each read goes straight into the buffer the
// protocol's get_buffer returned, which the loop exported (read_into). The export is handed
// back to the loop thread before the completion, so it is released by the time Python sees
// buffer_updated.
func (ac *aioConn) bufferedReader() {
	defer close(ac.readerDone)
	for {
		var req readReq
		select {
		case req = <-ac.reads:
		case <-ac.stop:
			return
		}
		n, err := ac.c.Read(req.data)
		if n >= coalesceMin && err == nil {
			var m int
			m, err = ac.readMore(req.data[n:])
			n += m
		}
		ac.loop.release(req.buf)
		if n > 0 {
			ac.loop.post(completion{token: ac.token.Load(), kind: evFilled, n: int64(n)})
		}
		if err != nil {
			ac.mu.Lock()
			closing := ac.closing
			ac.mu.Unlock()
			switch {
			case errors.Is(err, io.EOF):
				ac.loop.post(completion{token: ac.token.Load(), kind: evEOF})
			case closing || ac.aborted.Load():
			default:
				errno, msg := errnoOf(err)
				ac.loop.post(completion{token: ac.token.Load(), kind: evError, n: errno, msg: msg})
			}
			return
		}
	}
}

// ---- readiness selector (GoSelector) ----

// ---- module ----

type fn = func(a []*py.Object) any

// module returns the _goaio module's attributes.
func module() map[string]any {
	attrs := map[string]any{"SOURCES": sources}
	channelModule(attrs)
	def := func(name string, f fn) {
		attrs[name] = py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) { return f(a), nil })
	}
	loopOf := func(o *py.Object) *aioLoop { return lookup[*aioLoop](intArg([]*py.Object{o}, 0)) }
	connOf := func(o *py.Object) *aioConn { return lookup[*aioConn](intArg([]*py.Object{o}, 0)) }

	// Proactor loop.
	def("new_loop", func([]*py.Object) any {
		return register(&aioLoop{batch: newBatch[completion]()})
	})
	def("close_loop", func(a []*py.Object) any {
		if l := loopOf(a[0]); l != nil {
			l.shutdown()
		}
		unregister(intArg(a, 0))
		return nil
	})
	def("wakeup", func(a []*py.Object) any {
		if l := loopOf(a[0]); l != nil {
			kick(l.wake)
		}
		return nil
	})
	def("poll", func(a []*py.Object) any { return loopOf(a[0]).poll(timeoutArg(a[1])) })
	def("dial", func(a []*py.Object) any {
		l, token, host, port := loopOf(a[0]), intArg(a, 1), strArg(a, 2), intArg(a, 3)
		go func() {
			c, err := net.Dial("tcp", net.JoinHostPort(host, strconv.FormatInt(port, 10)))
			if err != nil {
				errno, msg := errnoOf(err)
				l.post(completion{token: token, kind: evError, n: errno, msg: msg})
				return
			}
			l.post(completion{token: token, kind: evConnected, n: newConn(l, c)})
		}()
		return nil
	})
	tlsModule(def, loopOf, connOf)
	sendfileModule(def, connOf)
	// pipe(loop, fd) -> conn: fd (a duplicate, which Go now owns) as a connection.
	def("pipe", func(a []*py.Object) any {
		h, err := newPipe(loopOf(a[0]), int(intArg(a, 1)))
		if err != nil {
			return oserror(err)
		}
		return h
	})
	// watch_hangup(conn): evEOF when the reading end of a write pipe closes.
	def("watch_hangup", func(a []*py.Object) any {
		if ac := connOf(a[0]); ac != nil {
			ac.watchHangup()
		}
		return nil
	})
	// wait_pid(loop, token, pid): evExited with the exit code when pid exits.
	def("wait_pid", func(a []*py.Object) any {
		waitChild(loopOf(a[0]), intArg(a, 1), intArg(a, 2))
		return nil
	})
	def("resolve", func(a []*py.Object) any {
		l, token, host := loopOf(a[0]), intArg(a, 1), strArg(a, 2)
		go func() {
			addrs, err := net.DefaultResolver.LookupHost(context.Background(), host)
			if err != nil {
				errno, msg := errnoOf(err)
				l.post(completion{token: token, kind: evError, n: errno, msg: msg})
				return
			}
			l.post(completion{token: token, kind: evResolved, addrs: addrs})
		}()
		return nil
	})
	def("listen", func(a []*py.Object) any {
		l, token, host, port := loopOf(a[0]), intArg(a, 1), strArg(a, 2), intArg(a, 3)
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.FormatInt(port, 10)))
		if err != nil {
			return oserror(err)
		}
		h := newListener(l, ln, func(c net.Conn) {
			l.post(completion{token: token, kind: evAccepted, n: newConn(l, c)})
		})
		return py.Tuple{h, ln.Addr().(*net.TCPAddr).Port}
	})
	def("close_listener", func(a []*py.Object) any {
		closeListener(intArg(a, 0))
		return nil
	})
	// A closed connection's handle is unregistered, and a transport may still be called
	// after close() (StreamReader resumes reading once its buffer drains): these are
	// no-ops then, as on asyncio's own transports.
	def("peername", func(a []*py.Object) any {
		if ac := connOf(a[0]); ac != nil {
			return addrTuple(ac.c.RemoteAddr())
		}
		return nil
	})
	def("sockname", func(a []*py.Object) any {
		if ac := connOf(a[0]); ac != nil {
			return addrTuple(ac.c.LocalAddr())
		}
		return nil
	})
	def("set_low_water", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac == nil {
			return nil
		}
		ac.token.Store(intArg(a, 1))
		ac.mu.Lock()
		ac.low = intArg(a, 2)
		ac.mu.Unlock()
		return nil
	})
	def("start_reading", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac != nil && !ac.readerOn.Swap(true) {
			ac.token.Store(intArg(a, 1))
			go ac.reader()
		}
		return nil
	})
	def("start_reading_into", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac != nil && !ac.readerOn.Swap(true) {
			ac.token.Store(intArg(a, 1))
			go ac.bufferedReader()
		}
		return nil
	})
	// read_into(conn, buffer) exports a writable buffer and queues one read into it.
	attrs["read_into"] = py.Func(func(a []*py.Object, _ py.Kwargs) (any, error) {
		ac := connOf(a[0])
		if ac == nil { // closed by close_loop under the transport: no read ever completes
			return nil, nil
		}
		// The loop thread closed the previous read's export before buffer_updated, so the
		// connection's one Buffer is free to export into again.
		b := &ac.rbuf
		if err := a[1].BufferInto(b, true); err != nil {
			return nil, err
		}
		data, err := b.Bytes()
		if err != nil || len(data) == 0 {
			b.Close()
			if err == nil {
				err = errors.New("get_buffer() returned an empty buffer")
			}
			return nil, err
		}
		// Try the read here first: data that is already waiting needs no trip through the
		// reader goroutine and back (two thread wakeups). The callback never waits, so
		// this is one non-blocking read(2).
		if ac.rc != nil {
			if n, ok := tryRead(ac.rc, data); ok { // n bytes, or 0 at end of stream
				b.Close()
				return n, nil
			}
		}
		select {
		case ac.reads <- readReq{b, data}:
		default:
			b.Close()
			return nil, errors.New("goaio: a read is already pending")
		}
		return nil, nil // pending: evFilled or evEOF follows
	})
	def("pause_reading", func(a []*py.Object) any {
		if ac := connOf(a[0]); ac != nil {
			ac.paused.Store(true)
		}
		return nil
	})
	def("resume_reading", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac == nil {
			return nil
		}
		ac.paused.Store(false)
		kick(ac.resume)
		return nil
	})
	def("write", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac == nil {
			return 0
		}
		data, err := a[1].UnsafeBytes()
		if err != nil {
			panic(err)
		}
		ac.mu.Lock()
		if ac.finished { // the writer exited (a failed write): nobody would send or release it
			q := ac.queued
			ac.mu.Unlock()
			return q
		}
		obj := a[1].NewRef() // the writer sends from the immutable bytes object
		ac.objs = append(ac.objs, obj)
		ac.queue = append(ac.queue, data)
		ac.queued += int64(len(data))
		q := ac.queued
		ac.mu.Unlock()
		kick(ac.wake)
		return q
	})
	def("write_eof", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac == nil {
			return nil
		}
		ac.mu.Lock()
		ac.eofWanted = true
		ac.mu.Unlock()
		kick(ac.wake)
		return nil
	})
	def("close", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac == nil {
			return nil
		}
		ac.mu.Lock()
		ac.closing = true
		ac.mu.Unlock()
		kick(ac.wake)
		unregister(intArg(a, 0))
		return nil
	})
	def("abort", func(a []*py.Object) any {
		abortConn(intArg(a, 0))
		return nil
	})

	selectorModule(def)
	return attrs
}

// Loop is a GoEventLoop as Go code sees it, for packages that drive Python callbacks from
// goroutines (asgi).
type Loop struct{ l *aioLoop }

// LookupLoop returns the loop whose GoEventLoop._id is id, or nil once it is closed.
func LookupLoop(id int64) *Loop {
	if l := lookup[*aioLoop](id); l != nil {
		return &Loop{l}
	}
	return nil
}

// Post delivers v, converted with py.From on the loop thread, to the callback the loop
// registered for token: handler(goaio.EV_GO, v, None). Goroutines may call it at any time.
//
// A value the loop never delivers is dropped: one still queued when the loop closes
// (close_loop, after its thread's last poll), one posted after that, which Post neither
// queues nor blocks on (it drops v before it returns), and the values of a poll whose
// conversion fails. aio then calls Drop, exactly once, on each Dropper in v (Dropper says
// where it looks, and what a failed conversion means for one). A value converted is the
// conversion's: a lease.Bytes's ReleaseLease, a *fusion.Bytes's slot adopted. Whatever
// else v holds that the garbage collector does not reclaim stays the poster's, and so do
// the *py.Object values in v, which are converted to new references.
func (l *Loop) Post(token int64, v any) {
	l.l.post(completion{token: token, kind: evGo, val: v})
}

// Release closes c (a *py.Object or *py.Buffer, which need a thread state) on the loop
// thread, at its next poll. Once the loop has closed, it closes c at once, attached on the
// calling goroutine (py.Do), or, once Python has finalized, drops it.
func (l *Loop) Release(c interface{ Close() }) { l.l.release(c) }

// Wake makes the loop thread poll again soon, as call_soon_threadsafe does.
func (l *Loop) Wake() { kick(l.l.wake) }

// Hooks let Python code that belongs to a loop run on other threads while the loop
// thread waits for events, never at the same time as the loop thread (asgi's inline
// requests). The loop thread holds them while it runs Python: it calls Serve at every
// poll, attached, to run work queued for whoever holds them; Unlock before it waits,
// attached; and Lock after it waits, with its thread state released, before it returns
// to Python. Lock may block until another thread lets go.
type Hooks interface {
	Serve()
	Unlock()
	Lock()
}

// SetHooks installs h. It must be called on the loop thread (from a callback), before
// the loop next polls.
func (l *Loop) SetHooks(h Hooks) { l.l.hooks = h }

// OnPollFailed makes f run when a poll's conversion fails (a Loop.Post value py.From
// cannot convert, Python out of memory), on the loop thread, attached, before aio drops
// the Droppers of that poll's values and the poll raises. f must not block.
//
// Such a poll loses every completion it took, and not only the posted values (Dropper):
// the data, EOF, drained and closed events of connections that are still open, finished
// reads, resolutions and channel operations, whose waiters then never wake. The
// exception leaves the loop's select(), and asyncio.run with it: the loop cannot go on
// serving what it served. f lets whoever routes work to the loop stop at once (asgi
// restarts the worker). It must be called on the loop thread (from a callback), before
// the loop next polls.
func (l *Loop) OnPollFailed(f func()) { l.l.pollFailed = f }

package aio

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// refcount returns sys.getrefcount(o) - 1: the references besides the call's argument.
func refcount(t *testing.T, o *py.Object) int64 {
	t.Helper()
	var n int64
	err := py.Do(func() error {
		sys, err := py.Import("sys")
		if err != nil {
			return err
		}
		defer sys.Close()
		r, err := sys.CallMethod("getrefcount", o)
		if err != nil {
			return err
		}
		defer r.Close()
		n, err = r.Int64()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n - 1
}

// An object handed to the loop thread to close (release: a written bytes object, a
// filled buffer, asgi's response bodies) is closed by close_loop if it was handed over
// before, and at once, on the releasing goroutine, if it is handed over after: no poll
// comes to close it then.
func TestReleaseAfterLoopClose(t *testing.T) {
	var obj *py.Object
	if err := py.Do(func() (err error) {
		obj, err = py.From([]any{}) // a new list: not immortal
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer py.Do(func() error { obj.Close(); return nil })
	base := refcount(t, obj)
	ref := func() *py.Object {
		var r *py.Object
		py.Do(func() error { r = obj.NewRef(); return nil })
		return r
	}

	l := &aioLoop{batch: newBatch[completion]()}
	l.release(ref()) // before the close: close_loop closes it
	if got := refcount(t, obj); got != base+1 {
		t.Fatalf("%d references after the release, want %d (the loop holds one)", got, base+1)
	}
	py.Do(func() error { // close_loop, on the loop thread
		l.closeChannelQueue()
		l.closeDone(true)
		return nil
	})
	if got := refcount(t, obj); got != base {
		t.Fatalf("%d references after close_loop, want %d: it did not close what was released before", got, base)
	}

	done := make(chan struct{})
	r := ref()
	go func() { // a goroutine with no thread state, as a connection's writer
		defer close(done)
		l.release(r)
	}()
	<-done
	if got := refcount(t, obj); got != base {
		t.Fatalf("%d references after a release once the loop had closed, want %d: it was never closed", got, base)
	}
	l.doneMu.Lock()
	n := len(l.done)
	l.doneMu.Unlock()
	if n != 0 {
		t.Fatalf("%d objects left in the closed loop's release list", n)
	}
}

// A completion posted after close_loop is discarded at once: it is not queued where
// nothing takes it, and a poster never blocks on backpressure that nothing relieves.
func TestPostAfterLoopClose(t *testing.T) {
	l := &aioLoop{batch: newBatch[completion]()}
	l.closeChannelQueue()
	posted := make(chan struct{})
	go func() {
		defer close(posted)
		for i := range maxBatch + 1 {
			l.post(completion{token: 1, kind: evGo, val: i})
		}
	}()
	select {
	case <-posted:
	case <-time.After(10 * time.Second):
		t.Fatalf("Post blocked after the loop closed (%d completions queued)", len(l.take()))
	}
	l.mu.Lock()
	n := len(l.items)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d completions queued after the loop closed", n)
	}
}

// connPair returns the client end of a connection to ln and the server end's handle,
// made for l (newConn).
func connPair(t *testing.T, ln net.Listener, l *aioLoop) (net.Conn, int64) {
	t.Helper()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			c = nil
		}
		accepted <- c
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := <-accepted
	if c == nil {
		t.Fatal("accept failed")
	}
	return client, newConn(l, c)
}

// peerOpen reports whether the other end of client is still open: a read times out
// rather than seeing its close (EOF, or a reset).
func peerOpen(client net.Conn) bool {
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err := client.Read(make([]byte, 1))
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// exited reports whether ch is closed within a few seconds.
func exited(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

func testListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

// tracked reports whether l tracks handle h for close_loop.
func tracked(l *aioLoop, h int64) bool {
	l.ownMu.Lock()
	defer l.ownMu.Unlock()
	_, ok := l.owned[h]
	return ok
}

// A connection dialed or accepted for a loop that closes before polling its completion
// (or that has closed) is known to nobody: no transport is ever made for it. The close
// closes it, and unregisters its handle.
func TestDroppedConnClosed(t *testing.T) {
	ln := testListener(t)
	l := &aioLoop{batch: newBatch[completion]()}
	kept, kh := connPair(t, ln, l) // polled: Python owns it
	defer kept.Close()
	defer abortConn(kh)
	l.post(completion{token: 2, kind: evConnected, n: kh})
	if evs := l.take(); len(evs) != 1 {
		t.Fatalf("%d completions queued, want 1", len(evs))
	}
	queued, qh := connPair(t, ln, l)
	defer queued.Close()
	l.post(completion{token: 1, kind: evAccepted, n: qh}) // the close comes first
	l.closeChannelQueue()
	if peerOpen(queued) {
		t.Error("an accepted connection the loop dropped at its close was left open")
	}
	if lookup[*aioConn](qh) != nil {
		t.Error("the dropped connection's handle is still registered")
	}
	if !peerOpen(kept) {
		t.Error("the close closed a connection that was polled before")
	}

	late, lh := connPair(t, ln, l)
	defer late.Close()
	l.post(completion{token: 3, kind: evConnected, n: lh})
	if peerOpen(late) {
		t.Error("a connection dialed after the loop closed was left open")
	}
	if lookup[*aioConn](lh) != nil {
		t.Error("the late connection's handle is still registered")
	}
}

// A poll whose conversion fails delivers none of the completions it took, so no
// transport is made for the connections dialed or accepted among them, which nobody else
// knows of: the poll aborts them before it raises. Those before and after the value that
// fails are both lost, as py does not say how far it got.
func TestFailedPollAbortsConns(t *testing.T) {
	ln := testListener(t)
	l, loop := newTestLoop()
	defer closeLoop(l)
	dialed, dh := connPair(t, ln, l)
	defer dialed.Close()
	accepted, ah := connPair(t, ln, l)
	defer accepted.Close()
	dc, acc := lookup[*aioConn](dh), lookup[*aioConn](ah)
	l.post(completion{token: 1, kind: evConnected, n: dh})
	loop.Post(2, struct{}{}) // py.From cannot convert a struct
	l.post(completion{token: 3, kind: evAccepted, n: ah})
	if _, err := pollOnce(l); err == nil {
		t.Fatal("the poll converted a struct")
	} else {
		t.Logf("the poll raised: %v", err)
	}
	for _, c := range []struct {
		name   string
		client net.Conn
		h      int64
		ac     *aioConn
	}{{"dialed", dialed, dh, dc}, {"accepted", accepted, ah, acc}} {
		if peerOpen(c.client) {
			t.Errorf("the %s connection of a failed poll was left open", c.name)
		}
		if lookup[*aioConn](c.h) != nil {
			t.Errorf("the %s connection's handle is still registered after the failed poll", c.name)
		}
		if !exited(c.ac.stop) {
			t.Errorf("the %s connection's writer goroutine did not exit", c.name)
		}
		if tracked(l, c.h) {
			t.Errorf("the loop still tracks the %s connection after its writer exited", c.name)
		}
	}
	// Their writers post nothing: there is no transport (token 0 is the loop's EV_READY).
	var n int
	if err := py.Do(func() error {
		res := l.poll(200 * time.Millisecond)
		defer res.Close()
		var err error
		n, err = res.Len()
		return err
	}); err != nil || n != 0 {
		t.Fatalf("a poll after the failed one: %d completions, %v; want none", n, err)
	}
}

// close_loop aborts the connections Python neither closed nor aborted (a transport left
// open), and closes the listeners it left open (a server never closed): their sockets
// close and their goroutines exit, and their handles are unregistered, so Python's later
// calls on them are no-ops. A connection Python closed before the loop is left to flush
// what was written before the close (its writer exits by itself).
func TestLoopCloseAbortsOpen(t *testing.T) {
	ln := testListener(t)
	l := &aioLoop{batch: newBatch[completion]()}

	// A transport reading (start_reading), and one with a BufferedProtocol whose read
	// waits for data (start_reading_into, read_into).
	reading, rh := connPair(t, ln, l)
	defer reading.Close()
	rc := lookup[*aioConn](rh)
	rc.readerOn.Store(true)
	go rc.reader()
	buffered, bh := connPair(t, ln, l)
	defer buffered.Close()
	bc := lookup[*aioConn](bh)
	bc.readerOn.Store(true)
	go bc.bufferedReader()
	// A transport that is neither (a write pipe, a paused one).
	idle, ih := connPair(t, ln, l)
	defer idle.Close()
	ic := lookup[*aioConn](ih)

	// A transport Python closed with more queued than the socket takes while the peer
	// does not read: the writer is still flushing when the loop closes.
	flushing, fh := connPair(t, ln, l)
	defer flushing.Close()
	fc := lookup[*aioConn](fh)
	// More than the socket takes: Windows's loopback can buffer 16 MiB and more for a peer
	// that never reads, so add 16 MiB at a time until the writer is stuck (its queue
	// stays non-empty), which it then stays.
	payload := make([]byte, 16<<20)
	for i := range payload {
		payload[i] = byte(i)
	}
	stuck := func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return fc.queued > 0
	}
	sent := 0 // queued in all
	for {
		if sent >= 512<<20 {
			t.Fatalf("the writer took %d MiB from a peer that does not read without blocking", sent>>20)
		}
		fc.mu.Lock()
		fc.queue = append(fc.queue, payload)
		fc.queued += int64(len(payload))
		fc.mu.Unlock()
		sent += len(payload)
		kick(fc.wake)
		time.Sleep(100 * time.Millisecond)
		if stuck() {
			break
		}
	}
	fc.mu.Lock()
	fc.closing = true // goaio close
	fc.mu.Unlock()
	kick(fc.wake)
	unregister(fh)

	// A server never closed.
	before := goroutines("aio.newListener")
	sl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sh := newListener(l, sl, func(c net.Conn) {
		l.post(completion{token: 9, kind: evAccepted, n: newConn(l, c)})
	})
	if !tracked(l, sh) || !tracked(l, rh) || !tracked(l, fh) {
		t.Fatal("the loop does not track its connections and listener")
	}

	closeLoop(l)

	for _, c := range []struct {
		name   string
		client net.Conn
		h      int64
		ac     *aioConn
	}{{"reading", reading, rh, rc}, {"buffered", buffered, bh, bc}, {"idle", idle, ih, ic}} {
		if peerOpen(c.client) {
			t.Errorf("close_loop left the %s connection open", c.name)
		}
		if lookup[*aioConn](c.h) != nil {
			t.Errorf("the %s connection's handle is still registered after close_loop", c.name)
		}
		if !exited(c.ac.stop) {
			t.Errorf("the %s connection's writer goroutine did not exit", c.name)
		}
		if c.ac.readerOn.Load() && !exited(c.ac.readerDone) {
			t.Errorf("the %s connection's reader goroutine did not exit", c.name)
		}
	}

	if lookup[*aioListener](sh) != nil {
		t.Error("the listener's handle is still registered after close_loop")
	}
	if c, err := net.DialTimeout("tcp", sl.Addr().String(), 2*time.Second); err == nil {
		c.Close()
		t.Error("close_loop left the listener open: a dial succeeded")
	}
	deadline := time.Now().Add(5 * time.Second)
	for goroutines("aio.newListener") > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := goroutines("aio.newListener"); n > before {
		t.Errorf("%d accept goroutines after close_loop, %d before the listener", n, before)
	}

	// The closed connection's writer flushes all that was written, then closes.
	flushing.SetReadDeadline(time.Now().Add(20 * time.Second))
	got, err := io.ReadAll(flushing)
	if err != nil || len(got) != sent {
		t.Errorf("the peer of the connection closed before the loop read %d of %d bytes (%v): close_loop cut its flush",
			len(got), sent, err)
	}
	if !exited(fc.stop) {
		t.Error("the closed connection's writer did not exit after its flush")
	}

	// What their goroutines post later, and Python's calls on their handles, are harmless.
	l.post(completion{token: 1, kind: evData, data: make([]byte, 1)})
	if n := len(l.take()); n != 0 {
		t.Errorf("%d completions queued after close_loop", n)
	}
	for _, h := range []int64{rh, bh, ih, fh, sh} {
		if tracked(l, h) {
			t.Errorf("the closed loop still tracks handle %d", h)
		}
	}
	abortConn(rh)     // goaio abort
	closeListener(sh) // goaio close_listener
}

// goroutines counts the goroutines whose stack has fn in it.
func goroutines(fn string) int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, fn) {
			count++
		}
	}
	return count
}

// From Python: a transport and a server left open when the loop closes. The peer sees the
// close, the port refuses connections, and the transport's methods are harmless after it:
// a BufferedProtocol's resume_reading reads again (read_into), which found no connection.
func TestLoopCloseOpenTransportsPython(t *testing.T) {
	err := py.Do(func() error {
		return py.Exec(`
import asyncio, socket
import goaio

peer = socket.socket()
peer.bind(("127.0.0.1", 0))
peer.listen()

class Buffered(asyncio.BufferedProtocol):
    def __init__(self):
        self.buf, self.got = bytearray(16), asyncio.get_event_loop().create_future()
    def connection_made(self, tr):
        self.tr = tr
    def get_buffer(self, hint):
        return self.buf
    def buffer_updated(self, n):
        self.tr.pause_reading()  # no read pending: resume_reading reads again
        if not self.got.done():
            self.got.set_result(n)

loop = goaio.GoEventLoop()
asyncio.set_event_loop(loop)
async def main():
    tr, proto = await loop.create_connection(Buffered, *peer.getsockname())
    s, _ = peer.accept()
    s.sendall(b"x")
    assert await asyncio.wait_for(proto.got, 5) == 1
    server = await loop.create_server(asyncio.Protocol, "127.0.0.1", 0)
    return tr, s, server.sockets[0].getsockname()[1]
tr, s, port = loop.run_until_complete(main())
loop.close()
asyncio.set_event_loop(None)

failures = []
s.settimeout(5)
try:
    if s.recv(1) != b"":
        failures.append("the peer of a transport left open read data")
except TimeoutError:
    failures.append("the peer of a transport left open saw no close")
# Windows retries a connect that a reset refuses, which then takes about 2 s to fail.
try:
    socket.create_connection(("127.0.0.1", port), timeout=10).close()
except ConnectionRefusedError:
    pass
else:
    failures.append("the server left open still accepts")
tr.resume_reading()
tr.write(b"late")
tr.pause_reading()
tr.write_eof()
tr.get_extra_info("peername")
tr.close()
tr.abort()
s.close()
peer.close()
assert not failures, failures
`)
	})
	if err != nil {
		t.Fatal(err)
	}
}

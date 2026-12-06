package aio

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// goaioCall calls _goaio.name(args...) on the loop thread.
func goaioCall(t *testing.T, name string, args ...any) {
	t.Helper()
	if err := py.Do(func() error {
		m, err := py.Import("_goaio")
		if err != nil {
			return err
		}
		defer m.Close()
		r, err := m.CallMethod(name, args...)
		if err != nil {
			return err
		}
		r.Close()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// newBytes returns a new bytes object of n copies of c, for the caller to close.
func newBytes(t *testing.T, n int, c byte) *py.Object {
	t.Helper()
	var o *py.Object
	if err := py.Do(func() (err error) {
		o, err = py.From(bytes.Repeat([]byte{c}, n))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return o
}

// writerTook waits until ac's writer has taken all that was queued (it is in its write).
func writerTook(t *testing.T, ac *aioConn) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ac.mu.Lock()
		n := len(ac.queue)
		ac.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the writer did not take what was queued within 5s")
}

// A connection Python closed (close) with more written than the socket takes, then
// close_loop: its writer goes on flushing, for flushGrace at most. Stock asyncio flushes
// nothing after loop.close() (the buffered data is dropped when the transport is
// collected); pythago gives a peer that reads the rest, and one that does not read cannot
// hold the socket and the writer after the loop is gone. Over TLS, the close then sends no
// close_notify, which tls.Conn.Close would try for 5 s more on the broken stream.
func TestLoopCloseBoundsFlush(t *testing.T) {
	const half = 8 << 20 // twice: more than the send and receive buffers hold
	for _, tlsOn := range []bool{false, true} {
		for _, reads := range []bool{false, true} {
			name := map[bool]string{false: "tcp", true: "tls"}[tlsOn] + "/" +
				map[bool]string{false: "peer never reads", true: "peer reads"}[reads]
			t.Run(name, func(t *testing.T) {
				// Never reads: short, so the test is fast. Reads: long enough for 16 MiB
				// under -race, so a cut flush means the fix cut it, not the grace.
				grace := 300 * time.Millisecond
				if reads {
					grace = 5 * time.Second
				}
				defer func(g time.Duration) { flushGrace = g }(flushGrace)
				flushGrace = grace

				l := &aioLoop{batch: newBatch[completion]()}
				lh := register(l)
				defer func() {
					if lookup[*aioLoop](lh) != nil {
						closeLoop(l)
						unregister(lh)
					}
				}()
				h, raw, peer, app := peerPair(t, l, tlsOn)
				raw.(*net.TCPConn).SetWriteBuffer(64 << 10)
				peer.(*net.TCPConn).SetReadBuffer(64 << 10)
				ac := lookup[*aioConn](h)
				ac.token.Store(1)
				ac.readerOn.Store(true) // start_reading
				go ac.reader()

				// Python writes A, which the writer takes and blocks on, and B, queued
				// behind it, then closes the transport and the loop.
				a, b := newBytes(t, half, 'a'), newBytes(t, half, 'b')
				defer py.Do(func() error { a.Close(); b.Close(); return nil })
				goaioCall(t, "write", h, a)
				writerTook(t, ac)
				base := refcount(t, b)
				goaioCall(t, "write", h, b)
				if got := refcount(t, b); got != base+1 {
					t.Fatalf("%d references to B after the write, want %d (the queue holds one)", got, base+1)
				}
				goaioCall(t, "close", h)
				closedAt := time.Now()
				if took := onLoopThread(t, fmt.Sprintf("_goaio.close_loop(%d)", lh)); took > loopThreadBound {
					t.Errorf("close_loop took %v on the loop thread, want under %v", took, loopThreadBound)
				}

				if reads {
					// Starts reading after close_loop: what the loop's close left queued
					// still arrives, in full.
					app.SetReadDeadline(time.Now().Add(30 * time.Second))
					got, err := io.ReadAll(app)
					if len(got) != 2*half || err != nil {
						t.Fatalf("the peer read %d of %d bytes (%v): the flush after close_loop was cut", len(got), 2*half, err)
					}
					if !bytes.Equal(got[:half], bytes.Repeat([]byte{'a'}, half)) ||
						!bytes.Equal(got[half:], bytes.Repeat([]byte{'b'}, half)) {
						t.Fatal("the peer read the wrong bytes")
					}
					if !exited(ac.stop) {
						t.Fatal("the writer did not exit after its flush")
					}
				} else {
					// The peer never reads: within the grace the writer is still flushing...
					select {
					case <-ac.stop:
						t.Fatalf("the writer exited %v after close_loop, before the grace of %v: the flush was not given its grace",
							time.Since(closedAt), grace)
					case <-time.After(grace / 2):
					}
					// ...and after it, it has given up and exited, and the socket is closed.
					margin := 2 * time.Second // well under the 5 s close_notify would add
					select {
					case <-ac.stop:
						t.Logf("the writer exited %v after close_loop (grace %v)", time.Since(closedAt), grace)
					case <-time.After(grace + margin - time.Since(closedAt)):
						t.Fatalf("the writer was still flushing %v after close_loop, with a grace of %v: a peer that never reads holds it",
							time.Since(closedAt), grace)
					}
					if err := raw.SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
						t.Errorf("the socket is still open when the writer exits (SetDeadline: %v)", err)
					}
					if err := peerSeesClose(peer); err != nil {
						t.Errorf("the peer did not see the connection end: %v", err)
					}
					// B, never sent, was released.
					if got := refcount(t, b); got != base {
						t.Errorf("%d references to B after the writer exited, want %d: what it never sent leaked", got, base)
					}
				}
				if !exited(ac.readerDone) {
					t.Error("the reader did not exit")
				}
				if tracked(l, h) {
					t.Error("the closed loop still tracks the connection")
				}
				// Its evError and evClosed went to the closed batch, which discards them.
				l.mu.Lock()
				n := len(l.items)
				l.mu.Unlock()
				if n != 0 {
					t.Errorf("%d completions queued after close_loop", n)
				}
			})
		}
	}
}

// The bound holds for the close_notify of a TLS connection too, when the writer starts it
// only after close_loop (it had flushed the rest by then) and the peer does not read:
// tls.Conn.Close sets a write deadline of its own, 5 s, over any the connection had, so
// close_loop closes the socket rather than setting a deadline. The writer is held after
// its last write (the loop's release lock) while close_loop runs and the send buffer is
// filled under the TLS layer.
func TestLoopCloseBoundsCloseNotify(t *testing.T) {
	grace := time.Second // longer than filling the send buffer takes
	defer func(g time.Duration) { flushGrace = g }(flushGrace)
	flushGrace = grace

	l := &aioLoop{batch: newBatch[completion]()}
	defer closeLoop(l)
	h, raw, peer := abortPair(t, l, true)
	ac := lookup[*aioConn](h)
	ac.token.Store(1)

	x := newBytes(t, 1, 'x')
	defer py.Do(func() error { x.Close(); return nil })
	l.doneMu.Lock() // the writer's release of x waits here, after its write
	held := true
	defer func() {
		if held {
			l.doneMu.Unlock()
		}
	}()
	goaioCall(t, "write", h, x)
	deadline := time.Now().Add(5 * time.Second)
	for goroutines("aio.(*aioLoop).release") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the writer did not reach its release of what it wrote")
		}
		time.Sleep(time.Millisecond)
	}
	goaioCall(t, "close", h)
	py.Do(func() error { // close_loop up to closeDone, which takes the lock held
		l.closeChannelQueue()
		l.closeOwned()
		return nil
	})
	closedAt := time.Now()
	fillSendBuffer(t, raw, peer)
	l.doneMu.Unlock() // the writer goes on: no more to write, so close_notify
	held = false
	py.Do(func() error { l.closeDone(true); return nil })

	select {
	case <-ac.stop:
		t.Logf("the writer exited %v after close_loop (grace %v)", time.Since(closedAt), grace)
	case <-time.After(grace + 2*time.Second - time.Since(closedAt)):
		t.Fatalf("the writer was still sending close_notify %v after close_loop, with a grace of %v: tls.Conn.Close's 5 s came on top",
			time.Since(closedAt), grace)
	}
	if err := peerSeesClose(peer); err != nil {
		t.Errorf("the peer did not see the connection end: %v", err)
	}
}

// Once a connection's writer has exited on a failed write (the peer reset it), a write
// Python makes before it sees the error is not queued: nobody would send it, or release
// the bytes object.
func TestWriteAfterWriterFailed(t *testing.T) {
	l := &aioLoop{batch: newBatch[completion]()}
	defer closeLoop(l)
	ln := testListener(t)
	client, h := connPair(t, ln, l)
	ac := lookup[*aioConn](h)
	defer abortConn(h)
	ac.token.Store(1)
	client.(*net.TCPConn).SetLinger(0)
	client.Close() // a reset

	small := newBytes(t, 4096, 'x')
	defer py.Do(func() error { small.Close(); return nil })
	deadline := time.Now().Add(10 * time.Second)
	for !exitedNow(ac.stop) {
		if time.Now().After(deadline) {
			t.Fatal("the writer did not fail on the reset connection within 10s")
		}
		goaioCall(t, "write", h, small)
		time.Sleep(10 * time.Millisecond)
	}
	var sawError bool
	for _, c := range l.take() {
		sawError = sawError || c.kind == evError
	}
	if !sawError {
		t.Error("the failed write posted no evError")
	}

	late := newBytes(t, 4096, 'y')
	defer py.Do(func() error { late.Close(); return nil })
	base := refcount(t, late)
	goaioCall(t, "write", h, late)
	if got := refcount(t, late); got != base {
		t.Errorf("%d references to a bytes object written after the writer exited, want %d: it is queued for nobody",
			got, base)
	}
}

// exitedNow reports whether ch is closed.
func exitedNow(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

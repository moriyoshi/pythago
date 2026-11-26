package aio

import (
	"errors"
	"net"
	"os"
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

// A connection dialed or accepted for a loop that closes before polling its completion
// (or that has closed) is known to nobody: no transport is ever made for it. The close
// closes it, and unregisters its handle.
func TestDroppedConnClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// connect returns the client end and the server end's handle, made for l.
	connect := func(l *aioLoop) (net.Conn, int64) {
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
	// open reports whether the server end of client is still open.
	open := func(client net.Conn) bool {
		client.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err := client.Read(make([]byte, 1))
		return errors.Is(err, os.ErrDeadlineExceeded)
	}

	l := &aioLoop{batch: newBatch[completion]()}
	kept, kh := connect(l) // polled: Python owns it
	defer kept.Close()
	defer abortConn(kh)
	l.post(completion{token: 2, kind: evConnected, n: kh})
	if evs := l.take(); len(evs) != 1 {
		t.Fatalf("%d completions queued, want 1", len(evs))
	}
	queued, qh := connect(l)
	defer queued.Close()
	l.post(completion{token: 1, kind: evAccepted, n: qh}) // the close comes first
	l.closeChannelQueue()
	if open(queued) {
		t.Error("an accepted connection the loop dropped at its close was left open")
	}
	if lookup[*aioConn](qh) != nil {
		t.Error("the dropped connection's handle is still registered")
	}
	if !open(kept) {
		t.Error("the close closed a connection that was polled before")
	}

	late, lh := connect(l)
	defer late.Close()
	l.post(completion{token: 3, kind: evConnected, n: lh})
	if open(late) {
		t.Error("a connection dialed after the loop closed was left open")
	}
	if lookup[*aioConn](lh) != nil {
		t.Error("the late connection's handle is still registered")
	}
}

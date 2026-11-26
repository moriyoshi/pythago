package workers

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

// testListener returns a TCP listener and a socketListener on a duplicate of its socket,
// as a worker has; Go's own Accept is never called on the first.
func testListener(t *testing.T) (net.Listener, *socketListener) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	rc, err := l.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var dup syscall.Handle
	if cerr := rc.Control(func(fd uintptr) {
		p, _ := syscall.GetCurrentProcess()
		err = syscall.DuplicateHandle(p, syscall.Handle(fd), p, &dup, 0, false, syscall.DUPLICATE_SAME_ACCESS)
	}); cerr != nil {
		t.Fatal(cerr)
	}
	if err != nil {
		t.Fatal(err)
	}
	sl, err := newSocketListener(dup)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sl.Close() })
	return l, sl
}

// replaceAcceptEx makes acceptEx f for the rest of the test.
func replaceAcceptEx(t *testing.T, f func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error) {
	saved := acceptEx
	acceptEx = f
	t.Cleanup(func() { acceptEx = saved })
}

type acceptResult struct {
	c   net.Conn
	err error
}

func acceptAsync(sl *socketListener) <-chan acceptResult {
	ch := make(chan acceptResult, 1)
	go func() {
		c, err := sl.Accept()
		ch <- acceptResult{c, err}
	}()
	return ch
}

// startClose calls sl.Close in a new goroutine and returns once Close has marked sl
// closed (Close itself then waits for Accept to return); the channel closes when Close
// returns.
func startClose(sl *socketListener) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		sl.Close()
		close(done)
	}()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		sl.mu.Lock()
		closed := sl.closed
		sl.mu.Unlock()
		if closed {
			break
		}
	}
	return done
}

// TestAcceptRetriesReset has a client reset its connection before the accept completes,
// for real: the first AcceptEx asks for the connection's first bytes too, so it completes
// only when data arrives, and the client closes with SO_LINGER 0 without sending any.
// That completion fails with ERROR_NETNAME_DELETED (Windows, and Wine); Accept must pass
// over it and return the next client's connection instead of failing, which would stop
// http.Server.Serve and the worker with it.
func TestAcceptRetriesReset(t *testing.T) {
	l, sl := testListener(t)
	withData := new([256]byte) // the first AcceptEx's buffer: 64 bytes of data, two addresses
	posted := make(chan int, 4)
	calls := 0
	replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
		calls++
		var err error
		if calls == 1 {
			err = syscall.AcceptEx(ls, as, &withData[0], 64, la, ra, n, ov)
		} else {
			err = syscall.AcceptEx(ls, as, buf, rl, la, ra, n, ov)
		}
		posted <- calls
		return err
	})
	res := acceptAsync(sl)
	waitPosted := func(want int) {
		t.Helper()
		select {
		case got := <-posted:
			if got != want {
				t.Fatalf("AcceptEx call %d, want %d", got, want)
			}
		case r := <-res:
			t.Fatalf("Accept returned %v, %v before AcceptEx call %d: it did not pass over the reset connection", r.c, r.err, want)
		case <-time.After(10 * time.Second):
			t.Fatalf("no AcceptEx call %d within 10 s", want)
		}
	}
	waitPosted(1)
	rc, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	rc.(*net.TCPConn).SetLinger(0)
	rc.Close() // a reset, before any data
	waitPosted(2)
	good, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	var r acceptResult
	select {
	case r = <-res:
	case <-time.After(10 * time.Second):
		t.Fatal("Accept did not return the second client's connection within 10 s")
	}
	if r.err != nil {
		t.Fatalf("Accept: %v, want the second client's connection", r.err)
	}
	defer r.c.Close()
	if got, want := r.c.RemoteAddr().String(), good.LocalAddr().String(); got != want {
		t.Errorf("Accept returned a connection from %s, want the second client's %s", got, want)
	}
	if _, err := good.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	r.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	b := make([]byte, 1)
	if _, err := r.c.Read(b); err != nil || b[0] != 'x' {
		t.Errorf("read on the accepted connection: %q, %v", b, err)
	}
}

// TestAcceptRetryErrors drives the retry with errors AcceptEx returns at once: Accept
// passes over WSAECONNRESET and ERROR_NETNAME_DELETED, returns any other error, and stops
// retrying once Close is called.
func TestAcceptRetryErrors(t *testing.T) {
	t.Run("reset", func(t *testing.T) {
		l, sl := testListener(t)
		calls := 0
		replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
			calls++
			switch calls {
			case 1:
				return syscall.WSAECONNRESET
			case 2:
				return syscall.ERROR_NETNAME_DELETED
			}
			return syscall.AcceptEx(ls, as, buf, rl, la, ra, n, ov)
		})
		res := acceptAsync(sl)
		good, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer good.Close()
		select {
		case r := <-res:
			if r.err != nil {
				t.Fatalf("Accept: %v after %d AcceptEx calls, want the connection from the third", r.err, calls)
			}
			r.c.Close()
		case <-time.After(10 * time.Second):
			t.Fatal("Accept did not return within 10 s")
		}
		if calls != 3 {
			t.Errorf("%d AcceptEx calls, want 3", calls)
		}
	})
	t.Run("other", func(t *testing.T) {
		_, sl := testListener(t)
		calls := 0
		replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
			calls++
			if calls == 2 { // retrying: end it
				startClose(sl)
			}
			return syscall.WSAEACCES
		})
		_, err := sl.Accept()
		if calls != 1 {
			t.Errorf("%d AcceptEx calls, want 1: Accept retried an error that is not a reset", calls)
		}
		if !errors.Is(err, syscall.WSAEACCES) {
			t.Errorf("Accept: %v, want WSAEACCES", err)
		}
	})
	t.Run("close", func(t *testing.T) {
		_, sl := testListener(t)
		const limit = 100
		calls := 0
		var closing <-chan struct{}
		replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
			calls++
			switch {
			case calls == 3: // Close, during an accept that then fails with a reset
				closing = startClose(sl)
			case calls > limit: // still retrying: end it
				return syscall.WSAEACCES
			}
			return syscall.WSAECONNRESET
		})
		_, err := sl.Accept()
		switch {
		case calls < 3:
			t.Fatalf("Accept: %v after %d AcceptEx calls: it did not retry the reset", err, calls)
		case err != net.ErrClosed || calls > 3:
			t.Errorf("Accept: %v after %d AcceptEx calls, want net.ErrClosed after 3: it kept retrying after Close", err, calls)
		}
		select {
		case <-closing:
		case <-time.After(10 * time.Second):
			t.Fatal("Close did not return within 10 s")
		}
	})
}

package workers

import (
	"errors"
	"net"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// testListener returns a TCP listener and a socketListener on a duplicate of its socket,
// as a worker has; Go's own Accept is never called on the first.
func testListener(t *testing.T) (net.Listener, *socketListener) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l, testSocketListener(t, l)
}

// testSocketListener returns a socketListener on a duplicate of l's socket and closes l
// when the test ends.
func testSocketListener(t *testing.T, l net.Listener) *socketListener {
	t.Helper()
	t.Cleanup(func() { l.Close() })
	rc, err := l.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var dup syscall.Handle
	if cerr := rc.Control(func(fd uintptr) {
		err = syscall.DuplicateHandle(currentProcess, syscall.Handle(fd), currentProcess, &dup, 0, false, syscall.DUPLICATE_SAME_ACCESS)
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
	return sl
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
	var withData []byte // the first AcceptEx's buffer: 64 bytes of data, two addresses
	posted := make(chan int, 4)
	calls := 0
	replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
		calls++
		var err error
		if calls == 1 {
			withData = make([]byte, 64+la+ra) // kept alive by the closure for the test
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

// TestAcceptAddrs checks the accepted connection's addresses: RemoteAddr is the client's
// LocalAddr and LocalAddr is the address the client dialed, for an IPv4 listener, an IPv6
// one and a dual-stack one that an IPv4 client reaches.
func TestAcceptAddrs(t *testing.T) {
	for _, tc := range []struct{ name, listen, dial string }{
		{"ipv4", "127.0.0.1:0", ""},
		{"ipv6", "[::1]:0", ""},
		{"dual-stack", "[::]:0", "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", tc.listen)
			if err != nil {
				t.Skipf("listen %s: %v", tc.listen, err)
			}
			sl := testSocketListener(t, l)
			dial := l.Addr().String()
			if tc.dial != "" {
				dial = net.JoinHostPort(tc.dial, strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
			}
			res := acceptAsync(sl)
			cc, err := net.Dial("tcp", dial)
			if err != nil {
				t.Fatal(err)
			}
			defer cc.Close()
			var r acceptResult
			select {
			case r = <-res:
			case <-time.After(10 * time.Second):
				t.Fatal("Accept did not return within 10 s")
			}
			if r.err != nil {
				t.Fatalf("Accept: %v", r.err)
			}
			defer r.c.Close()
			if got, want := r.c.RemoteAddr().String(), cc.LocalAddr().String(); got != want {
				t.Errorf("RemoteAddr %s, want the client's LocalAddr %s", got, want)
			}
			if got, want := r.c.LocalAddr().String(), cc.RemoteAddr().String(); got != want {
				t.Errorf("LocalAddr %s, want the address the client dialed, %s", got, want)
			}
			if tc.dial == "" {
				if got, want := r.c.LocalAddr().String(), sl.Addr().String(); got != want {
					t.Errorf("LocalAddr %s, want the listener's %s", got, want)
				}
			}
			t.Logf("listener %s, accepted %s <- %s", sl.Addr(), r.c.LocalAddr(), r.c.RemoteAddr())
		})
	}
}

// TestAcceptLateReset has the client reset its connection after the AcceptEx completed
// and before Accept returns: the acceptEx seam waits for the completion, resets the
// client (SO_LINGER 0) and lets the reset arrive before Accept goes on. The connection
// is the server's to find broken on its first read; Accept must not fail on it, which
// would stop http.Server.Serve and the worker with it.
func TestAcceptLateReset(t *testing.T) {
	l, sl := testListener(t)
	cc, err := net.Dial("tcp", l.Addr().String()) // queued before the AcceptEx is posted
	if err != nil {
		t.Fatal(err)
	}
	caddr := cc.LocalAddr().String()
	calls := 0
	replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
		calls++
		err := syscall.AcceptEx(ls, as, buf, rl, la, ra, n, ov)
		if calls == 1 {
			if err != nil && err != syscall.ERROR_IO_PENDING {
				t.Errorf("AcceptEx: %v", err)
				return err
			}
			if ev, werr := syscall.WaitForSingleObject(ov.HEvent&^1, 10000); ev != syscall.WAIT_OBJECT_0 {
				t.Errorf("AcceptEx did not complete within 10 s: %d, %v", ev, werr)
			}
			cc.(*net.TCPConn).SetLinger(0)
			cc.Close()
			time.Sleep(200 * time.Millisecond) // for the reset to arrive
		}
		return err
	})
	res := acceptAsync(sl)
	var r acceptResult
	select {
	case r = <-res:
	case <-time.After(10 * time.Second):
		t.Fatalf("Accept did not return within 10 s (%d AcceptEx calls)", calls)
	}
	if r.err != nil {
		t.Fatalf("Accept: %v after a reset that followed the accept, want the connection", r.err)
	}
	defer r.c.Close()
	if calls != 1 {
		t.Errorf("%d AcceptEx calls, want 1", calls)
	}
	if got := r.c.RemoteAddr().String(); got != caddr {
		t.Errorf("RemoteAddr %s, want the reset client's %s", got, caddr)
	}
	r.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	b := make([]byte, 1)
	n, err := r.c.Read(b)
	if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("read on the reset connection: %d, %v, want a reset or end of file", n, err)
	}
	t.Logf("read on the reset connection: %v", err)
}

// TestAcceptAddrsFromBuffer checks that Accept takes the connection's addresses from the
// AcceptEx buffer, not from getsockname and getpeername, which can fail once the peer has
// reset the connection (Wine still answers them then, so TestAcceptLateReset cannot tell).
// The acceptEx seam waits for the completion and rewrites both addresses in the buffer
// to TEST-NET-1 ones; Accept must return those.
func TestAcceptAddrsFromBuffer(t *testing.T) {
	l, sl := testListener(t)
	cc, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	rewritten := false
	replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
		err := syscall.AcceptEx(ls, as, buf, rl, la, ra, n, ov)
		if err != nil && err != syscall.ERROR_IO_PENDING {
			return err
		}
		if ev, werr := syscall.WaitForSingleObject(ov.HEvent&^1, 10000); ev != syscall.WAIT_OBJECT_0 {
			t.Errorf("AcceptEx did not complete within 10 s: %d, %v", ev, werr)
			return err
		}
		var lrsa, rrsa *syscall.RawSockaddrAny
		var llen, rlen int32
		syscall.GetAcceptExSockaddrs(buf, rl, la, ra, &lrsa, &llen, &rrsa, &rlen)
		for i, rsa := range []*syscall.RawSockaddrAny{lrsa, rrsa} {
			if rsa == nil || rsa.Addr.Family != syscall.AF_INET {
				t.Errorf("address %d in the AcceptEx buffer: %v, want an IPv4 one", i, rsa)
				return err
			}
			(*syscall.RawSockaddrInet4)(unsafe.Pointer(rsa)).Addr = [4]byte{192, 0, 2, byte(1 + i)}
		}
		rewritten = true
		return err
	})
	c, err := sl.Accept()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer c.Close()
	if !rewritten {
		t.Fatal("the acceptEx seam did not rewrite the addresses")
	}
	port := func(a net.Addr) string { return strconv.Itoa(a.(*net.TCPAddr).Port) }
	if got, want := c.LocalAddr().String(), "192.0.2.1:"+port(l.Addr()); got != want {
		t.Errorf("LocalAddr %s, want %s from the AcceptEx buffer: Accept did not take it from there", got, want)
	}
	if got, want := c.RemoteAddr().String(), "192.0.2.2:"+port(cc.LocalAddr()); got != want {
		t.Errorf("RemoteAddr %s, want %s from the AcceptEx buffer: Accept did not take it from there", got, want)
	}
}

// underWine reports whether the test runs under Wine, whose ntdll exports
// wine_get_version.
func underWine() bool {
	return syscall.NewLazyDLL("ntdll.dll").NewProc("wine_get_version").Find() == nil
}

// TestAcceptEarlyReset has a client reset its connection (SO_LINGER 0) while it waits in
// the listen queue, before any AcceptEx is posted. On native Windows (11 24H2) AcceptEx
// returns ERROR_IO_PENDING and its completion fails with ERROR_NETNAME_DELETED, as for a
// reset after the AcceptEx was posted (TestAcceptRetriesReset), and Go's own Accept
// passes over the connection; Accept must too, and return the next client's connection.
// Wine (11.21) fails the completion with ERROR_UNEXP_NET_ERR instead, which neither
// Accept nor Go's own retries (Go's fails with WSAENOTCONN): there the test checks for
// exactly that error and skips.
func TestAcceptEarlyReset(t *testing.T) {
	const errUnexpNetErr = syscall.Errno(59) // ERROR_UNEXP_NET_ERR
	wine := underWine()
	reset := func(addr string) {
		t.Helper()
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		c.(*net.TCPConn).SetLinger(0)
		c.Close()
		time.Sleep(100 * time.Millisecond) // for the reset to reach the queued connection
	}
	errno := func(err error) syscall.Errno {
		var e syscall.Errno
		errors.As(err, &e)
		return e
	}

	// The error itself, from one AcceptEx.
	l, sl := testListener(t)
	reset(l.Addr().String())
	var posted error
	replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
		posted = syscall.AcceptEx(ls, as, buf, rl, la, ra, n, ov)
		return posted
	})
	ch := make(chan acceptResult, 1)
	go func() { c, err := sl.acceptOne(); ch <- acceptResult{c, err} }()
	var r acceptResult
	select {
	case r = <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("the AcceptEx for the reset connection did not complete within 10 s")
	}
	if r.err == nil {
		r.c.Close()
		t.Fatalf("AcceptEx accepted the reset connection (from %s); want it to fail", r.c.RemoteAddr())
	}
	t.Logf("AcceptEx returned %v (%d); its completion: %v (%d)", posted, errno(posted), r.err, errno(r.err))
	want := syscall.ERROR_NETNAME_DELETED
	if wine {
		want = errUnexpNetErr
	}
	if got := errno(r.err); got != want {
		t.Errorf("the AcceptEx for the reset connection failed with %v (%d); want %v (%d)", r.err, got, want, want)
	}
	if wine {
		t.Skipf("Wine: the reset fails the AcceptEx with ERROR_UNEXP_NET_ERR, which Accept does not retry")
	}

	// Accept, which must pass over the reset connection.
	calls := 0
	replaceAcceptEx(t, func(ls, as syscall.Handle, buf *byte, rl, la, ra uint32, n *uint32, ov *syscall.Overlapped) error {
		calls++
		return syscall.AcceptEx(ls, as, buf, rl, la, ra, n, ov)
	})
	reset(l.Addr().String())
	good, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	select {
	case r = <-acceptAsync(sl):
	case <-time.After(10 * time.Second):
		t.Fatal("Accept did not return within 10 s")
	}
	if r.err != nil {
		t.Fatalf("Accept: %v (%d) after %d AcceptEx calls, want the second client's connection: it did not pass over the reset one", r.err, errno(r.err), calls)
	}
	defer r.c.Close()
	if got, want := r.c.RemoteAddr().String(), good.LocalAddr().String(); got != want {
		t.Errorf("Accept returned a connection from %s, want the second client's %s", got, want)
	}
	if calls != 2 {
		t.Errorf("%d AcceptEx calls, want 2: one for the reset connection, one for the second client's", calls)
	}
}

// TestConnCloseForgetsSocket: closing an accepted connection must leave no record of
// its socket in Winsock. One closed with CloseHandle (os.File's Close) leaves one, and a
// copy that Winsock takes in on the same handle value inherits it: getsockname on a
// copy of an IPv6 listener then fails with WSAEFAULT, natively. Windows reuses the last
// freed handle value first, so a copy made just after the close lands on the socket's.
func TestConnCloseForgetsSocket(t *testing.T) {
	l6, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("listen [::1]: %v", err)
	}
	defer l6.Close()
	rc6, err := l6.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var h6 syscall.Handle
	rc6.Control(func(fd uintptr) { h6 = syscall.Handle(fd) })
	l, sl := testListener(t) // IPv4
	landed := 0
	for i := 0; i < 20; i++ {
		res := acceptAsync(sl)
		cc, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		var r acceptResult
		select {
		case r = <-res:
		case <-time.After(10 * time.Second):
			t.Fatal("Accept did not return within 10 s")
		}
		if r.err != nil {
			t.Fatalf("Accept: %v", r.err)
		}
		sh := r.c.(*socketConn).sock.h
		cc.Close()
		r.c.Close()
		// A few copies in a row, held open, in case other handles were freed meanwhile.
		var copies []syscall.Handle
		for range 8 {
			var d syscall.Handle
			if err := syscall.DuplicateHandle(currentProcess, h6, currentProcess, &d, 0, false, syscall.DUPLICATE_SAME_ACCESS); err != nil {
				t.Fatal(err)
			}
			copies = append(copies, d)
			if d == sh {
				landed++
			}
			if _, err := syscall.Getsockname(d); err != nil {
				t.Errorf("getsockname on a copy of the IPv6 listener (handle %d; the closed connection's socket was %d): %v", d, sh, err)
			}
		}
		for _, d := range copies {
			procClosesk.Call(uintptr(d))
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	if landed == 0 {
		t.Skip("no copy landed on a closed connection's handle value")
	}
	t.Logf("a copy landed on the closed connection's handle value in %d of 20 rounds", landed)
}

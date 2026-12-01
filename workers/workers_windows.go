package workers

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/moriyoshi/pythago/internal/connectex"
)

// On Windows a worker cannot inherit a descriptor 3, Go has no FileListener there, and
// there is no SIGTERM to send. Instead:
//   - Spawn marks a duplicate of the listening socket inheritable and passes it, with the
//     read end of a stop pipe, through SysProcAttr.AdditionalInheritedHandles; the
//     handle values travel in handlesEnv;
//   - the worker accepts on the socket with an overlapped AcceptEx (socketListener), and
//     each accepted socket, overlapped, is served through an *os.File on a duplicate of
//     it, on Go's I/O completion port (socketConn): reads, writes and deadlines without
//     a thread per connection, and the socket itself is closed with closesocket;
//   - the stop pipe's write end stays with the supervisor, which writes stopByte to ask
//     the worker to stop and forceByte to force it (watchStop); the pipe closes when the
//     worker exits, or the supervisor does, and the worker takes end of file for a stop.

const handlesEnv = "PYTHAGO_WORKER_HANDLES"

var (
	ws2                        = syscall.NewLazyDLL("ws2_32.dll")
	procClosesk                = ws2.NewProc("closesocket")
	kernel32                   = syscall.NewLazyDLL("kernel32.dll")
	procCreateEventW           = kernel32.NewProc("CreateEventW")
	procSetEvent               = kernel32.NewProc("SetEvent")
	procWaitForMultipleObjects = kernel32.NewProc("WaitForMultipleObjects")
	procGetOverlappedResult    = kernel32.NewProc("GetOverlappedResult")
)

// currentProcess is the pseudo-handle GetCurrentProcess returns, which is a constant: it
// means this process, and is never closed.
const currentProcess = syscall.Handle(^uintptr(0))

// inheritedListener takes the listening socket and starts watching the stop pipe.
//
// It first runs the process-wide clear of the Winsock record that Go's
// syscall.LoadConnectEx leaves (internal/connectex), as package py's Init does: a worker
// is where a program starts serving, and InheritedListener is meant to be called at the
// top of main, before the program dials. Nothing in this package needs it (the inherited
// socket's handle value is taken from the start, accepted sockets are created by Winsock,
// and their *os.File duplicates never reach Winsock); the application's own sockets that
// Winsock takes in do. Its error is ignored: it means that Winsock is unusable, which the
// listener's own calls report.
func inheritedListener() (net.Listener, error) {
	connectex.Clear()
	v := os.Getenv(handlesEnv)
	os.Unsetenv(handlesEnv)
	ls, ps, ok := strings.Cut(v, ",")
	lh, err1 := strconv.ParseUint(ls, 10, 64)
	ph, err2 := strconv.ParseUint(ps, 10, 64)
	if !ok || err1 != nil || err2 != nil {
		return nil, fmt.Errorf("bad %s %q", handlesEnv, v)
	}
	syscall.SetHandleInformation(syscall.Handle(ph), syscall.HANDLE_FLAG_INHERIT, 0)
	go watchStop(os.NewFile(uintptr(ph), "workers-stop"))
	return newSocketListener(syscall.Handle(lh))
}

// socketListener accepts on an inherited listening socket with AcceptEx. The listener
// cannot use a completion port: a socket takes one, and the supervisor's Go runtime
// associated the shared listening socket with its own. So each AcceptEx completes on an
// event instead (the OVERLAPPED's event with its low bit set, which keeps the completion
// off any port), which Accept waits for together with Close's event; Close cancels a
// pending AcceptEx (CancelIoEx) rather than relying on closing the socket to wake it.
type socketListener struct {
	h       syscall.Handle
	family  int
	addr    net.Addr
	closeEv syscall.Handle // manual reset, set by Close
	mu      sync.Mutex
	closed  bool
	active  sync.WaitGroup // Accept calls in progress, which Close waits for
}

func newSocketListener(h syscall.Handle) (*socketListener, error) {
	sa, err := syscall.Getsockname(h)
	if err != nil {
		return nil, err
	}
	syscall.SetHandleInformation(h, syscall.HANDLE_FLAG_INHERIT, 0)
	ev, err := newEvent()
	if err != nil {
		return nil, err
	}
	family := syscall.AF_INET
	if _, ok := sa.(*syscall.SockaddrInet6); ok {
		family = syscall.AF_INET6
	}
	return &socketListener{h: h, family: family, addr: sockaddrTCP(sa), closeEv: ev}, nil
}

// newEvent returns a manual-reset event, not signaled.
func newEvent() (syscall.Handle, error) {
	h, _, errno := procCreateEventW.Call(0, 1, 0, 0)
	if h == 0 {
		return 0, errno
	}
	return syscall.Handle(h), nil
}

// acceptEx is syscall.AcceptEx; tests replace it.
var acceptEx = syscall.AcceptEx

// Accept takes the next connection. Like Go's own accept (internal/poll FD.Accept), it
// passes over a connection the client reset before the accept completed
// (resetBeforeAccept) and goes on to the next: such an error concerns that connection,
// not the listener, and http.Server.Serve would stop on it.
func (l *socketListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, net.ErrClosed
	}
	l.active.Add(1)
	l.mu.Unlock()
	defer l.active.Done()

	for {
		c, err := l.acceptOne()
		if err == nil {
			return c, nil
		}
		if err == net.ErrClosed || !resetBeforeAccept(err) {
			return nil, err
		}
		// Each retry consumes a connection from the queue, so this does not spin; still,
		// stop as soon as Close is called rather than take another connection.
		l.mu.Lock()
		closed := l.closed
		l.mu.Unlock()
		if closed {
			return nil, net.ErrClosed
		}
	}
}

// resetBeforeAccept reports whether err, from AcceptEx or its completion, is a connection
// reset before the accept completed: ERROR_NETNAME_DELETED or WSAECONNRESET, the two
// errors Go's accept retries.
func resetBeforeAccept(err error) bool {
	var oe *net.OpError
	if errors.As(err, &oe) {
		err = oe.Err
	}
	return err == syscall.ERROR_NETNAME_DELETED || err == syscall.WSAECONNRESET
}

// acceptOne accepts one connection with AcceptEx on a new socket. On failure it closes
// that socket and returns net.ErrClosed if Close interrupted it, else an *net.OpError.
//
// The connection's addresses come from the AcceptEx buffer (GetAcceptExSockaddrs), as in
// Go's own accept, not from getsockname and getpeername: those can fail once the peer has
// reset the connection, and the error would reach Accept's caller as the listener's.
func (l *socketListener) acceptOne() (net.Conn, error) {
	ns, err := syscall.Socket(l.family, syscall.SOCK_STREAM, syscall.IPPROTO_TCP) // overlapped
	if err != nil {
		return nil, l.opError(err)
	}
	syscall.SetHandleInformation(ns, syscall.HANDLE_FLAG_INHERIT, 0)
	ev, err := newEvent()
	if err != nil {
		procClosesk.Call(uintptr(ns))
		return nil, l.opError(err)
	}
	defer syscall.CloseHandle(ev)
	// On the heap, which does not move, for the life of the operation. Each address
	// takes at least 16 bytes more than its sockaddr, as AcceptEx requires.
	ov := &syscall.Overlapped{HEvent: ev | 1}
	buf := new([2]syscall.RawSockaddrAny)
	const addrLen = uint32(unsafe.Sizeof(buf[0]))
	var n uint32
	err = acceptEx(l.h, ns, (*byte)(unsafe.Pointer(&buf[0])), 0, addrLen, addrLen, &n, ov)
	if err != nil && err != syscall.ERROR_IO_PENDING {
		procClosesk.Call(uintptr(ns))
		return nil, l.opError(err)
	}
	waits := [2]syscall.Handle{ev, l.closeEv}
	r, _, _ := procWaitForMultipleObjects.Call(2, uintptr(unsafe.Pointer(&waits[0])), 0, syscall.INFINITE)
	if r == syscall.WAIT_OBJECT_0+1 { // Close
		syscall.CancelIoEx(l.h, ov)
		syscall.WaitForSingleObject(ev, syscall.INFINITE) // cancelled, or completed meanwhile
		procClosesk.Call(uintptr(ns))
		runtime.KeepAlive(buf)
		return nil, net.ErrClosed
	}
	ok, _, errno := procGetOverlappedResult.Call(uintptr(l.h), uintptr(unsafe.Pointer(ov)), uintptr(unsafe.Pointer(&n)), 0)
	if ok == 0 {
		procClosesk.Call(uintptr(ns))
		runtime.KeepAlive(buf)
		return nil, l.opError(errno)
	}
	// The two addresses point into buf.
	var lrsa, rrsa *syscall.RawSockaddrAny
	var llen, rlen int32
	syscall.GetAcceptExSockaddrs((*byte)(unsafe.Pointer(&buf[0])), 0, addrLen, addrLen, &lrsa, &llen, &rrsa, &rlen)
	laddr, raddr := rawSockaddrTCP(lrsa), rawSockaddrTCP(rrsa)
	runtime.KeepAlive(buf)
	// Gives the accepted socket the listener's properties, which shutdown (CloseWrite)
	// and the socket's other calls need.
	lh := l.h
	if err := syscall.Setsockopt(ns, syscall.SOL_SOCKET, syscall.SO_UPDATE_ACCEPT_CONTEXT,
		(*byte)(unsafe.Pointer(&lh)), int32(unsafe.Sizeof(lh))); err != nil {
		procClosesk.Call(uintptr(ns))
		return nil, l.opError(err)
	}
	// The *os.File gets a duplicate of the socket, which Winsock never sees (reads,
	// writes and deadlines are ReadFile and WriteFile on the same AFD file object), so
	// that os.File's CloseHandle leaves nothing behind (socketConn).
	var fh syscall.Handle
	if err := syscall.DuplicateHandle(currentProcess, ns, currentProcess, &fh, 0, false, syscall.DUPLICATE_SAME_ACCESS); err != nil {
		procClosesk.Call(uintptr(ns))
		return nil, l.opError(err)
	}
	c := &socketConn{File: os.NewFile(uintptr(fh), "workers-conn"), sock: &acceptedSocket{h: ns}, laddr: laddr, raddr: raddr}
	runtime.AddCleanup(c, (*acceptedSocket).close, c.sock) // Close not called
	return c, nil
}

// rawSockaddrTCP converts an address GetAcceptExSockaddrs found; it is nil if there was
// none, which gives an empty *net.TCPAddr.
func rawSockaddrTCP(rsa *syscall.RawSockaddrAny) net.Addr {
	if rsa == nil {
		return sockaddrTCP(nil)
	}
	sa, _ := rsa.Sockaddr()
	return sockaddrTCP(sa)
}

func (l *socketListener) opError(err error) error {
	return &net.OpError{Op: "accept", Net: "tcp", Addr: l.addr, Err: err}
}

// Close cancels a pending Accept, waits for it to return, and closes the socket.
func (l *socketListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	l.mu.Unlock()
	procSetEvent.Call(uintptr(l.closeEv))
	l.active.Wait()
	syscall.CloseHandle(l.closeEv)
	if r, _, errno := procClosesk.Call(uintptr(l.h)); r != 0 {
		return errno
	}
	return nil
}

func (l *socketListener) Addr() net.Addr { return l.addr }

// socketConn is an accepted connection: an *os.File on a duplicate of the socket, which
// Go serves through its I/O completion port because the socket is overlapped, and the
// socket itself for what goes through Winsock (shutdown, closesocket).
//
// Not the socket itself in the *os.File: os.File closes it with CloseHandle, which leaves
// Winsock's per-process record of the socket in place, and a socket that Winsock later
// takes in rather than creates (a DuplicateHandle or WSADuplicateSocket copy) on the same
// handle value inherits it: getsockname on a copy of an IPv6 listener then fails with
// WSAEFAULT, natively, every time the copy lands on the value of an IPv4 socket closed
// that way (TestConnCloseForgetsSocket; the listener tests also saw WSAEINVAL).
type socketConn struct {
	*os.File
	sock         *acceptedSocket
	laddr, raddr net.Addr
}

// acceptedSocket is the accepted socket's own handle, closed once with closesocket.
type acceptedSocket struct {
	mu     sync.Mutex
	h      syscall.Handle
	closed bool
}

func (s *acceptedSocket) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		procClosesk.Call(uintptr(s.h))
	}
}

func (c *socketConn) LocalAddr() net.Addr  { return c.laddr }
func (c *socketConn) RemoteAddr() net.Addr { return c.raddr }

// Close closes the connection: the *os.File's handle (once its I/O is done), and the
// socket with closesocket. The connection itself closes with the last of the two.
func (c *socketConn) Close() error {
	err := c.File.Close()
	c.sock.close()
	return err
}

// CloseWrite shuts down the sending side, as *net.TCPConn's does.
func (c *socketConn) CloseWrite() error {
	c.sock.mu.Lock()
	defer c.sock.mu.Unlock()
	if c.sock.closed {
		return net.ErrClosed
	}
	return syscall.Shutdown(c.sock.h, syscall.SHUT_WR)
}

func sockaddrTCP(sa syscall.Sockaddr) net.Addr {
	switch sa := sa.(type) {
	case *syscall.SockaddrInet4:
		return &net.TCPAddr{IP: net.IP(append([]byte(nil), sa.Addr[:]...)), Port: sa.Port}
	case *syscall.SockaddrInet6:
		a := &net.TCPAddr{IP: net.IP(append([]byte(nil), sa.Addr[:]...)), Port: sa.Port}
		if sa.ZoneId != 0 {
			a.Zone = strconv.FormatUint(uint64(sa.ZoneId), 10)
		}
		return a
	}
	return &net.TCPAddr{}
}

// listenerFile returns an inheritable duplicate of l's socket, for the workers.
func listenerFile(l net.Listener) (*os.File, error) {
	sc, ok := l.(syscall.Conn)
	if !ok {
		return nil, fmt.Errorf("workers: Spawn: %T has no file descriptor to pass on", l)
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return nil, err
	}
	var dup syscall.Handle
	cerr := rc.Control(func(fd uintptr) {
		err = syscall.DuplicateHandle(currentProcess, syscall.Handle(fd), currentProcess, &dup, 0, true, syscall.DUPLICATE_SAME_ACCESS)
	})
	if cerr != nil {
		return nil, cerr
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(dup), "workers-listener"), nil
}

// passFiles passes the listener and the stop pipe's read end to cmd as inherited
// handles; after is to be called once the worker has started, or failed to.
func passFiles(cmd *exec.Cmd, lf, stop *os.File) (after func(), err error) {
	var rh syscall.Handle
	if err := syscall.DuplicateHandle(currentProcess, syscall.Handle(stop.Fd()), currentProcess, &rh, 0, true, syscall.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, err
	}
	stop.Close()
	lh := syscall.Handle(lf.Fd())
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{lh, rh}}
	cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%d,%d", handlesEnv, lh, rh))
	return func() { syscall.CloseHandle(rh) }, nil // the worker has its own
}

// stop asks the worker p to stop: the stop byte. The pipe stays open, for a force.
func (s *stopper) stop(p *os.Process) { s.send(p, stopByte) }

// force asks the worker p to stop at once: the force byte.
func (s *stopper) force(p *os.Process) { s.send(p, forceByte) }

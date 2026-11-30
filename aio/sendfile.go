package aio

import (
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// loop.sendfile on a GoEventLoop transport (goaio.py GoEventLoop._sendfile_native): the
// connection's writer sends the file, after what Python queued before it, with Go's
// net package: sendfile(2) on Linux and the BSDs, TransmitFile on Windows (where the
// edition allows it unlimited; else, and under TLS, a copy through a buffer).

// sendFile is a file for ac's writer to send. Python writes nothing to the connection
// while it is pending (goaio.py raises, as asyncio's transports do), so what is queued
// when it is set all goes first, and nothing queued after it does.
type sendFile struct {
	f         *os.File
	count     int64 // 0: to the end of the file
	token     int64
	started   bool // the writer is sending it (under ac.mu)
	cancelled bool // sendfile_cancel set a write deadline under the send (under ac.mu)
}

// done closes sf's file and reports n bytes sent and err to Python (evSent).
func (sf *sendFile) done(l *aioLoop, n int64, err error) {
	sf.f.Close()
	c := completion{token: sf.token, kind: evSent, n: n}
	if err != nil {
		errno, msg := errnoOf(err)
		c.val, c.msg = errno, msg
	}
	l.post(c)
}

// sendFile sends sf, on the writer, from the file's position (which it moves past what
// it sent: Python's file shares it, a duplicate), and reports it. A failure of the
// connection is returned too, for the writer to end it as a failed write does; a cancel
// (sendfile_cancel) is no failure: what was sent is reported, and the connection goes on.
func (ac *aioConn) sendFile(sf *sendFile) error {
	var r io.Reader = sf.f
	if sf.count > 0 {
		r = &io.LimitedReader{R: sf.f, N: sf.count}
	}
	n, err := io.Copy(ac.c, r) // a *net.TCPConn's ReadFrom: sendfile(2), TransmitFile
	ac.mu.Lock()
	ac.file = nil
	cancelled := sf.cancelled
	ac.mu.Unlock()
	if cancelled {
		ac.c.SetWriteDeadline(time.Time{}) // after sendfile_cancel's, under ac.mu then
		if errors.Is(err, os.ErrDeadlineExceeded) {
			err = nil
		}
	}
	sf.done(ac.loop, n, err)
	return err
}

func sendfileModule(def func(string, fn), connOf func(*py.Object) *aioConn) {
	// sendfile(conn, token, fd, count) -> None or a failure: the writer sends count bytes
	// (0: all) of the open file fd from its position, once what is queued is sent. fd is
	// a duplicate that Go now owns (a handle on Windows), closed when the send ends.
	// evSent to token follows, with the bytes sent and None or (errno, message).
	def("sendfile", func(a []*py.Object) any {
		f := os.NewFile(uintptr(intArg(a, 2)), "sendfile")
		ac := connOf(a[0])
		if ac == nil { // closed or aborted
			f.Close()
			return oserror(net.ErrClosed)
		}
		sf := &sendFile{f: f, count: intArg(a, 3), token: intArg(a, 1)}
		ac.mu.Lock()
		pending, finished := ac.file != nil, ac.finished
		if !pending && !finished {
			ac.file = sf
		}
		ac.mu.Unlock()
		switch {
		case pending: // goaio.py sends one file at a time
			f.Close()
			panic("goaio: a sendfile is already pending")
		case finished: // the writer exited (a failed write): nobody would send it
			f.Close()
			return oserror(net.ErrClosed)
		}
		kick(ac.wake)
		return nil
	})
	// sendfile_cancel(conn): a cancelled loop.sendfile. A file not yet started is dropped
	// (evSent: 0 bytes); one being sent is interrupted with a write deadline, which its
	// send then clears, and evSent reports what went.
	def("sendfile_cancel", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac == nil {
			return nil
		}
		ac.mu.Lock()
		sf := ac.file
		switch {
		case sf == nil:
		case !sf.started:
			ac.file = nil
		default:
			sf.cancelled = true
			ac.c.SetWriteDeadline(time.Now())
			sf = nil
		}
		ac.mu.Unlock()
		if sf != nil {
			sf.done(ac.loop, 0, nil)
		}
		return nil
	})
}

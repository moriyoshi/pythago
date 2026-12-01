package aio

import (
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// loop.sendfile on a GoEventLoop transport (goaio.py GoEventLoop._sendfile_native): the
// connection's writer sends the file, after what Python queued before it, as the
// platform's stock asyncio loop does: on Unix sendfile(2) at explicit offsets, as the
// unix selector loop's os.sendfile (sendfile_unix.go: the file's position is Python's
// to set); on Windows from the position, as the proactor's, with Go's net package's
// TransmitFile where the edition allows it unlimited (server editions; else a copy
// through a buffer), or always through a buffer when Python asks (buffered:
// GoEventLoop.set_sendfile_buffered), since a cancel of TransmitFile aborts the
// connection (sendfile_windows.go).

// sendFile is a file for ac's writer to send, after what is queued when it is set. On a
// TCP connection (natively) Python writes nothing more while it is pending (goaio.py
// raises, as asyncio's transports do). Under TLS (asyncio's fallback, done in Go: copy)
// Python may write, and that goes after the file.
type sendFile struct {
	f         *os.File
	offset    int64
	count     int64 // 0: to the end of the file
	token     int64
	afterEOF  bool // queued after write_eof: the end of stream goes first
	started   bool // the writer is sending it (under ac.mu)
	cancelled bool // sendfile_cancel set a write deadline under the send (under ac.mu)
	copy      bool // TLS: copied in blocks (copyFile), a cancel between them
	buffered  bool // Windows: never TransmitFile (sendFileData); nothing on Unix
	sent      atomic.Int64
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

// sendFile sends sf, on the writer (sendFileData, per platform, or copyFile), and
// reports what was sent and how it failed. A failure of sendFileData leaves the
// connection to the next write, as a failed os.sendfile leaves asyncio's transport: it
// may be the file's (sendfile(2) refuses it), and Python may fall back to writing it. A
// failed write of copyFile ends the connection (it returns true), as a failed write does.
// A cancel (sendfile_cancel) is no failure.
func (ac *aioConn) sendFile(sf *sendFile) (failed bool) {
	var n int64
	var err error
	if sf.copy {
		n, err, failed = ac.copyFile(sf)
	} else {
		n, err = ac.sendFileData(sf)
	}
	ac.mu.Lock()
	ac.file = nil
	cancelled := sf.cancelled
	ac.mu.Unlock()
	if cancelled && !sf.copy {
		ac.c.SetWriteDeadline(time.Time{}) // after sendfile_cancel's, under ac.mu then
		if errors.Is(err, os.ErrDeadlineExceeded) {
			err = nil
		}
	}
	sf.done(ac.loop, n, err)
	if failed && !ac.aborted.Load() {
		errno, msg := errnoOf(err)
		ac.loop.post(completion{token: ac.token.Load(), kind: evError, n: errno, msg: msg})
	}
	return failed
}

// copyBlock is copyFile's block: asyncio's fallback reads 16 KiB at a time into the
// executor; a TLS record is 16 KiB.
const copyBlock = 256 << 10

// copyFile copies sf in blocks (ReadAt: the file's position is Python's), with Go's TLS:
// what asyncio's fallback does with executor reads and transport writes. A cancel takes
// effect between blocks: a write deadline would leave a tls.Conn failing every write
// after it. A block counts once its write is done (sf.sent, which sendfile_cancel
// reports), as asyncio's fallback counts one once its drain is: the block being written
// at a cancel still goes, uncounted, as the one asyncio's was draining does. failed is a
// failed write, which ends the connection.
func (ac *aioConn) copyFile(sf *sendFile) (n int64, err error, failed bool) {
	buf := make([]byte, copyBlock)
	for sf.count == 0 || n < sf.count {
		ac.mu.Lock()
		stop := sf.cancelled
		ac.mu.Unlock()
		if stop {
			return n, nil, false
		}
		want := int64(len(buf))
		if sf.count > 0 {
			want = min(want, sf.count-n)
		}
		r, rerr := sf.f.ReadAt(buf[:want], sf.offset+n)
		if r > 0 {
			w, werr := ac.c.Write(buf[:r])
			n += int64(w)
			sf.sent.Store(n)
			if werr != nil {
				return n, werr, true
			}
		}
		if rerr == io.EOF {
			return n, nil, false
		}
		if rerr != nil {
			return n, rerr, false
		}
	}
	return n, nil, false
}

func sendfileModule(def func(string, fn), connOf func(*py.Object) *aioConn) {
	// sendfile(conn, token, fd, offset, count, copy, buffered) -> None or a failure: the
	// writer sends count bytes (0: all) of the open file fd from offset, once what is
	// queued is sent: copied in blocks with copy (TLS), else natively, which on Windows
	// with buffered is a copy through a buffer, never TransmitFile.
	// fd is a duplicate that Go now owns (a handle on Windows), closed when the send ends.
	// evSent to token follows, with the bytes sent and None or (errno, message).
	def("sendfile", func(a []*py.Object) any {
		f := os.NewFile(uintptr(intArg(a, 2)), "sendfile")
		ac := connOf(a[0])
		if ac == nil { // closed or aborted
			f.Close()
			return oserror(net.ErrClosed)
		}
		sf := &sendFile{f: f, offset: intArg(a, 3), count: intArg(a, 4), token: intArg(a, 1),
			copy: intArg(a, 5) != 0, buffered: intArg(a, 6) != 0}
		ac.mu.Lock()
		pending, finished := ac.file != nil, ac.finished
		if !pending && !finished {
			sf.afterEOF = ac.eofWanted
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
	// sendfile_cancel(conn) -> int: a cancelled loop.sendfile. A file not yet started is
	// dropped (evSent: 0 bytes); one being sent is interrupted with a write deadline,
	// which its send then clears, or, copied (TLS), stops after the block being written;
	// evSent reports what went. It returns what a copy had sent by then (0 natively).
	def("sendfile_cancel", func(a []*py.Object) any {
		ac := connOf(a[0])
		if ac == nil {
			return 0
		}
		ac.mu.Lock()
		sf := ac.file
		var sent int64
		switch {
		case sf == nil:
		case !sf.started:
			ac.file = nil
		default:
			sf.cancelled = true
			if sf.copy {
				sent = sf.sent.Load()
			} else {
				ac.c.SetWriteDeadline(time.Now())
			}
			sf = nil
		}
		ac.mu.Unlock()
		if sf != nil {
			sf.done(ac.loop, 0, nil)
		}
		return sent
	})
}

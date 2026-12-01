//go:build !windows

package aio

import "syscall"

// maxSendfileChunk bounds one sendfile(2) call (Linux sends at most 0x7ffff000 anyway).
const maxSendfileChunk = 1 << 30

// sendFileData sends sf as the unix selector loop's _sock_sendfile_native_impl does:
// sendfile(2) from explicit offsets, so the file's position is left alone (Python sets
// it after: a cancelled send leaves it where it was, as on asyncio's loop), waiting for
// room on EAGAIN, until the count is sent or the file ends. A failure stops it with what
// was sent before: Python raises SendfileNotAvailableError for one before any byte.
// sf.buffered changes nothing here: a cancel (the write deadline) ends a sendfile(2)
// wait and leaves the connection usable.
func (ac *aioConn) sendFileData(sf *sendFile) (int64, error) {
	if ac.rc == nil { // not a socket of Go's net package: goaio.py sends to TCP only
		return 0, syscall.ENOTSUP
	}
	src := int(sf.f.Fd())
	var sent int64
	var failed error
	err := ac.rc.Write(func(fd uintptr) bool {
		for {
			n := maxSendfileChunk
			if sf.count > 0 {
				left := sf.count - sent
				if left <= 0 {
					return true
				}
				n = int(min(left, int64(n)))
			}
			off := sf.offset + sent
			w, e := syscall.Sendfile(int(fd), src, &off, n)
			if w > 0 { // the BSDs report what went with EAGAIN
				sent += int64(w)
			}
			switch {
			case e == syscall.EINTR:
			case e == syscall.EAGAIN:
				return false // wait for room (or the write deadline of a cancel)
			case e != nil:
				failed = e
				return true
			case w == 0: // the end of the file
				return true
			}
		}
	})
	if failed != nil {
		return sent, failed
	}
	return sent, err
}

package aio

import "io"

// sendFileData sends sf as asyncio's proactor does: from offset, through the file's
// position (Python sets it after), until the count is sent or the file ends. By default
// with Go's net package (a *net.TCPConn's ReadFrom): TransmitFile where the edition allows
// it unlimited (server editions: product type not VER_NT_WORKSTATION), else a copy
// through a buffer. A cancel (sendfile_cancel's write deadline, CancelIoEx) of a
// TransmitFile aborts the connection (WSAECONNABORTED), as the proactor's cancel does,
// while one of a send leaves it usable; with sf.buffered (GoEventLoop.set_sendfile_buffered)
// it is always a copy through a buffer, so a cancel leaves the connection usable on every
// edition, at the cost of TransmitFile's zero copy.
func (ac *aioConn) sendFileData(sf *sendFile) (int64, error) {
	if _, err := sf.f.Seek(sf.offset, io.SeekStart); err != nil {
		return 0, err
	}
	var r io.Reader = sf.f
	if sf.count > 0 {
		r = &io.LimitedReader{R: sf.f, N: sf.count}
	}
	if !sf.buffered {
		return io.Copy(ac.c, r) // a *net.TCPConn's ReadFrom
	}
	// Neither end's ReadFrom or WriteTo: ReadFrom would be TransmitFile.
	return io.CopyBuffer(struct{ io.Writer }{ac.c}, struct{ io.Reader }{r}, make([]byte, copyBlock))
}

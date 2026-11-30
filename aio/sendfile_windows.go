package aio

import "io"

// sendFileData sends sf as asyncio's proactor does: from offset, through the file's
// position (TransmitFile, which Go's net package uses for an *os.File, reads from it;
// Python sets it after), until the count is sent or the file ends.
func (ac *aioConn) sendFileData(sf *sendFile) (int64, error) {
	if _, err := sf.f.Seek(sf.offset, io.SeekStart); err != nil {
		return 0, err
	}
	var r io.Reader = sf.f
	if sf.count > 0 {
		r = &io.LimitedReader{R: sf.f, N: sf.count}
	}
	return io.Copy(ac.c, r) // a *net.TCPConn's ReadFrom: TransmitFile
}

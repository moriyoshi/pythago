package py_test

import (
	"os"
	"syscall"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// On Windows a Windows error code becomes OSError's winerror, from which Python derives
// errno and the subclass, as for its own calls: Winsock codes included.
func TestOSErrorWinerror(t *testing.T) {
	const wsaeconnrefused = syscall.Errno(10061)
	do(t, func() error {
		for _, c := range []struct {
			err  error
			want string
		}{
			{&os.PathError{Op: "open", Path: `C:\x`, Err: syscall.ERROR_ACCESS_DENIED}, `('PermissionError', 13, 5, 'C:\\x')`},
			{&os.PathError{Op: "open", Path: `C:\x`, Err: syscall.ERROR_PATH_NOT_FOUND}, `('FileNotFoundError', 2, 3, 'C:\\x')`},
			{os.NewSyscallError("connectex", wsaeconnrefused), `('ConnectionRefusedError', 10061, 10061, None)`},
		} {
			pe := pyErr(t, py.OSError(c.err))
			e := pe.Exception()
			setMain(t, "e", e)
			e.Close()
			if got := evalRepr(t, "(type(e).__name__, e.errno, e.winerror, e.filename)"); got != c.want {
				t.Errorf("%v: %s, want %s", c.err, got, c.want)
			}
			if s := evalRepr(t, "str(e).startswith('[WinError %d] ' % e.winerror) and not str(e).endswith('.')"); s != "True" {
				t.Errorf("%v: str %s", c.err, evalRepr(t, "str(e)"))
			}
		}
		return nil
	})
}

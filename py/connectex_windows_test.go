package py_test

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// connectExEnv makes this binary run connectExProbe instead of the tests: "load" or
// "dial".
const connectExEnv = "PYTHAGO_TEST_CONNECTEX"

func init() {
	if mode := os.Getenv(connectExEnv); mode != "" {
		os.Exit(connectExProbe(mode))
	}
}

// connectExSrc runs in connectExProbe's interpreter. probe() first takes in one
// DuplicateHandle copy of a Go listener with socket.socket(fileno=...), which is where
// Winsock first sees it, before any ConnectEx use, when no record can exist: if that
// fails, taking a copy in does not work here at all (Wine: WSAENOTSOCK) and probe()
// returns "skip". Then Go makes the process's first ConnectEx use and 8 more copies, held
// at once, so that the first one lands on the handle value LoadConnectEx's socket had;
// probe() takes each in and returns how many of them getsockname fails on (or the
// constructor).
const connectExSrc = `
import socket, _connectex

def name(h):
    s = socket.socket(fileno=h)
    try:
        s.getsockname()
    finally:
        s.close()

def probe():
    try:
        name(_connectex.listen())
    except OSError as e:
        return 'skip: a copy taken in before any ConnectEx use fails: %r' % (e,)
    failed, first = 0, None
    for h in _connectex.copies():
        try:
            name(h)
        except OSError as e:
            failed += 1
            first = first or repr(e)
    return 'failed %d %s' % (failed, first)
`

// connectExProbe initializes Python and runs probe(). _connectex.listen opens an IPv6
// listener and returns a copy of it; _connectex.copies makes the process's first
// ConnectEx use, by mode: "load" is syscall.LoadConnectEx itself, "dial" a net.Dial to
// the listener with keep-alive off (with it on, net's first keep-alive setup opens and
// closes a socket of its own on the freed value, which happens to clear the record), and
// returns 8 copies. It prints probe()'s result.
func connectExProbe(mode string) int {
	var l net.Listener
	var lh syscall.Handle
	self, _ := syscall.GetCurrentProcess()
	copyListener := func() (int64, error) {
		var h syscall.Handle
		err := syscall.DuplicateHandle(self, lh, self, &h, 0, false, syscall.DUPLICATE_SAME_ACCESS)
		return int64(h), err
	}
	if err := py.Init(py.Config{Modules: map[string]map[string]any{
		"_connectex": {
			"listen": py.Func(func([]*py.Object, py.Kwargs) (any, error) {
				var err error
				if l, err = net.Listen("tcp", "[::1]:0"); err != nil {
					return nil, err
				}
				rc, err := l.(syscall.Conn).SyscallConn()
				if err != nil {
					return nil, err
				}
				rc.Control(func(fd uintptr) { lh = syscall.Handle(fd) })
				return copyListener()
			}),
			"copies": py.Func(func([]*py.Object, py.Kwargs) (any, error) {
				if mode == "dial" {
					d := net.Dialer{KeepAlive: -1}
					c, err := d.Dial("tcp", l.Addr().String())
					if err != nil {
						return nil, err
					}
					defer c.Close()
				} else if err := syscall.LoadConnectEx(); err != nil {
					return nil, err
				}
				var hs []int64
				for range 8 {
					h, err := copyListener()
					if err != nil {
						return nil, err
					}
					hs = append(hs, h)
				}
				return hs, nil
			}),
		},
	}}); err != nil {
		fmt.Println("Init:", err)
		return 1
	}
	var got string
	err := py.Do(func() error {
		if err := py.Exec(connectExSrc); err != nil {
			return err
		}
		o, err := py.Eval("probe()")
		if err != nil {
			return err
		}
		defer o.Close()
		got, err = o.GoString()
		return err
	})
	if err != nil {
		fmt.Println("probe:", err)
		return 1
	}
	fmt.Println(got)
	return 0
}

// TestInitClearsConnectExRecord: after Init, the process's first ConnectEx use (Go's
// syscall.LoadConnectEx, which closes its probe socket with CloseHandle and so leaves
// Winsock's record of it; internal/connectex) leaves nothing that a socket Python takes
// in inherits. In a fresh process for each mode, since LoadConnectEx and Init run once
// per process.
func TestInitClearsConnectExRecord(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"load", "dial"} {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), connectExEnv+"="+mode)
		out, err := cmd.CombinedOutput()
		got := strings.TrimSpace(string(out))
		if err != nil {
			t.Fatalf("%s probe: %v\n%s", mode, err, got)
		}
		if strings.HasPrefix(got, "skip:") {
			t.Skip(got)
		}
		if !strings.HasPrefix(got, "failed 0 ") {
			t.Errorf("%s: %s; want no copy that Python takes in failing", mode, got)
		}
	}
}

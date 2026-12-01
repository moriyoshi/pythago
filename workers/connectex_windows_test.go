package workers_test

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/moriyoshi/pythago/internal/connectex"
	"github.com/moriyoshi/pythago/workers"
)

// connectExEnv makes this binary run connectExProbe instead of the tests: "plain",
// "cleared" or "inherited".
const connectExEnv = "WORKERS_TEST_CONNECTEX"

func init() {
	if mode := os.Getenv(connectExEnv); mode != "" {
		connectExProbe(mode)
	}
	// Before any test dials (TestSpawn, the listener tests), so that the copies
	// testSocketListener makes cannot take LoadConnectEx's record (internal/connectex).
	// The workers this binary starts run it again in InheritedListener, which does nothing
	// the second time.
	if err := connectex.Clear(); err != nil {
		fmt.Println("connectex.Clear:", err)
		os.Exit(1)
	}
}

// connectExProbe opens an IPv6 listener, then runs, by mode:
//   - "plain": syscall.LoadConnectEx, as the first net.Dial does;
//   - "cleared": connectex.Clear, then LoadConnectEx (which does nothing then);
//   - "inherited": InheritedListener, as a worker does, on a duplicate of the listener
//     and a pipe passed as Spawn passes them, then LoadConnectEx;
//
// then copies the listener as testSocketListener does: a copy made right after
// LoadConnectEx takes the handle value its socket had. It prints how many of 8 copies
// getsockname failed on, and exits.
func connectExProbe(mode string) {
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		fmt.Println("skip:", err)
		os.Exit(0)
	}
	rc, err := l.(syscall.Conn).SyscallConn()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	var h syscall.Handle
	rc.Control(func(fd uintptr) { h = syscall.Handle(fd) })
	switch mode {
	case "cleared":
		err = connectex.Clear()
	case "inherited":
		err = inheritListener(h)
	}
	if err == nil {
		err = syscall.LoadConnectEx()
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	failed, first := workers.CopyAndName(h, 8)
	fmt.Printf("failed %d %v\n", failed, first)
	l.Close()
	os.Exit(0)
}

// inheritListener makes this process a worker of itself: it passes a duplicate of h and
// the read end of a pipe in the environment, as Spawn does, and takes them with
// InheritedListener.
func inheritListener(h syscall.Handle) error {
	self, _ := syscall.GetCurrentProcess()
	var lh syscall.Handle
	if err := syscall.DuplicateHandle(self, h, self, &lh, 0, false, syscall.DUPLICATE_SAME_ACCESS); err != nil {
		return err
	}
	r, _, err := os.Pipe()
	if err != nil {
		return err
	}
	os.Setenv("PYTHAGO_WORKER", "0")
	os.Setenv("PYTHAGO_WORKER_HANDLES", fmt.Sprintf("%d,%d", lh, r.Fd()))
	il, err := workers.InheritedListener()
	if err == nil && il == nil {
		err = fmt.Errorf("InheritedListener took no listener")
	}
	return err
}

// TestConnectExRecordCleared: right after syscall.LoadConnectEx, a copy of a listener
// that lands on the handle value of its probe socket fails getsockname (the record that
// LoadConnectEx's CloseHandle leaves); after connectex.Clear none does, and none after a
// worker's InheritedListener, which runs it. In a fresh process each, since LoadConnectEx
// runs once per process.
func TestConnectExRecordCleared(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	probe := func(mode string) string {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), connectExEnv+"="+mode)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s probe: %v\n%s", mode, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	plain := probe("plain")
	if strings.HasPrefix(plain, "skip:") {
		t.Skip(plain)
	}
	if strings.HasPrefix(plain, "failed 0 ") {
		t.Skipf("LoadConnectEx left no record that a copy could take (%s): Go may close its socket with closesocket now, and internal/connectex can go", plain)
	}
	t.Logf("after LoadConnectEx alone: %s", plain)
	if got := probe("cleared"); !strings.HasPrefix(got, "failed 0 ") {
		t.Errorf("after connectex.Clear: %s; want no copy failing getsockname", got)
	}
	if got := probe("inherited"); !strings.HasPrefix(got, "failed 0 ") {
		t.Errorf("after InheritedListener: %s; want no copy failing getsockname", got)
	}
}

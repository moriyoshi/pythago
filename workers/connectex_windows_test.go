package workers_test

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/moriyoshi/pythago/workers"
)

// connectExEnv makes this binary run connectExProbe instead of the tests: "plain" or
// "cleared".
const connectExEnv = "WORKERS_TEST_CONNECTEX"

func init() {
	if mode := os.Getenv(connectExEnv); mode != "" {
		connectExProbe(mode)
	}
	// Before any test dials (TestSpawn, the listener tests): see ClearConnectExRecord.
	if err := workers.ClearConnectExRecord(); err != nil {
		fmt.Println("ClearConnectExRecord:", err)
		os.Exit(1)
	}
}

// connectExProbe opens an IPv6 listener, then runs syscall.LoadConnectEx ("plain") or
// ClearConnectExRecord ("cleared"), then copies the listener as testSocketListener does:
// a copy made right after LoadConnectEx takes the handle value its socket had. It prints
// how many of 8 copies getsockname failed on, and exits.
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
	if mode == "cleared" {
		err = workers.ClearConnectExRecord()
	} else {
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

// TestConnectExRecordCleared: right after syscall.LoadConnectEx, a copy of a listener
// that lands on the handle value of its probe socket fails getsockname (the record that
// LoadConnectEx's CloseHandle leaves); after ClearConnectExRecord none does. In a fresh
// process each, since LoadConnectEx runs once per process.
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
		t.Skipf("LoadConnectEx left no record that a copy could take (%s): Go may close its socket with closesocket now, and ClearConnectExRecord can go", plain)
	}
	t.Logf("after LoadConnectEx alone: %s", plain)
	if got := probe("cleared"); !strings.HasPrefix(got, "failed 0 ") {
		t.Errorf("after ClearConnectExRecord: %s; want no copy failing getsockname", got)
	}
}

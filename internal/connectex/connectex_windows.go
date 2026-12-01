package connectex

import (
	"sync"
	"syscall"
)

// sockets is how many sockets Clear opens and closes after LoadConnectEx: enough to reach
// the probe socket's value even if a few other handles were freed after it.
const sockets = 16

// Clear clears the record LoadConnectEx leaves (see the package documentation). It does
// the work once per process, the first time it is called, and returns that call's error
// every time.
//
// An error means that Winsock could not start (WSAStartup), that LoadConnectEx failed,
// or that no socket could be created; in each case no record was left to clear, or none
// can be. Callers that only want the mitigation ignore it: whatever made Clear fail makes
// the program's own socket use fail as well.
func Clear() error { return clearOnce() }

var clearOnce = sync.OnceValue(run)

func run() error {
	// WSAStartup first: LoadConnectEx keeps its first error for good, and without it that
	// would be WSANOTINITIALISED, which every later net.Dial would then return. Package
	// net calls it at init; package py does not import net. Never matched by WSACleanup,
	// as net's is not.
	var d syscall.WSAData
	if err := syscall.WSAStartup(0x202, &d); err != nil {
		return err
	}
	if err := syscall.LoadConnectEx(); err != nil {
		return err
	}
	var ss [sockets]syscall.Handle
	n := 0
	var err error
	for ; n < len(ss); n++ {
		if ss[n], err = syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP); err != nil {
			break
		}
	}
	for _, s := range ss[:n] {
		syscall.Closesocket(s)
	}
	if n == 0 {
		return err
	}
	return nil
}

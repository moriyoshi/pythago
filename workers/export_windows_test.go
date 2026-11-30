package workers

import "syscall"

// ClearConnectExRecord works around syscall.LoadConnectEx, which closes the IPv4 socket it
// opens to look up ConnectEx with CloseHandle, not closesocket (Go 1.26.11 to 1.27.4): Winsock
// keeps its record of that socket, and a socket that Winsock later takes in rather than
// creates (a DuplicateHandle or WSADuplicateSocket copy, as testSocketListener makes) on
// the same handle value inherits it, so that getsockname fails with WSAEFAULT or
// WSAEINVAL. It runs LoadConnectEx now, then opens and closes a few sockets: a new socket
// takes the most recently freed handle values first, and creating one replaces Winsock's
// record of its value. WSAStartup first: LoadConnectEx keeps its first error for good.
func ClearConnectExRecord() error {
	var d syscall.WSAData
	if err := syscall.WSAStartup(0x202, &d); err != nil {
		return err
	}
	if err := syscall.LoadConnectEx(); err != nil {
		return err
	}
	var ss []syscall.Handle
	for range 16 {
		s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
		if err != nil {
			break
		}
		ss = append(ss, s)
	}
	for _, s := range ss {
		procClosesk.Call(uintptr(s))
	}
	return nil
}

// CopyAndName makes n DuplicateHandle copies of the socket h and returns how many of
// them getsockname fails on, and the first error.
func CopyAndName(h syscall.Handle, n int) (int, error) {
	failed := 0
	var first error
	var copies []syscall.Handle
	for range n {
		var d syscall.Handle
		if err := syscall.DuplicateHandle(currentProcess, h, currentProcess, &d, 0, false, syscall.DUPLICATE_SAME_ACCESS); err != nil {
			return failed, err
		}
		copies = append(copies, d)
		if _, err := syscall.Getsockname(d); err != nil {
			failed++
			if first == nil {
				first = err
			}
		}
	}
	for _, d := range copies {
		procClosesk.Call(uintptr(d))
	}
	return failed, first
}

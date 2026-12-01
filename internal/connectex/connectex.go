// Package connectex clears, on Windows, the stale Winsock record that Go's
// syscall.LoadConnectEx leaves behind (Go 1.26.11 to 1.27.4), once per process, for
// package py (Init and Main) and package workers (a worker's InheritedListener), neither
// of which imports the other.
//
// LoadConnectEx runs once per process, at the first ConnectEx use (the first TCP
// net.Dial). It opens an IPv4 socket to look up ConnectEx and closes it with CloseHandle,
// not closesocket, so ws2_32 keeps its per-handle-value record of that socket (IPv4,
// stream, unbound). A socket that Winsock later takes in rather than creates (a
// DuplicateHandle copy, or a handle passed to Python's socket.socket(fileno=...)) and
// that lands on the same handle value inherits that record: getsockname on it fails with
// WSAEFAULT or WSAEINVAL. A socket Winsock creates on that value replaces the record, and
// closesocket removes it. So does, by chance, a default net.Dial when it is the process's
// first keep-alive setup: net's probe for the keep-alive options opens and closes a socket
// on the value LoadConnectEx just freed. The record outlives a first dial with keep-alive
// off, one that fails, and one after net already set keep-alive up (an accepted
// connection, as every server's).
//
// Clear runs LoadConnectEx itself, so that the probe socket is opened and closed inside
// Clear, then opens a few sockets and closes them with closesocket: Windows hands out the
// most recently freed handle values first, so they take the probe's value, and creating
// them replaces the record. It works when it runs before the process's first ConnectEx
// use. After that, LoadConnectEx does nothing, and the sockets reach the record only if
// its value is still free and among the most recently freed: often it is not, and a
// record held under another open object (an event, a timer, a file) comes back when that
// object closes. Removing a record whose value is not known cannot be done safely:
// closesocket on a guessed value would close whatever object holds it now.
//
// Go fixed LoadConnectEx upstream in commit 00be0f2640a1 (CL 828685, "internal/syscall,
// internal/poll: use closesocket to close temporary sockets"), which no release up to Go
// 1.27.4 contains. This package can go once the minimum Go contains it; workers'
// TestConnectExRecordCleared skips once LoadConnectEx leaves no record.
package connectex

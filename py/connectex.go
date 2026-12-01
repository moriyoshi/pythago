package py

import "github.com/moriyoshi/pythago/internal/connectex"

// clearConnectExRecord runs, on Windows, the process-wide clear of the Winsock record
// that Go's syscall.LoadConnectEx leaves (internal/connectex; nothing elsewhere), so that
// a socket handle that Winsock later takes in, such as one passed to Python's
// socket.socket(fileno=...), cannot inherit it. Init and Main call it before anything
// they do: it helps only before the process's first ConnectEx use (its first TCP
// net.Dial), and Go code that dials, such as GoEventLoop's connections, mostly runs
// after Init.
//
// Its error is not Init's: it means that Winsock could not start, or no socket could be
// created, so that there is no record to clear and the program's own socket use fails on
// its own.
func clearConnectExRecord() { _ = connectex.Clear() }

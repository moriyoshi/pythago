//go:build !windows

package py

import (
	"os"
	"unsafe"

	"github.com/ebitengine/purego"
)

// mainthunk is the address of pythago_mainthunk (mainfork_$GOARCH.s).
var mainthunk uintptr

// mainFrame is Py_RunMain's call for mainthunk: fn is Py_RunMain, args[0] getpid,
// args[1] the pid of the process that called Main, args[2] exit; ret is Py_RunMain's
// status. It is not on the goroutine's stack, which Go callbacks during the call can move,
// so the thunk reads it after the call.
var mainFrame cframe

// runMain runs Py_RunMain (the command line, then finalization) and returns its exit
// status.
//
// A child the command line forks (os.fork) and that does not end with os._exit returns
// from Py_RunMain too, once it has finalized, as stock python's does into exit. But it has
// only the thread that forked, and Go cannot run there: back in Go, Main would hand its
// status to the main goroutine, which waits for an M that only the parent's template
// thread could start, and the child would sleep forever. So mainthunk calls getpid after
// Py_RunMain and, in a forked child, calls exit with the status itself, never returning
// into Go.
func runMain() int {
	getpid, err := purego.Dlsym(purego.RTLD_DEFAULT, "getpid")
	if err != nil {
		return int(int32(call0(cRunMain)))
	}
	exit, err := purego.Dlsym(purego.RTLD_DEFAULT, "exit")
	if err != nil {
		return int(int32(call0(cRunMain)))
	}
	mainFrame = cframe{fn: cRunMain, args: [maxCArgs]uintptr{getpid, uintptr(os.Getpid()), exit}}
	runtimeCgocall(mainthunk, unsafe.Pointer(&mainFrame))
	return int(int32(mainFrame.ret))
}

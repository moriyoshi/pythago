package workers_test

import "syscall"

// alive reports whether process pid has not finished exiting: whether its process
// object is not signaled yet. Not its exit code: TerminateProcess sets that at once,
// before Windows has closed the process's handles, and until then a worker's pending
// AcceptEx can still take a connection from the shared queue, which its exit then resets
// (TestSpawn). The object is signaled once the handles are closed.
func alive(pid int) bool {
	const queryLimited = 0x1000
	h, err := syscall.OpenProcess(queryLimited|syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	r, err := syscall.WaitForSingleObject(h, 0)
	return err == nil && r == syscall.WAIT_TIMEOUT
}

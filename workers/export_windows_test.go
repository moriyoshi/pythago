package workers

import "syscall"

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

package py

// runMain runs Py_RunMain (the command line, then finalization) and returns its exit
// status. Windows has no fork: see mainfork.go.
func runMain() int {
	return int(int32(call0(cRunMain)))
}

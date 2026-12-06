// Package consoletest lets Windows tests type a Ctrl+C into the console of a process
// they started, as a user at that console would: the process gets a console of its own
// (Attr, hidden), and CtrlC sends CTRL_C_EVENT to every process attached to it, from a
// helper process (the test binary itself, re-run: a process that imports this package
// sends the event and exits when helperEnv is set). Kill stops the process and every
// process it started, through a job object.
//
// It is for the tests of internal/tools/asgiserve and internal/tools/wsgiserve; workers
// has the same technique in its own tests (workers/console_windows_test.go). Everything
// is Windows only.
package consoletest

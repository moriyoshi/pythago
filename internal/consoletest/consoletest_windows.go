package consoletest

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// helperEnv makes this binary send a console Ctrl+C to the console of the process it
// names, and exit.
const helperEnv = "PYTHAGO_CONSOLETEST_CTRL_C"

var (
	kernel32                  = syscall.NewLazyDLL("kernel32.dll")
	procFreeConsole           = kernel32.NewProc("FreeConsole")
	procAttachConsole         = kernel32.NewProc("AttachConsole")
	procSetConsoleCtrlHandler = kernel32.NewProc("SetConsoleCtrlHandler")
)

func init() {
	if v := os.Getenv(helperEnv); v != "" {
		os.Exit(send(v))
	}
}

// send attaches to the console of the process pid and sends it CTRL_C_EVENT: every
// process attached to that console gets one, as from a Ctrl+C typed there.
func send(pid string) int {
	p, err := strconv.Atoi(pid)
	if err != nil {
		fmt.Println(err)
		return 2
	}
	procFreeConsole.Call()
	if r, _, err := procAttachConsole.Call(uintptr(p)); r == 0 {
		fmt.Println("AttachConsole:", err)
		return 1
	}
	procSetConsoleCtrlHandler.Call(0, 1) // this process ignores the Ctrl+C it sends
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0); err != nil {
		fmt.Println("GenerateConsoleCtrlEvent:", err)
		return 1
	}
	return 0
}

// Attr returns the SysProcAttr of a process with a console of its own, hidden.
func Attr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true}
}

// TakeCtrlC makes this process handle Ctrl+C again (SetConsoleCtrlHandler(NULL, FALSE)),
// and the processes it starts after it. A process started with CREATE_NEW_PROCESS_GROUP
// ignores Ctrl+C, and so does every process it starts; the test may run under one (sshd,
// a CI runner). The process under test calls it before its main.
func TakeCtrlC() { procSetConsoleCtrlHandler.Call(0, 0) }

// CtrlC types a Ctrl+C into the console of the process pid.
func CtrlC(t testing.TB, pid int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), helperEnv+"="+strconv.Itoa(pid))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sending a Ctrl+C to the console of %d: %v %s", pid, err, out)
	}
}

// Kill puts the started process p in a job object that kills it, and every process it
// starts after this call, when the test ends. A process p started before the call is
// not in the job; the processes under test start theirs later than that (after their
// own start-up). If the job cannot be made, the test's end kills p alone.
func Kill(t testing.TB, p *os.Process) {
	t.Helper()
	job, err := newKillJob(p.Pid)
	if err != nil {
		t.Logf("no job object for process %d (%v): only it is killed at the end", p.Pid, err)
		t.Cleanup(func() { p.Kill() })
		return
	}
	t.Cleanup(func() {
		windows.TerminateJobObject(job, 1)
		windows.CloseHandle(job)
	})
}

func newKillJob(pid int) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	defer windows.CloseHandle(h)
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

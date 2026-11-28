//go:build !windows

package workers

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// listenerFD is the inherited listener's descriptor in a worker (ExtraFiles[0]), and
// stopFD the read end of its stop pipe (ExtraFiles[1]).
const (
	listenerFD = 3
	stopFD     = 4
)

// inheritedListener takes the listener on descriptor 3, starts watching the stop pipe on
// descriptor 4, and has the worker get SIGTERM when its parent exits where the kernel
// does not do that itself (watchParent).
func inheritedListener() (net.Listener, error) {
	watchParent()
	if _, err := unix.FcntlInt(stopFD, unix.F_GETFD, 0); err == nil {
		unix.CloseOnExec(stopFD)
		unix.SetNonblock(stopFD, true) // read through Go's poller, not on a thread of its own
		go watchStop(os.NewFile(stopFD, "workers-stop"))
	}
	f := os.NewFile(listenerFD, "workers-listener")
	defer f.Close() // FileListener holds its own descriptor
	return net.FileListener(f)
}

// listenerFile duplicates l's descriptor for the children. Not with l.File(): that
// *os.File is one Go put into non-blocking mode, so its Fd(), which os.StartProcess calls
// for every ExtraFiles entry, switches the descriptor to blocking mode. O_NONBLOCK belongs
// to the open file description, shared by the listener here and in every worker, so each
// start made the workers' listener blocking: a worker could then block inside accept(2),
// where Close cannot reach it, and ignore SIGTERM (1 TestSpawn run in about 40). An
// os.NewFile of a plain duplicate is left as it is by Fd.
func listenerFile(l net.Listener) (*os.File, error) {
	sc, ok := l.(syscall.Conn)
	if !ok {
		return nil, fmt.Errorf("workers: Spawn: %T has no file descriptor to pass on", l)
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return nil, err
	}
	dup := -1
	cerr := rc.Control(func(fd uintptr) {
		dup, err = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0)
	})
	if cerr != nil {
		return nil, cerr
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(dup), "workers-listener"), nil
}

// passFiles passes the listener as descriptor 3 and the stop pipe's read end as 4, and
// sets the worker's attributes (its parent-death signal); after is to be called once
// the worker has started, or failed to.
func passFiles(cmd *exec.Cmd, lf, stop *os.File) (after func(), err error) {
	cmd.ExtraFiles = []*os.File{lf, stop} // descriptors 3 and 4 in the child
	cmd.SysProcAttr = workerAttr()
	return func() { stop.Close() }, nil
}

// stop asks the worker p to stop: SIGTERM.
func (*stopper) stop(p *os.Process) { p.Signal(syscall.SIGTERM) }

// force asks the worker p to stop at once: the force byte, for a worker that watches its
// stop pipe (InheritedListener), and a SIGINT after the stop's SIGTERM, for one that
// takes a second signal as a force (uvicorn's). The byte is what a worker of this
// package relies on: when the two signals are pending together, the kernel delivers
// SIGINT first, and the worker sees an ordinary Ctrl+C followed by a SIGTERM.
func (s *stopper) force(p *os.Process) {
	s.send(p, forceByte)
	p.Signal(syscall.SIGINT)
}

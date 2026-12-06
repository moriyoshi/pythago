// Package workers serves one listener from several processes of the same program, as
// gunicorn and uvicorn's --workers do. With the GIL, one process runs Python on one core
// at a time, so this is how a GIL build uses several cores; it works for any
// http.Handler (asgi.Server, wsgi.Server, or plain Go) and does not start Python itself.
//
// The processes must be spawned (fork, then exec), not forked: a forked child has only
// the forking thread, and the Go runtime, net/http and the Go event loop cannot run there.
//
// A supervisor (Spawn) listens once and starts n copies of its own executable, with the
// same arguments. Each inherits the listening socket (as file descriptor 3, exec.Cmd
// ExtraFiles; on Windows as a handle) and finds it with InheritedListener; all of them
// accept from the one kernel queue. A program serves either way with a main like:
//
//	cfg := py.Config{...}
//	if py.IsPythonCommand() { os.Exit(py.Main(cfg, os.Args)) }
//	l, err := workers.InheritedListener()
//	if l == nil && processes > 1 {
//		l, err = net.Listen("tcp", addr)
//		err = workers.Spawn(ctx, l, processes) // supervises; Python is never started here
//		return
//	}
//	if l == nil { l, err = net.Listen("tcp", addr) }
//	py.Init(cfg); srv, err := asgi.New("app:app", opts)
//	hs := &http.Server{Handler: srv}
//	ctx, stop := workers.NotifyContext(context.Background())
//	defer stop()
//	go func() { <-ctx.Done(); hs.Shutdown(context.Background()) }()
//	go func() { <-workers.Forced(); srv.Close() }() // a second Ctrl+C, or Options.Force
//	hs.Serve(l)
//	srv.Shutdown(context.Background()) // returns early once Close has forced it
//
// Workers must shut down when NotifyContext's context is done (http.Server.Shutdown,
// then the server's own: asgi.Server.Shutdown, wsgi.Server.Close): on SIGTERM, which a
// worker also gets when the supervisor dies (on Linux from the parent-death signal, on
// darwin from a watch on the parent that InheritedListener starts). Windows has no
// SIGTERM to send: there a worker inherits the listening socket and the read end of a
// pipe that only the supervisor can write, and a byte on it, or its closing (the
// supervisor exits), is the stop request.
//
// A stop can be escalated to a forced one, as uvicorn's second Ctrl+C does. Forced's
// channel is closed when this process is asked to stop at once: on a SIGINT that follows
// an earlier SIGINT or SIGTERM, or when the supervisor forces its workers (Spawn's
// Options.Force). A worker then stops without waiting, as in the example: asgi's Close,
// and http.Server.Close once the server's own stop has returned. wsgi.Server.Close waits
// for the requests running in Python, so a wsgi worker forces only http.Server.Close.
// Spawn forces a worker with a byte on the stop pipe, which every worker has (on Unix as
// descriptor 4), and on Unix also with a SIGINT after the stop's SIGTERM, which is what
// a uvicorn worker, or any program that takes a second signal as a force, understands.
// The supervisor's closing the pipe, or exiting, is never a force.
package workers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// workerEnv marks a worker process; its value is the worker's index.
const workerEnv = "PYTHAGO_WORKER"

// InheritedListener returns the listener this process inherited as a worker started by
// Spawn, or nil (and no error) when it is not one. It takes the listener once: later
// calls return nil, and processes this one starts do not see themselves as workers.
//
// Call it before py.Init. Python copies the environment when it initializes, so after
// Init the marker would stay in os.environ, and a pythago program the application starts
// would take its own descriptor 3 for a listener.
func InheritedListener() (net.Listener, error) {
	if _, ok := os.LookupEnv(workerEnv); !ok {
		return nil, nil
	}
	os.Unsetenv(workerEnv)
	l, err := inheritedListener()
	if err != nil {
		return nil, fmt.Errorf("workers: inherited listener: %w", err)
	}
	return l, nil
}

// NotifyContext returns a context that is done when this process is asked to stop: on
// SIGINT or SIGTERM, which Spawn sends its workers, and in a worker started by Spawn when
// the supervisor asks it to stop, or forces it, through the stop pipe (Windows, which has
// no SIGTERM to send) or exits. A worker's main uses it to know when to shut down
// (http.Server.Shutdown, then the server's own: asgi's Shutdown, wsgi's Close).
//
// Unlike signal.NotifyContext, it keeps receiving SIGINT and SIGTERM once the context is
// done, until stop is called, so that a SIGINT after an earlier SIGINT or SIGTERM (a
// second Ctrl+C) closes Forced's channel. Only signals count towards that: a SIGINT after
// the stop pipe's request is the first signal, which matters on Windows, where a console
// Ctrl+C reaches the worker both directly and, from the supervisor, through the pipe, in
// either order. stop, like signal.NotifyContext's, restores the signals' default
// behaviour.
func NotifyContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	quit := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			signal.Stop(sigs)
			close(quit)
		})
		cancel()
	}
	go func() {
		asked := stopRequested // nil once it has been seen
		signaled := false
		for {
			select {
			case sig := <-sigs:
				if signaled && sig == os.Interrupt {
					requestForce()
				}
				signaled = true
				cancel()
			case <-asked:
				asked = nil
				cancel()
			case <-quit:
				return
			}
		}
	}()
	return ctx, stop
}

// Forced returns a channel that is closed when this process is asked to stop at once:
// on a SIGINT that follows an earlier SIGINT or SIGTERM while a NotifyContext context
// listens for them (its stop not called yet), as uvicorn's second Ctrl+C, or in a worker
// started by Spawn when the supervisor forces it (Options.Force). A force is also a stop
// request: NotifyContext's contexts are done by then, or are about to be. The channel
// is the same for every call, and is never closed in a process that is not asked to.
func Forced() <-chan struct{} { return forced }

var (
	// stopRequested is closed when the supervisor asks this worker to stop by other
	// means than a signal (the stop pipe), or when it is forced.
	stopRequested = make(chan struct{})
	stopOnce      sync.Once
	// forced is Forced's channel.
	forced    = make(chan struct{})
	forceOnce sync.Once
)

func requestStop() { stopOnce.Do(func() { close(stopRequested) }) }

func requestForce() {
	requestStop()
	forceOnce.Do(func() { close(forced) })
}

// The stop pipe's bytes. A worker takes any other byte, and end of file, for stopByte.
const (
	stopByte  = 's'
	forceByte = 'f'
)

// watchStop reads a worker's stop pipe until end of file: stopByte asks the worker to
// stop, forceByte to stop at once, and end of file (the supervisor closed its end, or
// exited) to stop.
func watchStop(r io.ReadCloser) {
	defer r.Close()
	buf := make([]byte, 8)
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			if b == forceByte {
				requestForce()
			} else {
				requestStop()
			}
		}
		if err != nil {
			requestStop()
			return
		}
	}
}

// Index returns this worker's index (0 to n-1) as Spawn numbered it, or -1 when this
// process is not a worker. Call it before InheritedListener.
func Index() int {
	v, ok := os.LookupEnv(workerEnv)
	if !ok {
		return -1
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		return -1
	}
	return i
}

// Options tune Spawn. Unless the environment sets GOMAXPROCS, each worker runs with
// GOMAXPROCS set to its share of the CPUs this process may use (at least 1).
type Options struct {
	// Grace is how long workers get to exit after the stop request (SIGTERM, or on
	// Windows the stop pipe) before they are killed (default 30 s); a force does not
	// change it.
	Grace time.Duration
	// Force, if set, escalates the stop: once it is closed (or receives), Spawn forces
	// the workers still running to stop at once (their Forced), and begins the stop
	// first if ctx is not done yet. On Unix a force is a byte on the worker's stop pipe
	// and a SIGINT, after the stop's SIGTERM; on Windows the byte.
	//
	// Spawn itself takes only the first SIGINT or SIGTERM, as uvicorn's supervisor does:
	// it ignores a second. To forward a second Ctrl+C to the workers as a force, as
	// gunicorn's arbiter forwards a SIGINT that follows its SIGTERM, pass Spawn a
	// NotifyContext context and Forced:
	//
	//	ctx, stop := workers.NotifyContext(context.Background())
	//	defer stop()
	//	err := workers.Spawn(ctx, l, n, workers.Options{Force: workers.Forced()})
	Force <-chan struct{}
	// Command, if set, makes a worker's command instead of this executable with its
	// arguments (os.Args); Spawn adds the listener and the worker marker.
	Command func(index int) *exec.Cmd
	// MaxEarlyExits is how many times in a row a worker may exit within 5 s of starting
	// before Spawn gives up: it stops the other workers and returns an error, rather than
	// restart a worker that cannot start (a bad configuration, an import error) forever
	// (default 5).
	MaxEarlyExits int
}

// earlyExit is how soon after starting a worker's exit counts towards MaxEarlyExits.
const earlyExit = 5 * time.Second

// Spawn supervises n worker processes serving l, until ctx is done, the process gets
// SIGINT or SIGTERM, or Options.Force fires; then it stops them (SIGTERM, or on Windows
// a byte on each one's stop pipe; then a force if Options.Force fires; SIGKILL after
// Grace) and returns. A worker that exits on its own is restarted, with a delay that
// grows while workers keep dying soon after they start. Workers get SIGTERM (on Windows,
// end of file on the stop pipe) if the supervisor dies, which is a stop, not a force.
func Spawn(ctx context.Context, l net.Listener, n int, opts ...Options) error {
	if n < 1 {
		return errors.New("workers: Spawn needs at least one worker")
	}
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Grace <= 0 {
		o.Grace = 30 * time.Second
	}
	if o.MaxEarlyExits <= 0 {
		o.MaxEarlyExits = 5
	}
	lf, err := listenerFile(l) // a duplicate, for the children
	if err != nil {
		return err
	}
	defer lf.Close()
	stops := newStopper()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Workers are started from one locked thread: Pdeathsig fires when the thread that
	// started a child exits, and Go may otherwise retire threads.
	starts := make(chan startReq)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread lives as long as the process
		for r := range starts {
			r.done <- r.cmd.Start()
		}
	}()
	defer close(starts)

	var mu sync.Mutex
	procs := make([]*os.Process, n)
	exits := make(chan workerExit, n)
	start := func(i int) error {
		var cmd *exec.Cmd
		if o.Command != nil {
			cmd = o.Command(i)
		} else {
			cmd = exec.Command(exe, os.Args[1:]...)
		}
		if cmd.Env == nil {
			cmd.Env = os.Environ()
		}
		cmd.Env = append(cmd.Env, workerEnv+"="+strconv.Itoa(i))
		if !hasEnv(cmd.Env, "GOMAXPROCS") {
			// Each worker's Go runtime gets its share of the CPUs: n runtimes each sized
			// for all of them oversubscribe the cores (4 workers on 4 cores: 162k req/s
			// with GOMAXPROCS=4 each, 234k with 1).
			cmd.Env = append(cmd.Env, "GOMAXPROCS="+strconv.Itoa(max(1, runtime.NumCPU()/n)))
		}
		if cmd.Stdout == nil {
			cmd.Stdout = os.Stdout
		}
		if cmd.Stderr == nil {
			cmd.Stderr = os.Stderr
		}
		started, err := stops.prepare(cmd, lf) // the listener, and how to stop the worker
		if err != nil {
			return err
		}
		r := startReq{cmd: cmd, done: make(chan error)}
		starts <- r
		err = <-r.done
		started(cmd.Process, err)
		if err != nil {
			return err
		}
		mu.Lock()
		procs[i] = cmd.Process
		mu.Unlock()
		began := time.Now()
		go func() {
			err := cmd.Wait()
			stops.forget(cmd.Process)
			exits <- workerExit{i, err, time.Since(began)}
		}()
		return nil
	}
	for i := range n {
		if err := start(i); err != nil {
			killAll(&mu, procs)
			return fmt.Errorf("workers: starting worker %d: %w", i, err)
		}
	}

	running := n
	backoff := make([]time.Duration, n) // per worker: grows while it keeps dying early
	early := make([]int, n)             // per worker: exits in a row soon after starting
	restart := make(chan int, n)
	for {
		select {
		case <-ctx.Done():
			return shutdown(&mu, procs, stops, exits, running, o.Grace, o.Force)
		case <-o.Force:
			return shutdown(&mu, procs, stops, exits, running, o.Grace, o.Force)
		case e := <-exits:
			running--
			mu.Lock()
			procs[e.index] = nil
			mu.Unlock()
			if ctx.Err() != nil {
				continue
			}
			if e.lived < earlyExit {
				early[e.index]++
				backoff[e.index] = min(max(2*backoff[e.index], 100*time.Millisecond), 30*time.Second)
			} else {
				early[e.index], backoff[e.index] = 0, 0
			}
			if early[e.index] >= o.MaxEarlyExits {
				err := fmt.Errorf("workers: worker %d exited %d times in a row within %v of starting (last: %v); giving up",
					e.index, early[e.index], earlyExit, e.err)
				log.Print(err)
				shutdown(&mu, procs, stops, exits, running, o.Grace, o.Force)
				return err
			}
			log.Printf("workers: worker %d exited (%v) after %v; restarting", e.index, e.err, e.lived.Round(time.Millisecond))
			i, d := e.index, backoff[e.index]
			time.AfterFunc(d, func() { restart <- i })
		case i := <-restart:
			if ctx.Err() != nil {
				continue
			}
			if err := start(i); err != nil {
				log.Printf("workers: restarting worker %d: %v", i, err)
				backoff[i] = min(max(2*backoff[i], 100*time.Millisecond), 30*time.Second)
				d := backoff[i]
				time.AfterFunc(d, func() { restart <- i })
				continue
			}
			running++
		}
	}
}

func hasEnv(env []string, name string) bool {
	for _, kv := range env {
		if strings.HasPrefix(kv, name+"=") {
			return true
		}
	}
	return false
}

type startReq struct {
	cmd  *exec.Cmd
	done chan error
}

type workerExit struct {
	index int
	err   error
	lived time.Duration
}

// shutdown asks the running workers to stop (SIGTERM, or on Windows the stop pipe) and
// waits for them, forcing them once force fires and killing those still running after
// grace.
func shutdown(mu *sync.Mutex, procs []*os.Process, stops *stopper, exits chan workerExit, running int, grace time.Duration, force <-chan struct{}) error {
	mu.Lock()
	for _, p := range procs {
		if p != nil {
			stops.stop(p)
		}
	}
	mu.Unlock()
	kill := time.NewTimer(grace)
	defer kill.Stop()
	for running > 0 {
		select {
		case e := <-exits:
			running--
			mu.Lock()
			procs[e.index] = nil
			mu.Unlock()
		case <-force:
			force = nil
			log.Printf("workers: forcing %d workers to stop", running)
			mu.Lock()
			for _, p := range procs {
				if p != nil {
					stops.force(p)
				}
			}
			mu.Unlock()
		case <-kill.C:
			mu.Lock()
			var left []string
			for i, p := range procs {
				if p != nil {
					left = append(left, fmt.Sprintf("%d (pid %d)", i, p.Pid))
				}
			}
			mu.Unlock()
			log.Printf("workers: %d workers still running after %v (%s); killing them", running, grace, strings.Join(left, ", "))
			killAll(mu, procs)
		}
	}
	return nil
}

// stopper keeps the write end of each worker's stop pipe, through which it asks the
// worker to stop (on Windows) or forces it (stop and force, by OS); a worker's pipe is
// closed when it exits (forget).
type stopper struct {
	mu    sync.Mutex
	pipes map[int]*os.File // by pid
}

func newStopper() *stopper { return &stopper{pipes: map[int]*os.File{}} }

// prepare passes the listener and a new stop pipe's read end to cmd (passFiles); started
// is to be called after cmd.Start, and keeps the write end for a started worker.
func (s *stopper) prepare(cmd *exec.Cmd, lf *os.File) (started func(*os.Process, error), err error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	after, err := passFiles(cmd, lf, r)
	if err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	return func(proc *os.Process, err error) {
		after() // the worker has its own read end
		if err != nil {
			w.Close()
			return
		}
		s.mu.Lock()
		s.pipes[proc.Pid] = w
		s.mu.Unlock()
	}, nil
}

// send writes b to p's stop pipe, if it still has one. One or two bytes per worker never
// fill the pipe, so this does not block; a worker that has exited fails it, harmlessly.
func (s *stopper) send(p *os.Process, b byte) {
	s.mu.Lock()
	w := s.pipes[p.Pid]
	s.mu.Unlock()
	if w != nil {
		w.Write([]byte{b})
	}
}

// forget closes p's stop pipe, if it still has one.
func (s *stopper) forget(p *os.Process) {
	s.mu.Lock()
	w := s.pipes[p.Pid]
	delete(s.pipes, p.Pid)
	s.mu.Unlock()
	if w != nil {
		w.Close()
	}
}

func killAll(mu *sync.Mutex, procs []*os.Process) {
	mu.Lock()
	defer mu.Unlock()
	for _, p := range procs {
		if p != nil {
			p.Kill()
		}
	}
}

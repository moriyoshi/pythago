package asgi

import (
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// The loop thread and the network poll (Options.LoopThread).
//
// In LoopThread mode, a request is a chain of hand-offs between goroutines: its
// goroutine posts it to the loop thread's goroutine (a channel send that readies that
// one), and the loop thread's respond and body ready the request's goroutine again. The
// Go scheduler runs a goroutine readied that way next, on the rest of the time slice of
// the one that readied it. With one P (GOMAXPROCS=1) under load, that P then never runs
// out of work of its own, and only a P without any polls the network. A connection whose
// next request arrives while its goroutine waits for it is then found by sysmon's poll
// alone, every 10 ms at most, which puts it on the global run queue; the P takes from
// that queue once in 61 rounds of its scheduler, and the hand-offs, which inherit the
// time slice, are no rounds. Such requests waited up to 60 ms (journal 2026-12-04).
//
// So the loop thread, in respond and body, waits once in a while (pollEvery) until the
// scheduler has polled the network (pollBarrier.wait). Without the loop goroutine to
// hand off to, the P runs what it has, runs out, and polls; what that poll finds, the
// waiting connections with the barrier's reader, queues in order, and the reader
// readies the loop goroutine.

// pollEvery is the longest, in nanoseconds, that a loop thread runs respond and body
// without waiting for a network poll (awaitPoll). Atomic so that tests can change it.
var pollEvery atomic.Int64

func init() { pollEvery.Store(int64(250 * time.Microsecond)) }

// pollBarrier is a worker's (LoopThread): a pipe, whose reader is a goroutine that waits
// for it in the network poller.
type pollBarrier struct {
	w      *os.File      // the pipe's write end
	done   chan struct{} // the reader read what wait wrote
	waitFn func()        // wait, as a func value made once
}

var pollByte [1]byte

// newPollBarrier starts the pipe's reader; it returns nil where the pipe is not in the
// network poller (Windows), or cannot be made.
func newPollBarrier() *pollBarrier {
	if runtime.GOOS == "windows" {
		return nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil
	}
	b := &pollBarrier{w: w, done: make(chan struct{})}
	b.waitFn = b.wait
	go b.read(r)
	return b
}

// read is the pipe's reader: it waits in the network poller for wait's byte, and tells
// wait. It returns once close has closed the write end.
func (b *pollBarrier) read(r *os.File) {
	defer r.Close()
	var buf [1]byte
	for {
		if _, err := r.Read(buf[:]); err != nil {
			return
		}
		b.done <- struct{}{}
	}
}

// wait returns once the network poller has found the pipe readable, that is, once the
// scheduler has polled the network since wait was called (the first wait may find the
// reader not yet waiting, and return without a poll). One wait at a time.
func (b *pollBarrier) wait() {
	if _, err := b.w.Write(pollByte[:]); err != nil {
		return
	}
	<-b.done
}

// close ends the reader. Nil does nothing.
func (b *pollBarrier) close() {
	if b != nil {
		b.w.Close()
	}
}

// awaitPoll is respond's and body's, on w's loop thread in LoopThread mode: once
// pollEvery has passed since its last wait returned, it waits for a network poll
// (pollBarrier), with the thread state released.
func (s *Server) awaitPoll(w *worker) {
	if w.noBarrier {
		return
	}
	if time.Since(w.polled) < time.Duration(pollEvery.Load()) {
		return
	}
	if w.barrier == nil {
		if w.barrier = newPollBarrier(); w.barrier == nil {
			w.noBarrier = true
			return
		}
	}
	py.Release(w.barrier.waitFn)
	w.polled = time.Now()
	if s.onPoll != nil {
		s.onPoll()
	}
}

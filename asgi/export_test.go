package asgi

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// WaitIdle waits until no one holds any of s's workers: each loop thread waits for
// events and no inline request runs or is queued. A request that arrives while one is
// held runs on the holder's thread (flat combining), which may be the loop thread, still
// finishing a request that continued there or the startup; only a request that finds
// its worker free is guaranteed to run inline, on its own goroutine.
func WaitIdle(s *Server, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for i := range s.slots {
		w := s.slots[i].w.Load()
		for {
			w.mu.Lock()
			idle := !w.busy && len(w.pending) == 0
			w.mu.Unlock()
			if idle {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("worker %d still held after %v", i, timeout)
			}
			time.Sleep(50 * time.Microsecond)
		}
	}
	return nil
}

// HoldCall makes the first _pythago_asgi function (start, body, respond, ...) that finds
// its request stop while it holds the request's reference, before it acts on it. held is
// closed once it stops. release lets it go on, and reports the request's handle when the
// call stopped and when it went on: they differ when the request was recycled (and taken
// by another) meanwhile; ok is false if no call stopped. Call it before s serves.
func HoldCall(s *Server) (held <-chan struct{}, release func() (before, after int64, ok bool)) {
	stopped := make(chan struct{})
	gate := make(chan struct{})
	report := make(chan [2]int64, 1)
	var armed atomic.Bool
	armed.Store(true)
	s.onCall = func(q *request) {
		if !armed.CompareAndSwap(true, false) {
			return
		}
		h := q.h
		close(stopped)
		<-gate
		report <- [2]int64{h, q.h}
	}
	var once sync.Once
	return stopped, func() (int64, int64, bool) {
		once.Do(func() { close(gate) })
		select {
		case <-stopped:
		default:
			return 0, 0, false
		}
		r, ok := <-report
		if ok {
			close(report)
		}
		return r[0], r[1], ok
	}
}

// Requests is how many requests s has registered and not finished.
func Requests(s *Server) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

// Queued is how many inline requests wait in s's workers' queues.
func Queued(s *Server) int {
	n := 0
	for i := range s.slots {
		w := s.slots[i].w.Load()
		w.mu.Lock()
		n += len(w.pending)
		w.mu.Unlock()
	}
	return n
}

// ServingRequest returns, for the one request s has registered, a function that reports
// whether its lifetime still goes on: whether anything holds a reference to it.
func ServingRequest(s *Server) (held func() bool, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reqs) != 1 {
		return nil, false
	}
	for _, q := range s.reqs {
		sc := q.sc
		id := sc.ID()
		held = func() bool {
			if !sc.TryRetain(id) {
				return false
			}
			sc.Release()
			return true
		}
	}
	return held, true
}

// PassHold holds the first request s's ServeHTTP serves (HoldPass).
type PassHold struct {
	// Held is closed once the request stops; Release lets it go on.
	Held    <-chan struct{}
	Release func()
	// Passed is closed once ServeHTTP has passed the request to its worker (submit
	// returned, or it posted). It is not when the worker refused it.
	Passed <-chan struct{}
	// Referenced reports whether anything still holds a reference to the request: true
	// until ServeHTTP has registered it.
	Referenced func() bool
}

// HoldPass makes the first request s's ServeHTTP serves stop: right past the shutdown
// check, before it is registered (early), or right before ServeHTTP passes it to its
// worker. Call it before s serves.
func HoldPass(s *Server, early bool) *PassHold {
	stopped, done, gate := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var first, passed atomic.Bool
	var firstQ atomic.Pointer[request]
	var referenced atomic.Pointer[func() bool]
	s.onServe = func(stage int, q *request) {
		switch stage {
		case 0: // the first request to get here is the one held
			if first.CompareAndSwap(false, true) && early {
				close(stopped)
				<-gate
			}
		case 1:
			if !firstQ.CompareAndSwap(nil, q) {
				return
			}
			sc := q.sc
			id := sc.ID()
			held := func() bool {
				if !sc.TryRetain(id) {
					return false
				}
				sc.Release()
				return true
			}
			referenced.Store(&held)
			if !early {
				close(stopped)
				<-gate
			}
		case 2:
			if q == firstQ.Load() && passed.CompareAndSwap(false, true) {
				close(done)
			}
		}
	}
	var once sync.Once
	return &PassHold{Held: stopped, Passed: done, Release: func() { once.Do(func() { close(gate) }) },
		Referenced: func() bool {
			p := referenced.Load()
			return p == nil || (*p)()
		}}
}

// HoldDetach makes s's first worker to detach stop in detach, on its loop thread once
// its loop has closed, before the worker detaches: held is closed once it stops, and
// release lets it go on. Call it before s closes.
func HoldDetach(s *Server) (held <-chan struct{}, release func()) {
	stopped, gate := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	s.onDetach = func() {
		if !armed.CompareAndSwap(true, false) {
			return
		}
		close(stopped)
		<-gate
	}
	var once sync.Once
	return stopped, func() { once.Do(func() { close(gate) }) }
}

// BreakPost makes the next post of a request to its loop thread ("r" with
// Options.LoopThread, a WebSocket's "w") hold a value py.From cannot convert, so that the
// poll that takes it fails: early puts it before the packed headers (headLease), where
// the conversion stops before it reaches any lease; otherwise it is the post's last
// value, which the conversion reaches after every lease. Call it before s serves.
func BreakPost(s *Server, early bool) {
	var armed atomic.Bool
	armed.Store(true)
	s.onPost = func(sc py.Tuple) {
		if !armed.CompareAndSwap(true, false) {
			return
		}
		if early {
			sc[2] = struct{}{} // the method
		} else {
			sc[len(sc)-1] = struct{}{}
		}
	}
}

// OnRestart makes f run each time one of s's slots restarts its worker, on the slot's
// thread, with the backoff it waits first. Call it before s serves.
func OnRestart(s *Server, f func(index int, delay time.Duration)) { s.onRestart = f }

// OnDrop makes f run each time a response of s drops a queue array, on the response's
// goroutine. Call it before s serves.
func OnDrop(s *Server, f func()) { s.onDrop = f }

// SetKeepQuiet sets how long a response's swaps use little of their queue arrays before
// it drops them, and returns a function that restores it. Not for parallel tests.
func SetKeepQuiet(d time.Duration) (restore func()) {
	old := keepQuiet.Swap(int64(d))
	return func() { keepQuiet.Store(old) }
}

// OnPoll makes f run on a loop thread of s each time it has waited for a network poll
// (LoopThread: awaitPoll, from respond and body). Call it before s serves.
func OnPoll(s *Server, f func()) { s.onPoll = f }

// SetPollEvery sets how long a loop thread runs respond and body between two waits for
// a network poll; restore puts the old value back.
func SetPollEvery(d time.Duration) (restore func()) {
	old := pollEvery.Swap(int64(d))
	return func() { pollEvery.Store(old) }
}

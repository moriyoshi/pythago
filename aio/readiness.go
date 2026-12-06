package aio

import (
	"time"

	"github.com/moriyoshi/pythago/py"
)

// Readers and writers on GoEventLoop (add_reader, add_writer): the loop keeps a readiness
// selector (GoSelector's watchers, selector_unix.go and selector_windows.go) whose reports
// go into the loop's completion queue as evReady instead of the selector's own, so the
// loop waits for both in one poll. As with GoSelector, a watcher that reported waits to be
// re-armed, by the next poll (after the callbacks ran), then re-checks the level.

// newSelector is sel_new([loop]): a selector for GoSelector, or, given a loop, for that
// loop's readers and writers.
func newSelector(a []*py.Object) any {
	s := &selector{batch: newBatch[selEvent](), fds: map[int]*selFD{}}
	if len(a) > 0 { // the loop is open: _add_reader and _add_writer check
		s.loop = lookup[*aioLoop](intArg(a, 0))
	}
	return register(s)
}

// notify reports that e.w is ready in direction e.dir.
func (s *selector) notify(e selEvent) {
	if s.loop != nil {
		s.loop.post(completion{kind: evReady, val: e})
		return
	}
	s.post(e)
}

// selPoll is what sel_poll reuses from one call to the next, on the select thread: the
// list it returns (py.ListResult: no *py.Object and GC cleanup per call) and its flat
// items, as the loop's poll does.
type selPoll struct {
	handed []selEvent // returned by the last poll; re-armed by the next one
	res    py.ListResult
	out    []any
}

// poll is sel_poll: the readiness reported since the last call, waiting up to timeout,
// as a flat list, fd and mask for each event (GoSelector.select takes them two at a
// time), which saves a tuple (and its Go boxing) per event. It re-arms the watchers
// that the last call reported: Python handled those.
func (s *selector) poll(timeout time.Duration) *py.Object {
	for _, e := range s.handed {
		kick(e.w.rearm[e.dir]) // Python handled these: re-check their level
	}
	s.handed = s.handed[:0]
	evs := s.wait(timeout)
	out := s.out[:0]
	for _, e := range evs {
		if e.w.closed.Load() { // unregistered (on this thread) since it was posted
			continue
		}
		s.handed = append(s.handed, e)
		out = append(out, e.w.fd, 1<<e.dir)
	}
	res, err := s.res.Build(out)
	clear(out) // keep nothing alive until the next call
	if cap(out) > 2*keepBatch {
		out = nil
	}
	s.out = out
	s.recycle(evs) // the next wait queues into their array
	if err != nil {
		panic(err) // raised in Python
	}
	return res
}

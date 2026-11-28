package aio

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// pollCase is a loop iteration: k values posted (Loop.Post, a token above the int
// values Go boxes for free, a nil value), then one poll with timeout.
type pollCase struct {
	k       int
	timeout time.Duration
}

func (c pollCase) String() string { return fmt.Sprintf("events=%d/timeout=%v", c.k, c.timeout) }

var pollCases = []pollCase{{0, 0}, {0, time.Microsecond}, {1, 0}, {8, 0}}

// iterate runs n iterations of c on l, on the loop thread (attached), and closes each
// poll's list as Python's return would take it.
func (c pollCase) iterate(l *aioLoop, loop *Loop, n int) {
	for range n {
		for i := range c.k {
			loop.Post(1<<20+int64(i), nil)
		}
		res := l.poll(c.timeout)
		if got, _ := res.Len(); got != 4*c.k {
			panic(fmt.Sprintf("poll returned %d items, want %d", got, 4*c.k))
		}
		res.Close()
	}
}

// maxPollAllocs bounds a loop iteration's Go allocations, posts included, per value
// posted, as measured: the token's box (an int64 above 255), which poll's flat list
// item needs. The rest is reused from one iteration to the next: the queue's array
// (batch.recycle), the list's items, its *py.Object (py.ListResult: no GC cleanup) and
// the wait's timer. It was 4 per poll (py.From's object, its cleanup's two, the list's
// box) and, per value, 2.5 (the tuple, its box, the token's box) plus the queue's array
// that the posts grew anew after every poll.
const maxPollAllocs = 1

// TestPollAllocs pins what one loop iteration allocates: nothing for a poll that finds
// nothing (paced: an SSE event's suspension), waiting or not, and one allocation per
// completion it returns.
func TestPollAllocs(t *testing.T) {
	for _, c := range pollCases {
		t.Run(c.String(), func(t *testing.T) {
			l, loop := newTestLoop()
			defer closeLoop(l)
			var allocs, bytes float64
			py.Do(func() error {
				c.iterate(l, loop, 100) // warm: the arrays grow once
				allocs = testing.AllocsPerRun(500, func() { c.iterate(l, loop, 1) })
				// Bytes at the test's GOMAXPROCS (AllocsPerRun sets 1).
				const n = 2000
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				c.iterate(l, loop, n)
				runtime.ReadMemStats(&after)
				bytes = float64(after.TotalAlloc-before.TotalAlloc) / n
				return nil
			})
			t.Logf("an iteration allocates %.2f times, %.1f bytes (GOMAXPROCS %d)", allocs, bytes, runtime.GOMAXPROCS(0))
			// 0.1: what the process's other goroutines allocate while a poll waits (the
			// counts are the process's), a few in 500 iterations; a regression is 1 or more.
			if want := float64(maxPollAllocs * c.k); allocs > want+0.1 {
				t.Errorf("an iteration of %d values allocates %.2f times, want at most %v (go test -run TestPollAllocs -memprofile m -memprofilerate 1 shows where)",
					c.k, allocs, want)
			}
			// 8: the token's box; 16 of slack for what else the process allocates
			// meanwhile (about 1-2 bytes an iteration in a test binary). Not for a poll
			// that waits: other goroutines run meanwhile, and the count above covers it.
			if want := float64(8*c.k + 16); c.timeout == 0 && bytes > want {
				t.Errorf("an iteration of %d values allocates %.1f bytes, want at most %v (-memprofile shows where)", c.k, bytes, want)
			}
		})
	}
}

// BenchmarkPollIteration is TestPollAllocs's iterations; per op is per iteration.
func BenchmarkPollIteration(b *testing.B) {
	for _, c := range pollCases {
		b.Run(c.String(), func(b *testing.B) {
			l, loop := newTestLoop()
			defer closeLoop(l)
			py.Do(func() error {
				c.iterate(l, loop, 100)
				b.ReportAllocs()
				b.ResetTimer()
				c.iterate(l, loop, b.N)
				return nil
			})
		})
	}
}

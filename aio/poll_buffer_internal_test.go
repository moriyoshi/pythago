package aio

import (
	"fmt"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// bufferPollCase is a loop iteration that delivers k pending channel receives of an
// *py.OwnedBuffer each (a channelResult, as channelOp.finish queues it), through one poll.
type bufferPollCase struct{ k int }

func (c bufferPollCase) String() string { return fmt.Sprintf("events=%d", c.k) }

var bufferPollCases = []bufferPollCase{{1}, {8}}

// iterate runs n iterations of c on l, on the loop thread (attached): it posts k leases
// over payload, polls, and closes the poll's list as Python's return would take it, which
// frees the memoryviews; the nested Do then drains their GoBuffers, as the next entry into
// Python does.
func (c bufferPollCase) iterate(l *aioLoop, loop *Loop, payload []byte, n int) {
	for range n {
		for i := range c.k {
			loop.Post(1<<20+int64(i), channelResult{value: py.NewOwnedBuffer(payload, true), status: channelReady})
		}
		res := l.poll(0)
		if got, _ := res.Len(); got != 4*c.k {
			panic(fmt.Sprintf("poll returned %d items, want %d", got, 4*c.k))
		}
		res.Close()
		_ = py.Do(func() error { return nil })
	}
}

// BenchmarkPollChannelBuffer is the Go→Python buffer message's poll path alone: a
// pending receive's lease made a memoryview and put in poll's list. Per op is per
// iteration (k messages).
func BenchmarkPollChannelBuffer(b *testing.B) {
	payload := make([]byte, 4096)
	for _, c := range bufferPollCases {
		b.Run(c.String(), func(b *testing.B) {
			l, loop := newTestLoop()
			defer closeLoop(l)
			py.Do(func() error {
				c.iterate(l, loop, payload, 100)
				b.ReportAllocs()
				b.ResetTimer()
				c.iterate(l, loop, payload, b.N)
				return nil
			})
		})
	}
}

// maxPollBufferAllocs bounds a buffer message's Go allocations on the poll path, the
// test's own included, as measured (2026-12-02): the lease (NewOwnedBuffer), its
// channelResult's box and the token's box, which the test makes, the lease's Pinner
// (pinned by newGoBuffer), and the box of the pyref.Ref that poll's list steals. It was 6:
// the memoryview's *py.Object and its GC cleanup, closed after the list was built, in
// place of the Ref's box.
const maxPollBufferAllocs = 5

// TestPollChannelBufferAllocs pins that a pending receive's lease reaches Python's list
// without an owned Object (pyref.Take): an Object and its cleanup are two allocations.
func TestPollChannelBufferAllocs(t *testing.T) {
	payload := make([]byte, 4096)
	for _, c := range bufferPollCases {
		t.Run(c.String(), func(t *testing.T) {
			l, loop := newTestLoop()
			defer closeLoop(l)
			var allocs float64
			py.Do(func() error {
				c.iterate(l, loop, payload, 100) // warm: the arrays and goBufSlots grow once
				allocs = testing.AllocsPerRun(500, func() { c.iterate(l, loop, payload, 1) })
				return nil
			})
			perMessage := allocs / float64(c.k)
			t.Logf("a message allocates %.2f times", perMessage)
			// 0.1: what the process's other goroutines allocate meanwhile.
			if perMessage > maxPollBufferAllocs+0.1 {
				t.Errorf("a buffer message on the poll path allocates %.2f times, want at most %d (an owned *py.Object costs 2; go test -run TestPollChannelBufferAllocs -memprofile m -memprofilerate 1 shows where)",
					perMessage, maxPollBufferAllocs)
			}
		})
	}
}

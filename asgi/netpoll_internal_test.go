//go:build !windows

package asgi

import (
	"net"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// socketPair returns the two ends of a Unix stream socket pair, both in the network
// poller. A byte written to one is readable at the other when write returns: loopback TCP
// on macOS hands a segment to the input thread instead (dlil), so the poll may come
// before the data.
func socketPair(t *testing.T) (net.Conn, net.Conn) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	var cs [2]net.Conn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "socketpair")
		c, err := net.FileConn(f) // a dup, set non-blocking and added to the poller
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		cs[i] = c
	}
	return cs[0], cs[1]
}

// pollBarrier.wait returns only once the scheduler has polled the network. With one P,
// a goroutine whose data arrived while it waited in the poller stays there while the P
// has other work: here the test's goroutine, which runtime.Gosched puts back on the
// global queue, ahead of a poll. After wait, the poll has queued that goroutine, and it
// runs at the next Gosched (or the one after, should the P take from the global queue
// first).
//
// (No pollBarrier on Windows: its pipes are not in the network poller.)
func TestPollBarrierWaitsForPoll(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	c, sc := socketPair(t)
	defer c.Close()
	defer sc.Close()
	b := newPollBarrier()
	if b == nil {
		t.Fatal("no pollBarrier")
	}
	defer b.close()
	var got atomic.Bool
	go func() {
		var buf [1]byte
		if _, err := sc.Read(buf[:]); err == nil {
			got.Store(true)
		}
	}()
	b.wait()                          // the first may not poll: its reader starts here
	time.Sleep(10 * time.Millisecond) // both readers wait in the poller (and the P polls: lastpoll is recent)
	for round := range 20 {
		if _, err := c.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		b.wait()
		for range 2 {
			if got.Load() {
				break
			}
			runtime.Gosched()
		}
		if !got.Load() {
			t.Fatalf("round %d: a connection's goroutine whose data had arrived did not run after the barrier: no network poll", round)
		}
		got.Store(false)
		go func() {
			var buf [1]byte
			if _, err := sc.Read(buf[:]); err == nil {
				got.Store(true)
			}
		}()
		time.Sleep(time.Millisecond) // it waits in the poller
	}
}

package aio

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// countLease is a Dropper that py converts as a lease.Bytes. It counts its conversion
// callbacks (ReleaseLease) and Drops as they come, and keeps the state a Dropper needs
// (Dropper): what it holds is released once, by whichever comes first.
type countLease struct {
	name     string
	conv     atomic.Int32 // ReleaseLease calls
	drops    atomic.Int32 // Drop calls
	done     atomic.Bool
	released atomic.Int32 // releases that took effect
}

func (c *countLease) LeasedBytes() []byte { return []byte(c.name) }
func (c *countLease) ReleaseLease()       { c.conv.Add(1); c.release() }
func (c *countLease) Drop()               { c.drops.Add(1); c.release() }
func (c *countLease) release() {
	if c.done.CompareAndSwap(false, true) {
		c.released.Add(1)
	}
}

// check fails unless c was converted conv times and dropped drops times.
func (c *countLease) check(t *testing.T, conv, drops int32) {
	t.Helper()
	if got := c.conv.Load(); got != conv {
		t.Errorf("%s: converted %d times, want %d", c.name, got, conv)
	}
	if got := c.drops.Load(); got != drops {
		t.Errorf("%s: dropped %d times, want %d", c.name, got, drops)
	}
	if got := c.released.Load(); got != 1 {
		t.Errorf("%s: released %d times, want 1", c.name, got)
	}
}

func newTestLoop() (*aioLoop, *Loop) {
	l := &aioLoop{batch: newBatch[completion]()}
	return l, &Loop{l}
}

// closeLoop is close_loop, on the loop thread.
func closeLoop(l *aioLoop) {
	py.Do(func() error {
		l.shutdown()
		return nil
	})
}

// pollOnce is one poll on the loop thread that does not wait; it returns how many
// completions it delivered, or the poll's panic as an error.
func pollOnce(l *aioLoop) (n int, err error) {
	perr := py.Do(func() (err error) {
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("poll panicked: %v", v)
			}
		}()
		res := l.poll(0)
		defer res.Close()
		n, err = res.Len()
		n /= 4 // flat: token, kind, a, b
		return err
	})
	return n, perr
}

// nested returns a value with a countLease in every kind of container drop looks into
// (and py.From converts), and those leases.
func nested(prefix string) (any, []*countLease) {
	var ds []*countLease
	d := func() *countLease {
		c := &countLease{name: fmt.Sprintf("%s%d", prefix, len(ds))}
		ds = append(ds, c)
		return c
	}
	v := py.Tuple{"n", d(), py.Tuple{d(), []any{d(), map[string]any{"k": d()}}},
		[]*countLease{d(), d()}, map[*countLease]int{d(): 1}, [2]any{d(), nil},
		[]byte("bytes"), "s", int64(1), nil}
	return v, ds
}

// A value queued when the loop closes is dropped there, once, and so is every Dropper
// nested in it; nothing converts it.
func TestDropQueuedAtClose(t *testing.T) {
	l, loop := newTestLoop()
	top := &countLease{name: "top"}
	loop.Post(1, top)
	v, ds := nested("queued")
	loop.Post(1, v)
	closeLoop(l)
	top.check(t, 0, 1)
	for _, d := range ds {
		d.check(t, 0, 1)
	}
	closeLoop(l) // nothing left to drop
	top.check(t, 0, 1)
}

// A value posted after the loop closed is dropped by Post itself, before it returns, on
// the posting goroutine.
func TestDropPostedAfterClose(t *testing.T) {
	l, loop := newTestLoop()
	closeLoop(l)
	top := &countLease{name: "top"}
	v, ds := nested("late")
	done := make(chan struct{})
	go func() { // a goroutine with no thread state
		defer close(done)
		loop.Post(1, top)
		loop.Post(1, v)
		if top.drops.Load() != 1 {
			t.Error("Post returned before it dropped the value")
		}
	}()
	<-done
	top.check(t, 0, 1)
	for _, d := range ds {
		d.check(t, 0, 1)
	}
}

// A value the poll converts is never dropped, neither then nor when the loop closes
// after; its Droppers' conversion callbacks ran once.
func TestNoDropWhenConverted(t *testing.T) {
	l, loop := newTestLoop()
	top := &countLease{name: "top"}
	loop.Post(1, top)
	v, ds := nested("converted")
	loop.Post(1, v)
	if n, err := pollOnce(l); err != nil || n != 2 {
		t.Fatalf("poll: %d completions, %v; want 2", n, err)
	}
	closeLoop(l)
	top.check(t, 1, 0)
	for _, d := range ds {
		d.check(t, 1, 0)
	}
}

// A poll whose conversion fails delivers none of the values it took: aio drops every
// Dropper of each, those the conversion reached before the failure (their ReleaseLease
// ran) too, which ignore it (Dropper). py converts in order and stops at the first
// error: here a struct, which it cannot convert, after one value and one Dropper.
func TestDropOnFailedConversion(t *testing.T) {
	l, loop := newTestLoop()
	before := &countLease{name: "before"}   // a value converted before the failing one
	reached := &countLease{name: "reached"} // in the failing value, before the struct
	after := &countLease{name: "after"}     // in the failing value, after it
	later := &countLease{name: "later"}     // a value after the failing one
	loop.Post(1, py.Tuple{"a", before})
	loop.Post(1, py.Tuple{"b", reached, struct{}{}, []any{after}})
	loop.Post(1, py.Tuple{"c", later})
	if _, err := pollOnce(l); err == nil {
		t.Fatal("the poll converted a struct")
	} else {
		t.Logf("the poll raised: %v", err)
	}
	before.check(t, 1, 1)
	reached.check(t, 1, 1)
	after.check(t, 0, 1)
	later.check(t, 0, 1)
	// The failed poll's values are gone: neither a later poll nor the close sees them.
	if n, err := pollOnce(l); err != nil || n != 0 {
		t.Fatalf("a poll after the failed one: %d completions, %v; want none", n, err)
	}
	closeLoop(l)
	for _, d := range []*countLease{before, reached, after, later} {
		if got := d.drops.Load(); got != 1 {
			t.Errorf("%s: dropped %d times after the close, want 1", d.name, got)
		}
	}
}

// Goroutines post while the loop thread polls and then closes the loop: every value is
// converted or dropped, exactly once. Values are converted until the loop stops polling,
// queued at the close (dropped by close_loop), and posted after it (dropped by Post).
func TestDropRace(t *testing.T) {
	const posters, each = 8, 3000
	l, loop := newTestLoop()
	ds := make([][]*countLease, posters)
	var posted atomic.Int64
	var wg sync.WaitGroup
	// Each poster holds at half its values until the close is about to start (so the rest
	// race the close), and holds its last eighth until the close returned (so some are
	// posted after it on every host, qemu's too).
	start, closing, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	for g := range posters {
		ds[g] = make([]*countLease, each)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := range each {
				switch i {
				case each / 2:
					<-closing
				case each - each/8:
					<-closed
				}
				d := &countLease{name: fmt.Sprintf("g%d.%d", g, i)}
				ds[g][i] = d
				if i%2 == 0 {
					loop.Post(1, py.Tuple{"v", d})
				} else {
					loop.Post(1, []any{int64(i), py.Tuple{d}})
				}
				posted.Add(1)
				if i%64 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}
	close(start)
	// Poll until a third is posted, stop polling until some values are queued, and close
	// while the posters go on.
	converted := 0
	for posted.Load() < posters*each/3 {
		n, err := pollOnce(l)
		if err != nil {
			t.Fatal(err)
		}
		converted += n
	}
	deadline := time.Now().Add(10 * time.Second)
	queued := 0
	for queued == 0 && time.Now().Before(deadline) {
		runtime.Gosched()
		l.mu.Lock()
		queued = len(l.items)
		l.mu.Unlock()
	}
	atClose := posted.Load()
	close(closing)
	closeLoop(l)
	close(closed)
	wg.Wait()
	var conv, drops int
	for _, g := range ds {
		for _, d := range g {
			c, dr := d.conv.Load(), d.drops.Load()
			if c+dr != 1 {
				t.Fatalf("%s: converted %d times and dropped %d times, want once in all", d.name, c, dr)
			}
			conv += int(c)
			drops += int(dr)
		}
	}
	t.Logf("%d values: %d converted (%d delivered), %d dropped; %d posted when the loop closed, at least %d of them queued",
		posters*each, conv, converted, drops, atClose, queued)
	if conv != converted {
		t.Errorf("%d conversion callbacks, %d values delivered", conv, converted)
	}
	if conv == 0 || queued == 0 || atClose == posters*each {
		t.Errorf("the race did not cover conversions, values queued at the close and posts after it: %d converted, %d queued, %d of %d posted at the close",
			conv, queued, atClose, posters*each)
	}
}

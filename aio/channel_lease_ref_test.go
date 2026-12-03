package aio_test

import (
	"runtime"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// leaseReferences delivers 101 leases from mk to Python, one per receive, through the
// receive's ready path (the lease is in the channel before the receive starts:
// startChannel's result tuple) or its pending path (the receive waits, and poll's list
// delivers the lease: channelResult.python). Python takes each lease as a pyref.Ref that
// the tuple or the list steals (2026-12-02), so it holds exactly the references it got:
// script's check(v) checks a value, and its state(), which must be the same after 100
// receives as after the first, counts what a reference too many (or too few) would change.
func leaseReferences[T any](t *testing.T, ready bool, attrs map[string]any, mk func() (T, error), script string) {
	t.Helper()
	capacity := 0
	if ready {
		capacity = 1
	}
	ch, signal, ack := make(chan T, capacity), make(chan int), make(chan bool)
	stop, failed := make(chan struct{}), make(chan error, 1)
	defer close(stop)
	go func() {
		for {
			select {
			case <-signal: // pending: the receive is pending by now
			case <-stop:
				return
			}
			var lease T
			if err := py.Do(func() (err error) { lease, err = mk(); return err }); err != nil {
				failed <- err
				return
			}
			select {
			case ch <- lease: // ready: into the buffer, before the receive starts
			case <-stop:
				return
			}
			if ready {
				select {
				case ack <- true:
				case <-stop:
					return
				}
			}
		}
	}()
	attrs["ch"], attrs["signal"], attrs["ack"], attrs["ready"] = ch, signal, ack, ready
	runChannels(t, attrs, script+`
import gc

async def receive(i):
    if host.ready:
        await host.signal.send(i)
        await host.ack.recv()
        v = await host.ch.recv()
    else:
        task = asyncio.ensure_future(host.ch.recv())
        await asyncio.sleep(0)  # the receive started, and found nothing: pending
        await host.signal.send(i)
        v = await task
    check(v)

async def settle():
    # Yield once: the loop step that woke a pending receive's caller holds its task, and
    # the task the value, until the step ends (TestChannelPendingResultReleased).
    await asyncio.sleep(0)
    gc.collect()
    return state()

async def main():
    await receive(0)  # one first, so that nothing the first receive sets up counts
    before = await settle()
    for i in range(1, 101):
        await receive(i)
    after = await settle()
    assert after == before, f"after 100 receives {after}, after the first {before}: a reference leaked or was released twice"
goaio.run(main())
`)
	select {
	case err := <-failed:
		t.Fatal(err)
	default:
	}
}

func TestChannelLeaseReferences(t *testing.T) {
	for _, ready := range []bool{true, false} {
		path := "Pending"
		if ready {
			path = "Ready"
		}
		t.Run(path+"/GoMemory", func(t *testing.T) {
			payload := []byte("go memory")
			leaseReferences(t, ready, map[string]any{
				"gc":   py.Func(func([]*py.Object, py.Kwargs) (any, error) { runtime.GC(); return nil, nil }),
				"pins": py.Func(func([]*py.Object, py.Kwargs) (any, error) { return py.ReadStats().GoBuffers, nil }),
			}, func() (*py.OwnedBuffer, error) {
				return py.NewOwnedBuffer(payload, true), nil
			}, `
import weakref
views = []
def check(v):
    assert isinstance(v, memoryview) and v == b"go memory", v
    views.append(weakref.ref(v))
def state():
    host.gc()
    # Views still alive (none: each was dropped), and GoBuffers still pinned.
    return sum(w() is not None for w in views), host.pins()
`)
		})
		t.Run(path+"/PythonExporter", func(t *testing.T) {
			var data *py.Object
			if err := py.Do(func() (err error) { data, err = py.Eval("bytearray(b'python memory')"); return err }); err != nil {
				t.Fatal(err)
			}
			defer py.Do(func() error { data.Close(); return nil })
			leaseReferences(t, ready, map[string]any{"data": data}, func() (*py.OwnedBuffer, error) {
				return data.OwnedBuffer()
			}, `
def check(v):
    assert isinstance(v, memoryview) and v.obj is host.data, v
def state():
    # An export still held (a view alive) refuses the resize.
    try:
        host.data.append(0)
        host.data.pop()
        resizable = True
    except BufferError:
        resizable = False
    return sys.getrefcount(host.data), resizable
`)
		})
		t.Run(path+"/String", func(t *testing.T) {
			var x *py.Object
			if err := py.Do(func() (err error) { x, err = py.Eval("'-'.join(['not', 'interned'])"); return err }); err != nil {
				t.Fatal(err)
			}
			defer py.Do(func() error { x.Close(); return nil })
			leaseReferences(t, ready, map[string]any{"x": x}, func() (*py.String, error) {
				return x.Unicode()
			}, `
def check(v):
    assert v is host.x, v
def state():
    return sys.getrefcount(host.x)
`)
		})
	}
}

// TestChannelBufferReadyAllocs pins what a ready receive of a buffer allocates in Go:
// the lease's Pinner (newGoBuffer), the pyref.Ref's box and the (status, value) tuple's
// two (its array and its box). It was 9 (2026-12-02): the memoryview's *py.Object and the
// result tuple's py.From Object, each with its GC cleanup, in place of the Ref's box.
func TestChannelBufferReadyAllocs(t *testing.T) {
	const n, warm = 1000, 10
	const maxAllocs = 4
	payload := make([]byte, 64)
	ch := make(chan *py.OwnedBuffer, n+warm)
	for range n + warm {
		ch <- py.NewOwnedBuffer(payload, true)
	}
	var marks []uint64
	runChannels(t, map[string]any{
		"ch": ch, "n": n, "warm": warm,
		"mark": py.Func(func([]*py.Object, py.Kwargs) (any, error) {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			marks = append(marks, m.Mallocs)
			return nil, nil
		}),
	}, `
async def main():
    for _ in range(host.warm):
        (await host.ch.recv()).release()
    host.mark()
    for _ in range(host.n):
        (await host.ch.recv()).release()
    host.mark()
goaio.run(main())
`)
	// The second mark's own allocations (marks' growth) and other goroutines' meanwhile
	// fall well under one per receive.
	perReceive := float64(marks[1]-marks[0]) / n
	t.Logf("a ready buffer receive allocates %.2f times", perReceive)
	if perReceive > maxAllocs+0.1 {
		t.Errorf("a ready buffer receive allocates %.2f times, want at most %d (an owned *py.Object costs 2)", perReceive, maxAllocs)
	}
}

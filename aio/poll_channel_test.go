package aio_test

import (
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// A pending receive's value reaches Python through poll, which converts it for the
// operation (channelResult.python: py.From of a *py.Object here, a new reference) before
// it puts it in its list, and closes that reference once the list holds its own. Python
// then holds exactly what it got: after 100 receives of the same object, its reference
// count is what it was.
func TestChannelPendingResultReleased(t *testing.T) {
	vals, signal := make(chan any), make(chan int)
	stop := make(chan struct{})
	defer close(stop)
	var x *py.Object
	if err := py.Do(func() (err error) { x, err = py.From([]any{"sentinel"}); return err }); err != nil {
		t.Fatal(err)
	}
	defer py.Do(func() error { x.Close(); return nil })
	go func() {
		for {
			select {
			case <-signal: // the receive is pending by now: poll delivers it
			case <-stop:
				return
			}
			select {
			case vals <- x:
			case <-stop:
				return
			}
		}
	}()
	runChannels(t, map[string]any{"vals": vals, "signal": signal, "x": x}, `
import gc

async def receive(i):
    task = asyncio.ensure_future(host.vals.recv())
    await asyncio.sleep(0)  # the receive started, and found nothing: pending
    await host.signal.send(i)
    assert await task is host.x

async def main():
    x = host.x
    # One first: one reference to the last value received outlives its receive (it
    # did before poll's list was flat too); that does not grow, and is not a leak.
    await receive(0)
    gc.collect()
    before = sys.getrefcount(x)
    for i in range(100):
        await receive(i)
    gc.collect()
    after = sys.getrefcount(x)
    assert after == before, f"{after - before} references to the value leaked in 100 receives"
goaio.run(main())
`)
}

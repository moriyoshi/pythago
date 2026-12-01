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

async def settle():
    # When the receive's task finished after main awaited it, main runs in the loop step
    # that the task's completion woke it in, and that step's Handle holds the task (its
    # argument), whose result is x, until the step ends. When the task finished first,
    # nothing does. Yield once so that neither count includes that step's reference.
    await asyncio.sleep(0)
    gc.collect()
    return sys.getrefcount(host.x)

async def main():
    await receive(0)  # one first, so that nothing the first receive sets up counts
    before = await settle()
    for i in range(100):
        await receive(i)
    after = await settle()
    assert after == before, f"{after - before} references to the value leaked in 100 receives"
goaio.run(main())
`)
}

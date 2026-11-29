package py

import (
	"runtime"
	"time"
)

// deadlockHold is the timer holdDeadlockDetector arms. It never fires (in 146 years) and
// is never stopped: a pending timer is all it takes.
var deadlockHold *time.Timer

// holdDeadlockDetector keeps the Go runtime from ending the process with "fatal error:
// all goroutines are asleep - deadlock!" while its goroutines wait only for Python
// threads, on Windows. Start calls it before the first Python thread can exist.
//
// On Windows CPython starts its threads itself (no goroutine-backed threads there), and
// they call Go through syscall.NewCallback: each call takes one of the runtime's extra Ms
// (needm) and gives it back when it returns (dropm). Without cgo, the runtime's deadlock
// check (checkdead in runtime/proc.go) discounts one extra M kept in the extra M list,
// the one made at start-up for such callbacks (its run0), so that a program which only
// created a callback can still be found deadlocked. Until a thread Go did not create
// has called Go once, that M is the only one: a program whose goroutines all wait for
// a Python thread that has not called Go yet (asgi.New waiting for its worker's first
// attach, a goroutine waiting on a channel a Python thread will send on) is declared
// deadlocked the moment its last M goes idle. That first call, finding the list
// emptied, makes a second extra M (cgocallbackg1's newextram), and from then on the
// check never fires: this only ever bites at start-up, so it depends on whether the
// first Python thread calls Go before the Go side waits (golang/go#55015).
//
// checkdead returns at once when any P has a pending timer. The timer makes every
// Windows process that runs Python behave from Init on as it does after its first
// Python thread called Go, and as a cgo program does: a real deadlock among goroutines
// hangs instead of being reported.
func holdDeadlockDetector() {
	if runtime.GOOS != "windows" || deadlockHold != nil {
		return
	}
	deadlockHold = time.AfterFunc(1<<62, func() {})
}

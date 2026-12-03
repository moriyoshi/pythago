package py

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The Go allocations of an OwnedBuffer's two directions, as measured on 2026-11-20
// (3.14t):
//   - 1 for a lease over a Python exporter (Object.OwnedBuffer, then Close inside
//     Python): the lease. The export's Buffer is reused (leaseExports), and the lease
//     holds no Object of its own: the export's Py_buffer refers to the exporter.
//   - 5 for a lease over Go memory turned into a memoryview (NewOwnedBuffer, TakeObject,
//     and the view's Close): the lease, the pin's first Pin, and the view's Object. The
//     memoryview is made with the C API from a GoBuffer that gets no Object.
//
// Before, they were 9 and 20: a new Buffer with its Py_buffer and GC cleanup, and a
// NewRef of the exporter; builtins and memoryview looked up and called through Objects,
// with NewBuffer's Pinner, shape slice, format C string and format maps.
//
// Since 2026-12-04 the Go lease makes 4: the lease and the view's Object (3 in own). The
// pin is a goBufSlots slot's reused Pinner (TestGoLeaseBatchAllocs holds leases at once).
const (
	maxPythonLeaseAllocs = 1
	maxGoLeaseAllocs     = 4
)

func TestOwnedBufferAllocs(t *testing.T) {
	if err := Do(func() error {
		exporter, err := Eval(`bytearray(b"lease")`)
		if err != nil {
			return err
		}
		defer exporter.Close()
		python := func() {
			lease, err := exporter.OwnedBuffer()
			if err != nil {
				t.Fatal(err)
			}
			if err := lease.Close(); err != nil {
				t.Fatal(err)
			}
		}
		data := []byte("go memory")
		goLease := func() {
			view, err := NewOwnedBuffer(data, true).TakeObject()
			if err != nil {
				t.Fatal(err)
			}
			view.Close()
		}
		for range 50 { // warm: the pools, goBufSlots
			python()
			goLease()
		}
		if n := testing.AllocsPerRun(1000, python); n > maxPythonLeaseAllocs {
			t.Errorf("a lease over a Python exporter allocates %v times, want at most %d", n, maxPythonLeaseAllocs)
		}
		if n := testing.AllocsPerRun(1000, goLease); n > maxGoLeaseAllocs {
			t.Errorf("a Go lease taken as a memoryview allocates %v times, want at most %d", n, maxGoLeaseAllocs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A closed lease's Buffer serves the next lease: the closed one must see nothing of it
// (closed), and the new one its own exporter's memory, also when the first lease was
// turned into a memoryview, which keeps working after its lease's Buffer is reused: it
// holds an export of its own (its exporter cannot be resized meanwhile), not a copy of
// the lease's.
func TestOwnedBufferExportReuse(t *testing.T) {
	if err := Do(func() error {
		a, err := Eval(`bytearray(b"first")`)
		if err != nil {
			return err
		}
		defer a.Close()
		b, err := Eval(`bytearray(b"second")`)
		if err != nil {
			return err
		}
		defer b.Close()
		for round := range 20 {
			la, err := a.OwnedBuffer()
			if err != nil {
				return err
			}
			var view *Object
			if round%2 == 0 {
				la.Close()
			} else if view, err = la.TakeObject(); err != nil {
				return err
			}
			lb, err := b.OwnedBuffer()
			if err != nil {
				return err
			}
			if data, err := la.Bytes(); err == nil {
				t.Fatalf("round %d: the closed lease still reads %q", round, data)
			}
			if data, err := lb.Bytes(); err != nil || string(data) != "second" {
				t.Fatalf("round %d: the new lease reads %q, %v; want its own exporter's bytes", round, data, err)
			}
			if view != nil {
				// The view holds an export of its own: its exporter cannot be resized.
				if r, err := a.CallMethod("append", 0); err == nil {
					r.Close()
					t.Fatalf("round %d: the first lease's memoryview holds no export of its exporter (it could be resized)", round)
				} else if !strings.Contains(err.Error(), "BufferError") {
					return err
				}
				got, err := view.CallMethod("tobytes")
				if err != nil {
					return err
				}
				s, _ := got.Bytes()
				got.Close()
				view.Close()
				if string(s) != "first" {
					t.Fatalf("round %d: the first lease's memoryview reads %q", round, s)
				}
			}
			lb.Close()
		}
		// Both exporters are free again: a resize needs no export open.
		_, err = a.CallMethod("append", 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// NewBuffer's format for every element type matches Python's struct module (the same
// item size as Go's), and PEP 3118's Zf and Zd for complex numbers, which struct lacks.
func TestFormatOfEveryElem(t *testing.T) {
	types := []reflect.Type{
		reflect.TypeFor[int8](), reflect.TypeFor[int16](), reflect.TypeFor[int32](), reflect.TypeFor[int64](),
		reflect.TypeFor[int](), reflect.TypeFor[uint8](), reflect.TypeFor[uint16](), reflect.TypeFor[uint32](),
		reflect.TypeFor[uint64](), reflect.TypeFor[uint](), reflect.TypeFor[uintptr](), reflect.TypeFor[float32](),
		reflect.TypeFor[float64](), reflect.TypeFor[complex64](), reflect.TypeFor[complex128](), reflect.TypeFor[bool](),
	}
	if err := Do(func() error {
		for _, ty := range types {
			f, err := formatOf(ty)
			if err != nil {
				return err
			}
			if ty.Kind() == reflect.Complex64 || ty.Kind() == reflect.Complex128 {
				// struct has no complex formats: PEP 3118's Zf and Zd, by size.
				if want := map[uintptr]string{8: "Zf", 16: "Zd"}[ty.Size()]; f != want {
					t.Errorf("%s: format %q, want %q", ty, f, want)
				}
				continue
			}
			size, err := Eval(fmt.Sprintf("__import__('struct').calcsize(%q)", f))
			if err != nil {
				return fmt.Errorf("%s: format %q: %w", ty, f, err)
			}
			n, _ := size.Int64()
			size.Close()
			if uintptr(n) != ty.Size() {
				t.Errorf("%s: format %q has item size %d, Go's is %d", ty, f, n, ty.Size())
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// goLeaseBatch is the number of Go leases TestGoLeaseBatchAllocs holds as memoryviews at
// once, as an aio channel's buffer does: a Pinner made per lease allocated (and set a
// finalizer) for all but the one the runtime's per-P cache gave back.
const goLeaseBatch = 16

// maxGoLeaseBatchAllocs is the allocations of one lease in a batch (measured 4.00 on
// 2026-12-04, 3.14t; 5.00 with a Pinner per lease): the lease and the view's Object (3 in
// own). A goBufSlots slot's Pinner is reused, so pinning allocates nothing.
const maxGoLeaseBatchAllocs = 4

func TestGoLeaseBatchAllocs(t *testing.T) {
	if err := Do(func() error {
		data := make([]byte, 64)
		views := make([]*Object, goLeaseBatch)
		batch := func() {
			for i := range views {
				v, err := NewOwnedBuffer(data, true).TakeObject()
				if err != nil {
					t.Fatal(err)
				}
				views[i] = v
			}
			for _, v := range views {
				v.Close()
			}
		}
		for range 10 { // warm: the slots, their Pinners and the free list
			batch()
		}
		if n := testing.AllocsPerRun(200, batch) / goLeaseBatch; n > maxGoLeaseBatchAllocs {
			t.Errorf("a Go lease taken as a memoryview, %d at a time, allocates %.2f times, want at most %d",
				goLeaseBatch, n, maxGoLeaseBatchAllocs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// watchedLease returns a memoryview over a new Go slice holding fill, which nothing in Go
// refers to afterwards, and a channel closed when the collector frees the slice.
//
//go:noinline
func watchedLease(t *testing.T, fill byte) (*Object, chan struct{}) {
	data := make([]byte, 4096)
	for i := range data {
		data[i] = fill
	}
	freed := make(chan struct{})
	runtime.AddCleanup(&data[0], func(c chan struct{}) { close(c) }, freed)
	view, err := NewOwnedBuffer(data, true).TakeObject()
	if err != nil {
		t.Fatal(err)
	}
	return view, freed
}

// collected reports whether freed closes within a few collections.
func collected(freed chan struct{}) bool {
	for range 5 {
		runtime.GC()
		select {
		case <-freed:
			return true
		case <-time.After(20 * time.Millisecond):
		}
	}
	return false
}

// checkView reads view (a memoryview) through Python and wants every byte to be fill.
func checkView(t *testing.T, what string, view *Object, fill byte) {
	t.Helper()
	got, err := view.CallMethod("tobytes")
	if err != nil {
		t.Fatal(err)
	}
	s, _ := got.Bytes()
	got.Close()
	if len(s) == 0 || strings.Trim(string(s), string([]byte{fill})) != "" {
		t.Errorf("%s: the view reads other bytes than %#x: its memory was freed and reused", what, fill)
	}
}

// A Go lease's memory stays pinned (alive: its slot's Pinner is the only Go reference to
// it) exactly as long as Python holds the GoBuffer, through any view of it, and no longer;
// releasing another lease, whose slot may be the one just freed, never unpins it.
func TestGoLeasePinLifetime(t *testing.T) {
	if err := Do(func() error {
		slice, err := Eval(`lambda m: m[1:]`)
		if err != nil {
			return err
		}
		defer slice.Close()
		a, aFreed := watchedLease(t, 0xa5)
		// A second lease, released at once, and a third, which takes its slot (the free
		// list is last in, first out): neither unpins a's memory.
		b, bFreed := watchedLease(t, 0xb6)
		b.Close()
		drainGoBuffers()
		if !collected(bFreed) {
			t.Error("a released lease's memory stays pinned")
		}
		c, cFreed := watchedLease(t, 0xc7)
		c.Close()
		drainGoBuffers()
		if collected(aFreed) {
			t.Fatal("a live view's memory was freed when other leases were released")
		}
		checkView(t, "after other leases", a, 0xa5)
		if !collected(cFreed) {
			t.Error("a released lease's memory stays pinned")
		}
		// A view derived in Python keeps the GoBuffer, and so the pin, after a's Close.
		derived, err := slice.Call(a)
		if err != nil {
			return err
		}
		a.Close()
		drainGoBuffers()
		if collected(aFreed) {
			t.Fatal("the memory was freed while a derived view still reads it")
		}
		checkView(t, "derived view", derived, 0xa5)
		derived.Close()
		drainGoBuffers()
		if !collected(aFreed) {
			t.Error("the memory stays pinned after Python freed every view")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A slot is reused only after its GoBuffer's token came back and its Pinner was unpinned,
// and a token names one use of a slot: an old token (released twice, or a failed
// newGoBuffer's) does not free the slot's next use.
func TestGoBufSlotReuse(t *testing.T) {
	if err := Do(func() error {
		drainGoBuffers()
		data := make([]byte, 8)
		s1, t1 := acquireGoBuf()
		s1.pin.Pin(&data[0])
		s2, t2 := acquireGoBuf()
		if s2 == s1 || t2 == t1 {
			t.Fatalf("a live slot was handed out again (tokens %#x and %#x)", t1, t2)
		}
		goBufMu.Lock()
		releaseGoBuf(t1)
		goBufMu.Unlock()
		s3, t3 := acquireGoBuf()
		if s3 != s1 {
			t.Errorf("a freed slot was not reused")
		}
		if t3 == t1 {
			t.Fatalf("a reused slot's token is the old one (%#x)", t1)
		}
		s3.pin.Pin(&data[0])
		goBufMu.Lock()
		releaseGoBuf(t1) // stale
		live := s3.live
		goBufMu.Unlock()
		if !live {
			t.Error("an old token freed the slot's next use")
		}
		goBufMu.Lock()
		releaseGoBuf(t2)
		releaseGoBuf(t3)
		releaseGoBuf(t3) // twice
		goBufMu.Unlock()
		s4, _ := acquireGoBuf()
		s5, _ := acquireGoBuf()
		if s4 == s5 {
			t.Error("a slot released twice was handed out twice")
		}
		goBufMu.Lock()
		for _, s := range []*goBufSlot{s4, s5} {
			for i, x := range goBufSlots {
				if x == s {
					releaseGoBuf(goBufToken(uint32(i), s.gen))
				}
			}
		}
		goBufMu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

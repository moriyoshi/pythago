package asgi

import (
	"strings"
	"testing"

	"github.com/moriyoshi/pythago/internal/lease"
)

// A receive() chunk read while the last one is still lent (not yet converted) gets
// memory of its own; once the lease is released, the buffer serves the next chunk.
func TestReceiveBufferBusy(t *testing.T) {
	sc := requests.Get()
	q := &sc.Root
	if q.mem == nil {
		q.sc, q.kick, q.mem = sc, make(chan struct{}, 1), new(requestMem)
		q.mem.bytes.SetNoZero()
	}
	defer sc.Release()
	read := func(s string) lease.Bytes {
		v, _, err := q.readPosted(new(bodyLease), strings.NewReader(s), 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		if l, ok := v.(lease.Bytes); ok {
			return l
		}
		return nil
	}
	first := read("first chunk")
	if first == nil {
		t.Fatal("the first chunk was not lent from the receive buffer")
	}
	second, _, _ := q.readPosted(new(bodyLease), strings.NewReader("second!!!!!"), 64<<10)
	if string(first.LeasedBytes()) != "first chunk" {
		t.Fatalf("a second read while the first chunk was lent overwrote it: %q", first.LeasedBytes())
	}
	if _, lent := second.(lease.Bytes); lent {
		t.Error("a second chunk was lent from the busy receive buffer")
	}
	first.ReleaseLease()
	third := read("third")
	if third == nil {
		t.Error("after the release, the receive buffer is still busy")
	} else {
		third.ReleaseLease()
	}
}

// A body lease releases its request's reference and the receive buffer once, whether
// the conversion (ReleaseLease) or aio (Drop, aio.Dropper) comes first, and whichever
// follows: aio drops every lease of a poll whose conversion failed, also those the
// conversion reached before it failed.
func TestBodyLeaseReleasedOnce(t *testing.T) {
	sc := requests.Get()
	q := &sc.Root
	if q.mem == nil {
		q.sc, q.kick, q.mem = sc, make(chan struct{}, 1), new(requestMem)
		q.mem.bytes.SetNoZero()
	}
	sc.Detach() // never recycled: a reference too many released shows as a dead lifetime
	id := sc.ID()
	// alive reports whether the request's lifetime holds just the test's reference.
	alive := func() bool {
		if !sc.TryRetain(id) {
			return false
		}
		sc.Release()
		return true
	}
	type step struct {
		name  string
		calls func(l *bodyLease)
	}
	for _, s := range []step{
		{"ReleaseLease, then Drop", func(l *bodyLease) { l.ReleaseLease(); l.Drop() }},
		{"Drop, then Drop", func(l *bodyLease) { l.Drop(); l.Drop() }},
		{"Drop, then ReleaseLease", func(l *bodyLease) { l.Drop(); l.ReleaseLease() }},
	} {
		l := new(bodyLease)
		v, _, err := q.readPosted(l, strings.NewReader("a chunk"), 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		if v != any(l) {
			t.Fatalf("%s: the chunk was not lent (%T)", s.name, v)
		}
		s.calls(l)
		if !alive() {
			t.Fatalf("%s: the request's reference was released twice", s.name)
		}
		if q.mem.recvBusy.Load() {
			t.Fatalf("%s: the receive buffer is still busy", s.name)
		}
	}
	// The check sees a lifetime ended: one reference released too many would show.
	l := new(bodyLease)
	q.lend(l, []byte("first"), false)
	l.Drop()
	sc.Release() // the test's: the lifetime ends
	if alive() {
		t.Fatal("the check does not see a lifetime ended: it proves nothing")
	}
}

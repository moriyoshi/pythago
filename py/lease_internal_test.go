package py

import (
	"bytes"
	"testing"
)

// scribbleLease is a lease whose release overwrites its memory, as a lender reusing it
// would, and counts releases.
type scribbleLease struct {
	b        []byte
	released int
}

func (l *scribbleLease) LeasedBytes() []byte { return l.b }
func (l *scribbleLease) ReleaseLease() {
	l.released++
	for i := range l.b {
		l.b[i] = 'X'
	}
}

// A lease converted by From (inside a tuple, as a posted value is) or passed as a call's
// argument becomes bytes with the memory's contents at conversion: the copy is made
// before the lease is released, which happens exactly once. Up to maxInline bytes the
// copy goes to the call's arena (setValue), above it the lease is converted on its own
// (fromRaw); both are covered.
func TestLeaseCopiedThenReleased(t *testing.T) {
	for _, n := range []int{15, maxInline, maxInline + 1, 4096} {
		want := bytes.Repeat([]byte("lent body bytes "), n/16+1)[:n]
		for _, via := range []string{"tuple", "call"} {
			if err := Do(func() error {
				l := &scribbleLease{b: bytes.Clone(want)}
				var o *Object
				var err error
				if via == "tuple" {
					o, err = From(Tuple{1, l})
				} else {
					var ident *Object
					if ident, err = Eval("lambda a, b: (a, b)"); err != nil {
						return err
					}
					defer ident.Close()
					o, err = ident.Call(1, l)
				}
				if err != nil {
					return err
				}
				defer o.Close()
				item, err := o.Item(1)
				if err != nil {
					return err
				}
				defer item.Close()
				got, err := item.Bytes()
				if err != nil {
					return err
				}
				if !bytes.Equal(got, want) {
					t.Errorf("%d bytes via %s: the bytes object holds %.20q…: the lease was released before the copy", n, via, got)
				}
				if l.released != 1 {
					t.Errorf("%d bytes via %s: released %d times, want 1", n, via, l.released)
				}
				return nil
			}); err != nil {
				t.Fatal(n, via, err)
			}
		}
	}
}

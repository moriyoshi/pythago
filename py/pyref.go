package py

import (
	"fmt"

	"github.com/moriyoshi/pythago/internal/pyref"
)

func init() { pyref.Take = takeRef }

// takeRef is pyref.Take: the lease's TakeObject, as a reference without an Object.
func takeRef(lease any) (pyref.Ref, error) {
	switch l := lease.(type) {
	case *OwnedBuffer:
		if l == nil {
			incRef(cNone)
			return pyref.Ref{P: cNone}, nil
		}
		p, err := l.take()
		return pyref.Ref{P: p}, err
	case *String:
		o, err := l.TakeObject() // the lease's own Object, or a new None for a nil one
		if err != nil {
			return pyref.Ref{}, err
		}
		return pyref.Ref{P: o.steal()}, nil
	}
	return pyref.Ref{}, fmt.Errorf("py: %T is not a lease", lease)
}

// dropRef releases the pyref.Refs in x that a failed conversion did not reach: x itself,
// or those in it when it is a Tuple or []any (which the conversion would have converted,
// stealing them). Refs are stolen also when the conversion fails (pyref.Ref).
func dropRef(x any) {
	switch v := x.(type) {
	case pyref.Ref:
		if v.P != 0 {
			decRef(v.P)
		}
	case Tuple:
		for _, e := range v {
			dropRef(e)
		}
	case []any:
		for _, e := range v {
			dropRef(e)
		}
	}
}

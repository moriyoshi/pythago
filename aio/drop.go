package aio

import (
	"reflect"

	"github.com/moriyoshi/pythago/py"
)

// Dropper is a part of a value posted to a loop (Loop.Post) that holds what the garbage
// collector does not reclaim: a lease on memory a server reuses, a fused slot. aio calls
// its Drop when the value it was posted in is never delivered, so that the poster need
// not track its posts.
//
// A posted value is either taken by the loop thread's poll, which converts it (py.From)
// for its callback, or dropped: still queued when the loop closes (close_loop, after its
// thread's last poll), or posted after that. Both are decided under the loop's queue
// lock, so for a whole value exactly one happens. aio calls Drop exactly once on each
// Dropper of a dropped value, and never on one of a value converted.
//
// When a poll's conversion fails (a value py.From cannot convert, Python out of memory),
// none of the values that poll took reaches its callback, and the poll raises. py stops
// at the first error of its walk without telling where, so aio cannot tell the Droppers
// the conversion reached, whose conversion callback ran (a lease.Bytes's ReleaseLease, a
// *fusion.Bytes's Claim), from those it did not: it calls Drop once on every Dropper of
// each value that poll took. So a Dropper:
//
//   - ignores Drop once its conversion callback has run, and its conversion callback
//     once Drop has (an atomic state; *fusion.Bytes and asgi's body leases hold one);
//   - is a new value with each post, never posted again once converted: a Drop after a
//     failed conversion could otherwise reach its next post, which it cannot tell apart.
//     Allocating it with the posted value costs nothing more (asgi's posts).
//
// aio finds the Droppers where py.From looks: the value itself, and the elements of
// py.Tuple values, other slices and arrays, and map keys and values, at any depth. It
// does not look inside a Dropper, nor inside any other value (a struct, a pointer, a
// *py.Object). A Dropper that appears twice in a value is dropped twice.
//
// aio calls Drop on the loop thread with its thread state attached (close_loop, a failed
// poll), or on the goroutine that called Post once the loop had closed, attached only if
// that caller was. Drop must not block. It needs no thread state; one that releases
// Python objects takes one with py.Do, which nests, or drops them once Python has
// finalized (py.Do fails).
type Dropper interface {
	// Drop releases what the value holds: the value it was posted in is never
	// delivered.
	Drop()
}

// drop calls Drop on each Dropper of v, a posted value never delivered (Dropper). It
// walks v only then: a value converted costs nothing.
func drop(v any) {
	switch v := v.(type) {
	case nil, *py.Object, string, []byte, bool, int, int64, float64:
	case Dropper:
		v.Drop()
	case py.Tuple:
		for _, e := range v {
			drop(e)
		}
	case []any:
		for _, e := range v {
			drop(e)
		}
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			if !mayHoldDropper(rv.Type().Elem()) {
				return
			}
			for i := range rv.Len() {
				drop(rv.Index(i).Interface())
			}
		case reflect.Map:
			keys, elems := mayHoldDropper(rv.Type().Key()), mayHoldDropper(rv.Type().Elem())
			if !keys && !elems {
				return
			}
			for it := rv.MapRange(); it.Next(); {
				if keys {
					drop(it.Key().Interface())
				}
				if elems {
					drop(it.Value().Interface())
				}
			}
		}
	}
}

var dropperType = reflect.TypeFor[Dropper]()

// mayHoldDropper reports whether a value of type t may be or hold a Dropper where drop
// looks: false for the scalars and strings, which a large []byte-like slice is made of.
func mayHoldDropper(t reflect.Type) bool {
	if t.Implements(dropperType) {
		return true
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.String:
		return false
	}
	return true
}

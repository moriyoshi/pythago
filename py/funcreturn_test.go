package py_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// A Func that returns an *Object it can no longer use raises a RuntimeError that says
// so: a borrowed Iterator item after Close (the errReleased panic, recovered by dispatch),
// and an object it closed. Neither returns NULL without an exception (SystemError).
func TestFuncReturnsReleasedObject(t *testing.T) {
	do(t, func() error {
		released, err := py.NewFunc("released", func([]*py.Object, py.Kwargs) (any, error) {
			l, err := py.From([]any{1, 2})
			if err != nil {
				return nil, err
			}
			defer l.Close()
			it, err := l.Iter()
			if err != nil {
				return nil, err
			}
			defer it.Close()
			it.Next()
			return it.Item(), nil // released by the deferred Close
		})
		if err != nil {
			return err
		}
		defer released.Close()
		closed, err := py.NewFunc("closed", func([]*py.Object, py.Kwargs) (any, error) {
			o, err := py.From("gone")
			if err != nil {
				return nil, err
			}
			o.Close()
			return o, nil
		})
		if err != nil {
			return err
		}
		defer closed.Close()
		for _, c := range []struct {
			name string
			fn   *py.Object
			want string
		}{
			{"a released Iterator item", released, "used after the call that lent it returned"},
			{"a closed object", closed, "returned a closed *Object"},
		} {
			_, err := c.fn.Call()
			var pe *py.Error
			if !errors.As(err, &pe) || pe.Type != "RuntimeError" || !strings.Contains(pe.Message, c.want) {
				t.Errorf("returning %s: %v, want a RuntimeError containing %q", c.name, err, c.want)
			}
		}
		return nil
	})
}

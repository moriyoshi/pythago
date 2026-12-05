package py_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/moriyoshi/pythago/py"
)

// ExecIn with a nil or closed globals returns ErrNoGlobals and runs nothing; with a dict
// it runs in that dict.
func TestExecInGlobals(t *testing.T) {
	const src = "import builtins\nbuiltins._pythago_execin_ran = True\nx = 6 * 7\n"
	execIn := func(globals *py.Object) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		return py.ExecIn(src, globals)
	}
	do(t, func() error {
		closed, err := py.From(map[string]any{})
		if err != nil {
			return err
		}
		closed.Close()
		if err := execIn(nil); !errors.Is(err, py.ErrNoGlobals) {
			t.Errorf("ExecIn(src, nil) = %v, want ErrNoGlobals", err)
		}
		// Before ErrNoGlobals, a closed one was NULL to PyEval_EvalCode: SIGSEGV.
		if err := execIn(closed); !errors.Is(err, py.ErrNoGlobals) {
			t.Errorf("ExecIn(src, closed) = %v, want ErrNoGlobals", err)
		}
		ran, err := py.Eval("getattr(__import__('builtins'), '_pythago_execin_ran', False)")
		if err != nil {
			return err
		}
		defer ran.Close()
		if v, _ := ran.Go(); v != false {
			t.Errorf("ExecIn ran src without a namespace (builtins._pythago_execin_ran = %v)", v)
		}

		g, err := py.From(map[string]any{})
		if err != nil {
			return err
		}
		defer g.Close()
		if err := execIn(g); err != nil {
			return err
		}
		x, err := g.Item("x")
		if err != nil {
			return err
		}
		defer x.Close()
		if v, err := x.Int64(); err != nil || v != 42 {
			t.Errorf("x = %v, %v; want 42", v, err)
		}
		return py.Exec("import builtins\ndel builtins._pythago_execin_ran")
	})
}

package main

import (
	"os"
	"regexp"
	"testing"
)

// TestPyNameMatchesShim checks that an lto image's pythago_symtab lists the names the
// extension shim exports in shared mode: the two rules are written twice, here and in py.
func TestPyNameMatchesShim(t *testing.T) {
	rule := regexp.MustCompile("var exported = regexp\\.MustCompile\\(`([^`]*)`\\)")
	for _, file := range []string{"../../py/extshim_linux.go", "../../py/extshim_darwin.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		m := rule.FindSubmatch(src)
		if m == nil {
			t.Fatalf("%s: no exported rule", file)
		}
		if got := string(m[1]); got != pyName.String() {
			t.Errorf("%s exports %q, pythago_symtab lists %q", file, got, pyName.String())
		}
	}
	for name, want := range map[string]bool{
		"Py_Initialize": true, "_PyRuntime": true, "PyExc_ValueError": true, "PY_TIMEOUT_MAX": true,
		"PY_TIMEOUT_MAXX": false, "_PY_TIMEOUT_MAX": false, "SSL_new": false, "_init": false,
	} {
		if got := pyName.MatchString(name); got != want {
			t.Errorf("pyName.MatchString(%q) = %v, want %v", name, got, want)
		}
	}
}

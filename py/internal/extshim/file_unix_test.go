//go:build linux || darwin

package extshim

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirProblem(t *testing.T) {
	const dir, file, euid, other = 0o040000, 0o100000, 1000, 1001
	for _, c := range []struct {
		name  string
		uid   uint32
		mode  uint32
		own   bool
		wants string // "" for no problem
	}{
		{"root, 0755", 0, dir | 0o755, false, ""},
		{"user, 0700", euid, dir | 0o700, false, ""},
		{"user, 0755", euid, dir | 0o755, false, ""},
		{"/tmp: root, 01777", 0, dir | 0o1777, false, ""},
		{"user, sticky and world-writable", euid, dir | 0o1777, false, ""},
		{"root, 0777", 0, dir | 0o777, false, "writable by other users and not sticky"},
		{"user, 0775", euid, dir | 0o775, false, "writable by other users and not sticky"},
		{"user, 0757", euid, dir | 0o757, false, "writable by other users and not sticky"},
		{"another user, 0755", other, dir | 0o755, false, "owned by uid 1001, neither root"},
		{"another user, 01777", other, dir | 0o1777, false, "owned by uid 1001, neither root"},
		{"a file", euid, file | 0o700, false, "is not a directory"},
		{"new: user, 0700", euid, dir | 0o700, true, ""},
		{"new: user, 0750", euid, dir | 0o750, true, "open to other users"},
		{"new: user, 0701", euid, dir | 0o701, true, "open to other users"},
		{"new: root, 0700", 0, dir | 0o700, true, "owned by uid 0, not this process's user"},
	} {
		got := dirProblem(c.uid, c.mode, euid, c.own)
		if c.wants == "" && got != "" || c.wants != "" && !strings.Contains(got, c.wants) {
			t.Errorf("%s: %q, want %q", c.name, got, c.wants)
		}
	}
}

// writeFile refuses a parent that another user could change, on the parent itself or on
// any directory above it, also through a symbolic link, and accepts a sticky one.
func TestWriteFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root: every directory is root's or this user's")
	}
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { // Mkdir under umask 002 leaves it 0775
		t.Fatal(err)
	}
	mkdir := func(name string, mode os.FileMode) string {
		p := filepath.Join(base, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil { // Mkdir's mode is masked by umask
			t.Fatal(err)
		}
		return p
	}
	open := mkdir("open", 0o777)
	below := filepath.Join(open, "below")
	if err := os.Mkdir(below, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(open, link); err != nil {
		t.Fatal(err)
	}
	groupw := mkdir("group", 0o770)
	sticky := mkdir("sticky", 0o777|os.ModeSticky)

	for _, c := range []struct{ name, parent, wants string }{
		{"world-writable", open, open + " is writable by other users and not sticky"},
		{"group-writable", groupw, groupw + " is writable by other users and not sticky"},
		{"below a world-writable directory", below, open + " is writable by other users and not sticky"},
		{"a link to a world-writable directory", link, open + " is writable by other users and not sticky"},
	} {
		path, _, err := writeFile(c.parent, "libshim.so", []byte("x"))
		if err == nil || !strings.Contains(err.Error(), c.wants) {
			t.Errorf("%s: path %q, error %v, want an error containing %q", c.name, path, err, c.wants)
		}
	}
	for _, d := range []string{open, below, groupw} {
		if ents, _ := os.ReadDir(d); len(ents) > 0 && d != open {
			t.Errorf("%s: left %v behind", d, ents)
		}
	}

	path, remove, err := writeFile(sticky, "libshim.so", []byte("shim"))
	if err != nil {
		t.Fatalf("sticky directory: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "shim" {
		t.Errorf("read back %q, %v", b, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o400 {
		t.Errorf("file mode: %v, %v; want 0400", fi.Mode(), err)
	}
	realSticky, err := filepath.EvalSymlinks(sticky) // macOS: /var is /private/var
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Dir(path)); err != nil || fi.Mode().Perm() != 0o700 || filepath.Dir(filepath.Dir(path)) != realSticky {
		t.Errorf("directory %s: %v, %v; want a 0700 directory in %s", filepath.Dir(path), fi.Mode(), err, realSticky)
	}
	remove()
	if ents, _ := os.ReadDir(sticky); len(ents) > 0 {
		t.Errorf("remove left %v behind", ents)
	}
}

package main

import (
	"archive/zip"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/moriyoshi/pythago/internal/pbs"
)

// hostPython fetches this host's stock PBS Python (install_only_stripped) of o's version
// and variant.
func hostPython(o *options) (string, error) {
	triple, err := pbs.Triple(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	flavor := "install_only_stripped"
	if o.variant == "freethreaded" {
		flavor = "freethreaded-" + flavor
	}
	rel := pbs.Release{Tag: o.release, Cache: o.cache, Log: log.Printf}
	a, err := rel.Find(o.python, triple, flavor)
	if err != nil {
		return "", err
	}
	dir, err := rel.Extract(a)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "python", "bin", "python3"), nil
}

// Top-level stdlib entries left out of the embedded tree: tests, GUI and IDE code, the
// bundled pip, build configuration (which holds libpython.a), and directories of shared
// objects or third-party packages.
var stdlibDrop = []string{"test", "idlelib", "tkinter", "turtledemo", "ensurepip", "lib-dynload",
	"site-packages", "__pycache__", "lib2to3", "turtle.py"}

// packStdlib writes the standard library to stdlib_<goos>_<goarch>.zip in the output
// package: sources, plus unchecked-hash .pyc files under __pycache__ when a Python of the
// same version can run here (bytecode does not depend on the architecture), one per
// module and level in o.pycLevels, named as importlib's cache_from_source names them
// (<name>.<tag>.pyc, .opt-1.pyc, .opt-2.pyc). py's importer reads only the file of the
// running interpreter's level (sys.flags.optimize) and compiles the source, in memory and
// on every start, where it is missing. The zip's bytes depend only on the stdlib and the
// compiling Python, not on o.work (stdlibCodeDir) or on when the Python's garbage
// collector ran (compileallDriver); its entries are stored in walk (lexical) order, with
// no times or permissions.
func packStdlib(o *options, lib, targetPython string, meta pbsMeta) error {
	stage := filepath.Join(o.work, "stdlib")
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	err := filepath.WalkDir(lib, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(lib, p)
		if rel == "." {
			return nil
		}
		top := strings.Split(rel, string(filepath.Separator))[0]
		if slices.Contains(stdlibDrop, top) || strings.HasPrefix(top, "config-") ||
			d.Name() == "__pycache__" || d.Name() == "tests" || d.Name() == "idle_test" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dst := filepath.Join(stage, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if strings.HasSuffix(p, ".so") {
			return nil
		}
		return copyFile(p, dst)
	})
	if err != nil {
		return err
	}

	python := o.pycPython
	if python == "" {
		python = targetPython
		if o.goarch != runtime.GOARCH || o.goos != runtime.GOOS {
			// The target's Python cannot run here; bytecode does not depend on the
			// architecture or OS, so use this host's stock build of the same version and
			// variant.
			host, err := hostPython(o)
			if err != nil {
				log.Printf("no host Python for .pyc files: %v", err)
			}
			python = host
		}
	}
	if python != "none" && python != "" {
		if out, err := exec.Command(python, "-I", "-c", "import sys; print('%d.%d' % sys.version_info[:2])").Output(); err != nil || strings.TrimSpace(string(out)) != meta.version {
			log.Printf("no Python %s runs here (%s); the stdlib has no .pyc files and compiles on import", meta.version, python)
		} else {
			log.Printf("compile .pyc files with %s, optimization levels %s", python, formatLevels(o.pycLevels))
			driver := filepath.Join(o.work, "pythago_compileall.py")
			if err := os.WriteFile(driver, []byte(compileallDriver), 0o644); err != nil {
				return err
			}
			cmd := exec.Command(python, compileallArgs(driver, o.pycLevels, stage, stdlibCodeDir(meta))...)
			cmd.Stdout, cmd.Stderr = io.Discard, io.Discard // a few files are syntax-error fixtures
			cmd.Run()
			o.pycCompiled = o.pycLevels
		}
	}

	zipPath := filepath.Join(o.out, "stdlib_"+o.goos+"_"+o.goarch+".zip")
	f, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	files := 0
	err = filepath.WalkDir(stage, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(stage, p)
		// Stored, not deflated: py serves stored entries in place from the embedded bytes.
		w, err := zw.CreateHeader(&zip.FileHeader{Name: filepath.ToSlash(rel), Method: zip.Store})
		if err != nil {
			return err
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(w, src)
		files++
		return err
	})
	if err == nil {
		err = zw.Close()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	st, _ := os.Stat(zipPath)
	log.Printf("stdlib: %d files, %d MB", files, st.Size()>>20)
	return nil
}

// compileallArgs is the command line, after the Python executable, that compiles the
// .pyc files of the tree dir at the given optimization levels with the compileallDriver
// script at driver, recording each module as under codeDir rather than dir in its code
// objects' co_filename.
func compileallArgs(driver string, levels []int, dir, codeDir string) []string {
	args := []string{"-I", driver, "-q", "-j0", "--invalidation-mode", "unchecked-hash"}
	for _, l := range levels {
		args = append(args, "-o", strconv.Itoa(l))
	}
	return append(args, "-d", codeDir, dir)
}

// stdlibCodeDir is the directory the stdlib's .pyc files name their modules under
// (co_filename): where py mounts the registered stdlib (its fsRoot, then
// lib/pythonLibDir()), so that the bytes do not depend on the work directory and py's
// loader, which sets co_filename to the module's path at load (_imp._fix_co_filename),
// finds it already set. A tree served elsewhere (Config.Files, Config.Stdlib) gets its own
// path from the loader as before, as does a stdlib compiled on a Windows host (compileall
// joins the rest of the path with backslashes there).
func stdlibCodeDir(meta pbsMeta) string { return "/pythago-fs/lib/python" + meta.pyver() }

// compileallDriver runs compileall's command line (python driver.py <compileall
// arguments>), compiling each module in a process of its own, with a garbage collection
// right before each code object is marshalled. marshal sets FLAG_REF on an object that has
// another reference when it is written (w_ref, Python/marshal.c), so a .pyc's bytes depend
// on every reference that is alive at that moment:
//   - On a free-threaded build every code object has deferred reference counting and is
//     freed only by the garbage collector; 3.14 compiles the generator expression of
//     tuple(...), all(...) and any(...) twice and keeps one, so the other holds references
//     to the tuples and bytes they share until a collection, which runs when the process's
//     memory has grown, and 1 to 3 stdlib .pyc files differ between two runs. Hence the
//     collection.
//   - Equal constants are shared or not depending on what the process compiled before:
//     3.15's webbrowser.py has the frozenset {"http", "https"} in two methods, which share
//     one object unless the process compiled pydoc.py first (both builds; 3.13 and 3.14 do
//     the same, but their stdlib has no such pair). compileall -j0 hands each worker
//     process modules four at a time, to whichever is free, so its .pyc differed between
//     two runs about one time in four. Hence a fresh process for each module: the bytes
//     then depend on the module alone. compileall's workers stay, but each forks a child
//     per module and compiles nothing itself, so every child starts from the same state.
//     Where there is no fork (Windows), the pool replaces its worker after each module
//     instead (max_tasks_per_child=1, chunks of one); that is how every platform did it at
//     first, and it costs much more: the pool starts the replacements one at a time
//     (forkserver round trips from its management thread), so on a 4-core GitHub runner
//     the stdlib took 3-4 s on 3.13, 13-17 s on 3.14t and 7-21 s on 3.15, against 2.3, 3.0
//     and 3.0 s forked, with the same bytes.
//
// The workers import this script as __mp_main__, which applies the collection in them and
// in the children they fork. Workers rather than the main process: the strings the
// compiling process has interned (its imports) decide whether a qualified name's constant
// is the interned string, so compiling in the main process (-j1, whose compileall.main
// imports argparse) writes a few modules (argparse, typing, weakref on 3.13) differently,
// though again the same way every time.
const compileallDriver = `# Written by pythago-dist: compileall with each module compiled in a fresh process and a
# garbage collection before each marshal.dumps.
import gc
import marshal
import os

_dumps = marshal.dumps


def _collect_and_dump(*args):
    gc.collect()
    return _dumps(*args)


marshal.dumps = _collect_and_dump


def _compile_forked(*args, **kwargs):
    import compileall
    import sys

    compile_file = getattr(compileall, "_pythago_compile_file", compileall.compile_file)
    sys.stdout.flush()
    sys.stderr.flush()
    pid = os.fork()
    if pid == 0:
        code = 2
        try:
            code = 0 if compile_file(*args, **kwargs) else 1
        finally:
            sys.stdout.flush()
            sys.stderr.flush()
            os._exit(code)
    return os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1]) == 0


if __name__ == "__main__":
    import compileall
    import concurrent.futures
    import sys

    if hasattr(os, "fork"):
        compileall._pythago_compile_file = compileall.compile_file
        compileall.compile_file = _compile_forked
    else:
        class _OneModulePerProcess(concurrent.futures.ProcessPoolExecutor):
            def __init__(self, *args, **kwargs):
                kwargs["max_tasks_per_child"] = 1
                super().__init__(*args, **kwargs)

            def map(self, fn, *iterables, **kwargs):
                kwargs["chunksize"] = 1
                return super().map(fn, *iterables, **kwargs)

        concurrent.futures.ProcessPoolExecutor = _OneModulePerProcess
    sys.exit(int(not compileall.main()))
`

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

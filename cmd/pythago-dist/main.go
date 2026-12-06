// Command pythago-dist generates a dist package: a CPython native image for one
// (Python version, variant, target), made with bao from a python-build-standalone (PBS)
// release, plus the standard library as an embedded zip. Importing the package registers
// both with package py; programs that import it build with CGO_ENABLED=0 only.
//
//	go get -tool github.com/moriyoshi/pythago/cmd/pythago-dist
//	go tool pythago-dist -python 3.13 -o ./pydist
//
// -target selects the goos/goarch (default: the host's). -mode selects the build:
//
//   - shared (the default): bao, built into pythago-dist, translates the libpython shared
//     object of PBS's install_only archive together with the prebuilt glue (package
//     glue), so no C toolchain is needed for a supported Python version and target.
//     Windows targets keep PBS's DLLs and load them with the Windows loader.
//   - lto (Linux only): LTO-lowers the bitcode libpython of PBS's full archive with a
//     regenerated inittab and links it with the glue; it needs LLVM (-llvm, else
//     $PYTHAGO_LLVM, else fetched into the user cache).
//
// PBS archives are verified against the digests GitHub publishes and cached under the
// user cache directory (-cache). Every package gets the license notices PBS ships in the
// matching full archive (python/licenses) in licenses/: pythago-dist bundles them for its
// default -release; for another release they come from the full archive, which needs
// zstd (see licenseNotices). The stdlib gets .pyc files when a Python of the same version
// runs on this host (-pyc-optimize selects the levels).
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/moriyoshi/pythago/internal/pbs"
	"github.com/moriyoshi/pythago/internal/toolchain"
)

// resolveToolchain fills o.llvm and o.bao (see package toolchain).
func resolveToolchain(o *options, cacheRoot string) error {
	var err error
	if o.llvm, err = toolchain.LLVM(o.llvm, cacheRoot); err != nil {
		return err
	}
	o.bao = toolchain.Bao(o.bao)
	return nil
}

type options struct {
	python, variant, target, release string
	pbs, llvm, bao, sysroot, sdk     string
	work, cache, out, pkg, pycPython string
	pycOptimize                      string // -pyc-optimize, parsed into pycLevels
	pycLevels                        []int  // optimization levels of the stdlib's .pyc files
	pycCompiled                      []int  // the levels packStdlib compiled (none without a Python)
	skipLTO, staticTLS               bool
	goos, goarch, triple             string
	mode, cacheRoot, windowsSDK      string
	llvmResolved                     bool
}

func main() {
	var o options
	flag.StringVar(&o.python, "python", "3.13", "Python version (major.minor)")
	flag.StringVar(&o.variant, "variant", "gil", "gil or freethreaded")
	flag.StringVar(&o.target, "target", runtime.GOOS+"/"+runtime.GOARCH, "goos/goarch")
	flag.StringVar(&o.release, "release", pbs.DefaultRelease, "python-build-standalone release tag")
	flag.StringVar(&o.pbs, "pbs", "", "use this extracted PBS directory (containing PYTHON.json) instead of fetching")
	flag.StringVar(&o.llvm, "llvm", "", "LLVM bin directory (clang, ld.lld, llvm-ar, llvm-nm), at least the PBS clang version (default: $PYTHAGO_LLVM, else fetch LLVM "+toolchain.LLVMVersion+")")
	flag.StringVar(&o.bao, "bao", "", "bao executable to run instead of the bao built into pythago-dist (default: $PYTHAGO_BAO)")
	prebuild := flag.String("prebuild-glue", "", "maintainers: build the shared-object glue objects for every supported target into this directory (glue/prebuilt), and exit")
	printToolchain := flag.Bool("print-toolchain", false, "resolve (and fetch) the toolchain, print llvm=DIR and bao=PATH (empty: built in), and exit")
	flag.StringVar(&o.sysroot, "sysroot", "", "glibc sysroot for a linux target (default / for native builds)")
	flag.StringVar(&o.sdk, "sdk", "", "macOS SDK directory for a darwin target (default: xcrun's, on macOS)")
	flag.StringVar(&o.windowsSDK, "windows-sdk", os.Getenv("PYTHAGO_WINDOWS_SDK"), "directory with Wine's msvcrt/ and windows/ headers and lib/<goarch>/ import libraries (ci/windows-wine.sh sdk), to compile the glue for a windows target without a prebuilt one (default: $PYTHAGO_WINDOWS_SDK)")
	flag.StringVar(&o.work, "work", "", "work directory (default: under the user cache directory)")
	flag.StringVar(&o.cache, "cache", "", "download cache (default: under the user cache directory)")
	flag.StringVar(&o.out, "o", "", "output package directory")
	flag.StringVar(&o.pkg, "package", "", "Go package name (default: the output directory's base name)")
	flag.StringVar(&o.pycPython, "pyc-python", "", "python of the same version to compile the stdlib's .pyc files (default: the PBS python if it runs here; none: skip)")
	flag.StringVar(&o.pycOptimize, "pyc-optimize", defaultPycOptimize, "comma-separated optimization levels to compile the stdlib's .pyc files at: 0 (.pyc, a plain run), 1 (.opt-1.pyc, -O), 2 (.opt-2.pyc, -OO); a level without them compiles each stdlib module from source on import, at every start. 0,1,2 adds about 20 MB")
	flag.StringVar(&o.mode, "mode", "shared", "shared: translate the PBS install_only libpython shared object (no LLVM with a prebuilt glue object); lto: LTO-lower the PBS full archive's bitcode libpython (needs LLVM)")
	flag.BoolVar(&o.staticTLS, "static-tls", false, "experimental: put the image's TLS in glibc static TLS at startup when glibc allows it (bao -linux-static-tls); the package's TLSStatic() reports whether it did")
	flag.BoolVar(&o.skipLTO, "skip-lto", false, "reuse the LTO-lowered libpython.o in the work directory even if its inputs changed")
	flag.Parse()
	if *printToolchain {
		cacheRoot, err := os.UserCacheDir()
		if err == nil {
			err = resolveToolchain(&o, cacheRoot)
		}
		if err != nil {
			log.Fatal("pythago-dist: ", err)
		}
		fmt.Printf("llvm=%s\nbao=%s\n", o.llvm, o.bao)
		return
	}
	if *prebuild != "" {
		o.out = *prebuild // satisfies run's checks; prebuildGlue writes only to the directory
		o.mode = "prebuild"
	}
	if err := run(&o); err != nil {
		log.Fatal("pythago-dist: ", err)
	}
}

func run(o *options) error {
	if o.out == "" {
		return fmt.Errorf("-o is required")
	}
	var ok bool
	if o.goos, o.goarch, ok = strings.Cut(o.target, "/"); !ok {
		return fmt.Errorf("unsupported target %q", o.target)
	}
	var err error
	if o.triple, err = pbs.Triple(o.goos, o.goarch); err != nil {
		return fmt.Errorf("unsupported target %q (linux, darwin or windows, arm64 or amd64)", o.target)
	}
	if o.variant != "gil" && o.variant != "freethreaded" {
		return fmt.Errorf("-variant must be gil or freethreaded")
	}
	if o.pycLevels, err = parsePycOptimize(o.pycOptimize); err != nil {
		return err
	}
	switch o.goos {
	case "linux":
		if (o.goarch != runtime.GOARCH || runtime.GOOS != "linux") && o.sysroot == "" {
			return fmt.Errorf("cross builds need -sysroot")
		}
	case "windows":
		if o.mode != "shared" {
			return fmt.Errorf("windows targets support only -mode shared")
		}
	case "darwin":
		if o.mode != "shared" && o.mode != "prebuild" {
			return fmt.Errorf("darwin targets support only -mode shared")
		}
		if runtime.GOOS != "darwin" && o.sdk == "" {
			return fmt.Errorf("darwin targets built on %s need -sdk (a macOS SDK directory)", runtime.GOOS)
		}
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	o.cacheRoot = cacheRoot
	if o.mode != "lto" && o.mode != "shared" && o.mode != "prebuild" {
		return fmt.Errorf("-mode must be lto or shared")
	}
	o.bao = toolchain.Bao(o.bao)
	key := fmt.Sprintf("%s-%s-%s-%s", o.python, o.variant, o.goarch, o.release)
	if o.mode == "shared" {
		key += "-shared"
	}
	if o.goos == "windows" {
		key += "-windows"
	}
	if o.cache == "" {
		o.cache = filepath.Join(cacheRoot, "pythago-dist", "downloads")
	}
	if o.work == "" {
		o.work = filepath.Join(cacheRoot, "pythago-dist", "work", key)
	}
	if o.pkg == "" {
		o.pkg = goIdent(filepath.Base(o.out))
	}
	for _, p := range []*string{&o.out, &o.work, &o.cache} {
		if *p, err = filepath.Abs(*p); err != nil {
			return err
		}
	}
	switch o.mode {
	case "shared":
		if o.goos == "windows" {
			return runWindows(o)
		}
		return runShared(o)
	case "prebuild":
		return prebuildGlue(o, o.out)
	}
	if err := o.needLLVM(); err != nil {
		return err
	}

	pbs := o.pbs
	if pbs == "" {
		if pbs, err = fetch(o); err != nil {
			return err
		}
	}
	meta, err := readMeta(pbs)
	if err != nil {
		return err
	}
	licenses, err := licenseNotices(o)
	if err != nil {
		return err
	}
	log.Printf("PBS: Python %s%s (%s)%s", meta.version, meta.abiTag, meta.target, meta.floorNote())
	archive, err := buildArchive(o, pbs, meta)
	if err != nil {
		return err
	}
	if err := runBao(o, pbs, meta, archive); err != nil {
		return err
	}
	if err := packStdlib(o, filepath.Join(pbs, "install", "lib", "python"+meta.pyver()), filepath.Join(pbs, "install", "bin", "python3"), meta); err != nil {
		return err
	}
	return emit(o, licenses, meta, false)
}

// needLLVM resolves LLVM (see package toolchain) when something must be compiled.
func (o *options) needLLVM() error {
	if o.llvmResolved {
		return nil
	}
	dir, err := toolchain.LLVM(o.llvm, o.cacheRoot)
	if err != nil {
		return err
	}
	if o.llvm, err = filepath.Abs(dir); err != nil {
		return err
	}
	o.llvmResolved = true
	return nil
}

// defaultPycOptimize is -pyc-optimize's default: level 0 only, as before the flag.
const defaultPycOptimize = "0"

// parsePycOptimize parses -pyc-optimize: distinct levels 0, 1 or 2, comma-separated, in
// any order. The result is sorted.
func parsePycOptimize(s string) ([]int, error) {
	var levels []int
	for f := range strings.SplitSeq(s, ",") {
		f = strings.TrimSpace(f)
		if len(f) != 1 || f[0] < '0' || f[0] > '2' {
			return nil, fmt.Errorf("-pyc-optimize %q: want levels 0, 1 or 2, comma-separated", s)
		}
		if l := int(f[0] - '0'); !slices.Contains(levels, l) {
			levels = append(levels, l)
		}
	}
	slices.Sort(levels)
	return levels, nil
}

// formatLevels formats optimization levels as -pyc-optimize takes them.
func formatLevels(levels []int) string {
	s := make([]string, len(levels))
	for i, l := range levels {
		s[i] = strconv.Itoa(l)
	}
	return strings.Join(s, ",")
}

// goIdent turns a directory name into a Go package name.
func goIdent(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9' && b.Len() > 0, r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "pythondist"
	}
	return b.String()
}

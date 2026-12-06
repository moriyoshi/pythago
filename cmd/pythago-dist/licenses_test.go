package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moriyoshi/pythago/internal/pbs"
)

// fakeFullArchive returns a .tar.zst of files, compressed with the zstd command.
func fakeFullArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(files[name]))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("zstd", "-q", "-c")
	cmd.Stdin = &buf
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// licenseRelease sets up a download cache whose release metadata lists the full archive
// for 3.13 linux/arm64 with digest, served by an HTTP server that counts its requests.
func licenseRelease(t *testing.T, archive []byte, digest string) (*options, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	o := &options{python: "3.13", variant: "gil", goos: "linux", goarch: "arm64",
		triple: "aarch64-unknown-linux-gnu", release: "20990101", cache: t.TempDir()}
	name := "cpython-3.13.99+20990101-aarch64-unknown-linux-gnu-pgo+lto-full.tar.zst"
	if digest == "" {
		sum := sha256.Sum256(archive)
		digest = hex.EncodeToString(sum[:])
	}
	meta, _ := json.Marshal(map[string]any{"assets": []map[string]string{
		{"name": name, "digest": "sha256:" + digest, "browser_download_url": srv.URL + "/" + name},
	}})
	if err := os.WriteFile(filepath.Join(o.cache, "release-astral-sh_python-build-standalone-20990101.json"), meta, 0o644); err != nil {
		t.Fatal(err)
	}
	return o, &hits
}

// keys lists m's file names, sorted.
func keys(m map[string][]byte) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// cacheEntries lists the download cache's entries.
func cacheEntries(t *testing.T, dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestLicenseNotices checks, for a release without bundled notices, that licenseNotices
// reads python/licenses, and nothing else, out of a full archive streamed from the
// release, caches only those files, and serves the next call from that cache without a
// request.
func TestLicenseNotices(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("no zstd on PATH")
	}
	archive := fakeFullArchive(t, map[string]string{
		"python/PYTHON.json":                    "{}",
		"python/install/lib/python3.13/LICENSE": "not a notice",
		"python/licenses/LICENSE.cpython.txt":   "PSF LICENSE AGREEMENT",
		"python/licenses/LICENSE.openssl-3.txt": "Apache License",
		"python/licenses/LICENSE.zlib.txt":      "zlib License",
	})
	o, hits := licenseRelease(t, archive, "")
	files, err := licenseNotices(o)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"LICENSE.cpython.txt", "LICENSE.openssl-3.txt", "LICENSE.zlib.txt"}
	if got := keys(files); !slices.Equal(got, want) {
		t.Errorf("notices %v, want %v", got, want)
	}
	if got := string(files["LICENSE.openssl-3.txt"]); got != "Apache License" {
		t.Errorf("LICENSE.openssl-3.txt = %q", got)
	}
	// Only the notices are kept, not the archive.
	entries := cacheEntries(t, o.cache)
	if len(entries) != 2 || !strings.HasSuffix(entries[0], "-pgo+lto-full-licenses") {
		t.Errorf("cache holds %v, want the release metadata and the notices", entries)
	}
	if again, err := licenseNotices(o); err != nil || !slices.Equal(keys(again), want) || hits.Load() != 1 {
		t.Errorf("second call: %v, %v after %d requests; want %v from the cache after 1", keys(again), err, hits.Load(), want)
	}

	// emitCommon writes them to licenses/, and the cgo guard.
	o.out, o.pkg = t.TempDir(), "pydist"
	if err := emitCommon(o, files); err != nil {
		t.Fatal(err)
	}
	if got := cacheEntries(t, filepath.Join(o.out, "licenses")); !slices.Equal(got, want) {
		t.Errorf("licenses/ holds %v, want %v", got, want)
	}
	guard, err := os.ReadFile(filepath.Join(o.out, cgoGuardFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"\n//go:build cgo\n", "\npackage pydist\n", "pythago_requires_CGO_ENABLED_0"} {
		if !strings.Contains(string(guard), s) {
			t.Errorf("%s lacks %q:\n%s", cgoGuardFile, s, guard)
		}
	}
}

// TestLicenseNoticesFail checks that licenseNotices fails, and caches nothing, for a
// release without bundled notices when the archive's digest does not match, it has no
// notices or none for CPython, or there is no zstd to read it.
func TestLicenseNoticesFail(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("no zstd on PATH")
	}
	good := map[string]string{"python/licenses/LICENSE.cpython.txt": "PSF"}
	for _, c := range []struct {
		name   string
		files  map[string]string
		digest string
		path   string
		want   string
	}{
		{"digest", good, strings.Repeat("0", 64), "", "sha256"},
		{"none", map[string]string{"python/install/LICENSE.txt": "PSF"}, "", "", "no license notices"},
		{"no cpython", map[string]string{"python/licenses/LICENSE.zlib.txt": "zlib"}, "", "", "no LICENSE.cpython.txt"},
		{"no zstd", good, "", t.TempDir(), "no bundled license notices for 3.13-gil-linux-arm64 of PBS release 20990101 (pythago-dist bundles those of release " + pbs.DefaultRelease + "); with zstd on PATH"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, hits := licenseRelease(t, fakeFullArchive(t, c.files), c.digest)
			if c.path != "" {
				t.Setenv("PATH", c.path)
			}
			if files, err := licenseNotices(o); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("licenseNotices = %v, %v; want an error with %q", keys(files), err, c.want)
			}
			if entries := cacheEntries(t, o.cache); len(entries) != 1 {
				t.Errorf("cache holds %v, want only the release metadata", entries)
			}
			if c.path != "" && hits.Load() != 0 {
				t.Errorf("%d requests without zstd, want none", hits.Load())
			}
		})
	}
}

// TestBundledNotices checks that every target bundled for pbs.DefaultRelease gets its
// notices from the bundle: without zstd, the network or anything in the download cache.
// Fetching the release metadata would write it to the cache (or fail offline).
func TestBundledNotices(t *testing.T) {
	idx, ok := pbs.BundledIndex(pbs.DefaultRelease)
	if !ok {
		t.Fatalf("no notices bundled for release %s", pbs.DefaultRelease)
	}
	t.Setenv("PATH", t.TempDir())
	for _, python := range []string{"3.13", "3.14", "3.15"} {
		for _, variant := range []string{"gil", "freethreaded"} {
			for _, target := range []string{"linux/arm64", "linux/amd64", "darwin/arm64", "darwin/amd64", "windows/arm64", "windows/amd64"} {
				o := &options{python: python, variant: variant, target: target, release: pbs.DefaultRelease, cache: t.TempDir()}
				o.goos, o.goarch, _ = strings.Cut(target, "/")
				o.triple, _ = pbs.Triple(o.goos, o.goarch)
				key := pbs.NoticesKey(python, variant == "freethreaded", o.goos, o.goarch)
				if _, ok := idx.Targets[key]; !ok {
					t.Errorf("%s: not bundled", key)
					continue
				}
				files, err := licenseNotices(o)
				if err != nil {
					t.Errorf("%s: %v", key, err)
					continue
				}
				for _, name := range []string{"cpython", "openssl-3", "libffi", "sqlite", "zlib", "mpdecimal", "expat", "bzip2", "liblzma", "zstd"} {
					if len(files["LICENSE."+name+".txt"]) == 0 {
						t.Errorf("%s: no LICENSE.%s.txt among %v", key, name, keys(files))
					}
				}
				if entries := cacheEntries(t, o.cache); len(entries) != 0 {
					t.Errorf("%s: the download cache holds %v, want nothing", key, entries)
				}
			}
		}
	}
}

// TestBundledNoticesMatchArchives compares the bundled notices with those of the full
// archives extracted in this host's pythago-dist download cache (lto mode extracts them),
// or cached by pythago-dist from an earlier release, byte for byte. Targets without one
// are skipped; internal/mknotices -check compares them all.
func TestBundledNoticesMatchArchives(t *testing.T) {
	idx, _ := pbs.BundledIndex(pbs.DefaultRelease)
	root, err := os.UserCacheDir()
	if err != nil {
		t.Skip(err)
	}
	cache := filepath.Join(root, "pythago-dist", "downloads")
	compared := 0
	for key, target := range idx.Targets {
		base := strings.TrimSuffix(target.Asset, ".tar.zst")
		var from string
		var archived map[string][]byte
		for _, dir := range []string{filepath.Join(cache, base, "python", "licenses"), filepath.Join(cache, base+"-licenses")} {
			if archived, err = readNotices(dir, dir); err == nil {
				from = dir
				break
			}
		}
		if from == "" {
			continue
		}
		compared++
		bundled, _, _ := pbs.BundledNotices(pbs.DefaultRelease, key)
		if !slices.Equal(keys(bundled), keys(archived)) {
			t.Errorf("%s: bundled %v, %s holds %v", key, keys(bundled), from, keys(archived))
		}
		for name, data := range archived {
			if b, ok := bundled[name]; ok && !bytes.Equal(b, data) {
				t.Errorf("%s: bundled %s differs from %s's", key, name, from)
			}
		}
	}
	if compared == 0 {
		t.Skipf("no full archive of release %s extracted in %s", pbs.DefaultRelease, cache)
	}
	t.Logf("%d of %d bundled targets compared with %s", compared, len(idx.Targets), cache)
}

// TestTestImageLicenses checks the package that ci/lib.sh generated in .work/testimage:
// its licenses/ holds PBS's notices, CPython's and the bundled libraries' among them, and
// it has the cgo guard. It is skipped where the test runs without the source tree.
func TestTestImageLicenses(t *testing.T) {
	image := filepath.Join("..", "..", ".work", "testimage")
	if _, err := os.Stat(filepath.Join(image, "go.mod")); err != nil {
		t.Skip("no test image in", image)
	}
	for _, name := range []string{"cpython", "openssl-3", "libffi", "sqlite", "zlib", "mpdecimal", "expat", "bzip2", "liblzma"} {
		st, err := os.Stat(filepath.Join(image, "licenses", "LICENSE."+name+".txt"))
		if err != nil || st.Size() == 0 {
			t.Errorf("test image: no license notice for %s (%v)", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(image, cgoGuardFile)); err != nil {
		t.Errorf("test image: %v", err)
	}
}

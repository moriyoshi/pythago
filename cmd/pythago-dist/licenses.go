package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/moriyoshi/pythago/internal/pbs"
)

// licenseNotices returns the license notices that PBS ships in the full archive the
// target's build is made from (python/licenses: CPython's LICENSE.cpython.txt and one
// LICENSE.<component>.txt for each library it bundles), file name to contents.
// install_only archives, which the shared and Windows modes use, have none. They come from
// the first of:
//   - the -pbs directory's licenses;
//   - the notices bundled in package pbs (pbs.DefaultRelease's), which need neither the
//     network nor zstd;
//   - the full archive extracted in the download cache (lto mode extracts it);
//   - <cache>/<full archive>-licenses, from an earlier run or put there by the user;
//   - the full archive itself, read once through the zstd command if it is on PATH
//     (pbs.Release.ExtractNotices), into that cache directory.
func licenseNotices(o *options) (map[string][]byte, error) {
	if o.pbs != "" {
		return readNotices(filepath.Join(o.pbs, "licenses"), o.pbs)
	}
	ft := o.variant == "freethreaded"
	key := pbs.NoticesKey(o.python, ft, o.goos, o.goarch)
	if files, t, ok := pbs.BundledNotices(o.release, key); ok {
		log.Printf("license notices: bundled, from %s", t.Asset)
		return files, nil
	}
	rel := pbs.Release{Tag: o.release, Cache: o.cache, Log: log.Printf}
	a, err := rel.Find(o.python, o.triple, pbs.FullFlavor(o.goos, ft))
	if err != nil {
		return nil, fmt.Errorf("license notices: %w", err)
	}
	base := strings.TrimSuffix(a.Name, ".tar.zst")
	if files, err := readNotices(filepath.Join(o.cache, base, "python", "licenses"), a.Name); err == nil {
		return files, nil
	}
	dir := filepath.Join(o.cache, base+"-licenses")
	if files, err := readNotices(dir, a.Name); err == nil {
		return files, nil
	}
	zstd, err := exec.LookPath("zstd")
	if err != nil {
		return nil, fmt.Errorf("no bundled license notices for %s of PBS release %s (pythago-dist bundles those of release %s); "+
			"with zstd on PATH, pythago-dist reads them from %s once. Or put that archive's python/licenses files in %s, "+
			"or pass -pbs with the extracted archive", key, o.release, pbs.DefaultRelease, a.Name, dir)
	}
	log.Printf("license notices: reading %s", a.Name)
	if err := rel.ExtractNotices(a, zstd, dir); err != nil {
		return nil, err
	}
	files, err := readNotices(dir, a.Name)
	if err != nil {
		os.RemoveAll(dir)
	}
	return files, err
}

// readNotices reads the license notices in dir, and fails unless CPython's is among them;
// from names where they came from.
func readNotices(dir, from string) (map[string][]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no license notices (python/licenses) in %s", from)
	}
	files := map[string][]byte{}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		if files[e.Name()], err = os.ReadFile(filepath.Join(dir, e.Name())); err != nil {
			return nil, err
		}
	}
	if _, ok := files[pbs.CPythonNotice]; !ok {
		return nil, fmt.Errorf("no %s among the license notices (python/licenses) in %s", pbs.CPythonNotice, from)
	}
	return files, nil
}

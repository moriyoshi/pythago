// Command mknotices writes the license notices that package pbs bundles: those of the PBS
// full archives (python/licenses) of one release, for each Python version, variant and
// target pythago-dist supports, each distinct file once (blobs/<sha256 prefix>-<name>)
// with an index of the sets (index.json). Maintainers run it when pbs.DefaultRelease
// changes (go generate ./internal/pbs), and with -check to verify the bundle against the
// archives. It reads every archive once, about 3 GB for a release: from the download cache
// if a verified copy is there, else from GitHub without keeping it. It needs the zstd
// command.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/moriyoshi/pythago/internal/pbs"
)

var targets = []struct{ goos, goarch string }{
	{"linux", "arm64"}, {"linux", "amd64"}, {"darwin", "arm64"}, {"darwin", "amd64"},
	{"windows", "arm64"}, {"windows", "amd64"},
}

func main() {
	release := flag.String("release", pbs.DefaultRelease, "PBS release tag")
	versions := flag.String("python", "3.13,3.14,3.15", "comma-separated Python versions")
	out := flag.String("o", "licenses", "bundle directory; the release's notices go to <dir>/<release>")
	cache := flag.String("cache", "", "download cache (default: pythago-dist's, under the user cache directory)")
	check := flag.Bool("check", false, "write nothing; fail if the bundle differs from the archives")
	jobs := flag.Int("j", 4, "archives read at once")
	flag.Parse()
	if *cache == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			log.Fatal(err)
		}
		*cache = filepath.Join(dir, "pythago-dist", "downloads")
	}
	if err := run(*release, strings.Split(*versions, ","), *out, *cache, *check, *jobs); err != nil {
		log.Fatal("mknotices: ", err)
	}
}

type job struct {
	key string
	a   pbs.Asset
	dir string
}

func run(release string, versions []string, out, cache string, check bool, jobs int) error {
	zstd, err := exec.LookPath("zstd")
	if err != nil {
		return err
	}
	rel := pbs.Release{Tag: release, Cache: cache, Log: log.Printf}
	tmp, err := os.MkdirTemp(cache, "mknotices-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var todo []job
	for _, v := range versions {
		for _, ft := range []bool{false, true} {
			for _, t := range targets {
				triple, err := pbs.Triple(t.goos, t.goarch)
				if err != nil {
					return err
				}
				a, err := rel.Find(v, triple, pbs.FullFlavor(t.goos, ft))
				if err != nil {
					return err
				}
				key := pbs.NoticesKey(v, ft, t.goos, t.goarch)
				todo = append(todo, job{key, a, filepath.Join(tmp, key)})
			}
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, len(todo))
	sem := make(chan struct{}, jobs)
	for i, j := range todo {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = rel.ExtractNotices(j.a, zstd, j.dir)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	idx := pbs.NoticesIndex{Release: release, Targets: map[string]pbs.NoticesTarget{}, Sets: map[string]map[string]string{}}
	blobs := map[string][]byte{}
	for _, j := range todo {
		entries, err := os.ReadDir(j.dir)
		if err != nil {
			return err
		}
		set := map[string]string{}
		var lines []string
		for _, e := range entries {
			if !e.Type().IsRegular() {
				return fmt.Errorf("%s: python/licenses/%s is not a file", j.a.Name, e.Name())
			}
			data, err := os.ReadFile(filepath.Join(j.dir, e.Name()))
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			blob := hex.EncodeToString(sum[:8]) + "-" + e.Name()
			blobs[blob], set[e.Name()] = data, blob
			lines = append(lines, e.Name()+"\x00"+blob+"\n")
		}
		if _, ok := set[pbs.CPythonNotice]; !ok {
			return fmt.Errorf("%s: no python/licenses/%s", j.a.Name, pbs.CPythonNotice)
		}
		sort.Strings(lines)
		sum := sha256.Sum256([]byte(strings.Join(lines, "")))
		id := hex.EncodeToString(sum[:6])
		idx.Sets[id] = set
		idx.Targets[j.key] = pbs.NoticesTarget{Asset: j.a.Name, Digest: j.a.Digest, Set: id}
	}
	index, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	gen := filepath.Join(tmp, "out")
	if err := os.MkdirAll(filepath.Join(gen, "blobs"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(gen, "index.json"), append(index, '\n'), 0o644); err != nil {
		return err
	}
	for name, data := range blobs {
		if err := os.WriteFile(filepath.Join(gen, "blobs", name), data, 0o644); err != nil {
			return err
		}
	}
	dst := filepath.Join(out, release)
	if check {
		if diff := compareTrees(gen, dst); len(diff) > 0 {
			return fmt.Errorf("%s differs from the archives:\n\t%s", dst, strings.Join(diff, "\n\t"))
		}
		log.Printf("%s matches the archives (%d targets, %d sets, %d files)", dst, len(idx.Targets), len(idx.Sets), len(blobs))
		return nil
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if err := os.Rename(gen, dst); err != nil {
		return err
	}
	log.Printf("wrote %s (%d targets, %d sets, %d files)", dst, len(idx.Targets), len(idx.Sets), len(blobs))
	return nil
}

// compareTrees lists the files that differ between directories a and b.
func compareTrees(a, b string) []string {
	files := func(root string) map[string][]byte {
		m := map[string][]byte{}
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				rel, _ := filepath.Rel(root, p)
				m[filepath.ToSlash(rel)], _ = os.ReadFile(p)
			}
			return nil
		})
		return m
	}
	fa, fb := files(a), files(b)
	var diff []string
	for name, data := range fa {
		if old, ok := fb[name]; !ok {
			diff = append(diff, "missing "+name)
		} else if !bytes.Equal(old, data) {
			diff = append(diff, "differs "+name)
		}
	}
	for name := range fb {
		if _, ok := fa[name]; !ok {
			diff = append(diff, "stale "+name)
		}
	}
	slices.Sort(diff)
	return diff
}

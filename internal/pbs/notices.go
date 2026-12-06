package pbs

import (
	"archive/tar"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

//go:generate go run ./internal/mknotices -o licenses

// CPythonNotice is CPython's own license notice among PBS's.
const CPythonNotice = "LICENSE.cpython.txt"

// noticesDir is the archive directory that holds the license notices of a full archive.
const noticesDir = "python/licenses/"

// The license notices of the full archives of DefaultRelease (python/licenses), for the
// versions, variants and targets in its index, so that pythago-dist needs neither the
// full archives nor zstd for them. internal/mknotices writes them (go generate) and checks
// them against the archives (-check).
//
//go:embed licenses
var bundled embed.FS

// NoticesIndex is licenses/<release>/index.json: each target's set of notices, and the
// files of the sets. A file's text is in blobs/<blob>, stored once.
type NoticesIndex struct {
	Release string                       `json:"release"`
	Targets map[string]NoticesTarget     `json:"targets"` // by NoticesKey
	Sets    map[string]map[string]string `json:"sets"`    // set → file name → blob
}

// NoticesTarget is the full archive a target's notices come from, and their set.
type NoticesTarget struct {
	Asset  string `json:"asset"`
	Digest string `json:"digest"`
	Set    string `json:"set"`
}

// NoticesKey names a target in a NoticesIndex: "3.13-gil-linux-arm64".
func NoticesKey(version string, freethreaded bool, goos, goarch string) string {
	variant := "gil"
	if freethreaded {
		variant = "freethreaded"
	}
	return version + "-" + variant + "-" + goos + "-" + goarch
}

// BundledIndex returns the index of the notices bundled for release, if any.
func BundledIndex(release string) (NoticesIndex, bool) {
	var idx NoticesIndex
	data, err := bundled.ReadFile("licenses/" + release + "/index.json")
	if err != nil {
		return idx, false
	}
	if err := json.Unmarshal(data, &idx); err != nil {
		panic("pbs: bundled " + release + "/index.json: " + err.Error())
	}
	return idx, true
}

// BundledNotices returns the license notices bundled for release and the target named by
// key (NoticesKey), file name to contents, and the full archive they come from.
func BundledNotices(release, key string) (map[string][]byte, NoticesTarget, bool) {
	idx, ok := BundledIndex(release)
	if !ok {
		return nil, NoticesTarget{}, false
	}
	t, ok := idx.Targets[key]
	if !ok {
		return nil, NoticesTarget{}, false
	}
	files := map[string][]byte{}
	for name, blob := range idx.Sets[t.Set] {
		data, err := bundled.ReadFile("licenses/" + release + "/blobs/" + blob)
		if err != nil {
			panic("pbs: bundled notices: " + err.Error())
		}
		files[name] = data
	}
	return files, t, true
}

// ExtractNotices writes the license notices (python/licenses) of full archive a to dst,
// reading it once through the zstd command: from the cache if a verified download is
// there, else from GitHub without keeping it. dst is written only once the archive's
// digest checks out.
func (r Release) ExtractNotices(a Asset, zstd, dst string) error {
	if !strings.HasSuffix(a.Name, ".tar.zst") {
		return fmt.Errorf("%s: want a .tar.zst archive", a.Name)
	}
	tmp := dst + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	err := r.Stream(a, func(rd io.Reader) error { return extractNotices(zstd, rd, tmp) })
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.RemoveAll(tmp)
	}
	return err
}

// extractNotices decompresses the .tar.zst stream r with zstd and writes the regular files
// under python/licenses/ to dst (created even if there are none), reading all of r.
func extractNotices(zstd string, r io.Reader, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	cmd := exec.Command(zstd, "-d", "-q", "-c", "--long=31")
	cmd.Stdin, cmd.Stderr = r, os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = copyNotices(tar.NewReader(out), dst)
	// Read zstd's output to the end, so that it reads all of r.
	if _, cerr := io.Copy(io.Discard, out); err == nil {
		err = cerr
	}
	if werr := cmd.Wait(); err == nil && werr != nil {
		err = fmt.Errorf("zstd: %w", werr)
	}
	return err
}

func copyNotices(tr *tar.Reader, dst string) error {
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		rel, ok := strings.CutPrefix(path.Clean(h.Name), noticesDir)
		if !ok || h.Typeflag != tar.TypeReg {
			continue
		}
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("unsafe path %q in archive", h.Name)
		}
		p := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		f, err := os.Create(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}

package pbs

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"strings"
	"testing"
)

// TestBundledIndex checks the bundle's consistency: each target names a set and a full
// archive of the release, each set holds CPython's notice, each blob a set names exists
// and is named after its content's digest and file name, and no blob is unused.
func TestBundledIndex(t *testing.T) {
	idx, ok := BundledIndex(DefaultRelease)
	if !ok {
		t.Fatalf("no notices bundled for release %s", DefaultRelease)
	}
	if idx.Release != DefaultRelease {
		t.Errorf("index of release %q, want %q", idx.Release, DefaultRelease)
	}
	used := map[string]bool{}
	for key, target := range idx.Targets {
		set, ok := idx.Sets[target.Set]
		if !ok {
			t.Errorf("%s: no set %s", key, target.Set)
		}
		if _, ok := set[CPythonNotice]; !ok {
			t.Errorf("%s: no %s", key, CPythonNotice)
		}
		if !strings.Contains(target.Asset, "+"+DefaultRelease+"-") || !strings.HasPrefix(target.Digest, "sha256:") {
			t.Errorf("%s: asset %q, digest %q", key, target.Asset, target.Digest)
		}
	}
	dir := "licenses/" + DefaultRelease + "/blobs/"
	for id, set := range idx.Sets {
		for name, blob := range set {
			data, err := bundled.ReadFile(dir + blob)
			if err != nil {
				t.Errorf("set %s: %v", id, err)
				continue
			}
			sum := sha256.Sum256(data)
			if want := hex.EncodeToString(sum[:8]) + "-" + name; blob != want {
				t.Errorf("set %s: %s is %s", id, name, blob)
			}
			used[blob] = true
		}
	}
	blobs, err := fs.ReadDir(bundled, strings.TrimSuffix(dir, "/"))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range blobs {
		if !used[b.Name()] {
			t.Errorf("blob %s is in no set", b.Name())
		}
	}
}

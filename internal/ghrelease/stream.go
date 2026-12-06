package ghrelease

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Stream calls fn with a's contents: from the cache if a verified copy of the download is
// there, else from the network, without keeping it. Once fn returns, the rest of the
// download is read and its sha256 digest checked against the release metadata's; a
// mismatch is an error, so the caller should commit what fn wrote only when Stream
// returns nil.
func (r Release) Stream(a Asset, fn func(io.Reader) error) error {
	want, ok := strings.CutPrefix(a.Digest, "sha256:")
	if !ok {
		return fmt.Errorf("%s: no sha256 digest in the release metadata", a.Name)
	}
	if file := filepath.Join(r.Cache, a.Name); fileDigest(file) == want {
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		defer f.Close()
		return fn(f)
	}
	r.logf("stream %s", a.Name)
	resp, err := get(a.URL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", a.URL, resp.Status)
	}
	h := sha256.New()
	body := io.TeeReader(resp.Body, h)
	if err := fn(body); err != nil {
		return fmt.Errorf("%s: %w", a.Name, err)
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		return fmt.Errorf("%s: %w", a.Name, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s: sha256 %s, want %s", a.Name, got, want)
	}
	return nil
}

func fileDigest(file string) string {
	d, _ := sha256File(file)
	return d
}

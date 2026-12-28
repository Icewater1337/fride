// Package release downloads FrIDE's own binaries from a GitHub release. The
// release workflow publishes one per platform, fride_<GOOS>_<GOARCH>, and
// their checksums in SHA256SUMS.
package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// API is where the releases are described.
const API = "https://api.github.com/repos/Icewater1337/fride/releases"

// Latest and Tag are the addresses of the newest release and of the one with
// a tag.
func Latest() string        { return API + "/latest" }
func Tag(tag string) string { return API + "/tags/" + tag }

// Release is a release as GitHub describes it.
type Release struct {
	Tag    string  `json:"tag_name"`
	Assets []Asset `json:"assets"`
}

// Asset is one of its files.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// Get reads the description at url.
func Get(ctx context.Context, url string) (Release, error) {
	var rel Release
	err := get(ctx, url, func(r io.Reader) error { return json.NewDecoder(r).Decode(&rel) })
	return rel, err
}

func (r Release) url(name string) string {
	for _, a := range r.Assets {
		if a.Name == name {
			return a.URL
		}
	}
	return ""
}

// Download puts the release's binary for a platform into a new file in dir,
// executable, and returns its path. It is checked against SHA256SUMS. The
// file is the caller's to move or remove.
func (r Release) Download(ctx context.Context, goos, goarch, dir string) (file string, err error) {
	want := "fride_" + goos + "_" + goarch
	url, sumsURL := r.url(want), r.url("SHA256SUMS")
	if url == "" {
		return "", fmt.Errorf("release %s has no %s", r.Tag, want)
	}
	// Refuse a release without checksums rather than skip the check: every
	// release the workflow publishes has them, and an asset that went missing
	// must not switch verification off.
	if sumsURL == "" {
		return "", fmt.Errorf("release %s has no SHA256SUMS", r.Tag)
	}
	sum := ""
	err = get(ctx, sumsURL, func(r io.Reader) error {
		b, err := io.ReadAll(io.LimitReader(r, 1<<20))
		for _, line := range bytes.Split(b, []byte("\n")) {
			// sha256sum prints "<hex>  <name>", or "<hex> *<name>" in binary mode.
			if f := strings.Fields(string(line)); len(f) == 2 && strings.TrimPrefix(f[1], "*") == want {
				sum = f[0]
			}
		}
		return err
	})
	if err != nil {
		return "", err
	}
	if sum == "" {
		return "", fmt.Errorf("SHA256SUMS of release %s lists no %s", r.Tag, want)
	}
	tmp, err := os.CreateTemp(dir, ".fride-update-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	err = get(ctx, url, func(r io.Reader) error { _, err := io.Copy(io.MultiWriter(tmp, h), r); return err })
	if got := hex.EncodeToString(h.Sum(nil)); err == nil && !strings.EqualFold(got, sum) {
		err = fmt.Errorf("the downloaded %s does not match SHA256SUMS: %s, want %s", want, got, sum)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	return tmp.Name(), err
}

func get(ctx context.Context, url string, read func(io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, res.Status)
	}
	return read(res.Body)
}

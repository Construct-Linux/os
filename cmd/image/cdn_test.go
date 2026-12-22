package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/update"
)

// The test CDN serves each channel's signed index, and a release file as a redirect to the file,
// as the update CDN does to GitHub: stable lists v1 alone. Its indexes are made as a release's are
// (release:index, channel-index): a release whose SHA256SUMS the release key did not sign is
// refused, not offered. Its releases are test builds, versioned by their time.
func TestUpdateCDN(t *testing.T) {
	key, other := newTestRelease(t), newTestRelease(t)
	pubring, err := os.ReadFile(key.pubring)
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{"v1": "20261004.093015", "v2": "20261004.101500"}
	releases := func(signers map[string]testRelease) string {
		dir := t.TempDir()
		for v, ver := range versions {
			rel := filepath.Join(dir, v+".release")
			if err := os.MkdirAll(rel, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(rel, "SHA256SUMS"), []byte(releaseSums(ver)), 0o644); err != nil {
				t.Fatal(err)
			}
			signers[v].sign(t, filepath.Join(rel, "SHA256SUMS"))
			if err := os.WriteFile(filepath.Join(rel, "construct_"+ver+".efi"), []byte("kernel "+ver), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	if c, err := newUpdateCDN(releases(map[string]testRelease{"v1": key, "v2": other}), versions, key.key, key.pubring); err == nil {
		c.srv.Close()
		t.Error("v2, which another key signed: offered on testing")
	}
	c, err := newUpdateCDN(releases(map[string]testRelease{"v1": key, "v2": key}), versions, key.key, key.pubring)
	if err != nil {
		t.Fatal(err)
	}
	defer c.srv.Close()
	// Its own transport, its connections closed before TestMain's goleak looks: the default one's
	// keep-alive connections outlive the test, and their goroutines were found as leaks.
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	base := strings.Replace(c.url, "10.0.2.2", "127.0.0.1", 1)
	get := func(path string) string {
		resp, err := client.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	stable := get("/stable/SHA256SUMS")
	if strings.Contains(stable, "20261004.101500") || !strings.Contains(stable, "construct_20261004.093015.efi") {
		t.Errorf("stable's index:\n%s", stable)
	}
	sig := get("/testing/SHA256SUMS.gpg")
	keys, err := update.ParseKeyring(pubring)
	if err != nil {
		t.Fatal(err)
	}
	if err := update.Verify(keys, []byte(get("/testing/SHA256SUMS")), []byte(sig)); err != nil {
		t.Errorf("testing's index does not verify: %v", err)
	}
	if got := get("/testing/construct_20261004.101500.efi"); got != "kernel 20261004.101500" || c.redirects.Load() != 1 {
		t.Errorf("the kernel image through the redirect: %q, %d redirects", got, c.redirects.Load())
	}
	// Only what an index lists is a file: a version no release has, a file in another release's
	// slot, a release directory's other files, and a path out of it are all nothing.
	for _, p := range []string{"/testing/construct_20261004.111500.efi", "/assets/v1/construct_20261004.101500.efi", "/assets/v2/SHA256SUMS", "/assets/v2/../release.pem"} {
		resp, err := client.Get(base + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %s, not 404", p, resp.Status)
		}
	}
	if c.redirects.Load() != 1 {
		t.Errorf("%d redirects after the refused requests, not 1", c.redirects.Load())
	}
}

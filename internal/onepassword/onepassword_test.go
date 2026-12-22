package onepassword

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

type entry struct {
	name, link string
	dir        bool
	mode       int64
}

func tarball(t *testing.T, entries []entry) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: e.mode}
		switch {
		case e.dir:
			h.Typeflag = tar.TypeDir
		case e.link != "":
			h.Typeflag, h.Linkname = tar.TypeSymlink, e.link
		default:
			h.Typeflag, h.Size = tar.TypeReg, int64(len(e.name))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(e.name))
		}
	}
	tw.Close()
	gz.Close()
	p := filepath.Join(t.TempDir(), "1password.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// The one top directory is stripped, its name gives the version, and no setuid bit survives.
func TestExtractTop(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "1Password")
	version, err := extractTop(tarball(t, []entry{
		{name: "1password-8.12.38.x64/", dir: true, mode: 0o755},
		{name: "1password-8.12.38.x64/1password", mode: 0o755},
		{name: "1password-8.12.38.x64/chrome-sandbox", mode: 0o4755},
		{name: "1password-8.12.38.x64/resources/app.asar", mode: 0o644},
		{name: "1password-8.12.38.x64/libffmpeg.so.1", link: "libffmpeg.so"},
	}), dest)
	if err != nil || version != "8.12.38" {
		t.Fatalf("%q %v", version, err)
	}
	fi, err := os.Stat(filepath.Join(dest, "chrome-sandbox"))
	if err != nil || fi.Mode()&os.ModeSetuid != 0 {
		t.Errorf("chrome-sandbox %v %v", fi.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(dest, "resources", "app.asar")); err != nil {
		t.Error(err)
	}
}

// Nothing is written outside the tree: neither a name with .. nor a link that leaves it.
func TestExtractTopStaysInside(t *testing.T) {
	for _, bad := range [][]entry{
		{{name: "1password-1.0.x64/1password", mode: 0o755}, {name: "1password-1.0.x64/../../escape", mode: 0o644}},
		{{name: "1password-1.0.x64/1password", mode: 0o755}, {name: "1password-1.0.x64/lib", link: "../../etc"}},
		{{name: "1password-1.0.x64/1password", mode: 0o755}, {name: "1password-1.0.x64/abs", link: "/etc/shadow"}},
		{{name: "1password-1.0.x64/1password", mode: 0o755}, {name: "other/1password", mode: 0o755}},
		// Each link stays inside on its own; through both, d is dest's parent.
		{
			{name: "1password-1.0.x64/1password", mode: 0o755}, {name: "1password-1.0.x64/b/", dir: true, mode: 0o755},
			{name: "1password-1.0.x64/b/c", link: ".."}, {name: "1password-1.0.x64/d", link: "b/c/.."},
			{name: "1password-1.0.x64/d/escape", mode: 0o644},
		},
		// Read from its name, l/l/1Password-BrowserSupport's target is l/escape; made through l,
		// which is dest itself, it is dest's parent's escape, which permissions makes setgid.
		{
			{name: "1password-1.0.x64/1password", mode: 0o755}, {name: "1password-1.0.x64/l", link: "."},
			{name: "1password-1.0.x64/l/l/1Password-BrowserSupport", link: "../escape"},
		},
	} {
		dir := t.TempDir()
		if _, err := extractTop(tarball(t, bad), filepath.Join(dir, "1Password")); err == nil {
			t.Errorf("%+v extracted", bad)
		}
		if _, err := os.Stat(filepath.Join(dir, "escape")); err == nil {
			t.Error("a file escaped the tree")
		}
	}
}

// The tarball's signature is checked against the key; another key's signature fails it, and a
// keyring that is not the pinned key is refused before anything is downloaded.
func TestOnePasswordSignature(t *testing.T) {
	signer, err := openpgp.NewEntity("1Password test", "", "test@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := openpgp.NewEntity("Other", "", "other@example.com", nil)
	dir := t.TempDir()
	file, sig := filepath.Join(dir, "f.tar.gz"), filepath.Join(dir, "f.tar.gz.sig")
	if err := os.WriteFile(file, []byte("the tarball"), 0o644); err != nil {
		t.Fatal(err)
	}
	var s bytes.Buffer
	if err := openpgp.DetachSign(&s, signer, strings.NewReader("the tarball"), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sig, s.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkDetached(openpgp.EntityList{signer}, file, sig); err != nil {
		t.Errorf("good signature: %v", err)
	}
	if err := checkDetached(openpgp.EntityList{other}, file, sig); err == nil {
		t.Error("another key's signature passed")
	}
	var pub bytes.Buffer
	w, _ := armor.Encode(&pub, openpgp.PublicKeyType, nil)
	_ = signer.Serialize(w)
	w.Close()
	key := filepath.Join(dir, "1password.asc")
	if err := os.WriteFile(key, pub.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := keyring(key); err == nil || !strings.Contains(err.Error(), fingerprint) {
		t.Errorf("a key that is not the pinned one: %v", err)
	}
}

// The key the image carries is 1Password's own, the one pinned.
func TestOnePasswordKeyInTheImage(t *testing.T) {
	if _, err := keyring("../../image/rootfs/usr/share/construct/1password.asc"); err != nil {
		t.Error(err)
	}
}

// Two installs at once - two clicks on the launcher during the minute the first install takes,
// each its own pkexec - would extract into the same staging tree and rename over each other: the
// second waits until the first has ended, and only then asks the server anything. The tarball
// here is not 1Password's, so each ends at its signature, and nothing is installed.
func TestTwoInstallsAtOnceTakeTurns(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("ETag", `"1"`)
		if r.Method == http.MethodGet && r.URL.Path == "/1password.tar.gz" {
			// Long enough for an install that does not wait to ask meanwhile.
			time.Sleep(200 * time.Millisecond)
		}
		_, _ = w.Write([]byte("not 1Password's"))
	}))
	defer srv.Close()
	a := app{url: srv.URL + "/1password.tar.gz", keyFile: "../../image/rootfs/usr/share/construct/1password.asc", dir: filepath.Join(t.TempDir(), "1Password")}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := a.install(t.Context()); err == nil || !strings.Contains(err.Error(), "not signed by 1Password") {
				t.Errorf("an install of a tarball 1Password did not sign: %v", err)
			}
		})
	}
	wg.Wait()
	one := []string{"HEAD /1password.tar.gz", "GET /1password.tar.gz", "GET /1password.tar.gz.sig"}
	if want := append(slices.Clone(one), one...); !slices.Equal(asked, want) {
		t.Errorf("the server was asked\n%q\nwant one install after the other\n%q", asked, want)
	}
	if _, err := os.Stat(a.dir); err == nil {
		t.Error("a tarball 1Password did not sign was installed")
	}
}

// An install never goes back: a signed tarball older than the tree installed - an old one a cache
// or a mirror serves again - is refused and the installed tree kept. Older by version, not by
// name: 8.12.9 is older than 8.12.10. The same version again, or a newer one, installs.
func TestAnOlderTarballDoesNotReplaceANewerOne(t *testing.T) {
	a := app{dir: filepath.Join(t.TempDir(), "1Password")}
	for _, step := range []struct {
		version, installed string
		refused            bool
	}{
		{"8.12.10", "8.12.10", false},
		{"8.12.9", "8.12.10", true},
		{"8.12.10", "8.12.10", false},
		{"8.13.0", "8.13.0", false},
		{"8.12.50", "8.13.0", true},
	} {
		_, err := a.put(tarball(t, []entry{{name: "1password-" + step.version + ".x64/1password", mode: 0o755}}), `"`+step.version+`"`)
		if (err != nil) != step.refused {
			t.Errorf("%s over the installed: %v, want refused %v", step.version, err, step.refused)
		}
		// The test's tarball writes each file's name as its content.
		b, _ := os.ReadFile(filepath.Join(a.dir, "1password"))
		if want := "1password-" + step.installed + ".x64/1password"; string(b) != want {
			t.Errorf("after %s, the installed tree is %q, want %s's", step.version, b, step.installed)
		}
	}
}

package onepassword

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"

	"github.com/Construct-Linux/os/internal/testns"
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

// imageKey is the key the image carries.
const imageKey = "../../image/rootfs/usr/share/construct/1password.asc"

// The key the image carries is 1Password's own, the one pinned.
func TestOnePasswordKeyInTheImage(t *testing.T) {
	if _, err := keyring(imageKey); err != nil {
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
	a := app{url: srv.URL + "/1password.tar.gz", keyFile: imageKey, dir: filepath.Join(t.TempDir(), "1Password")}
	// One that never lets the lock go leaves the other waiting: a failure, not the test's whole
	// time limit.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := a.install(ctx); err == nil || !strings.Contains(err.Error(), "not signed by 1Password") {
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
// name: 8.12.9 is older than 8.12.10, and a number one lacks is 0. The same version again, or a
// newer one, installs, and is the version answered.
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
		{"8.13", "8.13", false},
		{"8.13.1", "8.13.1", false},
		{"8.13", "8.13.1", true},
	} {
		got, err := a.put(tarball(t, []entry{{name: "1password-" + step.version + ".x64/1password", mode: 0o755}}), `"`+step.version+`"`)
		if (err != nil) != step.refused || (!step.refused && got != step.version) {
			t.Errorf("%s over the installed: %q %v, want refused %v", step.version, got, err, step.refused)
		}
		// The test's tarball writes each file's name as its content.
		b, _ := os.ReadFile(filepath.Join(a.dir, "1password"))
		if want := "1password-" + step.installed + ".x64/1password"; string(b) != want {
			t.Errorf("after %s, the installed tree is %q, want %s's", step.version, b, step.installed)
		}
	}
}

// What is no 1Password tree is refused: no top directory, one whose name carries no version, or
// one without 1password in it.
func TestExtractTopRefusesWhatIsNo1Password(t *testing.T) {
	for name, entries := range map[string][]entry{
		"nothing":            nil,
		"no version":         {{name: "1password/1password", mode: 0o755}},
		"no 1password in it": {{name: "1password-8.12.38.x64/1password-helper", mode: 0o755}},
	} {
		if version, err := extractTop(tarball(t, entries), filepath.Join(t.TempDir(), "1Password")); err == nil {
			t.Errorf("%s extracted as %q", name, version)
		}
	}
}

// 1Password is installed when the tree holds 1password.
func TestInstalled(t *testing.T) {
	was := stable.dir
	t.Cleanup(func() { stable.dir = was })
	stable.dir = t.TempDir()
	if Installed() {
		t.Error("an empty tree is installed")
	}
	if err := os.WriteFile(filepath.Join(stable.dir, "1password"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if !Installed() {
		t.Error("a tree with 1password is not installed")
	}
}

// The tree installed is the server's while its ETag is the one recorded: nothing more is asked
// than the headers. A server that gives no ETag is asked for the tarball every time.
func TestAnInstallOfTheTreeInstalledDownloadsNothing(t *testing.T) {
	for etag, want := range map[string][]string{
		`"1"`: {"HEAD /1password.tar.gz"},
		"":    {"HEAD /1password.tar.gz", "GET /1password.tar.gz", "GET /1password.tar.gz.sig"},
	} {
		var asked []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked = append(asked, r.Method+" "+r.URL.Path)
			if etag != "" {
				w.Header().Set("ETag", etag)
			}
			_, _ = w.Write([]byte("not 1Password's"))
		}))
		a := app{url: srv.URL + "/1password.tar.gz", keyFile: imageKey, dir: filepath.Join(t.TempDir(), "1Password")}
		if err := os.MkdirAll(a.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.dir, etagFile), []byte(etag), 0o644); err != nil {
			t.Fatal(err)
		}
		version, err := a.install(t.Context())
		srv.Close()
		if fresh := len(want) == 1; version != "" || (err == nil) != fresh {
			t.Errorf("ETag %q: installed %q %v", etag, version, err)
		}
		if !slices.Equal(asked, want) {
			t.Errorf("ETag %q: the server was asked %q, want %q", etag, asked, want)
		}
	}
}

// The helpers are made setgid to their groups, owned by root, by their descriptor: what is in a
// helper's place that is no file - a link the tarball made, to anything, or a directory - is
// refused and left as it was, as is a helper whose group the machine lacks. The MCP server is
// given the name onepassword-mcp, and a tree without it no such link.
func TestPermissionsMakeTheHelpersSetgid(t *testing.T) {
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Fatal(err)
	}
	if !testns.As(t, 0, os.Getgid()) {
		return
	}
	was := helpers
	t.Cleanup(func() { helpers = was })
	helpers = map[string]string{"browser-helper": g.Name, "1password-mcp": g.Name}
	file := func(dir, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mode := func(path string) os.FileMode {
		t.Helper()
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode()
	}

	dir := t.TempDir()
	file(dir, "browser-helper")
	file(dir, "1password-mcp")
	if err := permissions(dir); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"browser-helper", "1password-mcp"} {
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(dir, h), &st); err != nil || st.Uid != 0 || int(st.Gid) != os.Getgid() || mode(filepath.Join(dir, h)) != 0o755|os.ModeSetgid {
			t.Errorf("%s: %v, %d:%d, %v", h, mode(filepath.Join(dir, h)), st.Uid, st.Gid, err)
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "onepassword-mcp")); err != nil || target != "1password-mcp" {
		t.Errorf("onepassword-mcp: %q %v", target, err)
	}

	none := t.TempDir()
	if err := permissions(none); err != nil {
		t.Errorf("no helpers: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(none, "onepassword-mcp")); err == nil {
		t.Error("onepassword-mcp made in a tree without 1password-mcp")
	}

	outside := filepath.Join(t.TempDir(), "outside")
	file(filepath.Dir(outside), "outside")
	for name, place := range map[string]func(dir string){
		"a link": func(dir string) {
			if err := os.Symlink(outside, filepath.Join(dir, "browser-helper")); err != nil {
				t.Fatal(err)
			}
		},
		"a directory": func(dir string) {
			if err := os.Mkdir(filepath.Join(dir, "browser-helper"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := t.TempDir()
		place(dir)
		if err := permissions(dir); err == nil {
			t.Errorf("%s in the helper's place passed", name)
		}
		if m := mode(filepath.Join(dir, "browser-helper")); m&os.ModeSetgid != 0 {
			t.Errorf("%s in the helper's place is %v", name, m)
		}
	}
	if m := mode(outside); m != 0o755 {
		t.Errorf("what the link names is %v", m)
	}

	helpers = map[string]string{"browser-helper": "construct-no-such-group"}
	dir = t.TempDir()
	file(dir, "browser-helper")
	if err := permissions(dir); err == nil || mode(filepath.Join(dir, "browser-helper")) != 0o755 {
		t.Errorf("a helper of a group the machine lacks: %v %v", mode(filepath.Join(dir, "browser-helper")), err)
	}
}

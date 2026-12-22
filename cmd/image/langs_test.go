package main

import (
	"archive/tar"
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// What apko installs only when it is named: every package's translations, and the manual of a
// package with a command, unless docsLeftOut leaves it out. A split of something not installed,
// one installed already, and a library's -doc, an API reference, are not missing.
func TestMissingSplits(t *testing.T) {
	db := []apkPackage{
		{Name: "gnome-shell", Version: "50.1-r0", Files: []string{"usr/bin/gnome-shell"}},
		{Name: "gtk-4", Version: "4.22.0-r0", Files: []string{"usr/bin/gtk4-builder-tool"}},
		{Name: "gtk-4-lang", Version: "4.22.0-r0"},
		{Name: "procps", Version: "4.0.5-r1", Files: []string{"usr/bin/top"}},
		{Name: "coreutils", Version: "9.8-r0", Files: []string{"usr/bin/ls"}},
		{Name: "coreutils-doc", Version: "9.8-r0", Files: []string{"usr/share/man/man1/ls.1"}},
		{Name: "glibmm", Version: "2.86.0-r0", Files: []string{"usr/lib/libglibmm-2.68.so.1"}},
		{Name: "sudo", Version: "1.9.17-r0", Files: []string{"usr/sbin/visudo"}},
		{Name: "nodoc", Version: "1-r0", Files: []string{"usr/bin/nodoc"}},
	}
	var index []apkPackage
	for _, n := range []string{"gnome-shell-lang=50.1-r0", "gtk-4-lang=4.22.0-r0", "nautilus-lang=50.0-r0",
		"procps-doc=4.0.5-r1", "coreutils-doc=9.8-r0", "glibmm-doc=2.86.0-r0", "gtk-4-doc=4.22.0-r0", "sudo-doc=1.9.17-r0"} {
		name, version, _ := strings.Cut(n, "=")
		index = append(index, apkPackage{Name: name, Version: version})
	}
	if got, want := missingSplits(db, index), []string{"gnome-shell-lang", "procps-doc", "sudo-doc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("missingSplits = %v, want %v", got, want)
	}
}

// A split counts at the version the root installs its package at, which check-lock holds to the
// lock's pin: Wolfi splits a package's translations or manuals out with a new version, and a root
// built at its pins is not short of what Wolfi published since.
func TestASplitIsMissingAtTheInstalledVersionAlone(t *testing.T) {
	db := []apkPackage{
		{Name: "glib", Version: "2.90.0-r0"},
		{Name: "procps", Version: "4.0.5-r1", Files: []string{"usr/bin/top"}},
		{Name: "cracklib", Version: "2.10.4-r0", Files: []string{"usr/sbin/cracklib-check"}},
	}
	index := []apkPackage{
		{Name: "glib-lang", Version: "2.90.0-r0"},
		{Name: "procps-doc", Version: "4.0.5-r1"},
		// Split out after the pins: the versions the root installs have none.
		{Name: "cracklib-lang", Version: "2.10.4-r1"},
		{Name: "cracklib-doc", Version: "2.10.5-r0"},
		{Name: "procps-lang", Version: "4.0.5-r2"},
	}
	if got, want := missingSplits(db, index), []string{"glib-lang", "procps-doc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("missingSplits = %v, want %v", got, want)
	}
}

// langsWolfi answers https in place of the network, by URL: a body, a 404 for a URL it lacks, and
// a nil body for a server that never answers, which waits until the client gives up.
type langsWolfi map[string][]byte

func (w langsWolfi) RoundTrip(r *http.Request) (*http.Response, error) {
	b, ok := w[r.URL.String()]
	switch {
	case !ok:
		return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	case b == nil:
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
}

// langsCheckout is a checkout check-splits runs in, as task rootfs leaves it: image/apko.yaml's
// repositories, packages/'s index, Wolfi's index at the URL it names, and the root's tar with
// its apk database installed, after another file.
func langsCheckout(t *testing.T, installed string) string {
	t.Helper()
	t.Chdir(t.TempDir())
	writeFile(t, "image/apko.yaml", []byte("contents:\n  repositories:\n    - https://wolfi.example/os\n    - /work/packages\n  packages:\n    - gnome-shell\n"))
	must(t, os.MkdirAll(filepath.Join("packages", "x86_64"), 0o755))
	indexOf(t, filepath.Join("packages", "x86_64", "APKINDEX.tar.gz"), "P:construct-x\nV:1-r0\n\nP:construct-x-lang\nV:1-r0\n\n")
	wolfi := filepath.Join(t.TempDir(), "APKINDEX.tar.gz")
	indexOf(t, wolfi, "P:gnome-shell\nV:50.1-r0\n\nP:gnome-shell-lang\nV:50.1-r0\n\n")
	b, err := os.ReadFile(wolfi)
	must(t, err)
	old := http.DefaultTransport
	http.DefaultTransport = langsWolfi{"https://wolfi.example/os/x86_64/APKINDEX.tar.gz": b}
	t.Cleanup(func() { http.DefaultTransport = old })
	root := filepath.Join(out, "rootfs.tar")
	must(t, os.MkdirAll(out, 0o755))
	f, err := os.Create(root)
	must(t, err)
	tw := tar.NewWriter(f)
	for _, e := range [][2]string{{"etc/os-release", "ID=construct\n"}, {apkDB, installed}} {
		must(t, tw.WriteHeader(&tar.Header{Name: e[0], Mode: 0o644, Size: int64(len(e[1]))}))
		_, err := tw.Write([]byte(e[1]))
		must(t, err)
	}
	must(t, tw.Close())
	must(t, f.Close())
	return root
}

// check-splits reads what the root installed from its apk database, and what was split out of it
// from both indexes, Wolfi's over https and packages/': a split either has that the root lacks
// fails it, naming each.
func TestCheckSplitsReadsTheRootAndBothIndexes(t *testing.T) {
	root := langsCheckout(t, "P:gnome-shell\nV:50.1-r0\n\nP:construct-x\nV:1-r0\n\n")
	err := checkSplits(root)
	if err == nil || !strings.Contains(err.Error(), "- construct-x-lang\n    - gnome-shell-lang") {
		t.Errorf("a root without its translations: %v", err)
	}
	root = langsCheckout(t, "P:gnome-shell\nV:50.1-r0\n\nP:gnome-shell-lang\nV:50.1-r0\n\nP:construct-x\nV:1-r0\n\nP:construct-x-lang\nV:1-r0\n\n")
	if err := checkSplits(root); err != nil {
		t.Errorf("a root with its translations: %v", err)
	}
}

// What check-splits cannot read fails it, saying what: the root, its apk database, either index.
func TestCheckSplitsFailsOnWhatItCannotRead(t *testing.T) {
	for _, c := range []struct {
		name, says string
		breaks     func(root string)
	}{
		{"no root", "no such file", func(root string) { must(t, os.Remove(root)) }},
		{"no database", "has no " + apkDB, func(root string) { must(t, os.WriteFile(root, make([]byte, 1024), 0o644)) }},
		{"no configuration", "no such file", func(string) { must(t, os.Remove("image/apko.yaml")) }},
		{"no https repository", "names no https repository", func(string) {
			must(t, os.WriteFile("image/apko.yaml", []byte("contents:\n  repositories:\n    - /work/packages\n"), 0o644))
		}},
		{"Wolfi's index gone", "https://wolfi.example/os/x86_64/APKINDEX.tar.gz: 404 Not Found", func(string) {
			http.DefaultTransport = langsWolfi{}
		}},
		{"packages/' index gone", filepath.Join("packages", "x86_64", "APKINDEX.tar.gz") + ": open", func(string) {
			must(t, os.Remove(filepath.Join("packages", "x86_64", "APKINDEX.tar.gz")))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := langsCheckout(t, "P:gnome-shell\nV:50.1-r0\n\n")
			c.breaks(root)
			if err := checkSplits(root); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%v, want %q", err, c.says)
			}
		})
	}
}

// A CDN that stops answering fails the read in two minutes rather than hang task rootfs.
func TestReadIndexGivesUpOnACDNThatDoesNotAnswer(t *testing.T) {
	old := http.DefaultTransport
	http.DefaultTransport = langsWolfi{"https://wolfi.example/os/x86_64/APKINDEX.tar.gz": nil}
	t.Cleanup(func() { http.DefaultTransport = old })
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if _, err := readIndex("https://wolfi.example/os/x86_64/APKINDEX.tar.gz"); err == nil || time.Since(start) != 2*time.Minute {
			t.Errorf("after %v: %v, want a timeout at 2m", time.Since(start), err)
		}
	})
}

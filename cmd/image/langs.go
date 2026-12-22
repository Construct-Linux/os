package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Construct-Linux/os/internal/lock"
)

// readWolfiIndex reads the index of the Wolfi repository the root is built from: image/apko.yaml's
// https one, which the initrd's configuration names too, for the architecture the roots are.
func readWolfiIndex() ([]apkPackage, error) {
	repos, err := configList(lock.Roots["rootfs.tar"].Config, "repositories")
	if err != nil {
		return nil, err
	}
	for _, r := range repos {
		if strings.HasPrefix(r, "https://") {
			idx := r + "/x86_64/APKINDEX.tar.gz"
			pkgs, err := readIndex(idx)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", idx, err)
			}
			return pkgs, nil
		}
	}
	return nil, fmt.Errorf("%s names no https repository", lock.Roots["rootfs.tar"].Config)
}

// checkSplits (image check-splits) fails when the root installs a package and not what Wolfi or
// recipes/ split out of it that the desktop needs: its translations, <name>-lang, and a command's
// manual, <name>-doc. apko installs a split only when image/apko.yaml names it: without the -lang
// packages GNOME Shell, GTK and Files spoke English whatever the person chose - while AGENTS.md
// promises every language the packages ship - and without the -doc packages the root had
// man-db's index and 42 pages, and `man top` found neither man nor the page. It runs after
// check-lock in task rootfs, so a package added without them fails the build that added it.
func checkSplits(rootTar string) error {
	db, err := installedDB(rootTar)
	if err != nil {
		return err
	}
	index, err := readWolfiIndex()
	if err != nil {
		return err
	}
	ours := filepath.Join("packages", "x86_64", "APKINDEX.tar.gz")
	pkgs, err := readIndex(ours)
	if err != nil {
		return fmt.Errorf("%s: %w", ours, err)
	}
	index = append(index, pkgs...)
	if missing := missingSplits(db, index); len(missing) > 0 {
		return fmt.Errorf("the root lacks the translations or manuals of what it installs; add to image/apko.yaml (or a manual to docsLeftOut, with the reason):\n    - %s", strings.Join(missing, "\n    - "))
	}
	return nil
}

// docsLeftOut are the -doc packages of commands the root leaves out, each with the reason.
var docsLeftOut = map[string]string{
	"gtk-4-doc": "GTK's API reference in HTML, 93 MB, and no manual page in it",
}

// splits are what checkSplits asks of each installed package: the suffix of a split, and whether
// the package needs it. Every package its translations; a package with a command its manual,
// unless docsLeftOut leaves it out - a library's -doc is an API reference, not a manual.
var splits = []struct {
	suffix string
	needs  func(apkPackage) bool
}{
	{"-lang", func(apkPackage) bool { return true }},
	{"-doc", func(p apkPackage) bool { return hasCommand(p.Files) && docsLeftOut[p.Name+"-doc"] == "" }},
}

// missingSplits are the splits index has at the version db installs their package at, which db
// does not install, sorted. The version is what check-lock holds to the lock's pin, and Wolfi
// splits a package's translations or manuals out with a new version: a root built at its pins is
// judged by what those versions have, never by what Wolfi published since.
func missingSplits(db, index []apkPackage) []string {
	available := make(map[string]bool, len(index))
	for _, p := range index {
		available[p.Name+"="+p.Version] = true
	}
	installed := make(map[string]bool, len(db))
	for _, p := range db {
		installed[p.Name] = true
	}
	var out []string
	for _, p := range db {
		for _, s := range splits {
			if n := p.Name + s.suffix; available[n+"="+p.Version] && !installed[n] && s.needs(p) {
				out = append(out, n)
			}
		}
	}
	sort.Strings(out)
	return out
}

// hasCommand reports whether any of a package's files is in a directory the PATH names.
func hasCommand(files []string) bool {
	for _, f := range files {
		switch path.Dir(f) {
		case "bin", "sbin", "usr/bin", "usr/sbin":
			return true
		}
	}
	return false
}

// apkDB is where apko writes a root's apk database, in the root and in the initrd.
const apkDB = "usr/lib/apk/db/installed"

// installedDB is the root's apk database: its packages and the files each installed.
func installedDB(rootTar string) ([]apkPackage, error) {
	var db []apkPackage
	found := false
	err := tarLayer{file: rootTar}.walk(func(h *tar.Header, r io.Reader) error {
		if h.Name != apkDB {
			return nil
		}
		found = true
		var err error
		db, err = readAPKDB(r)
		return err
	})
	if err == nil && !found {
		err = fmt.Errorf("%s has no %s", rootTar, apkDB)
	}
	return db, err
}

// withIndex calls read with the APKINDEX of an APKINDEX.tar.gz, a path or an https URL.
func withIndex(src string, read func(io.Reader) error) error {
	var r io.ReadCloser
	if strings.HasPrefix(src, "https://") {
		// A CDN that stops answering would hang task rootfs, as it would task gap.
		resp, err := (&http.Client{Timeout: 2 * time.Minute}).Get(src)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return fmt.Errorf("%s", resp.Status)
		}
		r = resp.Body
	} else {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		r = f
	}
	defer r.Close()
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("no APKINDEX in it")
		}
		if err != nil {
			return err
		}
		if h.Name == "APKINDEX" {
			return read(tr)
		}
	}
}

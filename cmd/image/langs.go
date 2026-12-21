package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// wolfiIndex is the index of the Wolfi repository image/apko.yaml builds from.
const wolfiIndex = "https://packages.wolfi.dev/os/x86_64/APKINDEX.tar.gz"

// checkLangs fails when a package in the root has translations in a -lang package that the
// root does not install. Wolfi and recipes/ both split a package's catalogs into <name>-lang,
// which nothing installs unless image/apko.yaml names it; without them GNOME Shell, GTK and
// Files spoke English whatever the person chose - while AGENTS.md promises every language the
// packages ship. It runs after apko in task rootfs, so a package added without its
// translations fails the build that added it.
func checkLangs(rootTar string) error {
	installed, err := installedPackages(rootTar)
	if err != nil {
		return err
	}
	available, err := availablePackages()
	if err != nil {
		return err
	}
	if missing := missingLangs(installed, available); len(missing) > 0 {
		return fmt.Errorf("the root lacks the translations of what it installs; add to image/apko.yaml:\n    - %s", strings.Join(missing, "\n    - "))
	}
	return nil
}

// availablePackages are the names image/apko.yaml can install: Wolfi's and what recipes/ built.
func availablePackages() (map[string]bool, error) {
	available := map[string]bool{}
	for _, idx := range []string{wolfiIndex, "packages/x86_64/APKINDEX.tar.gz"} {
		if err := indexPackages(idx, available); err != nil {
			return nil, fmt.Errorf("%s: %w", idx, err)
		}
	}
	return available, nil
}

// missingLangs are the <name>-lang packages available for an installed package and not
// installed themselves, sorted.
func missingLangs(installed, available map[string]bool) []string {
	var out []string
	for p := range installed {
		if l := p + "-lang"; available[l] && !installed[l] {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

// missingSplits are the -lang and -doc packages index has for what db installs, which db does not
// install, sorted: missingLangs's and missingDocs's together.
func missingSplits(db, index []apkPackage) []string {
	installed, available := map[string]bool{}, map[string]bool{}
	for _, p := range db {
		installed[p.Name] = true
	}
	for _, p := range index {
		available[p.Name] = true
	}
	out := append(missingLangs(installed, available), missingDocs(db, available)...)
	sort.Strings(out)
	return out
}

// installedPackages are the names in the root's apk database.
func installedPackages(rootTar string) (map[string]bool, error) {
	db, err := installedDB(rootTar)
	names := map[string]bool{}
	for _, p := range db {
		names[p.Name] = true
	}
	return names, err
}

// installedDB is the root's apk database: its packages and the files each installed.
func installedDB(rootTar string) ([]apkPackage, error) {
	var db []apkPackage
	found := false
	err := tarLayer{file: rootTar}.walk(func(h *tar.Header, r io.Reader) error {
		if h.Name != "usr/lib/apk/db/installed" && h.Name != "lib/apk/db/installed" {
			return nil
		}
		found = true
		var err error
		db, err = readAPKDB(r)
		return err
	})
	if err == nil && !found {
		err = fmt.Errorf("%s has no lib/apk/db/installed", rootTar)
	}
	return db, err
}

// indexPackages adds the names in an APKINDEX.tar.gz, a path or an https URL, to names.
func indexPackages(src string, names map[string]bool) error {
	return withIndex(src, func(r io.Reader) error { return packageNames(r, names) })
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

// packageNames adds the packages of an apk database or index to names.
func packageNames(r io.Reader, names map[string]bool) error {
	db, err := readAPKDB(r)
	for _, p := range db {
		names[p.Name] = true
	}
	return err
}

package main

import (
	"reflect"
	"strings"
	"testing"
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

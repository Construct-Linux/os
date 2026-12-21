package main

import (
	"reflect"
	"testing"
)

func TestMissingDocs(t *testing.T) {
	db := []apkPackage{
		{Name: "procps", Files: []string{"usr/bin/top"}},
		{Name: "coreutils", Files: []string{"usr/bin/ls"}},
		{Name: "coreutils-doc", Files: []string{"usr/share/man/man1/ls.1"}},
		// A library: its -doc is an API reference, not a manual a person runs man for.
		{Name: "glibmm", Files: []string{"usr/lib/libglibmm-2.68.so.1"}},
		{Name: "gtk-4", Files: []string{"usr/bin/gtk4-builder-tool"}},
		{Name: "sudo", Files: []string{"usr/sbin/visudo"}},
		{Name: "nodoc", Files: []string{"usr/bin/nodoc"}},
	}
	available := map[string]bool{
		"procps-doc": true, "coreutils-doc": true, "glibmm-doc": true, "gtk-4-doc": true, "sudo-doc": true,
	}
	got := missingDocs(db, available)
	if want := []string{"procps-doc", "sudo-doc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("missingDocs = %v, want %v", got, want)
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

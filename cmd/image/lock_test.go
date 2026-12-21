package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A lock written is the lock read back: the configuration it includes and its two parts, each
// sorted by name.
func TestLockFileRoundTrip(t *testing.T) {
	root := lockedRoot{Name: "rootfs", Config: "image/apko.yaml", Lock: filepath.Join(t.TempDir(), "apko.lock.yaml"), Task: "rootfs"}
	l := lockFile{Config: root.Config, Ours: []pin{{"pcsc-lite", "2.5.3-r1"}, {"mesa", "26.2.5-r1"}}, Wolfi: []pin{{"zlib", "1.3.2.1_rc20260921-r0"}, {"glib", "2.86.0-r0"}}, Provided: []string{"glibc-locale-es", "glibc-locale-en"}}
	if err := l.write(root); err != nil {
		t.Fatal(err)
	}
	got, err := readLockFile(root.Lock)
	if err != nil {
		t.Fatal(err)
	}
	want := lockFile{Config: root.Config, Ours: []pin{{"mesa", "26.2.5-r1"}, {"pcsc-lite", "2.5.3-r1"}}, Wolfi: []pin{{"glib", "2.86.0-r0"}, {"zlib", "1.3.2.1_rc20260921-r0"}}}
	if strings.Join(changes(want, got), "\n") != "" || got.Config != want.Config || len(got.Ours) != 2 || len(got.Wolfi) != 2 || strings.Join(got.Provided, " ") != "glibc-locale-en glibc-locale-es" {
		t.Errorf("read back %+v, want %+v", got, want)
	}
	if un := got.uncovered([]string{"mesa", "glibc-locale-en", "new"}); strings.Join(un, " ") != "glibc-locale-en new" {
		t.Errorf("uncovered: %v", un)
	}
	if none, err := readLockFile(filepath.Join(t.TempDir(), "none")); err != nil || len(none.pinned()) != 0 {
		t.Errorf("a lock not written yet is empty: %+v, %v", none, err)
	}
}

// The lock apko's resolution makes pins the recipes' packages as resolved from packages/ and
// Wolfi's at the old lock's versions, or as resolved with all; what changed is said. A recipe
// whose package packages/ lacks, and one whose package resolved to Wolfi's, fail it.
func TestLockResolution(t *testing.T) {
	recipes := []recipe{{File: "pcsc-lite", Name: "pcsc-lite", Version: "2.5.3", Epoch: 1}}
	ours := []apkPackage{{Name: "pcsc-lite", Version: "2.5.3-r1", Origin: "pcsc-lite"}, {Name: "pcsc-lite-doc", Version: "2.5.3-r1", Origin: "pcsc-lite"}}
	resolved := []resolvedPackage{
		{"pcsc-lite", "/work/packages/x86_64/pcsc-lite-2.5.3-r1.apk", "2.5.3-r1"},
		{"zlib", "https://packages.wolfi.dev/os/x86_64/zlib-1.3.2.1_rc20260921-r0.apk", "1.3.2.1_rc20260921-r0"},
		{"glib", "https://packages.wolfi.dev/os/x86_64/glib-2.86.0-r0.apk", "2.86.0-r0"},
	}
	old := lockFile{Config: "image/apko.yaml", Ours: []pin{{"pcsc-lite", "2.5.2-r1"}}, Wolfi: []pin{{"zlib", "1.3.2.1_rc20260917-r0"}, {"gone", "1-r0"}}}
	l, err := lockResolution(resolved, old, false, recipes, ours)
	if err != nil {
		t.Fatal(err)
	}
	want := "+ glib=2.86.0-r0\n- gone=1-r0\n  pcsc-lite 2.5.2-r1 -> 2.5.3-r1"
	if got := strings.Join(changes(old, l), "\n"); got != want {
		t.Errorf("kept Wolfi's:\n%s\nwant:\n%s", got, want)
	}
	l, err = lockResolution(resolved, old, true, recipes, ours)
	if err != nil {
		t.Fatal(err)
	}
	want = "+ glib=2.86.0-r0\n- gone=1-r0\n  pcsc-lite 2.5.2-r1 -> 2.5.3-r1\n  zlib 1.3.2.1_rc20260917-r0 -> 1.3.2.1_rc20260921-r0"
	if got := strings.Join(changes(old, l), "\n"); got != want {
		t.Errorf("all:\n%s\nwant:\n%s", got, want)
	}
	if _, err := lockResolution(resolved, old, false, recipes, nil); err == nil || !strings.Contains(err.Error(), "task build -- pcsc-lite") {
		t.Errorf("packages/ without the recipe's package: %v", err)
	}
	wolfis := append([]resolvedPackage{{"pcsc-lite-doc", "https://packages.wolfi.dev/os/x86_64/pcsc-lite-doc-2.5.4-r0.apk", "2.5.4-r0"}}, resolved...)
	if _, err := lockResolution(wolfis, old, false, recipes, ours); err == nil || !strings.Contains(err.Error(), "pcsc-lite-doc resolved to Wolfi's 2.5.4-r0, above the recipe's 2.5.3-r1: give recipes/pcsc-lite.yaml") {
		t.Errorf("a recipe's subpackage resolved to Wolfi's: %v", err)
	}
}

// apko resolves the newest build packages/ holds, and a recipe's own version is not always it: an
// uncommitted build above it, put back from task build's out-dir after packages:prune, or the
// package of a recipe that is gone. The lock pins none of them, a subpackage neither.
func TestLockResolutionPinsOnlyTheRecipesBuild(t *testing.T) {
	recipes := []recipe{{File: "foo", Name: "foo", Version: "1.0", Epoch: 2}}
	ours := []apkPackage{
		{Name: "foo", Version: "1.0-r2", Origin: "foo"}, {Name: "foo", Version: "1.0-r3", Origin: "foo"},
		{Name: "foo-doc", Version: "1.0-r2", Origin: "foo"}, {Name: "foo-doc", Version: "1.0-r3", Origin: "foo"},
		{Name: "bar", Version: "1-r0", Origin: "bar"},
	}
	for _, c := range []struct {
		why      string
		resolved resolvedPackage
		want     string
	}{
		{"a build above the recipe's", resolvedPackage{"foo", "/work/packages/x86_64/foo-1.0-r3.apk", "1.0-r3"}, "packages/ holds foo=1.0-r3, not recipes/foo.yaml's 1.0-r2"},
		{"a subpackage of it", resolvedPackage{"foo-doc", "/work/packages/x86_64/foo-doc-1.0-r3.apk", "1.0-r3"}, "packages/ holds foo-doc=1.0-r3, not recipes/foo.yaml's 1.0-r2"},
		{"a recipe that is gone", resolvedPackage{"bar", "/work/packages/x86_64/bar-1-r0.apk", "1-r0"}, "packages/ holds bar=1-r0, which no recipe makes now"},
	} {
		l, err := lockResolution([]resolvedPackage{c.resolved}, lockFile{}, false, recipes, ours)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "task packages:prune") {
			t.Errorf("%s: pinned %+v, %v; want %q", c.why, l.Ours, err, c.want)
		}
	}
	if _, err := lockResolution([]resolvedPackage{{"foo", "/work/packages/x86_64/foo-1.0-r2.apk", "1.0-r2"}}, lockFile{}, false, recipes, ours); err != nil {
		t.Errorf("the recipe's build: %v", err)
	}
}

// What Wolfi has newer, as apk orders versions: a Wolfi pin below its newest, a recipe below
// Wolfi's own package of it (by origin, a subpackage too); a recipe's pin is the recipe's, and a
// line the index no longer has is no news.
// The second resolution pins Wolfi's packages the lock already pins, and nothing else: a name only
// Wolfi's newest version of a pinned package needs (PQC-MLKEM) is left to the pinned version to
// ask for, a recipe's package stays free to take its build, and nothing is pinned with -all.
func TestLockWorld(t *testing.T) {
	resolved := []resolvedPackage{
		{"openssl-4.0-libcrypto", "https://packages.wolfi.dev/os/x86_64/openssl-4.0-libcrypto-4.0.4-r5.apk", "4.0.4-r5"},
		{"PQC-MLKEM", "https://packages.wolfi.dev/os/x86_64/PQC-MLKEM-1-r0.apk", "1-r0"},
		{"trayscale", "./packages/x86_64/trayscale-0.21.0-r5.apk", "0.21.0-r5"},
	}
	old := lockFile{Ours: []pin{{"trayscale", "0.21.0-r4"}}, Wolfi: []pin{{"openssl-4.0-libcrypto", "4.0.4-r0"}, {"dropped", "1-r0"}}}
	want := "include: image/apko.yaml\ncontents:\n  packages:\n    - openssl-4.0-libcrypto=4.0.4-r0\n"
	if got := lockWorld("image/apko.yaml", resolved, old, false); got != want {
		t.Errorf("pinned:\n%s\nwant:\n%s", got, want)
	}
	if got := lockWorld("image/apko.yaml", resolved, old, true); got != "include: image/apko.yaml\ncontents:\n  packages:\n" {
		t.Errorf("-all:\n%s", got)
	}
}

func TestOutdated(t *testing.T) {
	l := lockFile{Ours: []pin{{"pcsc-lite", "2.5.3-r1"}}, Wolfi: []pin{{"zlib", "1.3.2.1_rc20260917-r0"}, {"mesa-libs", "18.0_rc20260919-r0"}, {"gone", "1-r0"}, {"nettle", "3.10.2-r2"}}}
	recipes := []recipe{{File: "pcsc-lite", Name: "pcsc-lite", Version: "2.5.3", Epoch: 1}, {File: "gdm", Name: "gdm", Version: "49.1", Epoch: 2}}
	index := []apkPackage{
		{Name: "zlib", Version: "1.3.2.1_rc20260921-r0", Origin: "zlib"}, {Name: "zlib", Version: "1.3.2.1_rc20260917-r0", Origin: "zlib"},
		{Name: "mesa-libs", Version: "18.0-r0", Origin: "mesa"}, {Name: "mesa-libs", Version: "18.0_rc20260919-r0", Origin: "mesa"},
		{Name: "nettle", Version: "3.10.2-r2", Origin: "nettle"},
		{Name: "pcsc-lite-doc", Version: "2.5.4-r0", Origin: "pcsc-lite"},
		{Name: "gdm", Version: "49.1-r1", Origin: "gdm"},
	}
	pins, over := outdated(l, recipes, index)
	if got, want := strings.Join(pins, "\n"), "mesa-libs 18.0_rc20260919-r0 18.0-r0\nzlib 1.3.2.1_rc20260917-r0 1.3.2.1_rc20260921-r0"; got != want {
		t.Errorf("pins:\n%s\nwant:\n%s", got, want)
	}
	if got, want := strings.Join(over, "\n"), "pcsc-lite 2.5.3-r1 2.5.4-r0"; got != want {
		t.Errorf("recipes:\n%s\nwant:\n%s", got, want)
	}
}

// What the root installs beyond the lock's pins is unlocked, at another version too.
func TestUnlocked(t *testing.T) {
	l := lockFile{Ours: []pin{{"pcsc-lite", "2.5.3-r1"}}, Wolfi: []pin{{"zlib", "1-r0"}}}
	db := []apkPackage{{Name: "pcsc-lite", Version: "2.5.3-r1"}, {Name: "zlib", Version: "2-r0"}, {Name: "new", Version: "1-r0"}}
	if got := strings.Join(unlocked(l, db), " "); got != "new=1-r0 zlib=2-r0" {
		t.Errorf("unlocked: %s", got)
	}
}

// The locks in the repository pin every package the configurations name, or know it as
// provided: a package added without task lock would come in at whatever version Wolfi has that
// hour. CI's check, which builds no root.
func TestLocksCoverConfigs(t *testing.T) {
	t.Chdir("../..")
	for _, root := range lockedRoots {
		l, err := readLockFile(root.Lock)
		if err != nil {
			t.Fatal(err)
		}
		if len(l.pinned()) == 0 {
			t.Fatalf("%s pins nothing: task lock", root.Lock)
		}
		names, err := configPackages(root.Config)
		if err != nil {
			t.Fatal(err)
		}
		provided := map[string]bool{}
		for _, p := range l.Provided {
			provided[p] = true
		}
		for _, n := range l.uncovered(names) {
			if !provided[n] {
				t.Errorf("%s names %s, which %s does not pin: task lock", root.Config, n, root.Lock)
			}
		}
	}
}

// The locks pin each recipe's package at the recipe's version and epoch: a recipe bumped without
// task lock builds a package the lock refuses, and apko on the release builder found out
// (construct-brand at r5, the lock at r4). CI's check, which builds no root.
func TestLocksPinRecipesAtTheirBuild(t *testing.T) {
	t.Chdir("../..")
	recipes, err := readRecipes("recipes")
	if err != nil {
		t.Fatal(err)
	}
	built := map[string]string{}
	for _, r := range recipes {
		built[r.Name] = fmt.Sprintf("%s-r%d", r.Version, r.Epoch)
	}
	for _, root := range lockedRoots {
		l, err := readLockFile(root.Lock)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range l.Ours {
			if want, ok := built[p.Name]; ok && p.Version != want {
				t.Errorf("%s pins %s=%s, its recipe builds %s: task build -- <recipe>, then task lock", root.Lock, p.Name, p.Version, want)
			}
		}
	}
}

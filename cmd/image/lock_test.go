package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/lock"
	"github.com/Construct-Linux/os/internal/melange"
)

// pins are name=version pins, as a lock writes them.
func pins(nv ...string) []lock.Pin {
	var ps []lock.Pin
	for _, s := range nv {
		name, version, _ := strings.Cut(s, "=")
		ps = append(ps, lock.Pin{Name: name, Version: version})
	}
	return ps
}

// The lock apko's resolution makes pins the recipes' packages as resolved from packages/ and
// Wolfi's at the old lock's versions, or as resolved with all; what changed is said. A recipe
// whose package packages/ lacks, and one whose package resolved to Wolfi's, fail it.
func TestLockResolution(t *testing.T) {
	recipes := []melange.Recipe{{File: "pcsc-lite", Name: "pcsc-lite", Version: "2.5.3", Epoch: 1}}
	ours := []apkPackage{{Name: "pcsc-lite", Version: "2.5.3-r1", Origin: "pcsc-lite"}, {Name: "pcsc-lite-doc", Version: "2.5.3-r1", Origin: "pcsc-lite"}}
	resolved := []resolvedPackage{
		{"pcsc-lite", "/work/packages/x86_64/pcsc-lite-2.5.3-r1.apk", "2.5.3-r1"},
		{"zlib", "https://packages.wolfi.dev/os/x86_64/zlib-1.3.2.1_rc20260921-r0.apk", "1.3.2.1_rc20260921-r0"},
		{"glib", "https://packages.wolfi.dev/os/x86_64/glib-2.86.0-r0.apk", "2.86.0-r0"},
	}
	old := lock.File{Config: "image/apko.yaml", Ours: pins("pcsc-lite=2.5.2-r1"), Wolfi: pins("zlib=1.3.2.1_rc20260917-r0", "gone=1-r0")}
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
	recipes := []melange.Recipe{{File: "foo", Name: "foo", Version: "1.0", Epoch: 2}}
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
		l, err := lockResolution([]resolvedPackage{c.resolved}, lock.File{}, false, recipes, ours)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "task packages:prune") {
			t.Errorf("%s: pinned %+v, %v; want %q", c.why, l.Ours, err, c.want)
		}
	}
	if _, err := lockResolution([]resolvedPackage{{"foo", "/work/packages/x86_64/foo-1.0-r2.apk", "1.0-r2"}}, lock.File{}, false, recipes, ours); err != nil {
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
	old := lock.File{Ours: pins("trayscale=0.21.0-r4"), Wolfi: pins("openssl-4.0-libcrypto=4.0.4-r0", "dropped=1-r0")}
	want := "include: image/apko.yaml\ncontents:\n  packages:\n    - openssl-4.0-libcrypto=4.0.4-r0\n"
	if got := lockWorld("image/apko.yaml", resolved, old, false); got != want {
		t.Errorf("pinned:\n%s\nwant:\n%s", got, want)
	}
	if got := lockWorld("image/apko.yaml", resolved, old, true); got != "include: image/apko.yaml\ncontents:\n  packages:\n" {
		t.Errorf("-all:\n%s", got)
	}
}

func TestOutdated(t *testing.T) {
	l := lock.File{Ours: pins("pcsc-lite=2.5.3-r1"), Wolfi: pins("zlib=1.3.2.1_rc20260917-r0", "mesa-libs=18.0_rc20260919-r0", "gone=1-r0", "nettle=3.10.2-r2")}
	recipes := []melange.Recipe{{File: "pcsc-lite", Name: "pcsc-lite", Version: "2.5.3", Epoch: 1}, {File: "gdm", Name: "gdm", Version: "49.1", Epoch: 2}}
	index := []apkPackage{
		{Name: "zlib", Version: "1.3.2.1_rc20260921-r0", Origin: "zlib"}, {Name: "zlib", Version: "1.3.2.1_rc20260917-r0", Origin: "zlib"},
		{Name: "mesa-libs", Version: "18.0-r0", Origin: "mesa"}, {Name: "mesa-libs", Version: "18.0_rc20260919-r0", Origin: "mesa"},
		{Name: "nettle", Version: "3.10.2-r2", Origin: "nettle"},
		{Name: "pcsc-lite-doc", Version: "2.5.4-r0", Origin: "pcsc-lite"},
		{Name: "gdm", Version: "49.1-r1", Origin: "gdm"},
	}
	if got, want := strings.Join(outdated(l, index), "\n"), "mesa-libs 18.0_rc20260919-r0 18.0-r0\nzlib 1.3.2.1_rc20260917-r0 1.3.2.1_rc20260921-r0"; got != want {
		t.Errorf("pins:\n%s\nwant:\n%s", got, want)
	}
	if got, want := strings.Join(passed(recipes, index), "\n"), "pcsc-lite 2.5.3-r1 2.5.4-r0"; got != want {
		t.Errorf("recipes:\n%s\nwant:\n%s", got, want)
	}
}

// What the root installs beyond the lock's pins is unlocked, at another version too.
func TestUnlocked(t *testing.T) {
	l := lock.File{Ours: pins("pcsc-lite=2.5.3-r1"), Wolfi: pins("zlib=1-r0")}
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
	for _, root := range lock.Roots {
		l, err := lock.Read(root.Lock)
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Pinned()) == 0 {
			t.Fatalf("%s pins nothing: task lock", root.Lock)
		}
		names, err := configList(root.Config, "packages")
		if err != nil {
			t.Fatal(err)
		}
		provided := map[string]bool{}
		for _, p := range l.Provided {
			provided[p] = true
		}
		for _, n := range l.Uncovered(names) {
			if !provided[n] {
				t.Errorf("%s names %s, which %s does not pin: task lock", root.Config, n, root.Lock)
			}
		}
	}
}

// The locks pin each recipe's packages at the recipe's version and epoch: a recipe bumped without
// task lock builds a package the lock refuses, and apko on the release builder found out
// (construct-brand at r5, the lock at r4). A recipe the lock pins only through its subpackages
// (openssh's client and server, ffmpeg's libraries) is held to it too, and so is a package of a
// recipe that is gone. CI's check, which builds no root.
func TestLocksPinRecipesAtTheirBuild(t *testing.T) {
	stale := func(dir string) []string {
		recipes, err := melange.ReadDir(filepath.Join(dir, "recipes"))
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, root := range lock.Roots {
			l, err := lock.Read(filepath.Join(dir, root.Lock))
			if err != nil {
				t.Fatal(err)
			}
			for _, off := range offRecipe(l.Ours, recipes) {
				lines = append(lines, root.Lock+" pins "+off+": task build -- <recipe>, then task lock")
			}
		}
		return lines
	}
	for _, line := range stale("../..") {
		t.Error(line)
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"recipes/openssh.yaml": "package:\n  name: openssh\n  version: 10.2_p1\n  epoch: 2\n\nsubpackages:\n  - name: ${{package.name}}-client\n",
		"image/apko.lock.yaml": "include: image/apko.yaml\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n" +
			"    - gone-doc=1-r0 # gone\n    - openssh-client=10.2_p1-r1 # openssh\n    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n",
		"image/initrd/apko.lock.yaml": "include: image/initrd/apko.yaml\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n" +
			"    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n",
	})
	got := strings.Join(stale(dir), "\n")
	for _, want := range []string{"pins openssh-client=10.2_p1-r1", "pins gone-doc=1-r0"} {
		if !strings.Contains(got, want) {
			t.Errorf("a lock that %s is not held to its recipe:\n%s", want, got)
		}
	}
}

// What a recipe's file says it makes is what melange made of it: every package the locks pin from
// packages/ is one its origin's recipe declares, a subpackage named from a range or the package's
// name too. The builds' order is decided by the declared names, before anything is built.
func TestRecipesDeclareWhatTheLocksPin(t *testing.T) {
	recipes, err := melange.ReadDir("../../recipes")
	must(t, err)
	makes := map[string]bool{}
	for _, r := range recipes {
		for _, p := range r.Makes {
			makes[r.Name+" "+p] = true
		}
	}
	for _, root := range lock.Roots {
		l, err := lock.Read(filepath.Join("../..", root.Lock))
		must(t, err)
		for _, p := range l.Ours {
			if !makes[p.Origin+" "+p.Name] {
				t.Errorf("%s pins %s, made by %s, whose recipe does not declare it", root.Lock, p.Name, p.Origin)
			}
		}
	}
}

// writeTree writes files, by path under dir, with their bodies.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		writeFile(t, filepath.Join(dir, name), []byte(body))
	}
}

// indexOf writes an APKINDEX.tar.gz at path whose APKINDEX is db, as melange index lays it.
func indexOf(t *testing.T, path, db string) {
	t.Helper()
	f, err := os.Create(path)
	must(t, err)
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	must(t, tw.WriteHeader(&tar.Header{Name: "APKINDEX", Mode: 0o644, Size: int64(len(db))}))
	_, err = tw.Write([]byte(db))
	must(t, err)
	must(t, tw.Close())
	must(t, gz.Close())
}

// lockCheckout is a checkout task lock writes in: one recipe built in packages/, every root's
// configuration and lock, and apko's resolutions in _output/lock, by file, as resolved names:
// a recipe's from packages/ and Wolfi's from its URL.
func lockCheckout(t *testing.T, resolved map[string][]resolvedPackage) string {
	t.Helper()
	dir := t.TempDir()
	lockBody := func(config string) string {
		return "include: " + config + "\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n" +
			"    - foo=1.0-r0 # foo\n    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n"
	}
	files := map[string]string{"recipes/foo.yaml": "package:\n  name: foo\n  version: 1.0\n  epoch: 0\n"}
	for _, root := range lock.Roots {
		files[root.Config] = "contents:\n  packages:\n    - foo\n    - zlib\n"
		files[root.Lock] = lockBody(root.Config)
	}
	writeTree(t, dir, files)
	must(t, os.MkdirAll(filepath.Join(dir, "packages", "x86_64"), 0o755))
	indexOf(t, filepath.Join(dir, "packages", "x86_64", "APKINDEX.tar.gz"), "P:foo\nV:1.0-r0\no:foo\n\n")
	must(t, os.MkdirAll(filepath.Join(dir, out, "lock"), 0o755))
	for file, pkgs := range resolved {
		var doc struct {
			Contents struct {
				Packages []resolvedPackage `json:"packages"`
			} `json:"contents"`
		}
		doc.Contents.Packages = pkgs
		b, err := json.Marshal(doc)
		must(t, err)
		must(t, os.WriteFile(filepath.Join(dir, out, "lock", file), b, 0o644))
	}
	return dir
}

// image lock write moves every lock or none: a lock the initrd's resolution refuses leaves the
// root's and the tools' as they were too, so the tree never holds half a move for the next build
// to install. With every resolution good, each lock takes its own.
func TestLockWriteWritesBothLocksOrNeither(t *testing.T) {
	foo := resolvedPackage{"foo", "/work/packages/x86_64/foo-1.0-r0.apk", "1.0-r0"}
	zlib := resolvedPackage{"zlib", "https://packages.wolfi.dev/os/x86_64/zlib-1.3.1-r0.apk", "1.3.1-r0"}
	added := resolvedPackage{"nettle", "https://packages.wolfi.dev/os/x86_64/nettle-3.10.2-r2.apk", "3.10.2-r2"}
	wolfisFoo := resolvedPackage{"foo", "https://packages.wolfi.dev/os/x86_64/foo-1.1-r0.apk", "1.1-r0"}
	for _, c := range []struct {
		why      string
		resolved map[string][]resolvedPackage
	}{
		{"the initrd has no resolution", map[string][]resolvedPackage{"rootfs.lock.json": {foo, zlib, added}, "tools.lock.json": {foo, zlib}}},
		{"the initrd's resolution takes Wolfi's package for a recipe's", map[string][]resolvedPackage{"rootfs.lock.json": {foo, zlib, added}, "initrd.lock.json": {wolfisFoo, zlib, added}, "tools.lock.json": {foo, zlib}}},
		{"the tools have no resolution", map[string][]resolvedPackage{"rootfs.lock.json": {foo, zlib, added}, "initrd.lock.json": {foo, zlib}}},
	} {
		dir := lockCheckout(t, c.resolved)
		before := map[string]string{}
		for _, root := range lock.Roots {
			b, err := os.ReadFile(filepath.Join(dir, root.Lock))
			must(t, err)
			before[root.Lock] = string(b)
		}
		t.Chdir(dir)
		if err := lockCmd([]string{"write"}); err == nil {
			t.Errorf("%s: lock write passed", c.why)
		}
		for path, was := range before {
			if b, err := os.ReadFile(path); err != nil || string(b) != was {
				t.Errorf("%s: lock write failed and left %s rewritten (%v):\n%s", c.why, path, err, b)
			}
		}
	}
	t.Chdir(lockCheckout(t, map[string][]resolvedPackage{"rootfs.lock.json": {foo, zlib, added}, "initrd.lock.json": {foo, zlib}, "tools.lock.json": {foo, zlib, added}}))
	if err := lockCmd([]string{"write"}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"image/apko.lock.yaml": "nettle=3.10.2-r2", "image/initrd/apko.lock.yaml": "foo=1.0-r0", "build/tools/apko.lock.yaml": "nettle=3.10.2-r2"} {
		if l, err := lock.Read(path); err != nil || l.Pinned()[strings.Split(want, "=")[0]] != strings.Split(want, "=")[1] {
			t.Errorf("%s does not pin %s: %+v, %v", path, want, l, err)
		}
	}
}

// task lock -- <argument> is -all or nothing: a misspelling (-al, all) is refused before anything
// is written, not taken for a lock that keeps Wolfi's pins, and --all is -all, as Go's flags take
// it. So is any other argument of lock outdated and lock passed.
func TestLockRefusesAnArgumentItDoesNotTake(t *testing.T) {
	zlib := resolvedPackage{"zlib", "https://packages.wolfi.dev/os/x86_64/zlib-1.3.2-r0.apk", "1.3.2-r0"}
	resolved := map[string][]resolvedPackage{"rootfs.newest.json": {zlib}, "initrd.newest.json": {zlib}, "tools.newest.json": {zlib}}
	world := filepath.Join(out, "lock", "rootfs.world.yaml")
	for _, args := range [][]string{{"world", "-al"}, {"world", "all"}, {"world", "-all", "x"}, {"write", "--al"}, {"outdated", "-all"}, {"passed", "x"}} {
		t.Chdir(lockCheckout(t, resolved))
		if err := lockCmd(args); err == nil {
			t.Errorf("lock %s passed", strings.Join(args, " "))
		}
		if _, err := os.Stat(world); err == nil {
			t.Errorf("lock %s wrote %s", strings.Join(args, " "), world)
		}
	}
	for flag, pinned := range map[string]bool{"": true, "-all": false, "--all": false} {
		t.Chdir(lockCheckout(t, resolved))
		args := []string{"world"}
		if flag != "" {
			args = append(args, flag)
		}
		if err := lockCmd(args); err != nil {
			t.Fatalf("lock world %s: %v", flag, err)
		}
		b, err := os.ReadFile(world)
		must(t, err)
		if got := strings.Contains(string(b), "- zlib=1.3.1-r0"); got != pinned {
			t.Errorf("lock world %s keeps Wolfi's pins: %v, want %v:\n%s", flag, got, pinned, b)
		}
	}
}

// construct-tools installs its lock's pins and nothing else of its own: a package its
// configuration names that the lock does not pin, nor knows as provided, fails task tools before
// apk takes it at whatever Wolfi has that hour.
func TestToolsInstallOnlyWhatTheLockPins(t *testing.T) {
	tools := lock.Roots["tools"]
	for _, c := range []struct {
		names, provided, want string
	}{
		{"foo zlib", "", "foo=1.0-r0\nzlib=1.3.1-r0\n"},
		{"foo zlib extra", "", ""},
		{"foo zlib extra", "extra", "foo=1.0-r0\nzlib=1.3.1-r0\n"},
	} {
		t.Chdir(lockCheckout(t, nil))
		config := "contents:\n  packages:\n"
		for _, n := range strings.Fields(c.names) {
			config += "    - " + n + "\n"
		}
		writeFile(t, tools.Config, []byte(config))
		if c.provided != "" {
			l, err := lock.Read(tools.Lock)
			must(t, err)
			l.Provided = strings.Fields(c.provided)
			must(t, l.Write(tools))
		}
		var b strings.Builder
		err := lockPins(&b, tools)
		if c.want == "" {
			if err == nil || !strings.Contains(err.Error(), "extra") {
				t.Errorf("%s, %s provided: installs %q (%v)", c.names, c.provided, b.String(), err)
			}
		} else if err != nil || b.String() != c.want {
			t.Errorf("%s, %s provided: installs %q (%v), want %q", c.names, c.provided, b.String(), err, c.want)
		}
	}
}

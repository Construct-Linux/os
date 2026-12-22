package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A recipe's package, version and epoch come from its package block, and its needs from its
// runtime dependencies and build environment, constraints dropped.
func TestReadRecipe(t *testing.T) {
	p := filepath.Join(t.TempDir(), "gdm.yaml")
	body := `# A header comment.
package:
  name: gdm
  version: "51.0"
  epoch: 3
  dependencies:
    runtime:
      - gnome-shell
      - glib>=2.80

environment:
  contents:
    packages:
      - accountsservice-dev
      - build-base

pipeline:
  - uses: fetch
    with:
      uri: https://example
subpackages:
  - name: gdm-dev
`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := readRecipe(p)
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "gdm" || r.Version != "51.0" || r.Epoch != 3 || r.apk() != "gdm-51.0-r3.apk" ||
		strings.Join(r.Needs, ",") != "gnome-shell,glib,accountsservice-dev,build-base" {
		t.Errorf("%+v", r)
	}
}

// The recipes whose package is missing build in waves after the missing recipes they need, a subpackage
// counting as its recipe's.
func TestMissingInWaves(t *testing.T) {
	recipes := []recipe{
		{File: "gdm", Name: "gdm", Version: "51.0", Epoch: 3, Needs: []string{"accountsservice-dev", "gnome-shell"}, Makes: []string{"gdm"}},
		{File: "accountsservice", Name: "accountsservice", Version: "26", Epoch: 1, Makes: []string{"accountsservice", "accountsservice-dev"}},
		{File: "gnome-shell", Name: "gnome-shell", Version: "51.0", Epoch: 1, Needs: []string{"mutter-dev"}, Makes: []string{"gnome-shell"}},
		{File: "mutter", Name: "mutter", Version: "51.0", Epoch: 0, Makes: []string{"mutter", "mutter-dev"}},
	}
	have := map[string]bool{"mutter-51.0-r0.apk": true}
	if got := fmt.Sprint(missingInWaves(recipes, have)); got != "[[accountsservice gnome-shell] [gdm]]" {
		t.Errorf("waves %s", got)
	}
	// mutter missing too: gnome-shell waits for it, gdm for gnome-shell.
	if got := fmt.Sprint(missingInWaves(recipes, nil)); got != "[[accountsservice mutter] [gnome-shell] [gdm]]" {
		t.Errorf("waves without mutter %s", got)
	}
	// A cycle builds, one side first.
	cycle := []recipe{{File: "a", Name: "a", Needs: []string{"b-dev"}, Makes: []string{"a"}}, {File: "b", Name: "b", Needs: []string{"a"}, Makes: []string{"b", "b-dev"}}}
	if got := fmt.Sprint(missingInWaves(cycle, nil)); got != "[[b] [a]]" {
		t.Errorf("a cycle %s", got)
	}
}

// A recipe that needs another's subpackage builds in the wave after it, whatever the
// subpackage is called: systemd's libudev-dev and NetworkManager's libnm start with neither
// recipe's name. A subpackage named from the package's name or from a range of the recipe's
// data counts too.
func TestMissingInWavesAfterTheRecipeThatDeclaresANeed(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"systemd.yaml": "package:\n  name: systemd\n  version: 263\n  epoch: 0\n\ndata:\n  - name: standalone\n    items:\n      \"tmpfiles\": \"tmpfiles.standalone\"\n" +
			"  - name: filesystems\n    items:\n      ext4: ext4\n\npipeline:\n  - name: build it\n    runs: make\n\nsubpackages:\n  - name: \"libudev-dev\"\n    pipeline:\n      - uses: split/dev\n" +
			"  - range: standalone\n    name: ${{range.key}}-standalone\n  - name: rootfs-${{range.key}}\n    range: filesystems\n",
		"installer.yaml": "package:\n  name: installer\n  version: 1\n  epoch: 0\n  dependencies:\n    runtime:\n      - rootfs-ext4\n",
		"networkmanager.yaml": "package:\n  name: networkmanager\n  version: 1.56\n  epoch: 0\nenvironment:\n  contents:\n    packages:\n      - libudev-dev\n" +
			"subpackages:\n  - name: libnm\n  - name: ${{package.name}}-tui\n",
		"gnome-bluetooth.yaml": "package:\n  name: gnome-bluetooth\n  version: 48\n  epoch: 0\nenvironment:\n  contents:\n    packages:\n      - libudev-dev\n",
		"vitals.yaml":          "package:\n  name: gnome-shell-extension-vitals\n  version: 72\n  epoch: 0\nenvironment:\n  contents:\n    packages:\n      - libnm\n      - tmpfiles-standalone\n",
		"nmtui-theme.yaml":     "package:\n  name: nmtui-theme\n  version: 1\n  epoch: 0\nenvironment:\n  contents:\n    packages:\n      - networkmanager-tui\n",
	})
	recipes, err := readRecipes(dir)
	must(t, err)
	if got := fmt.Sprint(missingInWaves(recipes, nil)); got != "[[systemd] [gnome-bluetooth installer networkmanager] [nmtui-theme vitals]]" {
		t.Errorf("waves %s", got)
	}
}

// Prune keeps what the recipes make: a package's build at its recipe's version and epoch, and no
// other - an older one, a newer one a recipe took back, or one of a recipe that is gone.
func TestUnmade(t *testing.T) {
	dir := t.TempDir()
	for _, a := range []struct{ name, origin, pkgver string }{
		{"gdm-51.0-r2", "gdm", "51.0-r2"}, {"gdm-51.0-r3", "gdm", "51.0-r3"}, {"gdm-dev-51.0-r3", "gdm", "51.0-r3"},
		{"udev-261.3-r6", "systemd", "261.3-r6"}, {"udev-261.3-r7", "systemd", "261.3-r7"},
		{"mesa-26.2.9-r4", "mesa", "26.2.9-r4"},
	} {
		apkOf(t, filepath.Join(dir, a.name+".apk"), "origin = "+a.origin+"\npkgver = "+a.pkgver+"\n")
	}
	must(t, os.WriteFile(filepath.Join(dir, "APKINDEX.tar.gz"), nil, 0o644))
	recipes := []recipe{{Name: "gdm", Version: "51.0", Epoch: 3}, {Name: "systemd", Version: "261.3", Epoch: 6}}
	got, err := unmade(dir, recipes)
	if err != nil || strings.Join(got, " ") != "gdm-51.0-r2.apk mesa-26.2.9-r4.apk udev-261.3-r7.apk" {
		t.Errorf("unmade %v %v", got, err)
	}
	// An apk that does not say what made it stops prune before it names a file to delete.
	apkOf(t, filepath.Join(dir, "stray-1.0-r0.apk"), "pkgname = stray\n")
	if got, err := unmade(dir, recipes); err == nil {
		t.Errorf("a stray apk was ordered: %v", got)
	}
}

// apkOf writes an apk at path with pkginfo as its .PKGINFO: as melange lays it, a tar in gzip,
// the control segment, with a file of the package after it.
func apkOf(t *testing.T, path, pkginfo string) {
	t.Helper()
	f, err := os.Create(path)
	must(t, err)
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range []struct{ name, body string }{{".PKGINFO", pkginfo}, {"usr/bin/x", "#!/bin/sh\n"}} {
		must(t, tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body))}))
		_, err = tw.Write([]byte(e.body))
		must(t, err)
	}
	must(t, tw.Close())
	must(t, gz.Close())
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A recipe changed since its base (unbumpedRecipes) makes a new package only with a new version
// or epoch: the builder's cache (cache pull, packages missing) knows a package by its apk's
// name alone, so a changed recipe under the same name is a hit on the old build, and the release
// ships it. Without git or origin/main there is nothing to compare, and the test says so.
func TestChangedRecipesBumpVersionOrEpoch(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range unbumpedRecipes(t, root) {
		t.Error(e)
	}
}

// unbumpedRecipes says of each recipe under root changed since its base that still makes the apk
// it made. The base is CONSTRUCT_BASE_REF when it is set: on a push, check.yml gives the commit
// the branch was at before it (origin/main is then the commit pushed, and its merge-base would
// compare nothing), all zeros for a push that made the branch, whose last commit is then
// compared with its parent. Otherwise it is where the branch left origin/main, as a pull
// request's is.
func unbumpedRecipes(t *testing.T, root string) []string {
	t.Helper()
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
		return string(out), err
	}
	ref := os.Getenv("CONSTRUCT_BASE_REF")
	if ref != "" && strings.Trim(ref, "0") == "" {
		ref = "HEAD~1"
	}
	var base string
	if ref == "" {
		b, err := git("merge-base", "HEAD", "origin/main")
		if err != nil {
			t.Skipf("no merge-base with origin/main to compare recipes with: %v", err)
		}
		base = strings.TrimSpace(b)
	} else {
		b, err := git("rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
		if err != nil {
			t.Fatalf("CONSTRUCT_BASE_REF=%s is no commit of this checkout to compare recipes with: %v", ref, err)
		}
		base = strings.TrimSpace(b)
	}
	// The working tree against the base: what is committed on the branch and what is not yet.
	changed, err := git("diff", "--name-only", base, "--", "recipes")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, p := range strings.Fields(changed) {
		name, _, _ := strings.Cut(strings.TrimPrefix(p, "recipes/"), "/")
		names[strings.TrimSuffix(name, ".yaml")] = true
	}
	var unbumped []string
	for name := range names {
		file := filepath.Join(root, "recipes", name+".yaml")
		if _, err := os.Stat(file); err != nil {
			continue // removed
		}
		old, err := git("show", base+":recipes/"+name+".yaml")
		if err != nil {
			continue // new: no package of its name was built before
		}
		oldFile := filepath.Join(t.TempDir(), name+".yaml")
		if err := os.WriteFile(oldFile, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		was, err := readRecipe(oldFile)
		if err != nil {
			t.Fatal(err)
		}
		now, err := readRecipe(file)
		if err != nil {
			t.Fatal(err)
		}
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if was.apk() == now.apk() && withoutComments(old) != withoutComments(string(text)) {
			unbumped = append(unbumped, fmt.Sprintf("recipes/%s changed since %.12s but still makes %s: raise its epoch", name, base, now.apk()))
		}
	}
	return unbumped
}

// A recipe changed in a commit pushed to main, without a new version or epoch, fails: on a push,
// check.yml's checkout has origin/main at the commit pushed, and gives the commit before the push
// as CONSTRUCT_BASE_REF, or all zeros for the push that made the branch.
func TestARecipeChangedOnAPushToMainNeedsABump(t *testing.T) {
	const was = "package:\n  name: x\n  version: 1.0\n  epoch: 0\npipeline:\n  - runs: make\n"
	clone, before := pushedRepo(t, map[string][]byte{"recipes/x.yaml": []byte(was)},
		map[string][]byte{"recipes/x.yaml": []byte(was + "  - runs: make install\n")})
	for _, ref := range []string{before, strings.Repeat("0", 40)} {
		t.Setenv("CONSTRUCT_BASE_REF", ref)
		if got := unbumpedRecipes(t, clone); len(got) != 1 || !strings.HasPrefix(got[0], "recipes/x changed since") {
			t.Errorf("CONSTRUCT_BASE_REF=%s: unbumped = %q; want recipes/x", ref, got)
		}
	}
}

// withoutComments is a recipe without its blank lines and the lines that are only a comment, so
// a recipe whose comments alone changed builds what it built. A # inside a block scalar (a
// pipeline's runs: |) is the block's own text, which may land in a package, and stays.
func withoutComments(recipe string) string {
	var out []string
	block := -1 // the indent of the line that opened a block scalar, or -1 outside one
	for _, line := range strings.Split(recipe, "\n") {
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if block >= 0 && (trimmed == "" || indent > block) {
			out = append(out, line)
			continue
		}
		block = -1
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if blockScalar.MatchString(trimmed) {
			block = indent
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

var blockScalar = regexp.MustCompile(`(^-|:)\s*[|>][-+0-9]*$`)

func TestWithoutComments(t *testing.T) {
	was := "# old header\npackage:\n  name: x\n  # old\npipeline:\n  - runs: |\n      # kept\n      make\n"
	if got := withoutComments("# new header\n\npackage:\n  name: x\npipeline:\n  - runs: |\n      # kept\n      make\n"); got != withoutComments(was) {
		t.Errorf("only the comments outside block scalars changed, yet %q differs from %q", got, withoutComments(was))
	}
	if withoutComments(strings.Replace(was, "# kept", "# changed", 1)) == withoutComments(was) {
		t.Error("a # line inside a block scalar is the block's text, and a change to it is a change")
	}
}

// A root holds Wolfi's package where a recipe's should be when a package whose origin is a
// recipe's is installed at any version but the recipe's: Wolfi's bump above an override's
// version, which apko takes without a word. The subpackages of an overtaken recipe fail too;
// what no recipe makes, and a recipe's package at its own version, pass.
func TestOvertaken(t *testing.T) {
	recipes := []recipe{
		{File: "pcsc-lite", Name: "pcsc-lite", Version: "2.5.2", Epoch: 1},
		{File: "mesa", Name: "mesa", Version: "26.2.5", Epoch: 1},
	}
	db := []apkPackage{
		{Name: "pcsc-lite", Version: "2.5.3-r0", Origin: "pcsc-lite"}, {Name: "pcsc-lite-doc", Version: "2.5.3-r0", Origin: "pcsc-lite"},
		{Name: "mesa", Version: "26.2.5-r1", Origin: "mesa"}, {Name: "mesa-dev", Version: "26.2.5-r1", Origin: "mesa"},
		{Name: "glib", Version: "2.86.0-r0", Origin: "glib"},
	}
	got := overtaken(recipes, db)
	want := []string{
		"pcsc-lite is 2.5.3-r0 in the root, not the recipe's 2.5.2-r1: give recipes/pcsc-lite.yaml a version or epoch above Wolfi's, then task lock",
		"pcsc-lite-doc is 2.5.3-r0 in the root, not the recipe's 2.5.2-r1: give recipes/pcsc-lite.yaml a version or epoch above Wolfi's, then task lock",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("overtaken:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// apk's database and an index are blocks of one-letter fields, a package each: P: its name, V:
// its version, o: its origin, F: a directory and the R: lines after it the files in it, relative
// to the root. Fields nothing reads, and lines before the first package, are left.
func TestReadAPKDB(t *testing.T) {
	for _, c := range []struct {
		why, db string
		want    []apkPackage
	}{
		{"a database", "C:Q1abc=\nP:glib\nV:2.90.0-r0\nA:x86_64\no:glib\nD:so:libc.so.6\nF:usr/lib\nR:libglib-2.0.so.0\nR:libgio-2.0.so.0\nF:usr/bin\nR:gio\n\n" +
			"P:glib-lang\nV:2.90.0-r0\no:glib\nR:at-the-root\n",
			[]apkPackage{{"glib", "2.90.0-r0", "glib", []string{"usr/lib/libglib-2.0.so.0", "usr/lib/libgio-2.0.so.0", "usr/bin/gio"}}, {"glib-lang", "2.90.0-r0", "glib", []string{"at-the-root"}}}},
		{"an index", "V:ignored\nP:zlib\nV:1.3.1-r0\nS:12345\no:zlib\n", []apkPackage{{Name: "zlib", Version: "1.3.1-r0", Origin: "zlib"}}},
		{"nothing", "", nil},
	} {
		got, err := readAPKDB(strings.NewReader(c.db))
		if err != nil || fmt.Sprintf("%q", got) != fmt.Sprintf("%q", c.want) {
			t.Errorf("%s: %q, %v; want %q", c.why, got, err, c.want)
		}
	}
}

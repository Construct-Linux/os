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

	"github.com/Construct-Linux/os/internal/melange"
)

// The recipes whose package is missing build in waves after the missing recipes that make what
// they need, a subpackage of any name counting as its recipe's.
func TestMissingInWaves(t *testing.T) {
	recipes := []melange.Recipe{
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
	// systemd makes libudev-dev, whose name does not start with systemd's.
	udev := []melange.Recipe{
		{File: "systemd", Name: "systemd", Makes: []string{"systemd", "libudev-dev"}},
		{File: "gnome-bluetooth", Name: "gnome-bluetooth", Needs: []string{"libudev-dev"}, Makes: []string{"gnome-bluetooth"}},
	}
	if got := fmt.Sprint(missingInWaves(udev, nil)); got != "[[systemd] [gnome-bluetooth]]" {
		t.Errorf("waves of a subpackage named otherwise %s", got)
	}
	// A cycle builds, one side first.
	cycle := []melange.Recipe{{File: "a", Name: "a", Needs: []string{"b-dev"}, Makes: []string{"a"}}, {File: "b", Name: "b", Needs: []string{"a"}, Makes: []string{"b", "b-dev"}}}
	if got := fmt.Sprint(missingInWaves(cycle, nil)); got != "[[b] [a]]" {
		t.Errorf("a cycle %s", got)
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
	recipes := []melange.Recipe{{Name: "gdm", Version: "51.0", Epoch: 3}, {Name: "systemd", Version: "261.3", Epoch: 6}}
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

// unbumpedRecipes says of each recipe under root changed since its base (baseCommit) that still
// makes the apk it made.
func unbumpedRecipes(t *testing.T, root string) []string {
	t.Helper()
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
		return string(out), err
	}
	base, err := baseCommit(root)
	if err != nil {
		// A checkout with no origin/main has nothing to compare with; a base named that is not
		// there is a mistake.
		if os.Getenv("CONSTRUCT_BASE_REF") == "" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	// The working tree against the base: what is committed on the branch and what is not yet.
	changed, err := git("diff", "--name-only", base, "--", "recipes")
	if err != nil {
		t.Fatal(err)
	}
	// Each changed recipe, and whether a file in its directory changed: a patch its pipeline
	// applies changes the package as surely as its yaml does.
	names := map[string]bool{}
	for _, p := range strings.Fields(changed) {
		name, _, inDir := strings.Cut(strings.TrimPrefix(p, "recipes/"), "/")
		name = strings.TrimSuffix(name, ".yaml")
		names[name] = names[name] || inDir
	}
	var unbumped []string
	for name, dirChanged := range names {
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
		was, err := melange.Read(oldFile)
		if err != nil {
			t.Fatal(err)
		}
		now, err := melange.Read(file)
		if err != nil {
			t.Fatal(err)
		}
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if was.APK() == now.APK() && (dirChanged || withoutComments(old) != withoutComments(string(text))) {
			unbumped = append(unbumped, fmt.Sprintf("recipes/%s changed since %.12s but still makes %s: raise its epoch", name, base, now.APK()))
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

// A recipe's package changes with the files in its directory as surely as with its yaml: the
// patches melange's patch step applies (recipes/ghostty/*.patch). One changed, the yaml kept,
// makes the same apk, which the builder's cache serves; with the epoch raised it passes.
func TestARecipesPatchChangedNeedsABump(t *testing.T) {
	const recipe = "package:\n  name: x\n  version: 1.0\n  epoch: %d\npipeline:\n  - uses: patch\n    with:\n      patches: x/fix.patch\n"
	for epoch, want := range map[int]int{0: 1, 1: 0} {
		clone, before := pushedRepo(t,
			map[string][]byte{"recipes/x.yaml": fmt.Appendf(nil, recipe, 0), "recipes/x/fix.patch": []byte("-old\n+new\n")},
			map[string][]byte{"recipes/x.yaml": fmt.Appendf(nil, recipe, epoch), "recipes/x/fix.patch": []byte("-old\n+other\n")})
		t.Setenv("CONSTRUCT_BASE_REF", before)
		if got := unbumpedRecipes(t, clone); len(got) != want {
			t.Errorf("recipes/x/fix.patch changed, the epoch now %d: unbumped = %q, want %d", epoch, got, want)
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
	recipes := []melange.Recipe{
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

// image packages, as task packages and packages:prune run it in a checkout: missing prints the
// recipes packages/ lacks, a wave a line, with or without a packages/ at all; prune removes the
// apks no recipe makes now and prints each, and stops at an apk that does not say what made it;
// sources checks the recipes' git-checkouts. Any other argument is refused.
func TestPackagesCmd(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeTree(t, dir, map[string]string{
		"recipes/foo.yaml": "package:\n  name: foo\n  version: 1.0\n  epoch: 0\n",
		"recipes/bar.yaml": "package:\n  name: bar\n  version: 2.0\n  epoch: 1\n",
	})
	run := func(args ...string) string {
		t.Helper()
		printed, err := printedBy(t, func() error { return packagesCmd(args) })
		if err != nil {
			t.Errorf("packages %s: %v", strings.Join(args, " "), err)
		}
		return printed
	}
	if got := run("missing"); got != "bar foo\n" {
		t.Errorf("missing without packages/: %q", got)
	}
	pkgs := filepath.Join("packages", "x86_64")
	must(t, os.MkdirAll(pkgs, 0o755))
	apkOf(t, filepath.Join(pkgs, "bar-2.0-r1.apk"), "origin = bar\npkgver = 2.0-r1\n")
	apkOf(t, filepath.Join(pkgs, "bar-2.0-r0.apk"), "origin = bar\npkgver = 2.0-r0\n")
	apkOf(t, filepath.Join(pkgs, "baz-1-r0.apk"), "origin = baz\npkgver = 1-r0\n")
	if got := run("missing"); got != "foo\n" {
		t.Errorf("missing: %q", got)
	}
	if got := run("sources"); got != "sources: 0 git-checkouts on their remotes\n" {
		t.Errorf("sources: %q", got)
	}
	if got := run("prune"); got != "bar-2.0-r0.apk\nbaz-1-r0.apk\n" {
		t.Errorf("prune: %q", got)
	}
	if left, err := os.ReadDir(pkgs); err != nil || len(left) != 1 || left[0].Name() != "bar-2.0-r1.apk" {
		t.Errorf("prune left %v, %v", left, err)
	}
	apkOf(t, filepath.Join(pkgs, "stray-1.0-r0.apk"), "pkgname = stray\n")
	if err := packagesCmd([]string{"prune"}); err == nil {
		t.Error("prune past an apk that does not say what made it")
	}
	for _, args := range [][]string{{}, {"prnue"}, {"missing", "prune"}} {
		if printed, err := printedBy(t, func() error { return packagesCmd(args) }); err == nil {
			t.Errorf("packages %q passed: %s", args, printed)
		}
	}
	writeTree(t, dir, map[string]string{"recipes/foo.yaml": "package:\n  version: 1.0\n"})
	for _, cmd := range []string{"missing", "prune"} {
		if err := packagesCmd([]string{cmd}); err == nil {
			t.Errorf("packages %s past a recipe it cannot read", cmd)
		}
	}
}

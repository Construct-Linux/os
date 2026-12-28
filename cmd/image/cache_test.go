package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A cached build's key takes the pins its build reads from build/versions.env, each as its
// line, and refuses a pin the file does not set; every cacheable's pins are set there.
func TestPinLines(t *testing.T) {
	env := "# pins\nKERNEL_VERSION=7.2.10\nGRYPE_IMAGE=anchore/grype:latest@sha256:0\nKERNEL_SHA256=abc\n"
	got, err := pinLines(env, []string{"KERNEL_SHA256", "KERNEL_VERSION"})
	if err != nil || strings.Join(got, " ") != "KERNEL_SHA256=abc KERNEL_VERSION=7.2.10" {
		t.Errorf("pinLines: %v, %v", got, err)
	}
	if _, err := pinLines(env, []string{"QEMU_VERSION"}); err == nil {
		t.Error("a pin the file does not set passed")
	}
	t.Chdir("../..")
	for _, c := range cacheable {
		if _, err := cacheKey(c); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// cacheCheckout is a clone with what every cached output is built from committed - a recipe, and
// env as build/versions.env, files over them - and aws and docker on PATH as scripts that write
// their arguments to the file it answers: the bucket holds nothing, and nothing but packages/ is
// built here.
func cacheCheckout(t *testing.T, env []byte, files map[string]string) (clone, calls string) {
	t.Helper()
	tree := map[string][]byte{"build/versions.env": env, "build/x86-64-v3.env": []byte("CFLAGS=-march=x86-64-v3\n"),
		"kernel/desktop.config": []byte("CONFIG_X=y\n"), "firmware/Dockerfile": []byte("FROM x\n"), "build/qemu/Dockerfile": []byte("FROM x\n"),
		"recipes/glib.yaml": []byte("package:\n  name: glib\n  version: 2.91.1\n  epoch: 1\n")}
	for p, b := range files {
		tree[p] = []byte(b)
	}
	clone, _ = pushedRepo(t, tree, map[string][]byte{"recipes/x.yaml": []byte("package:\n  name: x\n  version: 1\n  epoch: 0\n")})
	bin := t.TempDir()
	calls = filepath.Join(bin, "calls")
	writeFile(t, filepath.Join(bin, "aws"), []byte("#!/bin/sh\necho aws \"$@\" >> "+calls+"\n"+
		"[ \"$1\" != s3api ] || { echo 'An error occurred (404) when calling the HeadObject operation: Not Found' >&2; exit 254; }\n"))
	writeFile(t, filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho docker \"$@\" >> "+calls+"\nexit 1\n"))
	for _, cmd := range []string{"aws", "docker"} {
		must(t, os.Chmod(filepath.Join(bin, cmd), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CONSTRUCT_PACKAGES_BUCKET", "bucket")
	return clone, calls
}

// cache push stores packages/ only as the committed recipes build it: the builder takes an apk
// by its name, so a build of a recipe edited and not committed, or of one never committed, would
// be its hit for the committed recipe. It is refused before anything is stored; a checkout whose
// recipes are committed stores packages/.
func TestCachePushRefusesPackagesOfUncommittedRecipes(t *testing.T) {
	env, err := os.ReadFile("../../build/versions.env")
	must(t, err)
	for why, edit := range map[string]string{
		"a recipe edited":         "recipes/glib.yaml",
		"a recipe not yet in git": "recipes/new.yaml",
	} {
		clone, calls := cacheCheckout(t, env, nil)
		writeFile(t, filepath.Join(clone, edit), []byte("package:\n  name: x\n  version: 1\n  epoch: 0\npipeline:\n  - runs: make\n"))
		t.Chdir(clone)
		if err := cacheCmd([]string{"push"}); err == nil || !strings.Contains(err.Error(), edit) {
			t.Errorf("%s: cache push answered %v; want a refusal naming %s", why, err, edit)
		}
		if b, _ := os.ReadFile(calls); strings.Contains(string(b), "aws s3") {
			t.Errorf("%s: cache push stored before it refused:\n%s", why, b)
		}
	}
	clone, calls := cacheCheckout(t, env, nil)
	t.Chdir(clone)
	if err := cacheCmd([]string{"push"}); err != nil {
		t.Fatalf("a checkout whose recipes are committed: %v", err)
	}
	if b, _ := os.ReadFile(calls); !strings.Contains(string(b), "aws s3 sync --only-show-errors --delete packages/ s3://bucket/packages/") {
		t.Errorf("a checkout whose recipes are committed did not store packages/:\n%s", b)
	}
}

// The bucket's packages/ is the one built with the checkout's build/x86-64-v3.env, melange's
// image and the Wolfi repository every recipe builds against: none of them names an apk anew, so
// a change to any of them is another place in the bucket, a miss, and every recipe builds again.
// cache pull reads packages/ where cache push writes it. A recipe, which its apk's name says, and
// another build's pin keep the place.
func TestPackagesCacheIsKeyedByWhatEveryRecipeBuildShares(t *testing.T) {
	env, err := os.ReadFile("../../build/versions.env")
	must(t, err)
	// where answers where pull reads packages/ from and push writes it to, in a checkout with files.
	where := func(files map[string]string) (pull, push string) {
		clone, calls := cacheCheckout(t, env, files)
		t.Chdir(clone)
		must(t, cacheCmd([]string{"pull"}))
		must(t, cacheCmd([]string{"push"}))
		b, _ := os.ReadFile(calls)
		for _, line := range strings.Split(string(b), "\n") {
			if sync, ok := strings.CutPrefix(line, "aws s3 sync --only-show-errors --delete "); ok {
				switch src, dst, _ := strings.Cut(sync, " "); {
				case dst == "packages/":
					pull = src
				case src == "packages/":
					push = dst
				}
			}
		}
		return pull, push
	}
	// setPin is build/versions.env with pin set to value.
	setPin := func(pin, value string) string {
		var lines []string
		for _, line := range strings.Split(strings.TrimSuffix(string(env), "\n"), "\n") {
			if !strings.HasPrefix(line, pin+"=") {
				lines = append(lines, line)
			}
		}
		return strings.Join(append(lines, pin+"="+value), "\n") + "\n"
	}
	pull, push := where(nil)
	if pull == "" || pull != push {
		t.Fatalf("pull reads packages/ from %q, push writes it to %q", pull, push)
	}
	for why, files := range map[string]map[string]string{
		"build/x86-64-v3.env":  {"build/x86-64-v3.env": "CFLAGS=-march=x86-64-v4\n"},
		"melange's image":      {"build/versions.env": setPin("MELANGE_IMAGE", "cgr.dev/chainguard/melange@sha256:0")},
		"the Wolfi repository": {"build/versions.env": setPin("WOLFI_REPOSITORY", "https://packages.wolfi.dev/another")},
	} {
		if _, got := where(files); got == push {
			t.Errorf("%s changed, and packages/ is stored where it was: %s", why, got)
		}
	}
	for why, files := range map[string]map[string]string{
		"a recipe":          {"recipes/glib.yaml": "package:\n  name: glib\n  version: 2.91.1\n  epoch: 2\n"},
		"the scanner's pin": {"build/versions.env": setPin("GRYPE_IMAGE", "anchore/grype@sha256:0")},
	} {
		if _, got := where(files); got != push {
			t.Errorf("%s changed, and packages/ moved from %s to %s", why, push, got)
		}
	}
}

// cacheBucket stands a directory for the bucket behind the aws cacheCheckout put on PATH:
// head-object finds what cp stored there, cp copies either way, and sync fails when failSync.
func cacheBucket(t *testing.T, calls string, failSync bool) {
	t.Helper()
	bucket := t.TempDir()
	sync := ""
	if failSync {
		sync = "[ \"$2\" != sync ] || exit 1\n"
	}
	writeFile(t, filepath.Join(filepath.Dir(calls), "aws"), []byte("#!/bin/sh\necho aws \"$@\" >> "+calls+"\n"+sync+
		"B="+bucket+"\n"+`case "$1 $2" in
"s3api head-object") [ -f "$B/$6" ] && exit 0; echo 'An error occurred (404) when calling the HeadObject operation: Not Found' >&2; exit 254 ;;
"s3 cp") case $4 in
	s3://*) cp "$B/${4#s3://*/}" "$5" ;;
	*) mkdir -p "$(dirname "$B/${5#s3://*/}")" && cp "$4" "$B/${5#s3://*/}" ;;
	esac ;;
esac
`))
	must(t, os.Chmod(filepath.Join(filepath.Dir(calls), "aws"), 0o755))
}

// What cache push stores of the outputs built, cache pull lays back where their builds wrote
// them; an output not built is not stored, and one the bucket lacks is a miss.
func TestCachePullLaysBackWhatPushStored(t *testing.T) {
	env, err := os.ReadFile("../../build/versions.env")
	must(t, err)
	clone, calls := cacheCheckout(t, env, nil)
	cacheBucket(t, calls, false)
	t.Chdir(clone)
	built := map[string]string{"_output/kernel/bzImage": "kernel", "_output/modules/m.ko": "module", "_output/firmware/firmware.tar": "firmware"}
	for p, b := range built {
		writeFile(t, p, []byte(b))
	}
	must(t, cacheCmd([]string{"push"}))
	for _, d := range []string{"_output/kernel", "_output/modules", "_output/firmware"} {
		must(t, os.RemoveAll(d))
	}
	must(t, cacheCmd([]string{"packages"}))
	for p := range built {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("cache packages fetched %s", p)
		}
	}
	must(t, cacheCmd([]string{"pull"}))
	for p, want := range built {
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Errorf("%s after pull: %q, %v; want %q", p, b, err, want)
		}
	}
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "docker load") || strings.Contains(string(b), "docker save") {
		t.Errorf("the QEMU image, neither built nor stored, went through docker:\n%s", b)
	}
}

// A sync of packages/ that fails fails pull and push: a builder that went on would build every
// recipe, or store outputs beside packages/ it did not store.
func TestCacheFailsWithTheSyncOfPackages(t *testing.T) {
	env, err := os.ReadFile("../../build/versions.env")
	must(t, err)
	for _, cmd := range []string{"pull", "packages", "push"} {
		clone, calls := cacheCheckout(t, env, nil)
		cacheBucket(t, calls, true)
		t.Chdir(clone)
		if err := cacheCmd([]string{cmd}); err == nil {
			t.Errorf("cache %s passed a failed sync", cmd)
		}
	}
}

// cache takes pull or push alone, and the bucket from CONSTRUCT_PACKAGES_BUCKET; anything else is
// refused before the bucket is asked.
func TestCacheTakesPullOrPushAndABucket(t *testing.T) {
	env, err := os.ReadFile("../../build/versions.env")
	must(t, err)
	clone, calls := cacheCheckout(t, env, nil)
	t.Chdir(clone)
	for _, args := range [][]string{{"pull", "push"}, {"fetch"}} {
		if err := cacheCmd(args); err == nil {
			t.Errorf("%q passed", args)
		}
	}
	t.Setenv("CONSTRUCT_PACKAGES_BUCKET", "")
	if err := cacheCmd([]string{"pull"}); err == nil {
		t.Error("pull without a bucket passed")
	}
	if b, _ := os.ReadFile(calls); len(b) > 0 {
		t.Errorf("the bucket was asked:\n%s", b)
	}
}

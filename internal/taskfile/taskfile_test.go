package taskfile

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// testKeys are the harness's throwaway keys, there already: keygen:test makes none.
func (w *world) testKeys() {
	for _, f := range []string{".cache/test-keys/release.pgp", ".cache/test-keys/pcr.pem", ".cache/test-keys/pcr-public.pem", ".cache/test-keys/secureboot/db.crt"} {
		w.file(f, "")
	}
}

// A release of test:lifecycle's that fails to build says why where the run's output is read: the
// end of its build's log, as task build shows a recipe's, and nothing after it runs.
func TestALifecycleReleaseThatFailsToBuildShowsItsLog(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.testKeys()
	w.stub("task", `for ((i = 1; i <= 60; i++)); do echo "usb line $i"; done; exit 1`)
	out, err := w.task("test:lifecycle")
	if err == nil {
		t.Fatalf("test:lifecycle passed with a release that does not build:\n%s", out)
	}
	if !strings.Contains(out, "usb line 60\n") {
		t.Errorf("test:lifecycle shows nothing of the failed build's log:\n%s", out)
	}
	if n := len(w.calls("task")); n != 1 {
		t.Errorf("test:lifecycle built %d releases, want it to stop at the first", n)
	}
	if d := w.calls("docker"); len(d) != 0 {
		t.Errorf("test:lifecycle ran %q after a release failed", d)
	}
}

// stick is what task usb reads before it runs cmd/image: the package key (task keygen), the
// public keys in SIGNING_HOME, keys here, and cmd/image itself, which task tools builds: a
// stand-in that writes what each of its commands writes and fails as IMAGE_FAIL says.
func (w *world) stick() {
	for _, f := range []string{"melange.rsa.pub", "build/dbx.auth", "keys/release.pgp", "keys/pcr-public.pem", "keys/secureboot/PK.crt", "keys/secureboot/KEK.crt", "keys/secureboot/db.crt", "keys/secureboot/PK.auth", "keys/secureboot/KEK.auth", "keys/secureboot/db.auth"} {
		w.file(f, "")
	}
	w.file("_output/bin/image", standIn+`case "$1" in
disk) mkdir -p _output/disk && touch _output/disk/root.img _output/disk.raw _output/root.tar ;;
usb) mkdir -p _output/usb/efi/EFI _output/usb/root/etc && touch _output/usb/built.json _output/usb/efi/EFI/BOOTX64.EFI _output/usb/root/etc/os-release _output/root.tar ;;
usb-seal) touch _output/usb/root.raw ;;
usb-join) touch _output/usb/construct.efi ;;
usb-disk) touch _output/usb/disk.raw ;;
forge) touch _output/lifecycle/forged.stick ;;
esac
if [ "$1" = "$IMAGE_FAIL" ]; then exit 3; fi
`)
}

// A stick's kernel image carries the PCR key's public half as it is kept - keys/, pinned, for a
// release's key in KMS; beside the key in SIGNING_HOME otherwise - never one derived from the key
// it is then signed with: sign-pcr holds the key to the half, so a key that is not the one
// installed machines' TPMs hold /var's key to stops the build instead of shipping in it.
func TestAStickCarriesThePCRKeysPublicHalfAsItIsKept(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		from string
	}{
		"in files": {[]string{"usb", "SIGNING_HOME=home", "--", "-test"}, "home/pcr-public.pem"},
		"in KMS":   {[]string{"usb", "KMS=true", "--", "-version", "20261004.1"}, "keys/pcr-public.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.stick()
			for _, f := range []string{"release.pgp", "pcr.pem", "secureboot/PK.crt", "secureboot/KEK.crt", "secureboot/db.crt", "secureboot/PK.auth", "secureboot/KEK.auth", "secureboot/db.auth"} {
				w.file("home/"+f, "")
			}
			w.file("keys/pcr-public.pem", "the half keys/ pins")
			w.file("home/pcr-public.pem", "the half beside the person's key")
			if out, err := w.task(c.args...); err != nil {
				t.Fatalf("task %s: %v\n%s", strings.Join(c.args, " "), err, out)
			}
			got, err := os.ReadFile(filepath.Join(w.dir, "_output/release-key/pcr-public.pem"))
			if want, _ := os.ReadFile(filepath.Join(w.dir, c.from)); err != nil || string(got) != string(want) {
				t.Errorf("the stick's PCR public half is %q (%v), want %s's %q", got, err, c.from, want)
			}
		})
	}
}

// What a container writes as root is the person's again, their uid's and their gid's, once it
// ends however it ends: what apko and melange write, and what cmd/image writes in
// construct-tools, whose exit is the step's, so a step that fails stops the task. The stick's
// baked root alone stays root's until usb-seal has sealed it, since the image's files must be
// root's. What only gives files back runs build/versions.env's wolfi-base, pinned as every image a
// build runs is.
func TestWhatAContainerWroteIsGivenBack(t *testing.T) {
	env, err := os.ReadFile("../../build/versions.env")
	if err != nil {
		t.Fatal(err)
	}
	wolfi := regexp.MustCompile(`(?m)^WOLFI_BASE_IMAGE=(\S+)$`).FindSubmatch(env)
	if wolfi == nil {
		t.Fatal("build/versions.env pins no WOLFI_BASE_IMAGE")
	}
	usb := []string{"usb", "SIGNING_HOME=keys", "--", "-test"}
	for _, c := range []struct {
		name  string
		task  []string
		fail  string   // the cmd/image command that fails, none when empty
		next  string   // the go command after it, which its failure must stop
		mine  []string // the person's after the task
		roots []string // still root's
		gone  []string // no longer there
	}{
		{"build", []string{"build", "--", "foo"}, "", "", []string{"packages/x86_64/foo-1-r0.apk", "packages/x86_64/APKINDEX.tar.gz", ".cache/out/foo/x86_64/foo-1-r0.apk"}, nil, []string{"packages/x86_64/APKINDEX.new.tar.gz"}},
		// lock builds both roots, so rootfs and initrd are checked here.
		{"lock", []string{"lock"}, "", "", []string{"_output/lock/rootfs.newest.json", "_output/rootfs.tar", "_output/initrd.tar"}, nil, nil},
		{"packages:prune", []string{"packages:prune"}, "", "", []string{"packages/x86_64/APKINDEX.tar.gz"}, nil, nil},
		{"disk fails", []string{"disk", "--", "-test"}, "disk", "", []string{"_output/disk/root.img", "_output/disk.raw", "_output/root.tar"}, nil, nil},
		{"usb fails", usb, "usb", "run ./cmd/image sign-efi", []string{"_output/usb", "_output/usb/built.json", "_output/usb/efi/EFI/BOOTX64.EFI", "_output/root.tar"}, []string{"_output/usb/root", "_output/usb/root/etc/os-release"}, nil},
		{"usb-seal fails", usb, "usb-seal", "run ./cmd/image sign-pcr", []string{"_output/usb/root.raw", "_output/usb/root/etc/os-release"}, nil, nil},
		{"usb-join fails", usb, "usb-join", "run ./cmd/image usb-sign", []string{"_output/usb/construct.efi"}, nil, nil},
		{"usb-disk fails", usb, "usb-disk", "", []string{"_output/usb/disk.raw"}, nil, nil},
		{"usb", usb, "", "", []string{"_output/usb/built.json", "_output/usb/efi/EFI/BOOTX64.EFI", "_output/usb/root/etc/os-release", "_output/usb/root.raw", "_output/usb/construct.efi", "_output/usb/disk.raw"}, nil, nil},
		{"forge fails", []string{"test:lifecycle"}, "forge", "run ./cmd/image lifecycle", []string{"_output/lifecycle/forged.stick", "_output/lifecycle/v2.raw", "_output/lifecycle/v3.release/SHA256SUMS"}, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.testKeys()
			w.stick()
			// What image lifecycle-release keeps of each release task usb built, which go, a
			// stand-in, does not.
			w.file("_output/lifecycle/v2.raw", "")
			w.file("_output/lifecycle/v3.release/SHA256SUMS", "")
			// What apko and melange's index, recorded and not run, would have written, and an
			// apk prune keeps, for it to index.
			for _, f := range []string{"packages/x86_64/bar-1-r0.apk", "packages/x86_64/APKINDEX.new.tar.gz", "packages/x86_64/APKINDEX.tar.gz", "_output/rootfs.tar", "_output/initrd.tar", "_output/lock/rootfs.newest.json"} {
				w.file(f, "")
			}
			w.env = append(w.env, "IMAGE_FAIL="+c.fail)
			out, err := w.task(c.task...)
			if c.fail == "" && err != nil {
				t.Fatalf("task %s: %v\n%s", c.task[0], err, out)
			}
			if c.fail != "" && (err == nil || !strings.Contains(out, "exit status 3")) {
				t.Fatalf("task %s with cmd/image %s failing: %v, want its exit status 3\n%s", c.task[0], c.fail, err, out)
			}
			for _, g := range w.calls("go") {
				// By its words: image lifecycle-release, which runs before forge, is not lifecycle.
				if next := strings.Fields(c.next); len(next) > 0 && len(g) >= len(next) && slices.Equal(g[:len(next)], next) {
					t.Errorf("go %s ran after cmd/image %s failed", c.next, c.fail)
				}
			}
			for _, d := range w.calls("docker") {
				for _, a := range d {
					if d[0] == "run" && strings.Contains(a, "wolfi-base") && a != string(wolfi[1]) {
						t.Errorf("docker runs %s, want build/versions.env's %s", a, wolfi[1])
					}
				}
			}
			owners := w.owners()
			for _, p := range c.mine {
				if owners[p] != "1000:2000" {
					t.Errorf("%s is %q's, want the person's, 1000:2000", p, owners[p])
				}
			}
			for _, p := range c.roots {
				if o, ok := owners[p]; ok {
					t.Errorf("%s was given to %s, want it root's", p, o)
				}
			}
			for _, p := range c.gone {
				if _, err := os.Stat(filepath.Join(w.dir, p)); !os.IsNotExist(err) {
					t.Errorf("%s is still there", p)
				}
			}
		})
	}
}

// A prune that takes every apk out of packages/ leaves no index, as a checkout has before its
// first build, and not the old one, which names the apks it took out: melange, given no apk,
// writes no index.
func TestAPruneThatLeavesNoApkLeavesNoIndex(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.file("melange.rsa", "")
	w.file("melange.rsa.pub", "")
	w.file("packages/x86_64/APKINDEX.tar.gz", "the index of the apks prune took out")
	if out, err := w.task("packages:prune"); err != nil {
		t.Fatalf("task packages:prune: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "packages/x86_64/APKINDEX.tar.gz")); !os.IsNotExist(err) {
		t.Errorf("packages/ holds no apk and still an index (%v)", err)
	}
}

// The release builder checks a commit as a pull request is checked - task check: gofmt, vet, the
// Go tests, growth and the recipes' sources - before it builds, signs or publishes anything: a
// commit whose checks failed on its push is on main all the same. It compares with the newest
// release, the build machines last updated to and whose packages the cache holds: a recipe
// changed since without a new version is the cache's old build in the release. A check that
// fails, or no release to compare with, stops release:check and the release built on it.
func TestTheBuilderChecksACommitBeforeItBuildsIt(t *testing.T) {
	for name, c := range map[string]struct {
		task             []string
		goTest, describe string
		checked          bool
	}{
		"release:check":                 {[]string{"release:check"}, "", "echo v20261220.1", true},
		"release:check, a test failing": {[]string{"release:check"}, "exit 1", "echo v20261220.1", false},
		"release:check, no release":     {[]string{"release:check"}, "", "exit 128", false},
		"release:build, a test failing": {[]string{"release:build"}, "exit 1", "echo v20261220.1", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.env = append(w.env, "CONSTRUCT_BUILDER=builder", "CONSTRUCT_PACKAGES_BUCKET=packages", "CONSTRUCT_DIST_BUCKET=dist")
			w.stub("git", `[ "$1" = describe ] || exit 0
`+c.describe)
			// go test records the base it compares with, a call of its own named "base<".
			w.stub("go", `[ "$1" = test ] || exit 0
rec=$(printf '%s\x1f' "base<" "$CONSTRUCT_BASE_REF")
printf '%s\x1e' "$rec" >> "$STANDIN_LOG"
`+c.goTest)
			for _, p := range []string{"gofmt", "install", "construct-github-token", "nproc"} {
				w.stub(p, "")
			}
			w.stub("tee", "cat")
			out, err := w.task(c.task...)
			if (err == nil) != c.checked {
				t.Fatalf("task %s: %v, want it to pass %v\n%s", c.task[0], err, c.checked, out)
			}
			tested, built := -1, -1
			for i, r := range w.records() {
				switch {
				case r[0] == "base<" && tested < 0:
					tested = i
					if r[1] != "v20261220.1" {
						t.Errorf("go test compared with %q, want the newest release, v20261220.1", r[1])
					}
				case r[0] == "aws" || r[0] == "task" || r[0] == "docker" && r[1] == "build" ||
					r[0] == "go" && len(r) > 3 && strings.HasPrefix(r[3], "sign-"):
					if built < 0 {
						built = i
					}
				}
			}
			switch {
			case c.checked && (tested < 0 || built < tested):
				t.Errorf("record %d builds or publishes, %d tests: the tests run first", built, tested)
			case !c.checked && built >= 0:
				t.Errorf("%q ran, after the check failed", w.records()[built])
			}
		})
	}
}

// release:withdraw records the withdrawal in the repository's tags, refs/tags/withdrawn/v<version>,
// before it changes any index: channel-index signs no index that lists a version recorded so,
// and an index put back in the bucket from before the withdrawal would otherwise be signed again
// at the next release. A record there already - a withdrawal tried before - is taken; with none
// there and none made, no index changes.
func TestAWithdrawalIsRecordedBeforeAnIndexChanges(t *testing.T) {
	for name, c := range map[string]struct {
		made, there bool
	}{
		"recorded":        {true, false},
		"recorded before": {false, true},
		"not recorded":    {false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			exit := func(ok bool) string {
				if ok {
					return "exit 0"
				}
				return "exit 1"
			}
			w.stub("gh", `case "$*" in
*"--method POST"*"ref=refs/tags/withdrawn/v20261004.1"*) `+exit(c.made)+` ;;
*"git/ref/tags/withdrawn/v20261004.1"*) `+exit(c.there)+` ;;
*"git/ref/tags/v20261004.1"*) echo 0123456789abcdef0123456789abcdef01234567 ;;
*) exit 1 ;;
esac`)
			out, err := w.task("release:withdraw", "VERSION=20261004.1", "CHANNEL=testing", "CONSTRUCT_DIST_BUCKET=dist")
			if recorded := c.made || c.there; (err == nil) != recorded {
				t.Fatalf("release:withdraw: %v, want it to pass %v\n%s", err, recorded, out)
			}
			recorded, changed := -1, -1
			for i, r := range w.records() {
				if r[0] == "gh" && slices.Contains(r, "--method") && slices.Contains(r, "ref=refs/tags/withdrawn/v20261004.1") && recorded < 0 {
					recorded = i
					if !slices.Contains(r, "sha=0123456789abcdef0123456789abcdef01234567") {
						t.Errorf("the withdrawal is recorded at %q, want the release's commit", r)
					}
				}
				if r[0] == "go" && len(r) > 2 && r[2] == "./cmd/image" && r[3] == "channel-index" && changed < 0 {
					changed = i
				}
			}
			switch {
			case recorded < 0:
				t.Error("no withdrawal recorded")
			case (c.made || c.there) && changed < recorded:
				t.Errorf("an index changed (%d) before the withdrawal was recorded (%d)", changed, recorded)
			case !c.made && !c.there && changed >= 0:
				t.Errorf("an index changed with no withdrawal recorded: %q", w.records()[changed])
			}
		})
	}
}

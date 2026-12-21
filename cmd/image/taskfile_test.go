package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// taskWorld runs the real task on a copy of Taskfile.yml, in a directory that holds what a test
// puts there, with stand-ins on PATH for every program a task starts: what a task does is what it
// asks of docker, go, task and the rest, and none of them may run for real in a test. The rest of
// PATH is tools that only read and make files; a command that is neither fails the task. Worlds
// share nothing, so their tests run in parallel.
type taskWorld struct {
	t        *testing.T
	task     string
	dir, bin string
	log      string
	env      []string
}

func newTaskWorld(t *testing.T) *taskWorld {
	t.Helper()
	task, err := exec.LookPath("task")
	if err != nil {
		t.Skip("no task on PATH; task check, which CI runs, has it")
	}
	root := t.TempDir()
	w := &taskWorld{t: t, task: task, dir: filepath.Join(root, "checkout"), bin: filepath.Join(root, "bin"), log: filepath.Join(root, "calls")}
	w.env = []string{"PATH=" + w.bin, "HOME=" + filepath.Join(root, "home"), "TASK_LOG=" + w.log, "TEST_UID=1000", "TEST_GID=2000"}
	if err := os.MkdirAll(w.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"Taskfile.yml", "build/versions.env"} {
		data, err := os.ReadFile(filepath.Join("../..", f))
		if err != nil {
			t.Fatal(err)
		}
		w.file(f, string(data))
	}
	for _, c := range []string{"basename", "bash", "cat", "cp", "dirname", "find", "flock", "head", "ls", "mkdir", "mv", "rm", "sed", "sh", "sort", "tail", "touch"} {
		p, err := exec.LookPath(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, filepath.Join(w.bin, c)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []string{"aws", "gh", "git", "go", "openssl", "task", "xz"} {
		w.stub(c, "")
	}
	// chown records each file it gives to an owner, every one beneath a path with -R, in the
	// checkout as /work is.
	w.env = append(w.env, "OWNED="+filepath.Join(root, "owned"))
	w.stub("chown", `r=
if [ "$1" = -R ]; then r=1; shift; fi
owner=$1
shift
st=0
for p in "$@"; do
  p=${p#/work/}
  [ -e "$p" ] || { echo "chown: no $p" >&2; st=1; continue; }
  if [ -n "$r" ]; then find "$p"; else echo "$p"; fi | while read -r f; do printf '%s\t%s\n' "$owner" "$f"; done >> "$OWNED"
done
exit $st`)
	w.stub("id", `case "$1" in -u) echo "$TEST_UID" ;; -g) echo "$TEST_GID" ;; *) exit 1 ;; esac`)
	// A container of construct-tools, whose entrypoint is bash, or of wolfi-base runs its
	// command here, in the checkout as /work is; any other image's is only recorded, but for
	// melange's build of a recipe, which leaves an apk of it in its out-dir.
	w.stub("docker", `[ "$1" = run ] || exit 0
args=("$@")
for i in "${!args[@]}"; do
  case "${args[$i]}" in
  construct-tools) exec bash "${args[@]:i+1}" ;;
  *wolfi-base*) exec "${args[@]:i+1}" ;;
  --out-dir) d=${args[$((i + 1))]} && mkdir -p "$d/x86_64" && touch "$d/x86_64/${d##*/}-1-r0.apk" ;;
  esac
done`)
	return w
}

// file writes content to path under the checkout.
func (w *taskWorld) file(path, content string) {
	w.t.Helper()
	p := filepath.Join(w.dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		w.t.Fatal(err)
	}
}

// stub puts a stand-in for name on PATH that records its command line, then runs script.
func (w *taskWorld) stub(name, script string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.bin, name), []byte(standIn+script+"\n"), 0o755); err != nil {
		w.t.Fatal(err)
	}
}

// standIn records a stand-in's name and arguments, \x1f after each and \x1e after the call, in
// one write.
const standIn = "#!/bin/bash\nrec=$(printf '%s\\x1f' \"${0##*/}\" \"$@\")\nprintf '%s\\x1e' \"$rec\" >> \"$TASK_LOG\"\n"

// run runs task with args in the checkout, returning what it printed.
func (w *taskWorld) run(args ...string) (string, error) {
	w.t.Helper()
	cmd := exec.Command(w.task, args...)
	cmd.Dir = w.dir
	cmd.Env = w.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// calls is every recorded command line of the stand-in name, in order.
func (w *taskWorld) calls(name string) [][]string {
	w.t.Helper()
	data, err := os.ReadFile(w.log)
	if err != nil && !os.IsNotExist(err) {
		w.t.Fatal(err)
	}
	var calls [][]string
	for _, rec := range strings.Split(string(data), "\x1e") {
		args := strings.Split(strings.TrimSuffix(rec, "\x1f"), "\x1f")
		if args[0] == name {
			calls = append(calls, args[1:])
		}
	}
	return calls
}

// owners is who each file chown gave away belongs to now.
func (w *taskWorld) owners() map[string]string {
	w.t.Helper()
	owned := ""
	for _, e := range w.env {
		if v, ok := strings.CutPrefix(e, "OWNED="); ok {
			owned = v
		}
	}
	data, err := os.ReadFile(owned)
	if err != nil && !os.IsNotExist(err) {
		w.t.Fatal(err)
	}
	owners := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if owner, path, ok := strings.Cut(line, "\t"); ok {
			owners[path] = owner
		}
	}
	return owners
}

// testKeys are the harness's throwaway keys, there already: keygen:test makes none.
func (w *taskWorld) testKeys() {
	for _, f := range []string{".cache/test-keys/release.pgp", ".cache/test-keys/pcr.pem", ".cache/test-keys/secureboot/db.crt"} {
		w.file(f, "")
	}
}

// A release of test:lifecycle's that fails to build says why where the run's output is read: the
// end of its build's log, as task build shows a recipe's, and nothing after it runs.
func TestALifecycleReleaseThatFailsToBuildShowsItsLog(t *testing.T) {
	t.Parallel()
	w := newTaskWorld(t)
	w.testKeys()
	w.stub("task", `for ((i = 1; i <= 60; i++)); do echo "usb line $i"; done; exit 1`)
	out, err := w.run("test:lifecycle")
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
func (w *taskWorld) stick() {
	for _, f := range []string{"melange.rsa.pub", "build/dbx.auth", "keys/release.pgp", "keys/secureboot/PK.crt", "keys/secureboot/KEK.crt", "keys/secureboot/db.crt", "keys/secureboot/PK.auth", "keys/secureboot/KEK.auth", "keys/secureboot/db.auth"} {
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
		{"build", []string{"build", "--", "foo"}, "", "", []string{"packages/x86_64/foo-1-r0.apk", "packages/x86_64/APKINDEX.tar.gz", ".cache/out/foo/x86_64/foo-1-r0.apk", ".cache/logs/foo.log"}, nil, []string{"packages/x86_64/APKINDEX.new.tar.gz"}},
		{"rootfs", []string{"rootfs"}, "", "", []string{"_output/rootfs.tar"}, nil, nil},
		{"initrd", []string{"initrd"}, "", "", []string{"_output/initrd.tar"}, nil, nil},
		{"lock", []string{"lock"}, "", "", []string{"_output/lock/rootfs.newest.json", "_output/rootfs.tar", "_output/initrd.tar"}, nil, nil},
		{"packages:prune", []string{"packages:prune"}, "", "", []string{"packages/x86_64/APKINDEX.tar.gz"}, nil, nil},
		{"disk", []string{"disk", "--", "-test"}, "", "", []string{"_output/disk/root.img", "_output/disk.raw", "_output/root.tar"}, nil, nil},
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
			w := newTaskWorld(t)
			w.testKeys()
			w.stick()
			// What test:lifecycle copies of each release task usb built.
			w.file("_output/usb/disk.raw", "")
			w.file("_output/release/20261221.1/SHA256SUMS", "")
			// What apko and melange's index, recorded and not run, would have written.
			for _, f := range []string{"packages/x86_64/APKINDEX.new.tar.gz", "packages/x86_64/APKINDEX.tar.gz", "_output/rootfs.tar", "_output/initrd.tar", "_output/lock/rootfs.newest.json"} {
				w.file(f, "")
			}
			w.env = append(w.env, "IMAGE_FAIL="+c.fail)
			out, err := w.run(c.task...)
			if c.fail == "" && err != nil {
				t.Fatalf("task %s: %v\n%s", c.task[0], err, out)
			}
			if c.fail != "" && (err == nil || !strings.Contains(out, "exit status 3")) {
				t.Fatalf("task %s with cmd/image %s failing: %v, want its exit status 3\n%s", c.task[0], c.fail, err, out)
			}
			for _, g := range w.calls("go") {
				if c.next != "" && strings.HasPrefix(strings.Join(g, " "), c.next) {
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

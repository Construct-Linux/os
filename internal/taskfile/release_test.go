package taskfile

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// builder is the release builder's environment, and stand-ins for what only it has.
func (w *world) builder() {
	w.env = append(w.env, "CONSTRUCT_BUILDER=builder", "CONSTRUCT_PACKAGES_BUCKET=packages", "CONSTRUCT_DIST_BUCKET=dist")
	for _, p := range []string{"gofmt", "install", "construct-github-token", "nproc"} {
		w.stub(p, "")
	}
	w.stub("tee", "cat")
}

// clone makes the checkout a clone of main, as the builder's is: a real git, recorded, whose origin
// is a bare repository beside it, and main's commit is the release v20261220.1's. go is a stand-in
// whose tests pass, that names the next release, and whose task lock moves a pin when LOCK_MOVES
// is set.
func (w *world) clone() {
	w.t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		w.t.Skip("no git on PATH")
	}
	w.stub("git", `exec `+real+` "$@"`)
	w.stub("go", `case "$*" in
"run ./cmd/image release-version") echo 20261223.1 ;;
"run ./cmd/image lock write"*) [ -z "$LOCK_MOVES" ] || echo "moved" >> image/apko.lock.yaml ;;
esac`)
	w.env = append(w.env, "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")
	for _, f := range []string{"image/apko.lock.yaml", "image/initrd/apko.lock.yaml", "build/tools/apko.lock.yaml"} {
		w.file(f, "pins\n")
	}
	w.file(".gitignore", "_output/\n.cache/\npackages/\nmelange.rsa*\n")
	origin := filepath.Join(filepath.Dir(w.dir), "origin.git")
	w.git("init", "-q", "--bare", "-b", "main", origin)
	w.git("init", "-q", "-b", "main")
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "main")
	w.git("tag", "v20261220.1")
	w.git("remote", "add", "origin", origin)
	w.git("push", "-q", "origin", "main")
	w.git("fetch", "-q", "origin")
	if err := os.Remove(w.log); err != nil && !os.IsNotExist(err) {
		w.t.Fatal(err)
	}
}

// lockable is what task lock reads that apko and the package key would have written: apko is
// recorded and not run.
func (w *world) lockable() {
	for _, f := range []string{"melange.rsa.pub", "_output/rootfs.tar", "_output/initrd.tar", "_output/lock/rootfs.newest.json"} {
		w.file(f, "")
	}
}

// git runs git in the checkout, or fails the test.
func (w *world) git(args ...string) string {
	w.t.Helper()
	out, err := w.exec("git", args...)
	if err != nil {
		w.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

// commit commits files, each with its content, over the checkout's HEAD.
func (w *world) commit(files map[string]string) {
	w.t.Helper()
	for f, content := range files {
		w.file(f, content)
	}
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "change")
}

// originMain is the commit origin's main is.
func (w *world) originMain() string {
	w.t.Helper()
	return w.git("--git-dir", filepath.Join(filepath.Dir(w.dir), "origin.git"), "rev-parse", "main")
}

// first is the index of the first record match takes, -1 for none.
func (w *world) first(match func(r []string) bool) int {
	return slices.IndexFunc(w.records(), match)
}

func pushed(r []string) bool    { return r[0] == "git" && r[1] == "push" }
func signed(r []string) bool    { return r[0] == "go" && len(r) > 3 && strings.HasPrefix(r[3], "sign-") }
func harnessed(r []string) bool { return r[0] == "task" && r[1] == "test:lifecycle" }

// The builder checks and releases main's commits, and one other: a single commit over main that
// changes the locks and nothing else, which release:weekly makes and release:build puts on main.
// Any other commit off main stops release:check before it checks anything.
func TestTheBuilderChecksMainsCommitsAndALockCommitOverMain(t *testing.T) {
	locks := map[string]string{"image/apko.lock.yaml": "moved\n", "image/initrd/apko.lock.yaml": "moved\n", "build/tools/apko.lock.yaml": "moved\n"}
	for name, c := range map[string]struct {
		commits  []map[string]string
		merged   bool // the commits made on a branch beside main and merged into it
		admitted bool
	}{
		"main's commit":        {nil, false, true},
		"the locks":            {[]map[string]string{locks}, false, true},
		"a lock and more":      {[]map[string]string{{"image/apko.lock.yaml": "moved\n", "image/apko.yaml": "more\n"}}, false, false},
		"anything but locks":   {[]map[string]string{{"Taskfile.yml": "changed\n"}}, false, false},
		"two commits of locks": {[]map[string]string{locks, {"image/apko.lock.yaml": "moved again\n"}}, false, false},
		"a merge of locks":     {[]map[string]string{locks}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.builder()
			w.clone()
			if c.merged {
				w.git("checkout", "-q", "-b", "side")
			}
			for _, files := range c.commits {
				w.commit(files)
			}
			if c.merged {
				w.git("checkout", "-q", "main")
				w.git("merge", "-q", "--no-ff", "-m", "merge", "side")
			}
			out, err := w.task("release:check")
			if (err == nil) != c.admitted {
				t.Fatalf("task release:check: %v, want it to pass %v\n%s", err, c.admitted, out)
			}
			if tested := w.first(func(r []string) bool { return r[0] == "go" && r[1] == "test" }); !c.admitted && tested >= 0 {
				t.Errorf("release:check refused the commit and ran %q all the same", w.records()[tested])
			}
		})
	}
}

// release:build puts a lock commit over main on main once the harness passed it and before
// anything is signed with KMS, without force: a main that moved meanwhile refuses it, and the
// release stops unsigned. A release of main's own commit pushes nothing.
func TestAReleasePutsItsLockCommitOnMainBeforeItIsSigned(t *testing.T) {
	for name, c := range map[string]struct {
		lock, moved bool
	}{
		"main's commit":                {false, false},
		"a lock commit":                {true, false},
		"a lock commit, main moved on": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.builder()
			w.stick()
			w.clone()
			main := w.git("rev-parse", "HEAD")
			if c.lock {
				w.commit(map[string]string{"image/apko.lock.yaml": "moved\n"})
			}
			if c.moved {
				other := filepath.Join(filepath.Dir(w.dir), "other")
				w.git("clone", "-q", filepath.Join(filepath.Dir(w.dir), "origin.git"), other)
				w.git("-C", other, "commit", "-q", "--allow-empty", "-m", "a person's")
				w.git("-C", other, "push", "-q", "origin", "main")
			}
			before := w.originMain()
			head := w.git("rev-parse", "HEAD")
			out, err := w.task("release:build")
			if (err == nil) == c.moved {
				t.Fatalf("task release:build: %v, want it to fail %v\n%s", err, c.moved, out)
			}
			push, sign, harness := w.first(pushed), w.first(signed), w.first(harnessed)
			switch {
			case !c.lock:
				if push >= 0 || w.originMain() != main {
					t.Errorf("a release of main's commit pushed %q, main is %s, want %s", w.records()[push], w.originMain(), main)
				}
			case c.moved:
				if sign >= 0 || w.originMain() != before {
					t.Errorf("main moved, the push was refused, and %q ran; main is %s, want %s", w.records()[max(sign, 0)], w.originMain(), before)
				}
			default:
				if w.originMain() != head {
					t.Errorf("main is %s after the release, want its lock commit %s", w.originMain(), head)
				}
				if harness < 0 || push < harness || sign < push {
					t.Errorf("harness at record %d, push at %d, first signature at %d: want them in that order", harness, push, sign)
				}
			}
		})
	}
}

// release:weekly moves every Wolfi pin and releases the commit that moved them; when nothing
// moved and main's commit is a release's already, it says so and builds nothing. Every channel's
// index is signed again first, whatever the week builds.
func TestTheWeeklyReleaseBuildsOnlyWhatIsNew(t *testing.T) {
	for name, c := range map[string]struct {
		moves, released, built bool
	}{
		"nothing new":           {false, true, false},
		"a pin moved":           {true, true, true},
		"main ahead of release": {false, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.builder()
			w.stick()
			w.clone()
			if !c.released {
				w.commit(map[string]string{"README.md": "news\n"})
				w.git("push", "-q", "origin", "main")
				w.git("fetch", "-q", "origin")
			}
			if c.moves {
				w.env = append(w.env, "LOCK_MOVES=1")
			}
			w.lockable()
			out, err := w.task("release:weekly")
			if err != nil {
				t.Fatalf("task release:weekly: %v\n%s", err, out)
			}
			locked := w.first(func(r []string) bool {
				return r[0] == "go" && slices.Equal(r[1:], []string{"run", "./cmd/image", "lock", "write", "-all"})
			})
			if locked < 0 {
				t.Errorf("release:weekly did not move every Wolfi pin (task lock -- -all)")
			}
			resigned := w.first(func(r []string) bool {
				return r[0] == "go" && slices.Equal(r[1:], []string{"run", "./cmd/image", "release", "resign", "-bucket", "dist", "-key", "kms:alias/construct-release"})
			})
			if resigned < 0 || resigned > locked {
				t.Errorf("release:weekly signed every channel's index again at %d, want it first, before the lock at %d", resigned, locked)
			}
			if built := w.first(signed) >= 0; built != c.built {
				t.Errorf("release:weekly signed a release %v, want %v\n%s", built, c.built, out)
			}
			if !c.built && !strings.Contains(out, "nothing new") {
				t.Errorf("release:weekly built nothing and did not say why:\n%s", out)
			}
			if head := w.git("rev-parse", "HEAD"); c.moves && w.originMain() != head {
				t.Errorf("main is %s, want the weekly's lock commit %s", w.originMain(), head)
			}
		})
	}
}

// release:lock pushes the locks it moved to lock/<commit>, a branch for a person to put on main,
// and leaves main as it was; when nothing moved it pushes nothing.
func TestALockRunPushesItsLocksToABranchOfItsOwn(t *testing.T) {
	for name, moves := range map[string]bool{"a pin moved": true, "nothing moved": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.builder()
			w.clone()
			if moves {
				w.env = append(w.env, "LOCK_MOVES=1")
			}
			w.lockable()
			main, short := w.originMain(), w.git("rev-parse", "--short=12", "HEAD")
			if out, err := w.task("release:lock"); err != nil {
				t.Fatalf("task release:lock: %v\n%s", err, out)
			}
			if w.originMain() != main {
				t.Errorf("release:lock moved main to %s", w.originMain())
			}
			branch := w.git("ls-remote", "origin", "refs/heads/lock/"+short)
			if moves != (branch != "") || moves && !strings.HasPrefix(branch, w.git("rev-parse", "HEAD")) {
				t.Errorf("origin's lock/%s is %q, want the lock commit %v", short, branch, moves)
			}
		})
	}
}

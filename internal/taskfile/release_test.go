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

// The builder checks and releases main's commits: any other stops release:check before it tests or
// builds anything, and one behind main's head, whose locks' commit main would refuse, stops
// release:build before it signs an index.
func TestTheBuilderTakesMainsCommits(t *testing.T) {
	for name, c := range map[string]struct {
		task           string
		pushed, behind bool
		admitted       bool
	}{
		"check, main's head":     {"release:check", true, false, true},
		"check, main's older":    {"release:check", true, true, true},
		"check, not on main":     {"release:check", false, false, false},
		"build, main's older":    {"release:build", true, true, false},
		"build, not on main":     {"release:build", false, false, false},
		"build, off the builder": {"release:build", true, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.builder()
			w.clone()
			w.lockable()
			w.commit(map[string]string{"README.md": "news\n"})
			if c.pushed {
				w.git("push", "-q", "origin", "main")
			}
			if c.behind {
				w.git("reset", "-q", "--hard", "HEAD^")
			}
			if strings.Contains(name, "off the builder") {
				w.env = append(w.env, "CONSTRUCT_BUILDER=")
			}
			out, err := w.task(c.task)
			if (err == nil) != c.admitted {
				t.Fatalf("task %s: %v, want it to pass %v\n%s", c.task, err, c.admitted, out)
			}
			if ran := w.first(func(r []string) bool { return r[0] == "go" }); !c.admitted && ran >= 0 {
				t.Errorf("%s refused the commit and ran %q all the same", c.task, w.records()[ran])
			}
		})
	}
}

// release:build signs every channel's index again, moves every Wolfi pin, and releases what that
// makes: the locks' commit goes on main once the harness passed it and before anything is signed
// with KMS, without force, so a main that moved meanwhile refuses it and the release stops
// unsigned. When nothing moved and main's head is a release's already, it says so, tests nothing
// and signs no release.
func TestAReleaseIsMainAndItsNewestPins(t *testing.T) {
	for name, c := range map[string]struct {
		moves, released, mainMoves bool
		built                      bool
	}{
		"nothing new":                 {false, true, false, false},
		"a pin moved":                 {true, true, false, true},
		"main ahead of the release":   {false, false, false, true},
		"a pin and main moved":        {true, false, false, true},
		"main moved during the tests": {true, true, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.builder()
			w.stick()
			w.clone()
			w.lockable()
			if !c.released {
				w.commit(map[string]string{"README.md": "news\n"})
				w.git("push", "-q", "origin", "main")
				w.git("fetch", "-q", "origin")
			}
			if c.moves {
				w.env = append(w.env, "LOCK_MOVES=1")
			}
			main := w.originMain()
			if c.mainMoves {
				other := filepath.Join(filepath.Dir(w.dir), "other")
				w.git("clone", "-q", filepath.Join(filepath.Dir(w.dir), "origin.git"), other)
				w.git("-C", other, "commit", "-q", "--allow-empty", "-m", "a person's")
				main = w.git("-C", other, "rev-parse", "HEAD")
				w.stub("task", `[ "$1" != test:lifecycle ] || git -C `+other+` push -q origin main`)
			}
			out, err := w.task("release:build")
			if (err == nil) == c.mainMoves {
				t.Fatalf("task release:build: %v, want it to fail %v\n%s", err, c.mainMoves, out)
			}
			image := func(args ...string) int {
				return w.first(func(r []string) bool {
					return r[0] == "go" && slices.Equal(r[1:], append([]string{"run", "./cmd/image"}, args...))
				})
			}
			resigned := image("release", "resign", "-bucket", "dist", "-key", "kms:alias/construct-release")
			locked := image("lock", "write", "-all")
			if resigned < 0 || locked < resigned {
				t.Errorf("indexes signed again at record %d, every pin moved at %d: want both, in that order", resigned, locked)
			}
			harness, sign := w.first(harnessed), w.first(signed)
			if built := sign >= 0; built != c.built {
				t.Errorf("signed a release %v, want %v\n%s", built, c.built, out)
			}
			if !c.built && !c.mainMoves && (harness >= 0 || !strings.Contains(out, "nothing new")) {
				t.Errorf("with nothing new the harness ran at %d, and it said:\n%s", harness, out)
			}
			if c.moves && !c.mainMoves {
				main = w.git("rev-parse", "HEAD")
				put := w.first(func(r []string) bool { return pushed(r) && strings.HasSuffix(r[len(r)-1], ":refs/heads/main") })
				if harness < 0 || put < harness || sign < put {
					t.Errorf("harness at record %d, push at %d, first signature at %d: want them in that order", harness, put, sign)
				}
			}
			if w.originMain() != main {
				t.Errorf("main is %s, want %s", w.originMain(), main)
			}
		})
	}
}

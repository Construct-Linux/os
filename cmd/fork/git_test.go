package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Each commit of a range has the patch id git patch-id --stable gives its own diff: a rename, a
// binary file, a mode change, several files and the same change on both sides, while a merge and
// a commit with no diff have none.
func TestPatchIDsAreEachCommitsOwn(t *testing.T) {
	w := setup(t)
	write(t, w.upstream, "b.txt", "b\n")
	git(t, w.upstream, "add", "b.txt")
	git(t, w.upstream, "commit", "-q", "-m", "b: add")
	same := git(t, w.upstream, "rev-parse", "HEAD")
	git(t, w.upstream, "mv", "a.txt", "renamed.txt")
	git(t, w.upstream, "commit", "-q", "-m", "a: rename")
	if err := os.WriteFile(filepath.Join(w.upstream, "bin"), []byte{0, 1, 2, 0xff}, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, w.upstream, "add", "bin")
	git(t, w.upstream, "commit", "-q", "-m", "bin: add")
	git(t, w.upstream, "commit", "-q", "--allow-empty", "-m", "nothing")
	git(t, w.upstream, "checkout", "-q", "-b", "side", "HEAD~3")
	write(t, w.upstream, "c.txt", "c\n")
	write(t, w.upstream, "ci.yml", "changed\n")
	git(t, w.upstream, "add", "-A")
	git(t, w.upstream, "commit", "-q", "-m", "c and ci")
	git(t, w.upstream, "checkout", "-q", "main")
	git(t, w.upstream, "merge", "-q", "--no-ff", "-m", "merge side", "side")
	git(t, w.fork, "fetch", "-q", "upstream")
	git(t, w.fork, "cherry-pick", same)

	r := repo{w.fork}
	ids := map[string]map[string]string{}
	for rng, n := range map[string]int{"HEAD..upstream/main": 4, "upstream/main..HEAD": 3} {
		got, err := r.patchIDs(context.Background(), rng)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{}
		for _, sha := range strings.Fields(git(t, w.fork, "rev-list", "--no-merges", rng)) {
			if f := strings.Fields(patchID(t, w.fork, sha)); len(f) > 0 {
				want[sha] = f[0]
			}
		}
		if len(want) != n || len(got) != n {
			t.Errorf("%s: %d ids, and %d commits with a diff, want %d", rng, len(got), len(want), n)
		}
		for sha, id := range want {
			if got[sha] != id {
				t.Errorf("%s: %s's id is %q, want %q", rng, short(sha), got[sha], id)
			}
		}
		ids[rng] = got
	}
	head := git(t, w.fork, "rev-parse", "HEAD")
	if up, fork := ids["HEAD..upstream/main"][same], ids["upstream/main..HEAD"][head]; up == "" || up != fork {
		t.Errorf("the change made on both sides: %q upstream, %q in the fork", up, fork)
	}
}

// patchID is what git patch-id --stable says of commit's diff alone.
func patchID(t *testing.T, dir, commit string) string {
	t.Helper()
	c := exec.Command("sh", "-c", `git show --format= "$1" | git patch-id --stable`, "sh", commit)
	c.Dir = dir
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

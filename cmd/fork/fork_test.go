package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// git runs git in dir for a test, failing it on an error.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A world is an upstream repository, the fork cloned from it on gnome-51 with upstream as a
// remote, a recipe pinning the fork's head, and where the reports go.
type world struct {
	upstream, fork, forks, recipes, out string
}

// args are what a command that writes reports is given; checks, check's, which writes none.
func (w world) args(name string) []string { return append(w.checks(name), "-out", w.out) }

func (w world) checks(name string) []string {
	return []string{name, "-recipes", w.recipes, "-forks", w.forks}
}

func setup(t *testing.T) world {
	t.Helper()
	root := t.TempDir()
	// No signing, hooks or identity from the person's own configuration.
	cfg := filepath.Join(root, "gitconfig")
	write(t, root, "gitconfig", "[user]\n\tname = test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	w := world{upstream: filepath.Join(root, "upstream"), forks: filepath.Join(root, "forks"), recipes: filepath.Join(root, "recipes"), out: filepath.Join(root, "out")}
	w.fork = filepath.Join(w.forks, "thefork")
	for _, d := range []string{w.upstream, w.forks, w.recipes} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, w.upstream, "init", "-q")
	write(t, w.upstream, "a.txt", "one\ntwo\nthree\n")
	write(t, w.upstream, "metadata.json", "{\n  \"version\": 1,\n  \"uuid\": \"thefork@example.com\",\n  \"name\": \"The fork\",\n  \"shell-version\": [\"49\", \"50\", \"51\"]\n}\n")
	write(t, w.upstream, "ci.yml", "upstream's CI\n")
	git(t, w.upstream, "add", "-A")
	git(t, w.upstream, "commit", "-q", "-m", "base")
	git(t, w.forks, "clone", "-q", w.upstream, "thefork")
	git(t, w.fork, "remote", "rename", "origin", "upstream")
	git(t, w.fork, "checkout", "-q", "-b", "gnome-51")
	// The fork: 51 alone, upstream's CI gone, and one fix of its own on a.txt's first line.
	write(t, w.fork, "metadata.json", "{\n  \"version\": 1,\n  \"uuid\": \"thefork@example.com\",\n  \"name\": \"The fork\",\n  \"shell-version\": [\"51\"]\n}\n")
	git(t, w.fork, "rm", "-q", "ci.yml")
	git(t, w.fork, "commit", "-q", "-a", "-m", "metadata: declare GNOME Shell 51 only, drop upstream's CI")
	write(t, w.fork, "a.txt", "one, the fork's way\ntwo\nthree\n")
	git(t, w.fork, "commit", "-q", "-a", "-m", "a: fix the first line the fork's way")
	write(t, w.recipes, "thefork.yaml", "package:\n  name: thefork\n  version: \"1\"\n  epoch: 2\n\npipeline:\n  - uses: git-checkout\n    with:\n      repository: https://github.com/Construct-Linux/thefork\n      branch: gnome-51\n      expected-commit: "+git(t, w.fork, "rev-parse", "HEAD")+"\n")
	return w
}

func (w world) report(t *testing.T) report {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.out, "thefork", "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r report
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// Upstream fixed the same line another way and added a file; the fork took one upstream commit
// as it was. sync stops on the conflict and says where the sides meet; check refuses the tree
// until it is resolved; the commit and pin follow.
func TestConflictThenResolve(t *testing.T) {
	w := setup(t)
	ctx := context.Background()
	write(t, w.upstream, "a.txt", "one, upstream's way\ntwo\nthree\n")
	git(t, w.upstream, "commit", "-q", "-a", "-m", "a: fix the first line")
	write(t, w.upstream, "b.txt", "b\n")
	git(t, w.upstream, "add", "b.txt")
	git(t, w.upstream, "commit", "-q", "-m", "b: add")
	write(t, w.upstream, "ci.yml", "upstream's CI, changed\n")
	git(t, w.upstream, "commit", "-q", "-a", "-m", "ci: change")
	taken := git(t, w.upstream, "rev-parse", "HEAD~1")
	git(t, w.fork, "fetch", "-q", "upstream")
	git(t, w.fork, "cherry-pick", taken)

	var out bytes.Buffer
	// A merge left for a person is not a sync that succeeded: what runs it next must stop.
	if err := syncCmd(ctx, w.args("thefork"), &out); err == nil {
		t.Error("sync left conflicts and succeeded")
	}
	r := w.report(t)
	if r.Result != "conflicts" || !strings.Contains(out.String(), "conflicts in 2 file(s)") {
		t.Fatalf("%s\n%+v", out.String(), r)
	}
	kinds := map[string]string{}
	for _, c := range r.Conflicts {
		kinds[c.Path] = c.Kind
	}
	if kinds["a.txt"] != "both modified" || kinds["ci.yml"] != "deleted by the fork, changed upstream" {
		t.Errorf("conflicts: %+v", r.Conflicts)
	}
	if len(r.Theirs) != 3 || len(r.Ours) != 3 {
		t.Fatalf("commits: %d upstream, %d ours", len(r.Theirs), len(r.Ours))
	}
	var identical, overlaps int
	for _, c := range append(r.Theirs, r.Ours...) {
		if c.Identical != "" {
			identical++
		}
		if len(c.Overlaps) > 0 {
			overlaps++
		}
	}
	if identical != 2 || overlaps != 4 {
		t.Errorf("%d identical and %d overlapping, want b's two and a's and ci's four:\n%+v\n%+v", identical, overlaps, r.Theirs, r.Ours)
	}
	md, _ := os.ReadFile(filepath.Join(w.out, "thefork", "report.md"))
	if !strings.Contains(string(md), "| a.txt | both modified | 1 |") || !strings.Contains(string(md), "identical to") {
		t.Errorf("report.md:\n%s", md)
	}

	out.Reset()
	if err := checkCmd(ctx, w.checks("thefork"), &out); err == nil || !strings.Contains(out.String(), "unresolved") {
		t.Errorf("check on a conflict: %v\n%s", err, out.String())
	}
	// Resolved: upstream's line, the CI stays gone, the merge committed.
	write(t, w.fork, "a.txt", "one, upstream's way\ntwo\nthree\n")
	git(t, w.fork, "add", "a.txt")
	git(t, w.fork, "rm", "-q", "ci.yml")
	out.Reset()
	if err := checkCmd(ctx, w.checks("thefork"), &out); err != nil {
		t.Fatalf("check after resolving: %v\n%s", err, out.String())
	}
	git(t, w.fork, "commit", "-q", "-m", "Merge upstream main into gnome-51")
	out.Reset()
	if err := pinCmd(ctx, w.args("thefork"), &out); err != nil {
		t.Fatal(err)
	}
	recipe, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
	head := git(t, w.fork, "rev-parse", "HEAD")
	if !strings.Contains(string(recipe), "expected-commit: "+head) || !strings.Contains(string(recipe), "version: \"1\"\n  epoch: 3\n") {
		t.Errorf("the pin after a merge at the same upstream version:\n%s\n%s", recipe, out.String())
	}
	if !strings.Contains(out.String(), "push gnome-51") {
		t.Errorf("an unpushed head is noted:\n%s", out.String())
	}
	// Once more: nothing to merge.
	out.Reset()
	if err := syncCmd(ctx, w.args("thefork"), &out); err != nil || w.report(t).Result != "at-head" {
		t.Errorf("sync with nothing new: %v, %s", err, out.String())
	}
}

// Upstream's change touches what the fork never did: the merge is committed with upstream's
// subjects, and the pin takes upstream's new version at epoch 0.
func TestCleanMerge(t *testing.T) {
	w := setup(t)
	ctx := context.Background()
	write(t, w.upstream, "c.txt", "c\n")
	write(t, w.upstream, "metadata.json", "{\n  \"version\": 2,\n  \"uuid\": \"thefork@example.com\",\n  \"name\": \"The fork\",\n  \"shell-version\": [\"49\", \"50\", \"51\"]\n}\n")
	git(t, w.upstream, "add", "-A")
	git(t, w.upstream, "commit", "-q", "-m", "c: add, and v2")
	var out bytes.Buffer
	if err := syncCmd(ctx, w.args("thefork"), &out); err != nil {
		t.Fatal(err)
	}
	r := w.report(t)
	if r.Result != "merged" || r.MergeCommit != git(t, w.fork, "rev-parse", "HEAD") {
		t.Fatalf("%+v", r)
	}
	if msg := git(t, w.fork, "log", "-1", "--format=%B"); !strings.Contains(msg, "Merge upstream main into gnome-51") || !strings.Contains(msg, "c: add, and v2") {
		t.Errorf("the merge's message:\n%s", msg)
	}
	if got, _ := os.ReadFile(filepath.Join(w.fork, "metadata.json")); !strings.Contains(string(got), `["51"]`) {
		t.Errorf("the fork's shell-version was lost: %s", got)
	}
	out.Reset()
	if err := checkCmd(ctx, w.checks("thefork"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	out.Reset()
	if err := pinCmd(ctx, w.args("thefork"), &out); err != nil {
		t.Fatal(err)
	}
	recipe, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
	if !strings.Contains(string(recipe), "version: \"2\"\n  epoch: 0\n") || !strings.Contains(out.String(), "(upstream's 2 from metadata.json)") {
		t.Errorf("upstream's v2 not taken:\n%s\n%s", recipe, out.String())
	}
}

// fork update syncs, checks and pins; a merge the check refuses is not pinned.
func TestUpdate(t *testing.T) {
	w := setup(t)
	write(t, w.upstream, "c.txt", "c\n")
	git(t, w.upstream, "add", "-A")
	git(t, w.upstream, "commit", "-q", "-m", "c: add")
	var out bytes.Buffer
	if err := updateCmd(t.Context(), w.args("thefork"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	recipe, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
	if !strings.Contains(string(recipe), "expected-commit: "+git(t, w.fork, "rev-parse", "HEAD")) {
		t.Errorf("the merge is not pinned:\n%s\n%s", recipe, out.String())
	}

	write(t, w.upstream, "broken.json", "{\n")
	git(t, w.upstream, "add", "-A")
	git(t, w.upstream, "commit", "-q", "-m", "broken: add")
	out.Reset()
	if err := updateCmd(t.Context(), w.args("thefork"), &out); err == nil || !strings.Contains(out.String(), "broken.json: not valid JSON") {
		t.Errorf("update past a failed check: %v\n%s", err, out.String())
	}
	if after, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml")); !bytes.Equal(recipe, after) {
		t.Errorf("a merge the check refused is pinned:\n%s", after)
	}
}

// fork exits 2 with its usage when given no command, 1 with what failed, 0 with what it said.
func TestRun(t *testing.T) {
	w := setup(t)
	for _, c := range []struct {
		args         []string
		code         int
		stdout, said string
	}{
		{nil, 2, "", "usage:"},
		{[]string{"nosuch"}, 1, "", `fork: unknown command "nosuch"`},
		{[]string{"list", "-recipes", w.recipes}, 0, "thefork thefork gnome-51 " + git(t, w.fork, "rev-parse", "HEAD") + "\n", ""},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), c.args, &stdout, &stderr); code != c.code || stdout.String() != c.stdout || !strings.HasPrefix(stderr.String(), c.said) {
			t.Errorf("fork %q: exit %d, stdout %q, stderr %q", c.args, code, stdout.String(), stderr.String())
		}
	}
}

// fork clone asks GitHub of each fork the recipes build from, or of the one named first. The
// context is cancelled so that GitHub is not asked: what was to be asked fails.
func TestCloneAsksGitHub(t *testing.T) {
	w := setup(t)
	t.Chdir(filepath.Dir(w.recipes))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, args := range [][]string{nil, {"thefork", "-forks", w.forks}} {
		if err := cloneCmd(ctx, args, io.Discard); err == nil || !strings.Contains(err.Error(), "thefork: ") || !strings.Contains(err.Error(), "context canceled") {
			t.Errorf("fork clone %q: %v", args, err)
		}
	}
	if err := cloneCmd(ctx, []string{"-nosuch"}, io.Discard); err == nil {
		t.Error("an unknown flag was no error")
	}
}

// A checkout behind the recipe's pin, with nothing of its own (the pin was merged and pushed from
// another machine), is brought to the pin before upstream is merged: the merge is over what the
// recipe builds. One that diverged from the pin is refused, and nothing is merged.
func TestSyncFromThePin(t *testing.T) {
	w := setup(t)
	ctx := context.Background()
	pinned := git(t, w.fork, "rev-parse", "HEAD")
	git(t, w.fork, "reset", "-q", "--hard", "HEAD~1")
	write(t, w.upstream, "c.txt", "c\n")
	git(t, w.upstream, "add", "-A")
	git(t, w.upstream, "commit", "-q", "-m", "c: add")
	var out bytes.Buffer
	if err := syncCmd(ctx, w.args("thefork"), &out); err != nil {
		t.Fatal(err)
	}
	if r := w.report(t); r.Result != "merged" || git(t, w.fork, "rev-parse", "HEAD^1") != pinned {
		t.Fatalf("not merged over the pin: %+v, first parent %s\n%s", r, git(t, w.fork, "rev-parse", "HEAD^1"), out.String())
	}
	if !strings.Contains(out.String(), "fast-forwarded to the recipe's") {
		t.Errorf("the move is not said: %s", out.String())
	}

	w = setup(t)
	git(t, w.fork, "reset", "-q", "--hard", "HEAD~1")
	write(t, w.fork, "b.txt", "elsewhere\n")
	git(t, w.fork, "add", "-A")
	git(t, w.fork, "commit", "-q", "-m", "b: a commit the pin never saw")
	head := git(t, w.fork, "rev-parse", "HEAD")
	if err := syncCmd(ctx, w.args("thefork"), &out); err == nil || !strings.Contains(err.Error(), "neither contains nor is contained") {
		t.Fatalf("a diverged checkout was synced: %v", err)
	}
	if got := git(t, w.fork, "rev-parse", "HEAD"); got != head {
		t.Errorf("the diverged checkout moved to %s", got)
	}
}

// Upstream released the fork's own history as one commit: the sides conflict everywhere they
// both touched, and nothing differs where only upstream did. -ours records the head.
func TestSquashedUpstream(t *testing.T) {
	w := setup(t)
	ctx := context.Background()
	// Upstream squashes the fork's two commits into one, plus a README line the fork never had.
	git(t, w.upstream, "fetch", "-q", w.fork, "gnome-51:fork")
	git(t, w.upstream, "merge", "-q", "--squash", "fork")
	write(t, w.upstream, "README.md", "release\n")
	git(t, w.upstream, "add", "-A")
	git(t, w.upstream, "commit", "-q", "-m", "version 2.0")
	var out bytes.Buffer
	if err := syncCmd(ctx, w.args("thefork"), &out); err != nil {
		t.Fatal(err)
	}
	r := w.report(t)
	// metadata.json and ci.yml and a.txt were changed identically by both: git merges those
	// cleanly; only the squash's new README is upstream's alone.
	if r.Result != "merged" || r.Untouched.Paths != 1 || r.Untouched.Differ != 1 {
		t.Fatalf("%+v", r)
	}
	git(t, w.fork, "reset", "-q", "--hard", "HEAD^1")
	out.Reset()
	if err := syncCmd(ctx, append(w.args("thefork"), "-ours"), &out); err != nil {
		t.Fatal(err)
	}
	if r := w.report(t); r.Result != "recorded" {
		t.Fatalf("%+v", r)
	}
	if diff := git(t, w.fork, "diff", "HEAD^1", "HEAD", "--stat"); diff != "" {
		t.Errorf("-ours changed the tree:\n%s", diff)
	}
	if _, err := git2(w.fork, "merge-base", "--is-ancestor", "upstream/main", "HEAD"); err != nil {
		t.Error("upstream's head is not recorded as merged")
	}
}

// task fork:update, as a person runs it: -ours goes to the sync and the fork is checked and
// pinned; a conflict stops it at the sync's report, with nothing checked or pinned.
func TestUpdateTask(t *testing.T) {
	if _, err := exec.LookPath("task"); err != nil {
		t.Skip("task is not installed")
	}
	update := func(w world, extra ...string) (string, error) {
		c := exec.Command("task", append([]string{"fork:update", "--"}, append(w.args("thefork"), extra...)...)...)
		c.Dir = filepath.Join("..", "..")
		out, err := c.CombinedOutput()
		return string(out), err
	}
	t.Run("ours", func(t *testing.T) {
		w := setup(t)
		git(t, w.upstream, "fetch", "-q", w.fork, "gnome-51:fork")
		git(t, w.upstream, "merge", "-q", "--squash", "fork")
		git(t, w.upstream, "commit", "-q", "-m", "version 2.0")
		out, err := update(w, "-ours")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		recipe, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
		if r := w.report(t); r.Result != "recorded" || !strings.Contains(string(recipe), "expected-commit: "+git(t, w.fork, "rev-parse", "HEAD")) {
			t.Errorf("%+v\n%s\n%s", r, recipe, out)
		}
	})
	t.Run("conflict", func(t *testing.T) {
		w := setup(t)
		write(t, w.upstream, "a.txt", "one, upstream's way\ntwo\nthree\n")
		git(t, w.upstream, "commit", "-q", "-a", "-m", "a: fix the first line")
		before, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
		out, err := update(w)
		after, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
		if err == nil || !strings.Contains(out, "conflicts in 1 file(s)") || strings.Contains(out, "FAIL:") || !bytes.Equal(before, after) {
			t.Errorf("update past a conflict: %v\n%s", err, out)
		}
	})
}

func git2(dir string, args ...string) (string, error) {
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.Output()
	return strings.TrimSpace(string(out)), err
}

// check tries every patch of a patch step's list, as melange applies them: the second one no
// longer applying fails it. A build script's text that reads as a patch step's is the script's.
func TestCheckEveryPatch(t *testing.T) {
	w := setup(t)
	write(t, w.recipes, "one.patch", "diff --git a/new.txt b/new.txt\nnew file mode 100644\n--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1 @@\n+new\n")
	write(t, w.recipes, "two.patch", "--- a/gone.txt\n+++ b/gone.txt\n@@ -1 +1 @@\n-x\n+y\n")
	recipe, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
	write(t, w.recipes, "thefork.yaml", string(recipe)+"  - uses: patch\n    with:\n      patches: one.patch two.patch\n"+
		"  - runs: |\n      cat > schema.yaml <<EOF\n        patches: none.patch\n      EOF\n")
	var out bytes.Buffer
	err := checkCmd(context.Background(), w.checks("thefork"), &out)
	if err == nil || !strings.Contains(out.String(), "two.patch no longer applies") || strings.Contains(out.String(), "one.patch") || strings.Contains(out.String(), "none.patch") {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// check parses a fork's TypeScript with the esbuild on PATH and never runs a program the tree
// carries: an upstream's commit that adds node_modules/.bin/esbuild would run in the forks
// workflow's job, which then holds FORKS_TOKEN.
func TestCheckRunsNoProgramTheTreeCarries(t *testing.T) {
	w := setup(t)
	tools := t.TempDir()
	for dir, ran := range map[string]string{filepath.Join(w.fork, "node_modules", ".bin"): "the tree's", tools: "PATH's"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\necho \"" + ran + "\" >> " + filepath.Join(tools, "ran") + "\n"
		if err := os.WriteFile(filepath.Join(dir, "esbuild"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	write(t, w.fork, "extension.ts", "export const x: number = 1;\n")
	git(t, w.fork, "add", "-A", "-f")
	git(t, w.fork, "commit", "-q", "-m", "upstream: TypeScript, and an esbuild of its own")
	var out bytes.Buffer
	_ = checkCmd(context.Background(), w.checks("thefork"), &out)
	if ran, _ := os.ReadFile(filepath.Join(tools, "ran")); string(ran) != "PATH's\n" {
		t.Errorf("extension.ts was parsed by %q, want PATH's esbuild alone\n%s", ran, out.String())
	}
}

// metadata that lists every shell fails the check; the fork's 51 alone passes.
func TestShell51(t *testing.T) {
	if err := shell51([]byte(`{"shell-version": ["50", "51"]}`)); err == nil {
		t.Error("two shells passed")
	}
	if err := shell51([]byte(`{"shell-version": ["51"]}`)); err != nil {
		t.Error(err)
	}
	if err := shell51([]byte(`{"version": 3}`)); err != nil {
		t.Error("metadata without shell-version is not an extension's:", err)
	}
}

// Each command takes the flags its usage line names, and no other: a flag it took and never read
// - a report directory for a command that writes none - would leave a person looking for what it
// never made.
func TestEachCommandTakesTheFlagsItsUsageNames(t *testing.T) {
	commands := map[string]func(context.Context, []string, io.Writer) error{
		"sync": syncCmd, "check": checkCmd, "pin": pinCmd, "update": updateCmd, "clone": cloneCmd, "merge": mergeCmd,
		"propose": proposeCmd, "brand": brandCmd, "list": func(_ context.Context, args []string, out io.Writer) error { return listCmd(args, out) },
	}
	named := map[string]map[string]bool{}
	takesRecipe := map[string]bool{}
	for _, line := range strings.Split(usage, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "fork" {
			continue
		}
		named[f[1]], takesRecipe[f[1]] = map[string]bool{}, strings.Contains(line, "<recipe>")
		for _, m := range regexp.MustCompile(`\[-([a-z]+)`).FindAllStringSubmatch(line, -1) {
			named[f[1]][m[1]] = true
		}
	}
	if len(named) != len(commands) {
		t.Fatalf("the usage names %d commands, the test %d", len(named), len(commands))
	}
	empty := t.TempDir()
	for name, run := range commands {
		flags, ok := named[name]
		if !ok {
			t.Errorf("the usage has no line for %s", name)
			continue
		}
		for _, flag := range []string{"recipes", "forks", "out", "ours"} {
			// A recipe no directory holds stops each command that takes one before it does anything.
			args := []string{"-recipes", empty}
			if takesRecipe[name] {
				args = append([]string{"nosuch"}, args...)
			}
			if flags["out"] {
				args = append(args, "-out", t.TempDir())
			}
			args = append(args, "-"+flag)
			if flag != "ours" {
				args = append(args, t.TempDir())
			}
			err := run(t.Context(), args, io.Discard)
			if refused := err != nil && strings.Contains(err.Error(), "flag provided but not defined"); refused == flags[flag] {
				said, _, _ := strings.Cut(fmt.Sprint(err), "\n")
				t.Errorf("fork %s -%s: %s; its usage names it: %v", name, flag, said, flags[flag])
			}
		}
	}
}

// check skips what is not the fork's to parse - what a package manager vendored or a build
// made, an icon theme's links, tsconfig's JSON with comments - and applies the recipe's patches
// from a -recipes given relative to where it runs.
func TestCheckSkipsWhatIsNotItsToParse(t *testing.T) {
	w := setup(t)
	for _, d := range []string{"node_modules/x", "dist", "links"} {
		if err := os.MkdirAll(filepath.Join(w.fork, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, w.fork, "node_modules/x/package.json", "not JSON")
	write(t, w.fork, "dist/bundle.json", "not JSON")
	write(t, w.fork, "tsconfig.json", "{\n  // comments\n}\n")
	if err := os.Symlink("../nowhere.svg", filepath.Join(w.fork, "links", "a.svg")); err != nil {
		t.Fatal(err)
	}
	git(t, w.fork, "add", "-A", "-f")
	git(t, w.fork, "commit", "-q", "-m", "what check leaves alone")
	write(t, w.recipes, "new.patch", "diff --git a/new.txt b/new.txt\nnew file mode 100644\n--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1 @@\n+new\n")
	recipe, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
	write(t, w.recipes, "thefork.yaml", string(recipe)+"  - uses: patch\n    with:\n      patches: new.patch\n")
	t.Chdir(filepath.Dir(w.recipes))
	var out bytes.Buffer
	if err := checkCmd(t.Context(), []string{"thefork", "-recipes", "recipes", "-forks", w.forks}, &out); err != nil {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// check fails each file that does not parse, by the tool that parses it, and metadata that
// declares more than GNOME Shell 51.
func TestCheckFailsWhatDoesNotParse(t *testing.T) {
	w := setup(t)
	tools := t.TempDir()
	for tool, said := range map[string]string{"node": "SyntaxError: js", "esbuild": "ERROR: ts", "glib-compile-schemas": "no such key"} {
		write(t, tools, tool, "#!/bin/sh\necho '"+said+"' >&2\nexit 1\n")
		if err := os.Chmod(filepath.Join(tools, tool), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.Mkdir(filepath.Join(w.fork, "schemas"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, w.fork, "bad.js", "export const x =;\n")
	write(t, w.fork, "bad.ts", "export const x: =;\n")
	write(t, w.fork, "bad.json", "{\n")
	write(t, w.fork, "bad.ui", "<interface>\n")
	write(t, w.fork, "schemas/org.example.gschema.xml", "<schemalist/>\n")
	write(t, w.fork, "metadata.json", `{"shell-version": ["50", "51"]}`)
	git(t, w.fork, "add", "-A")
	git(t, w.fork, "commit", "-q", "-m", "what does not parse")
	var out bytes.Buffer
	err := checkCmd(t.Context(), w.checks("thefork"), &out)
	for _, want := range []string{"FAIL: bad.js: does not parse:\nSyntaxError: js", "FAIL: bad.ts: does not parse:\nERROR: ts", "FAIL: bad.json: not valid JSON",
		"FAIL: bad.ui: not well-formed XML", "FAIL: " + filepath.Join(w.fork, "schemas") + ": no such key", "FAIL: metadata.json: shell-version"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
	if err == nil {
		t.Error("check passed")
	}
}

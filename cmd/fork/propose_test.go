package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/forks"
	"github.com/Construct-Linux/os/internal/github"
)

// A hub is the forks workflow's world, setup's made into GitHub's and a runner's. GitHub's side:
// the fork and this repository as bare repositories, the fork's upstream, an API that says which
// was forked from which, and a gh that records what it is asked. The runner's: this repository's
// checkout, its recipes the fork's and the brand's, and an empty directory to clone the forks in.
type hub struct {
	world
	api *github.Client
	// checkout is this repository's, and origin its repository on GitHub; forkOrigin is the fork's.
	checkout, origin, forkOrigin string
	ghCalls                      string
}

func newHub(t *testing.T) hub {
	t.Helper()
	w := setup(t)
	root := filepath.Dir(w.forks)
	h := hub{world: w, checkout: filepath.Join(root, "os"), origin: filepath.Join(root, "github", "os.git"),
		forkOrigin: filepath.Join(root, "github", "thefork.git"), ghCalls: filepath.Join(root, "gh-calls")}
	git(t, root, "clone", "-q", "--bare", w.fork, h.forkOrigin)
	if err := os.RemoveAll(w.fork); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q", "--bare", h.origin)
	git(t, root, "clone", "-q", h.origin, h.checkout)
	recipe, err := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	h.recipes = filepath.Join(h.checkout, "recipes")
	if err := os.Mkdir(h.recipes, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, h.recipes, "thefork.yaml", string(recipe))
	write(t, h.recipes, "construct-brand.yaml", "package:\n  name: construct-brand\n  version: \"1\"\n\npipeline:\n  - uses: git-checkout\n    with:\n"+
		"      repository: https://github.com/Construct-Linux/brand\n      branch: main\n      expected-commit: 32b719201ebc44bf6971c0b875d920cec041bd80\n")
	git(t, h.checkout, "add", "-A")
	git(t, h.checkout, "commit", "-q", "-m", "the recipes")
	git(t, h.checkout, "push", "-q", "origin", "main")

	api := map[string]any{
		"/repos/Construct-Linux/thefork": github.Repo{FullName: "Construct-Linux/thefork", CloneURL: h.forkOrigin,
			Parent: &github.Repo{FullName: "upstream/thefork", DefaultBranch: "main", CloneURL: w.upstream}},
		"/repos/Construct-Linux/brand": github.Repo{FullName: "Construct-Linux/brand", CloneURL: filepath.Join(root, "github", "brand.git")},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if v, ok := api[r.URL.Path]; ok {
			_ = json.NewEncoder(rw).Encode(v)
			return
		}
		http.NotFound(rw, r)
	}))
	t.Cleanup(srv.Close)
	h.api = &github.Client{Base: srv.URL, HTTP: srv.Client()}

	// gh records each call, its arguments apart by \x1f, and answers as gh does with GitHub
	// behind it: a pull request opened is open for its head, numbered in order; a second for the
	// same head is refused; and gh pr edit fails, as it does on GitHub for asking GraphQL about
	// classic projects.
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(root, "gh-open")
	write(t, bin, "gh", `#!/bin/bash
{ for a in "$@"; do printf '%s\037' "$a"; done; printf '\036'; } >> `+h.ghCalls+`
touch `+open+`
case "$1 $2" in
"pr create")
	while [ $# -gt 0 ]; do [ "$1" = --head ] && head=$2; shift; done
	if grep -qx "$head" `+open+`; then echo "a pull request for branch \"$head\" into branch \"main\" already exists" >&2; exit 1; fi
	echo "$head" >> `+open+`
	echo "https://github.com/Construct-Linux/os/pull/$(wc -l < `+open+`)" ;;
"pr view")
	n=$(grep -nx "$3" `+open+` | cut -d: -f1)
	[ -n "$n" ] || { echo "no pull requests found for branch \"$3\"" >&2; exit 1; }
	echo "$n" ;;
"pr edit")
	echo "GraphQL: Projects (classic) is being deprecated in favor of the new Projects experience (repository.pullRequest.projectCards)" >&2
	exit 1 ;;
esac
`)
	if err := os.Chmod(filepath.Join(bin, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Nothing a test pushes reaches GitHub.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+filepath.Join(root, "nowhere")+".pushInsteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/")
	return h
}

func (h hub) args() []string {
	return []string{"-recipes", h.recipes, "-forks", h.forks, "-out", h.out}
}

// gh is what gh was asked, a call each.
func (h hub) gh(t *testing.T) [][]string {
	t.Helper()
	b, err := os.ReadFile(h.ghCalls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var calls [][]string
	for _, c := range strings.Split(string(b), "\x1e") {
		if c != "" {
			calls = append(calls, strings.Split(strings.TrimSuffix(c, "\x1f"), "\x1f"))
		}
	}
	return calls
}

// results are what the last merge came to.
func (h hub) results(t *testing.T) []outcome {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.out, outcomes))
	if err != nil {
		t.Fatal(err)
	}
	var rs []outcome
	if err := json.Unmarshal(b, &rs); err != nil {
		t.Fatal(err)
	}
	return rs
}

// clone, as the workflow runs it for every fork.
func (h hub) clone(t *testing.T) string {
	t.Helper()
	pins, err := forks.Read(h.recipes)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := cloneForks(t.Context(), h.api, h.forks, pins, false, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	return out.String()
}

// The forks workflow, step by step: clone puts the fork beside this repository on its branch,
// with upstream as GitHub names its parent, and leaves out the brand, which is no fork; merge
// merges upstream's new commit and checks it; propose pushes the merge to the fork's
// upstream-merge and opens a pull request of its pin, from main, leaving the checkout as it was.
func TestTheForksWorkflow(t *testing.T) {
	h := newHub(t)
	ctx := t.Context()
	if said := h.clone(t); !strings.Contains(said, "brand: no upstream") || !strings.Contains(said, h.fork+": upstream is upstream/thefork") {
		t.Errorf("clone said:\n%s", said)
	}
	if got := git(t, h.fork, "remote", "get-url", "upstream"); got != h.upstream {
		t.Errorf("upstream is %s, want GitHub's parent %s", got, h.upstream)
	}
	if b := git(t, h.fork, "branch", "--show-current"); b != "gnome-51" {
		t.Errorf("cloned on %s", b)
	}
	if _, err := os.Stat(filepath.Join(h.forks, "brand")); !os.IsNotExist(err) {
		t.Errorf("the brand was cloned: %v", err)
	}
	// Again, over a checkout already there: kept, its upstream GitHub's parent.
	git(t, h.fork, "remote", "set-url", "upstream", "elsewhere")
	h.clone(t)
	if got := git(t, h.fork, "remote", "get-url", "upstream"); got != h.upstream {
		t.Errorf("upstream is %s after a second clone", got)
	}

	write(t, h.upstream, "c.txt", "c\n")
	git(t, h.upstream, "add", "c.txt")
	git(t, h.upstream, "commit", "-q", "-m", "c: add")
	var out bytes.Buffer
	if err := mergeCmd(ctx, h.args(), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	head := git(t, h.fork, "rev-parse", "HEAD")
	want := outcome{Recipe: "thefork", Fork: "thefork", Branch: "gnome-51", Result: "merged", Commit: head}
	if rs := h.results(t); len(rs) != 1 || rs[0] != want {
		t.Fatalf("merge came to %+v, want %+v\n%s", rs, want, out.String())
	}
	if summary, _ := os.ReadFile(filepath.Join(h.out, "summary.md")); !strings.Contains(string(summary), "## thefork: merged") || !strings.Contains(string(summary), "\n# thefork: merged") {
		t.Errorf("summary.md:\n%s", summary)
	}

	out.Reset()
	if err := proposeCmd(ctx, h.args(), &out); err != nil || strings.Contains(out.String(), "note:") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if got := git(t, h.forkOrigin, "rev-parse", "upstream-merge"); got != head {
		t.Errorf("upstream-merge is %s, want the merge %s", got, head)
	}
	if pin := git(t, h.origin, "show", "fork/thefork:recipes/thefork.yaml"); !strings.Contains(pin, "expected-commit: "+head) {
		t.Errorf("fork/thefork pins:\n%s", pin)
	}
	if parent, main := git(t, h.origin, "rev-parse", "fork/thefork^"), git(t, h.origin, "rev-parse", "main"); parent != main {
		t.Errorf("fork/thefork is on %s, not main's %s", parent, main)
	}
	var opened [][]string
	for _, c := range h.gh(t) {
		if c[0] == "pr" && c[1] == "create" {
			opened = append(opened, c)
		}
	}
	if len(opened) != 1 || !hasArgs(opened[0], "--head", "fork/thefork", "--base", "main", "--label", "update") {
		t.Errorf("gh was asked to open %q", opened)
	}
	// gh pr create fails on a label the repository lacks, and task labels makes the repository's
	// from .github/labels.json.
	var groups []struct{ Labels []struct{ Name string } }
	if b, err := os.ReadFile("../../.github/labels.json"); err != nil || json.Unmarshal(b, &groups) != nil {
		t.Fatalf("no .github/labels.json to read: %v", err)
	}
	made := map[string]bool{}
	for _, g := range groups {
		for _, l := range g.Labels {
			made[l.Name] = true
		}
	}
	for _, c := range opened {
		for i := 0; i+1 < len(c); i++ {
			if c[i] == "--label" && !made[c[i+1]] {
				t.Errorf("the pull request is labelled %s, which .github/labels.json does not make", c[i+1])
			}
		}
	}
	if s := git(t, h.checkout, "status", "--porcelain"); s != "" || git(t, h.checkout, "branch", "--show-current") != "main" {
		t.Errorf("the checkout moved: %q, on %s", s, git(t, h.checkout, "branch", "--show-current"))
	}
	if wts := git(t, h.checkout, "worktree", "list"); strings.Count(wts, "\n") != 0 {
		t.Errorf("worktrees left:\n%s", wts)
	}
}

// A merge that conflicts is left in its checkout for a person, and proposed by no one. The next
// merge, over the one left in progress, fails its sync, and quotes no report of the one before.
func TestAConflictIsNotProposed(t *testing.T) {
	h := newHub(t)
	h.clone(t)
	write(t, h.upstream, "a.txt", "one, upstream's way\ntwo\nthree\n")
	git(t, h.upstream, "commit", "-q", "-a", "-m", "a: fix the first line")
	var out bytes.Buffer
	if err := mergeCmd(t.Context(), h.args(), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if rs := h.results(t); len(rs) != 1 || rs[0].Result != "conflicts" || rs[0].Commit != "" {
		t.Fatalf("merge came to %+v", rs)
	}
	if err := proposeCmd(t.Context(), h.args(), &out); err != nil {
		t.Fatal(err)
	}
	if b, _ := git2(h.forkOrigin, "rev-parse", "-q", "--verify", "upstream-merge"); b != "" || len(h.gh(t)) != 0 {
		t.Errorf("a conflict was proposed: upstream-merge %q, gh %q", b, h.gh(t))
	}
	if err := mergeCmd(t.Context(), h.args(), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	summary, _ := os.ReadFile(filepath.Join(h.out, "summary.md"))
	if rs := h.results(t); len(rs) != 1 || rs[0].Result != syncFailed || strings.Contains(string(summary), "\n# thefork: conflicts") {
		t.Errorf("merge over a merge in progress came to %+v:\n%s", rs, summary)
	}
}

// hasArgs says whether call holds each flag followed by its value.
func hasArgs(call []string, pairs ...string) bool {
	for i := 0; i < len(pairs); i += 2 {
		found := false
		for j := 0; j+1 < len(call); j++ {
			found = found || (call[j] == pairs[i] && call[j+1] == pairs[i+1])
		}
		if !found {
			return false
		}
	}
	return true
}

// week is one run of the forks workflow after upstream committed file: merge and propose, the
// fork already cloned. It says what propose answered.
func (h hub) week(t *testing.T, file string) error {
	t.Helper()
	write(t, h.upstream, file, file+"\n")
	git(t, h.upstream, "add", file)
	git(t, h.upstream, "commit", "-q", "-m", file+": add")
	var out bytes.Buffer
	if err := mergeCmd(t.Context(), h.args(), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if rs := h.results(t); len(rs) != 1 || rs[0].Result != "merged" {
		t.Fatalf("merge came to %+v\n%s", rs, out.String())
	}
	return proposeCmd(t.Context(), h.args(), &out)
}

// personCommits pushes a commit of a person's onto branch of the bare repository origin, as one
// would who took up the workflow's pull request or upstream-merge, and says what it is.
func personCommits(t *testing.T, origin, branch string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "person")
	git(t, filepath.Dir(dir), "clone", "-q", "-b", branch, origin, dir)
	write(t, dir, "person.txt", "a person's\n")
	git(t, dir, "add", "person.txt")
	git(t, dir, "-c", "user.email=person@example.com", "commit", "-q", "-m", "a person's fix")
	git(t, dir, "push", "-q", "origin", branch)
	return git(t, dir, "rev-parse", "HEAD")
}

// What the workflow pushed, it replaces the next week, and the pull request it opened, still
// open, is the one it updates: its title and body, by GitHub's REST API, and no second one beside
// it. A commit a person pushed on either of its branches - the fork's upstream-merge, this
// repository's fork/<fork> - it leaves where it is, and says so.
func TestProposeWeekAfterWeek(t *testing.T) {
	h := newHub(t)
	h.clone(t)
	if err := h.week(t, "c.txt"); err != nil {
		t.Fatal(err)
	}
	if err := h.week(t, "d.txt"); err != nil {
		t.Fatalf("the workflow's own branches, a week on: %v", err)
	}
	head := git(t, h.fork, "rev-parse", "HEAD")
	if got := git(t, h.forkOrigin, "rev-parse", "upstream-merge"); got != head {
		t.Errorf("upstream-merge is %s, not the second week's merge %s", got, head)
	}
	if pin := git(t, h.origin, "show", "fork/thefork:recipes/thefork.yaml"); !strings.Contains(pin, "expected-commit: "+head) {
		t.Errorf("fork/thefork pins:\n%s", pin)
	}
	var opened, updated [][]string
	for _, c := range h.gh(t) {
		switch {
		case c[0] == "pr" && c[1] == "create":
			opened = append(opened, c)
		case c[0] == "api" && hasArgs(c, "-X", "PATCH"):
			updated = append(updated, c)
		}
	}
	if len(opened) != 1 || len(updated) != 1 || !slices.Contains(updated[0], "repos/{owner}/{repo}/pulls/1") ||
		!slices.ContainsFunc(updated[0], func(a string) bool { return strings.HasPrefix(a, "body=") && strings.Contains(a, head) }) {
		t.Errorf("gh was asked to open %q and to update %q, want the one opened updated with the merge %s", opened, updated, head)
	}

	merge := personCommits(t, h.forkOrigin, "upstream-merge")
	pr := personCommits(t, h.origin, "fork/thefork")
	if err := h.week(t, "e.txt"); err == nil {
		t.Error("propose said nothing of the branches it left")
	}
	if got := git(t, h.forkOrigin, "rev-parse", "upstream-merge"); got != merge {
		t.Errorf("the person's commit on upstream-merge was replaced by %s", got)
	}
	if got := git(t, h.origin, "rev-parse", "fork/thefork"); got != pr {
		t.Errorf("the person's commit on fork/thefork was replaced by %s", got)
	}
}

// A person's commit on this repository's fork/<fork> alone is theirs as well, while the fork's
// upstream-merge, still the workflow's own, moves on to the week's merge.
func TestProposeKeepsAPersonsPullRequestBranch(t *testing.T) {
	h := newHub(t)
	h.clone(t)
	if err := h.week(t, "c.txt"); err != nil {
		t.Fatal(err)
	}
	pr := personCommits(t, h.origin, "fork/thefork")
	if err := h.week(t, "d.txt"); err == nil {
		t.Error("propose said nothing of the branch it left")
	}
	if got := git(t, h.origin, "rev-parse", "fork/thefork"); got != pr {
		t.Errorf("the person's commit on fork/thefork was replaced by %s", got)
	}
	if got, head := git(t, h.forkOrigin, "rev-parse", "upstream-merge"), git(t, h.fork, "rev-parse", "HEAD"); got != head {
		t.Errorf("upstream-merge is %s, not the week's merge %s", got, head)
	}
}

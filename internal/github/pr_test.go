package github

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeGh puts first on PATH a gh that records each call but pr view, its arguments a line each
// and the call ended by "--", in calls; that answers pr view with view, failing when view is
// "none" as gh does for a branch with no pull request; and fails the call it records with the
// lines of refuse on standard error when refuse is not empty.
func fakeGh(t *testing.T, view, refuse string) (calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	script := `#!/bin/sh
if [ "$1 $2" = "pr view" ]; then
	[ "$FAKE_VIEW" = none ] && { echo "no pull requests found for branch \"$3\"" >&2; exit 1; }
	echo "$FAKE_VIEW"
	exit 0
fi
for a in "$@"; do printf '%s\n' "$a"; done >> "$FAKE_CALLS"
echo -- >> "$FAKE_CALLS"
[ -z "$FAKE_REFUSE" ] || { printf '%s\n' "$FAKE_REFUSE" >&2; exit 1; }
echo https://github.com/o/r/pull/1
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_VIEW", view)
	t.Setenv("FAKE_REFUSE", refuse)
	t.Setenv("FAKE_CALLS", calls)
	return calls
}

// called is what gh was asked, but pr view.
func called(t *testing.T, calls string) [][]string {
	t.Helper()
	b, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var cs [][]string
	for _, c := range strings.Split(string(b), "--\n") {
		if c != "" {
			cs = append(cs, strings.Split(strings.TrimSuffix(c, "\n"), "\n"))
		}
	}
	return cs
}

var proposal = PR{Head: "fork/thefork", Base: "main", Title: "fork: thefork", Body: "the merge", Labels: []string{"update", "fork"}}

// A head with no pull request open - none at all, or one closed, which pr view's filter leaves
// out - gets one opened, labelled; one open for it is updated, its title and body, by the API.
func TestProposeOpensOrUpdates(t *testing.T) {
	create := []string{"pr", "create", "--title", "fork: thefork", "--body", "the merge", "--head", "fork/thefork", "--base", "main", "--label", "update", "--label", "fork"}
	for view, want := range map[string][]string{
		"none": create,
		"":     create,
		"7":    {"api", "-X", "PATCH", "--silent", "repos/{owner}/{repo}/pulls/7", "-f", "title=fork: thefork", "-f", "body=the merge"},
	} {
		calls := fakeGh(t, view, "")
		var out bytes.Buffer
		if err := Propose(t.Context(), t.TempDir(), proposal, &out); err != nil {
			t.Errorf("pr view answering %q: %v", view, err)
		}
		if got := called(t, calls); len(got) != 1 || !slices.Equal(got[0], want) {
			t.Errorf("pr view answering %q: gh was asked %q, want %q", view, got, want)
		}
		if !strings.Contains(out.String(), "pull/1") {
			t.Errorf("pr view answering %q: gh's output is not passed on: %q", view, out.String())
		}
	}
}

// gh refusing is an error naming what it was asked and the last line it said, or what it was
// asked alone when it said nothing.
func TestProposeSaysWhyGhRefused(t *testing.T) {
	fakeGh(t, "none", "a warning\na pull request for branch \"fork/thefork\" already exists")
	// gh's standard output and error are written to out at once: a buffer would be written by two
	// goroutines.
	err := Propose(t.Context(), t.TempDir(), proposal, io.Discard)
	if err == nil || err.Error() != `gh pr create: exit status 1: a pull request for branch "fork/thefork" already exists` {
		t.Errorf("refused: %v", err)
	}
	t.Setenv("FAKE_REFUSE", " ")
	if err := Propose(t.Context(), t.TempDir(), proposal, io.Discard); err == nil || err.Error() != "gh pr create: exit status 1" {
		t.Errorf("refused in silence: %v", err)
	}
}

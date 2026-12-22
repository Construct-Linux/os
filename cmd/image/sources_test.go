package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/melange"
)

// fakeGit puts a git on PATH that answers ls-remote with what script prints, the attempt's number
// in $n: a forge's outage is what the check must tell apart from a ref that moved.
func fakeGit(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	body := "#!/bin/sh\nn=$(($(cat " + dir + "/n 2>/dev/null || echo 0) + 1)); echo $n > " + dir + "/n\n" + script
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

const outage = `echo "warning: redirecting to https://forge/x.git/" >&2
echo "remote: The git server, Gitaly, is not available at this time." >&2
echo "fatal: unable to access 'https://forge/x/': The requested URL returned error: 503" >&2
exit 128
`

func TestSourcesOutlastAForgesBriefOutage(t *testing.T) {
	fakeGit(t, `[ "$n" -gt 1 ] || { `+outage+` }
printf 'abc\trefs/tags/1.0\n'
`)
	c := checkoutRef{"x", melange.Checkout{Repository: "https://forge/x", Tag: "1.0", Commit: "abc"}}
	if msg := checkRef(context.Background(), c); msg != "" {
		t.Fatalf("a 503 then the tag: %q, want the tag found", msg)
	}
}

// A forge that stays down is asked three times, after a pause and a longer one, and the check says
// git's fatal line, not its warnings; a git that fails saying nothing says its exit status.
func TestSourcesSayWhyAForgeDidNotAnswer(t *testing.T) {
	asked := filepath.Join(t.TempDir(), "asked")
	fakeGit(t, "date +%s%N >> "+asked+"\n"+outage)
	c := checkoutRef{"x", melange.Checkout{Repository: "https://forge/x", Tag: "1.0"}}
	msg := checkRef(context.Background(), c)
	if !strings.Contains(msg, "error: 503") || strings.Contains(msg, "redirecting") {
		t.Fatalf("a forge down: %q, want git's fatal line and not its warning", msg)
	}
	b, err := os.ReadFile(asked)
	must(t, err)
	var at []time.Duration
	for _, l := range strings.Fields(string(b)) {
		ns, err := strconv.ParseInt(l, 10, 64)
		must(t, err)
		at = append(at, time.Duration(ns))
	}
	if len(at) != 3 || at[1]-at[0] < 450*time.Millisecond || at[2]-at[1] < 950*time.Millisecond {
		t.Errorf("asked at %v: want three asks, 500 ms and then 1 s apart at least", at)
	}
	fakeGit(t, "exit 2")
	if msg := checkRef(context.Background(), c); !strings.Contains(msg, "exit status 2") {
		t.Errorf("a git that failed silently: %q, want its exit status", msg)
	}
}

// What the remote has, against what the recipe expects: a tag at another commit than the
// recipe's, by its peeled commit when it is annotated, fails; a tag the recipe pins no commit
// for, and a branch, pass wherever they are; a branch that is gone fails.
func TestSourcesCheckTheRefTheRecipeNames(t *testing.T) {
	fakeGit(t, `case "$3" in
refs/tags/1.0) printf 'abc\trefs/tags/1.0\n';;
refs/tags/2.0) printf 'tagobj\trefs/tags/2.0\ndef\trefs/tags/2.0^{}\n';;
refs/heads/main) printf 'fff\trefs/heads/main\n';;
esac
`)
	for _, c := range []struct {
		checkout melange.Checkout
		want     string
	}{
		{melange.Checkout{Tag: "1.0", Commit: "abc"}, ""},
		{melange.Checkout{Tag: "1.0", Commit: "def"}, "the tag is at abc, the recipe expects def"},
		{melange.Checkout{Tag: "1.0"}, ""},
		{melange.Checkout{Tag: "2.0", Commit: "def"}, ""},
		{melange.Checkout{Tag: "2.0", Commit: "tagobj"}, "the tag is at def, the recipe expects tagobj"},
		{melange.Checkout{Branch: "main", Commit: "abc"}, ""},
		{melange.Checkout{Branch: "gone"}, "no such branch on the remote"},
	} {
		c.checkout.Repository = "https://forge/x"
		if got := checkRef(context.Background(), checkoutRef{"x", c.checkout}); !strings.Contains(got, c.want) || (c.want == "") != (got == "") {
			t.Errorf("%+v: %q, want %q", c.checkout, got, c.want)
		}
	}
	// A failure names the recipe's checkout by its tag, or by its branch when it names none.
	for c, want := range map[checkoutRef]string{
		{"x", melange.Checkout{Repository: "https://forge/x", Tag: "1.0", Commit: "abc"}}: "x: https://forge/x tag 1.0",
		{"x", melange.Checkout{Repository: "https://forge/x", Branch: "main"}}:            "x: https://forge/x branch main",
	} {
		if got := c.String(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// packages sources checks every recipe's git-checkouts and fails naming how many would fail
// melange's clone; with every one on its remote it passes, and a recipe it cannot read fails it.
func TestPackagesSources(t *testing.T) {
	fakeGit(t, `[ "$2" = https://forge/a ] && printf 'abc\trefs/tags/1.0\n'; true`)
	recipe := func(name, repo string) string {
		return "package:\n  name: " + name + "\n  version: 1.0\n  epoch: 0\npipeline:\n  - uses: git-checkout\n    with:\n      repository: " + repo +
			"\n      tag: 1.0\n      expected-commit: abc\n"
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"a.yaml": recipe("a", "https://forge/a"), "b.yaml": recipe("b", "https://forge/a")})
	if err := packagesSources(dir); err != nil {
		t.Errorf("every checkout on its remote: %v", err)
	}
	writeTree(t, dir, map[string]string{"b.yaml": recipe("b", "https://forge/b")})
	if err := packagesSources(dir); err == nil || err.Error() != "1 of 2 git-checkouts would fail melange's clone" {
		t.Errorf("a tag gone from its remote: %v", err)
	}
	writeTree(t, dir, map[string]string{"b.yaml": "package:\n  name: b\n  version: 1.0\n  epoch: 0\npipeline:\n  - uses: git-checkout\n    with:\n      tag: 1.0\n"})
	if err := packagesSources(dir); err == nil {
		t.Error("a recipe the reader refuses passed")
	}
}

func TestSourcesDoNotRetryAnAnswer(t *testing.T) {
	fakeGit(t, `[ "$n" -eq 1 ] || printf 'abc\trefs/tags/1.0\n'`)
	c := checkoutRef{"x", melange.Checkout{Repository: "https://forge/x", Tag: "1.0"}}
	if msg := checkRef(context.Background(), c); !strings.Contains(msg, "no such tag") {
		t.Fatalf("an answer without the tag: %q, want no such tag", msg)
	}
}

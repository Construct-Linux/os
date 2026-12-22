package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestSourcesSayWhyAForgeDidNotAnswer(t *testing.T) {
	fakeGit(t, outage)
	c := checkoutRef{"x", melange.Checkout{Repository: "https://forge/x", Tag: "1.0"}}
	msg := checkRef(context.Background(), c)
	if !strings.Contains(msg, "error: 503") || strings.Contains(msg, "redirecting") {
		t.Fatalf("a forge down: %q, want git's fatal line and not its warning", msg)
	}
}

func TestSourcesDoNotRetryAnAnswer(t *testing.T) {
	fakeGit(t, `[ "$n" -eq 1 ] || printf 'abc\trefs/tags/1.0\n'`)
	c := checkoutRef{"x", melange.Checkout{Repository: "https://forge/x", Tag: "1.0"}}
	if msg := checkRef(context.Background(), c); !strings.Contains(msg, "no such tag") {
		t.Fatalf("an answer without the tag: %q, want no such tag", msg)
	}
}

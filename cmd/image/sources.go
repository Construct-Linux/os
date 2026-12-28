package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Construct-Linux/os/internal/melange"
)

// The recipes' sources before a builder is launched: every git-checkout's branch is on its
// remote, and every tag is, at the commit the recipe expects. A branch merged and deleted, or a
// tag moved, fails melange's clone minutes into a release, buried among the builds beside it;
// git ls-remote says so in seconds, before anything is built.

// checkoutRef is one git-checkout of a recipe, its ${{...}} substituted.
type checkoutRef struct {
	Recipe string
	melange.Checkout
}

func (c checkoutRef) String() string {
	ref := "branch " + c.Branch
	if c.Tag != "" {
		ref = "tag " + c.Tag
	}
	return fmt.Sprintf("%s: %s %s", c.Recipe, c.Repository, ref)
}

// remoteCommit is the commit c's branch or tag is at on its remote, "" for a ref it lacks:
// ls-remote's lines are "<sha>\t<ref>", and an annotated tag's commit is its peeled ^{} line.
func remoteCommit(ctx context.Context, c melange.Checkout) (string, error) {
	ref := "refs/heads/" + c.Branch
	if c.Tag != "" {
		ref = "refs/tags/" + c.Tag
	}
	out, err := lsRemote(ctx, c.Repository, ref, ref+"^{}")
	if err != nil {
		return "", fmt.Errorf("git ls-remote: %w", err)
	}
	got := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if sha, name, ok := strings.Cut(l, "\t"); ok {
			got[name] = sha
		}
	}
	return cmp.Or(got[ref+"^{}"], got[ref]), nil
}

// checkRef is what is wrong with c on its remote, or "".
func checkRef(ctx context.Context, c checkoutRef) string {
	sha, err := remoteCommit(ctx, c.Checkout)
	if err != nil {
		return err.Error()
	}
	// Ifs, not a switch's cases: Go's coverage counts no case expression, and a mutant in one is
	// judged by the whole package's tests instead of the few that run it.
	if sha == "" && c.Tag != "" {
		return "no such tag on the remote"
	}
	if sha == "" {
		return "no such branch on the remote (merged and deleted? the recipe should name the branch it was merged into)"
	}
	if c.Tag != "" && c.Commit != "" && sha != c.Commit {
		return fmt.Sprintf("the tag is at %s, the recipe expects %s", sha, c.Commit)
	}
	return ""
}

// lsRemote asks the remote a few times before it fails: a forge that answers 503 or not within a
// minute says nothing of the ref, and one such answer would fail every pull request's check. The
// error is git's last line, its fatal, not the warnings before it.
func lsRemote(ctx context.Context, repository string, refs ...string) ([]byte, error) {
	out, err := lsRemoteOnce(ctx, repository, refs)
	for _, pause := range []time.Duration{500 * time.Millisecond, time.Second} {
		if err == nil {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(pause):
		}
		out, err = lsRemoteOnce(ctx, repository, refs)
	}
	return out, err
}

func lsRemoteOnce(ctx context.Context, repository string, refs []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"ls-remote", repository}, refs...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("no answer within a minute")
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(bytes.TrimSpace(ee.Stderr)) > 0 {
		lines := strings.Split(strings.TrimSpace(string(ee.Stderr)), "\n")
		return nil, errors.New(lines[len(lines)-1])
	}
	return out, err
}

// packagesSources checks every recipe's git-checkouts against their remotes, a few at once, and
// fails with each one that would fail melange's clone.
func packagesSources(recipesDir string) error {
	recipes, err := melange.ReadDir(recipesDir)
	if err != nil {
		return err
	}
	var refs []checkoutRef
	for _, r := range recipes {
		for _, c := range r.Checkouts {
			refs = append(refs, checkoutRef{r.File, c})
		}
	}
	var (
		mu       sync.Mutex
		failures []string
		wg       sync.WaitGroup
		sem      = make(chan struct{}, 16)
	)
	for _, c := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if msg := checkRef(context.Background(), c); msg != "" {
				mu.Lock()
				failures = append(failures, fmt.Sprintf("%s: %s", c, msg))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(failures) > 0 {
		sort.Strings(failures)
		for _, f := range failures {
			fmt.Fprintln(os.Stderr, "sources:", f)
		}
		return fmt.Errorf("%d of %d git-checkouts would fail melange's clone", len(failures), len(refs))
	}
	fmt.Printf("sources: %d git-checkouts on their remotes\n", len(refs))
	return nil
}

package main

import (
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

// checkRef is what is wrong with c on its remote, or "": ls-remote's lines are "<sha>\t<ref>", and
// an annotated tag's commit is its peeled ^{} line.
func checkRef(ctx context.Context, c checkoutRef) string {
	ref := "refs/heads/" + c.Branch
	if c.Tag != "" {
		ref = "refs/tags/" + c.Tag
	}
	cmd := exec.CommandContext(ctx, "git", "ls-remote", c.Repository, ref, ref+"^{}")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		msg := err.Error()
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			msg = strings.TrimSpace(string(ee.Stderr))
		}
		return "git ls-remote: " + msg
	}
	got := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if sha, name, ok := strings.Cut(l, "\t"); ok {
			got[name] = sha
		}
	}
	sha, ok := got[ref+"^{}"]
	if !ok {
		sha, ok = got[ref]
	}
	switch {
	case !ok && c.Tag != "":
		return "no such tag on the remote"
	case !ok:
		return "no such branch on the remote (merged and deleted? the recipe should name the branch it was merged into)"
	case c.Tag != "" && c.Commit != "" && sha != c.Commit:
		return fmt.Sprintf("the tag is at %s, the recipe expects %s", sha, c.Commit)
	}
	return ""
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
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if msg := checkRef(ctx, c); msg != "" {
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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// proposeCmd (fork propose) puts each merge fork merge made cleanly, and check passed, before a
// person: the merge on its fork's upstream-merge branch, and in the repository the recipes are
// in a pull request of the recipe's pin on fork/<repository>, from origin's main. Nothing is
// merged here: the person fast-forwards the fork's branch to upstream-merge and merges the pull
// request. git pushes, and gh opens the pull requests, as whoever they are logged in as: the
// forks workflow gives them FORKS_TOKEN.
func proposeCmd(ctx context.Context, args []string, out io.Writer) error {
	fl := flag.NewFlagSet("propose", flag.ContinueOnError)
	var w where
	w.flags(fl)
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() > 0 {
		return fmt.Errorf("propose takes no recipe: it proposes what fork merge merged\n%s", usage)
	}
	b, err := os.ReadFile(filepath.Join(w.out, outcomes))
	if err != nil {
		return fmt.Errorf("%w: fork merge first", err)
	}
	var results []outcome
	if err := json.Unmarshal(b, &results); err != nil {
		return fmt.Errorf("%s: %w", filepath.Join(w.out, outcomes), err)
	}
	recipes, err := filepath.Abs(w.recipes)
	if err != nil {
		return err
	}
	top, err := (repo{recipes}).git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(top, recipes)
	if err != nil {
		return err
	}
	// A fork whose branch a person holds is theirs this week; the others are proposed.
	var errs []error
	for _, o := range results {
		if o.Result != "merged" {
			continue
		}
		if err := propose(ctx, w, repo{top}, rel, o, out); err != nil {
			fmt.Fprintf(out, "%s: %v\n", o.Fork, err)
			errs = append(errs, fmt.Errorf("%s: %w", o.Fork, err))
		}
	}
	return errors.Join(errs...)
}

// propose pushes o's merge to its fork's upstream-merge, and pins it in a worktree of checkout's
// origin/main, rel its recipes directory, whose commit it pushes to fork/<fork> and proposes.
// checkout stays as it was: a person may run this from theirs.
func propose(ctx context.Context, w where, checkout repo, rel string, o outcome, out io.Writer) error {
	fork := repo{filepath.Join(w.forks, o.Fork)}
	if err := fork.pushOwn(ctx, "origin", o.Commit, "upstream-merge"); err != nil {
		return err
	}
	wt, err := os.MkdirTemp("", "fork-propose-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(wt)
	if _, err := checkout.git(ctx, "worktree", "add", "-q", "--detach", wt, "origin/main"); err != nil {
		return err
	}
	defer func() {
		if _, err := checkout.git(ctx, "worktree", "remove", "--force", wt); err != nil {
			fmt.Fprintln(out, "note:", err)
		}
	}()
	tree := repo{wt}
	if err := pinFork(ctx, where{recipes: filepath.Join(wt, rel), forks: w.forks, out: w.out}, o.Recipe, out); err != nil {
		return err
	}
	title := o.Recipe + ": upstream merged into the fork"
	body := fmt.Sprintf("The forks workflow merged upstream into Construct-Linux/%s cleanly (its upstream-merge branch, %s). "+
		"The pin moves to it; the comment above git-checkout still describes the previous pin and is the review's to write.\n\n"+
		"Before merging: fast-forward the fork's %s to upstream-merge, task build -- %s, task lock, task test.\n", o.Fork, o.Commit, o.Branch, o.Recipe)
	if _, err := tree.git(ctx, "add", filepath.Join(rel, o.Recipe+".yaml")); err != nil {
		return err
	}
	if _, err := tree.git(ctx, "commit", "-q", "-m", title, "-m", body); err != nil {
		return err
	}
	branch := "fork/" + o.Fork
	if err := tree.pushOwn(ctx, "origin", "HEAD", branch); err != nil {
		return err
	}
	create := exec.CommandContext(ctx, "gh", "pr", "create", "--title", title, "--body", body, "--base", "main", "--head", branch, "--label", "update")
	create.Dir, create.Stdout = checkout.dir, out
	if create.Run() == nil {
		return nil
	}
	edit := exec.CommandContext(ctx, "gh", "pr", "edit", branch, "--body", body)
	edit.Dir, edit.Stderr = checkout.dir, out
	return edit.Run()
}

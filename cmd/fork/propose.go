package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/Construct-Linux/os/internal/forks"
	"github.com/Construct-Linux/os/internal/github"
)

// proposeCmd (fork propose) opens a pull request in each fork whose branch lacks commits of its
// upstream's default branch, from the one to the other: GitHub shows what came in and what
// conflicts, and keeps it current as upstream moves. One already open is left as it is. Merged,
// or resolved and pushed (the fork-merge skill), Renovate moves the recipe to the branch's head.
func proposeCmd(ctx context.Context, args []string, out io.Writer) error {
	fl := flag.NewFlagSet("propose", flag.ContinueOnError)
	var w where
	w.flags(fl, 0)
	if err := fl.Parse(args); err != nil {
		return err
	}
	pins, err := forks.Read(w.recipes)
	if err != nil {
		return err
	}
	return propose(ctx, github.New(os.Getenv("GITHUB_TOKEN")), pins, out)
}

// propose goes on past a fork that fails: another's upstream is no less behind.
func propose(ctx context.Context, gh *github.Client, pins []forks.Pin, out io.Writer) error {
	var errs []error
	for _, p := range pins {
		said, err := proposeFork(ctx, gh, p)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
			continue
		}
		fmt.Fprintf(out, "%s: %s\n", p.Name, said)
	}
	return errors.Join(errs...)
}

func proposeFork(ctx context.Context, gh *github.Client, p forks.Pin) (string, error) {
	path := "/repos/Construct-Linux/" + p.Name
	repo, err := gh.Repo(ctx, "Construct-Linux/"+p.Name)
	if err != nil {
		return "", err
	}
	// A repository GitHub knows no parent of (the brand) is the project's own.
	if repo.Parent == nil {
		return "no upstream", nil
	}
	owner, _, _ := strings.Cut(repo.Parent.FullName, "/")
	head := owner + ":" + repo.Parent.DefaultBranch
	var c struct {
		AheadBy int `json:"ahead_by"` // upstream's commits the fork's branch lacks
	}
	if err := gh.Do(ctx, http.MethodGet, path+"/compare/"+url.PathEscape(p.Branch)+"..."+url.PathEscape(head), nil, &c); err != nil {
		return "", err
	}
	if c.AheadBy == 0 {
		return "at upstream's head", nil
	}
	type pull struct {
		URL string `json:"html_url"`
	}
	var open []pull
	if err := gh.Do(ctx, http.MethodGet, path+"/pulls?state=open&base="+url.QueryEscape(p.Branch)+"&head="+url.QueryEscape(head), nil, &open); err != nil {
		return "", err
	}
	if len(open) > 0 {
		return fmt.Sprintf("%d commit(s) behind, open at %s", c.AheadBy, open[0].URL), nil
	}
	var made pull
	err = gh.Do(ctx, http.MethodPost, path+"/pulls", map[string]string{
		"title": "Merge " + repo.Parent.FullName + " into " + p.Branch, "head": head, "base": p.Branch,
		"body": "Merge it with a merge commit once `task fork:check` holds on the merged tree; the fork-merge skill (os, .claude/skills) resolves what conflicts. " +
			"The recipe's pin is a pull request of its own after it.",
	}, &made)
	return fmt.Sprintf("%d commit(s) behind, opened %s", c.AheadBy, made.URL), err
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Construct-Linux/os/internal/forks"
	"github.com/Construct-Linux/os/internal/github"
)

// cloneCmd (fork clone [<recipe>]) puts a fork's checkout where the other commands work on it,
// <-forks>/<repository>, on the recipe's branch, with upstream as its upstream remote: the
// repository GitHub says it was forked from, which watch compares the fork with too. Without a
// recipe, every fork the recipes build from; a repository that is no fork (the brand) follows
// nothing and is left out. A checkout already there is kept, and its upstream set. GITHUB_TOKEN,
// when set, is GitHub's API's token.
func cloneCmd(ctx context.Context, args []string, out io.Writer) error {
	fl := flag.NewFlagSet("clone", flag.ContinueOnError)
	var w where
	w.flags(fl, checkouts)
	// The recipe comes first when there is one: task fork:clone -- gnome-shell-extension-vitals.
	named := len(args) > 0 && !strings.HasPrefix(args[0], "-")
	var pins []forks.Pin
	if named {
		name, err := parse(fl, args)
		if err != nil {
			return err
		}
		pin, err := forks.Find(w.recipes, name)
		if err != nil {
			return err
		}
		pins = []forks.Pin{pin}
	} else {
		if err := fl.Parse(args); err != nil {
			return err
		}
		if fl.NArg() > 0 {
			return fmt.Errorf("the recipe comes first\n%s", usage)
		}
		var err error
		if pins, err = forks.Read(w.recipes); err != nil {
			return err
		}
	}
	return cloneForks(ctx, github.New(os.Getenv("GITHUB_TOKEN")), w.forks, pins, named, out)
}

// cloneForks clones each of pins into dir; named says the person named the one fork, for whom one
// that has no upstream is an error rather than one to leave out.
func cloneForks(ctx context.Context, gh *github.Client, dir string, pins []forks.Pin, named bool, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, p := range pins {
		gr, err := gh.Repo(ctx, "Construct-Linux/"+p.Name)
		if err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}
		if gr.Parent == nil {
			if named {
				return fmt.Errorf("Construct-Linux/%s is no fork: it has no upstream to follow", p.Name)
			}
			fmt.Fprintf(out, "%s: no upstream (Construct-Linux/%s is no fork): skipped\n", p.Name, p.Name)
			continue
		}
		r := repo{filepath.Join(dir, p.Name)}
		if _, err := os.Stat(r.dir); errors.Is(err, fs.ErrNotExist) {
			if _, err := (repo{dir}).git(ctx, "clone", "-q", "-b", p.Branch, gr.CloneURL, p.Name); err != nil {
				return err
			}
		}
		set := "set-url"
		if _, err := r.git(ctx, "remote", "get-url", "upstream"); err != nil {
			set = "add"
		}
		if _, err := r.git(ctx, "remote", set, "upstream", gr.Parent.CloneURL); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s: upstream is %s\n", r.dir, gr.Parent.FullName)
	}
	return nil
}

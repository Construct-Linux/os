package github

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// PR is a pull request as Propose opens it.
type PR struct {
	Head, Base, Title, Body string
	Labels                  []string // a new one's
}

// Propose opens pr in the repository of the checkout at dir, or updates the title and body of
// the one open for its head: a proposal made again replaces the last, as its branch's push did.
// By gh, as whoever it is logged in as, a person or a workflow's GH_TOKEN; the update by the REST
// API, since gh pr edit asks GraphQL for classic projects, which GitHub refuses.
func Propose(ctx context.Context, dir string, pr PR, out io.Writer) error {
	view := exec.CommandContext(ctx, "gh", "pr", "view", pr.Head, "--json", "state,number", "--jq", `select(.state == "OPEN") | .number`)
	view.Dir = dir
	args := []string{"pr", "create", "--title", pr.Title, "--body", pr.Body, "--head", pr.Head, "--base", pr.Base}
	for _, l := range pr.Labels {
		args = append(args, "--label", l)
	}
	if n, err := view.Output(); err == nil && strings.TrimSpace(string(n)) != "" {
		args = []string{"api", "-X", "PATCH", "--silent", "repos/{owner}/{repo}/pulls/" + strings.TrimSpace(string(n)), "-f", "title=" + pr.Title, "-f", "body=" + pr.Body}
	}
	c := exec.CommandContext(ctx, "gh", args...)
	var said bytes.Buffer
	c.Dir, c.Stdout, c.Stderr = dir, out, io.MultiWriter(out, &said)
	if err := c.Run(); err != nil {
		err = fmt.Errorf("gh %s %s: %w", args[0], args[1], err)
		if s := strings.TrimSpace(said.String()); s != "" {
			err = fmt.Errorf("%w: %s", err, s[strings.LastIndex(s, "\n")+1:])
		}
		return err
	}
	return nil
}

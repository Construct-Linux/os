// Package github is how the repository's programs speak to GitHub: its REST API through one
// client, so every request asks for the same version of the API, with the same token, time limit
// and limit on how much of an answer is read; and pull requests through gh (Propose), as whoever
// it is logged in as.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client is GitHub's REST API.
type Client struct {
	// Base is the API's URL, https://api.github.com, or a test's server.
	Base string
	// Token is a workflow's job's or a person's GITHUB_TOKEN. Without one the requests are
	// anonymous, which GitHub answers 60 times an hour from one address.
	Token string
	HTTP  *http.Client
}

// New is a client of GitHub's API with token, which may be empty.
func New(token string) *Client {
	return &Client{Base: "https://api.github.com", Token: token, HTTP: &http.Client{Timeout: time.Minute}}
}

// version is the API version every request asks for: its answers' form, whatever GitHub serves
// by default.
const version = "2022-11-28"

// maxAnswer bounds how much of an answer is read: a page of 100 issues, or a compare of 250
// commits, is a few MiB.
const maxAnswer = 32 << 20

// Do sends a request to path under Base, its query included, with in as its JSON body when not
// nil, and decodes the answer into out when not nil.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", version)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }() // read to its end or given up on
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(out); err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	return nil
}

// Repo is a repository as GitHub describes it.
type Repo struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	CloneURL      string `json:"clone_url"`
	// Parent is the repository this one was forked from: a fork's upstream, whose default
	// branch the fork follows. nil for a repository that is no fork, the project's own.
	Parent *Repo `json:"parent"`
}

// Repo is the repository owner/name.
func (c *Client) Repo(ctx context.Context, fullName string) (Repo, error) {
	var r Repo
	err := c.Do(ctx, http.MethodGet, "/repos/"+fullName, nil, &r)
	return r, err
}

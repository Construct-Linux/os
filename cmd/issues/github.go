package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/Construct-Linux/os/internal/github"
)

// Issue is an issue as this program reads and writes it.
type Issue struct {
	Number int
	Title  string
	Body   string
	Labels []string
	Open   bool
	// NotPlanned is an issue a person closed as not planned: its test does not open another.
	NotPlanned bool
}

// GitHub is the repository's issues.
type GitHub interface {
	// Issues are every issue, open or closed, pull requests left out.
	Issues(ctx context.Context) ([]Issue, error)
	CreateIssue(ctx context.Context, title, body string, labels []string) (int, error)
	Comment(ctx context.Context, number int, body string) error
	CloseIssue(ctx context.Context, number int, comment string) error
}

// rest is GitHub's REST API for one repository.
type rest struct {
	gh   *github.Client
	repo string // owner/name
}

// fromEnv is the repository GITHUB_REPOSITORY names, with GITHUB_TOKEN: what a workflow's job has.
func fromEnv() (*rest, error) {
	repo, token := os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_TOKEN")
	if repo == "" || token == "" {
		return nil, errors.New("GITHUB_REPOSITORY (owner/name) and GITHUB_TOKEN must be set")
	}
	return &rest{gh: github.New(token), repo: repo}, nil
}

// do is a request of path under the repository.
func (r *rest) do(ctx context.Context, method, path string, in, out any) error {
	return r.gh.Do(ctx, method, "/repos/"+r.repo+path, in, out)
}

// pages is every item of a listing at path, a page of 100 at a time until a short one.
func pages[T any](ctx context.Context, r *rest, path string) ([]T, error) {
	var all []T
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for page := 1; ; page++ {
		var items []T
		if err := r.do(ctx, http.MethodGet, fmt.Sprintf("%s%sper_page=100&page=%d", path, sep, page), nil, &items); err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) < 100 {
			return all, nil
		}
	}
}

func (r *rest) Issues(ctx context.Context) ([]Issue, error) {
	type issue struct {
		Number      int    `json:"number"`
		Title       string `json:"title"`
		Body        string `json:"body"`
		State       string `json:"state"`
		StateReason string `json:"state_reason"`
		Labels      []struct {
			Name string `json:"name"`
		} `json:"labels"`
		PullRequest *struct{} `json:"pull_request"`
	}
	raw, err := pages[issue](ctx, r, "/issues?state=all")
	if err != nil {
		return nil, err
	}
	var issues []Issue
	for _, i := range raw {
		if i.PullRequest != nil {
			continue
		}
		is := Issue{Number: i.Number, Title: i.Title, Body: i.Body, Open: i.State == "open", NotPlanned: i.StateReason == "not_planned"}
		for _, l := range i.Labels {
			is.Labels = append(is.Labels, l.Name)
		}
		issues = append(issues, is)
	}
	return issues, nil
}

func (r *rest) CreateIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	var created struct {
		Number int `json:"number"`
	}
	err := r.do(ctx, http.MethodPost, "/issues", map[string]any{"title": title, "body": body, "labels": labels}, &created)
	return created.Number, err
}

func (r *rest) Comment(ctx context.Context, number int, body string) error {
	return r.do(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", number), map[string]string{"body": body}, nil)
}

func (r *rest) CloseIssue(ctx context.Context, number int, comment string) error {
	if err := r.Comment(ctx, number, comment); err != nil {
		return err
	}
	return r.do(ctx, http.MethodPatch, fmt.Sprintf("/issues/%d", number),
		map[string]string{"state": "closed", "state_reason": "completed"}, nil)
}

// logged says each write as it makes it, or with dry says it instead of making it. Reads go to
// the repository when there is one to read - so a dry run says update where a run would - and
// find nothing when there is none.
type logged struct {
	gh  GitHub // nil: no repository to read
	out io.Writer
	dry bool
}

func (l logged) say(format string, args ...any) {
	if l.dry {
		format = "would " + format
	}
	fmt.Fprintf(l.out, format+"\n", args...)
}

func (l logged) Issues(ctx context.Context) ([]Issue, error) {
	if l.gh == nil {
		return nil, nil
	}
	return l.gh.Issues(ctx)
}

func (l logged) CreateIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	l.say("open %q [%s]\n%s", title, strings.Join(labels, ", "), indent(body))
	if l.dry {
		return 0, nil
	}
	return l.gh.CreateIssue(ctx, title, body, labels)
}

func (l logged) Comment(ctx context.Context, number int, body string) error {
	l.say("comment on #%d\n%s", number, indent(body))
	if l.dry {
		return nil
	}
	return l.gh.Comment(ctx, number, body)
}

func (l logged) CloseIssue(ctx context.Context, number int, comment string) error {
	l.say("close #%d: %s", number, comment)
	if l.dry {
		return nil
	}
	return l.gh.CloseIssue(ctx, number, comment)
}

func indent(s string) string {
	return "    " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n    ")
}

// marker is key as an issue carries it, which finds the issue again in a later run, escaped: a key
// holds a check's name, which can hold a space or "-->", and a key the marker could
// not read back opened an issue every run.
func marker(key string) string { return "<!-- watch:" + url.PathEscape(key) + " -->" }

var markerRE = regexp.MustCompile(`<!-- watch:(\S+) -->`)

// markerKey is the key of the marker in body. A marker written before keys were escaped holds the
// key as it is, which unescaping leaves alone: no name it was written for holds a %.
func markerKey(body string) (string, bool) {
	m := markerRE.FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	if key, err := url.PathUnescape(m[1]); err == nil {
		return key, true
	}
	return m[1], true
}

// byKey is the issues this program filed, by the key of their marker: the open one of each key, and the
// newest closed one.
func byKey(issues []Issue) (open, closed map[string]Issue) {
	open, closed = map[string]Issue{}, map[string]Issue{}
	for _, i := range issues {
		key, ok := markerKey(i.Body)
		if !ok {
			continue
		}
		if i.Open {
			// Two open issues of one key are a person's doing; the older is the one kept current.
			if cur, ok := open[key]; !ok || i.Number < cur.Number { //nomutant:conditionals-boundary an issue number is one issue's: no two are equal
				open[key] = i
			}
		} else if cur, ok := closed[key]; !ok || i.Number > cur.Number { //nomutant:conditionals-boundary an issue number is one issue's: no two are equal
			closed[key] = i
		}
	}
	return open, closed
}

// repository is the repository the environment names, every write said on out; with dry nothing
// is written, and the environment need not name one.
func repository(dry bool, out io.Writer) (GitHub, error) {
	r, err := fromEnv()
	switch {
	case err == nil:
		return logged{gh: r, out: out, dry: dry}, nil
	case dry:
		fmt.Fprintf(out, "a dry run with no repository to read (%v): everything reads as new\n", err)
		return logged{out: out, dry: true}, nil
	}
	return nil, err
}

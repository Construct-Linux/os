package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/github"
)

// fakeGitHub is a repository in memory: its issues, and the comments left on them.
type fakeGitHub struct {
	issues   []Issue
	comments map[int][]string
	writes   int
}

func (f *fakeGitHub) Issues(context.Context) ([]Issue, error) { return f.issues, nil }

func (f *fakeGitHub) CreateIssue(_ context.Context, title, body string, labels []string) (int, error) {
	f.writes++
	n := len(f.issues) + 1
	f.issues = append(f.issues, Issue{Number: n, Title: title, Body: body, Labels: labels, Open: true})
	return n, nil
}

func (f *fakeGitHub) issue(n int) *Issue {
	for i := range f.issues {
		if f.issues[i].Number == n {
			return &f.issues[i]
		}
	}
	return nil
}

func (f *fakeGitHub) Comment(_ context.Context, n int, body string) error {
	f.writes++
	if f.issue(n) == nil {
		return fmt.Errorf("no issue %d", n)
	}
	if f.comments == nil {
		f.comments = map[int][]string{}
	}
	f.comments[n] = append(f.comments[n], body)
	return nil
}

func (f *fakeGitHub) CloseIssue(ctx context.Context, n int, comment string) error {
	if err := f.Comment(ctx, n, comment); err != nil {
		return err
	}
	f.issue(n).Open = false
	return nil
}

// The REST client pages through a listing, leaves pull requests out of the issues, reads a
// person's not-planned close, comments on an issue and closes it.
func TestRESTClient(t *testing.T) {
	var commented string
	var closed map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues":
			var page []map[string]any
			if r.URL.Query().Get("page") == "1" {
				for n := 1; n <= 100; n++ {
					page = append(page, map[string]any{"number": n, "state": "open"})
				}
			} else if r.URL.Query().Get("page") == "2" {
				page = []map[string]any{
					{"number": 101, "state": "closed", "state_reason": "not_planned", "labels": []map[string]string{{"name": "security"}}},
					{"number": 102, "state": "open", "pull_request": map[string]string{}},
				}
			}
			_ = json.NewEncoder(w).Encode(page)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/5/comments":
			var c struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&c)
			commented = c.Body
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/o/r/issues/5":
			_ = json.NewDecoder(r.Body).Decode(&closed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	r := &rest{gh: &github.Client{Base: srv.URL, Token: "tok", HTTP: srv.Client()}, repo: "o/r"}
	issues, err := r.Issues(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 101 {
		t.Fatalf("%d issues, want 101 (the pull request left out)", len(issues))
	}
	if last := issues[100]; last.Number != 101 || last.Open || !last.NotPlanned || strings.Join(last.Labels, ",") != "security" {
		t.Errorf("issue 101 read as %+v", last)
	}
	if err := r.Comment(t.Context(), 5, "fails again"); err != nil || commented != "fails again" {
		t.Errorf("commented %q: %v", commented, err)
	}
	if err := r.CloseIssue(t.Context(), 5, "passes"); err != nil || commented != "passes" || closed["state"] != "closed" || closed["state_reason"] != "completed" {
		t.Errorf("closed as %v, commented %q: %v", closed, commented, err)
	}
	if err := r.CloseIssue(t.Context(), 6, "passes"); err == nil {
		t.Error("an issue that takes no comment was closed")
	}
	if err := (&rest{gh: &github.Client{Base: srv.URL, Token: "bad", HTTP: srv.Client()}, repo: "o/r"}).Comment(t.Context(), 5, "x"); err == nil {
		t.Error("a refused request was no error")
	}
}

// A run writes to the repository only when the environment names it and its token; a dry run
// needs neither.
func TestRepositoryFromEnv(t *testing.T) {
	for _, c := range []struct {
		repo, token string
		ok          bool
	}{{"o/r", "tok", true}, {"o/r", "", false}, {"", "tok", false}} {
		t.Setenv("GITHUB_REPOSITORY", c.repo)
		t.Setenv("GITHUB_TOKEN", c.token)
		if _, err := repository(false, io.Discard); (err == nil) != c.ok {
			t.Errorf("GITHUB_REPOSITORY=%q GITHUB_TOKEN=%q: %v", c.repo, c.token, err)
		}
		if _, err := repository(true, io.Discard); err != nil {
			t.Errorf("a dry run, GITHUB_REPOSITORY=%q GITHUB_TOKEN=%q: %v", c.repo, c.token, err)
		}
	}
}

// A check's name with a space, a quote or the end of a comment in it is found again by its marker,
// and so is one of an issue filed before keys were escaped.
func TestMarkerNamesItsKey(t *testing.T) {
	for _, key := range []string{"harness:test:usb", verdictKey("test:lifecycle", sudoKey), "harness:test:usb:a-->b"} {
		if got, ok := markerKey("failed\n\n" + marker(key) + "\n"); !ok || got != key {
			t.Errorf("%q read back as %q, %v", key, got, ok)
		}
	}
	if got, ok := markerKey("<!-- watch:harness:test:usb:lf/shell -->"); !ok || got != "harness:test:usb:lf/shell" {
		t.Errorf("an unescaped key read as %q, %v", got, ok)
	}
	if _, ok := markerKey("a person's bug"); ok {
		t.Error("an issue without a marker has a key")
	}
}

// Of several issues of one key, the oldest open one is kept current, and the newest closed one says
// whether a person wants no more of it; an issue without a marker is not this program's.
func TestByKey(t *testing.T) {
	issue := func(n int, open bool) Issue { return Issue{Number: n, Open: open, Body: marker("k")} }
	for _, order := range [][]Issue{
		{issue(1, false), issue(2, true), issue(3, false), issue(4, true), {Number: 5, Open: true}},
		{issue(4, true), issue(3, false), issue(2, true), issue(1, false)},
	} {
		open, closed := byKey(order)
		if len(open) != 1 || len(closed) != 1 || open["k"].Number != 2 || closed["k"].Number != 3 {
			t.Errorf("open %+v, closed %+v", open, closed)
		}
	}
}

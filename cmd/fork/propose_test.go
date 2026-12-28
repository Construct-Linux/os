package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/forks"
	"github.com/Construct-Linux/os/internal/github"
)

// propose opens one pull request, from upstream's default branch to the branch the recipe builds,
// in each fork behind its upstream: none where one is open, the fork is at upstream's head or the
// repository is no fork; and a fork GitHub does not answer for fails it after the others.
func TestProposeOpensOnePullRequestPerForkBehind(t *testing.T) {
	var opened []string
	mux := http.NewServeMux()
	for name, c := range map[string]struct{ repo, ahead, open string }{
		"behind":   {`{"parent":{"full_name":"up/behind","default_branch":"main"}}`, `{"ahead_by":3}`, `[]`},
		"proposed": {`{"parent":{"full_name":"up/proposed","default_branch":"main"}}`, `{"ahead_by":2}`, `[{"html_url":"https://example.com/7"}]`},
		"current":  {`{"parent":{"full_name":"up/current","default_branch":"main"}}`, `{"ahead_by":0,"behind_by":9}`, `[]`},
		"brand":    {`{}`, ``, ``},
	} {
		repo := "/repos/Construct-Linux/" + name
		answer := func(body string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
		}
		mux.HandleFunc("GET "+repo, answer(c.repo))
		mux.HandleFunc("GET "+repo+"/compare/gnome-51...up:main", answer(c.ahead))
		mux.HandleFunc("GET "+repo+"/pulls", func(w http.ResponseWriter, r *http.Request) {
			if q := r.URL.Query(); q.Get("state") != "open" || q.Get("base") != "gnome-51" || q.Get("head") != "up:main" {
				t.Errorf("asked for the pulls of %s", r.URL)
			}
			_, _ = io.WriteString(w, c.open)
		})
		mux.HandleFunc("POST "+repo+"/pulls", func(w http.ResponseWriter, r *http.Request) {
			var pr map[string]string
			if err := json.NewDecoder(r.Body).Decode(&pr); err != nil {
				t.Error(err)
			}
			opened = append(opened, name+" "+pr["head"]+" "+pr["base"])
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"html_url":"https://example.com/8"}`)
		})
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var pins []forks.Pin
	for _, n := range []string{"gone", "behind", "proposed", "current", "brand"} {
		pins = append(pins, forks.Pin{Name: n, Branch: "gnome-51"})
	}
	var out strings.Builder
	err := propose(t.Context(), &github.Client{Base: srv.URL, HTTP: srv.Client()}, pins, &out)
	if err == nil || !strings.Contains(err.Error(), "gone: ") {
		t.Errorf("a fork GitHub does not know: %v", err)
	}
	if got := strings.Join(opened, "\n"); got != "behind up:main gnome-51" {
		t.Errorf("opened %q", got)
	}
	if want := "behind: 3 commit(s) behind, opened https://example.com/8\nproposed: 2 commit(s) behind, open at https://example.com/7\ncurrent: at upstream's head\nbrand: no upstream\n"; out.String() != want {
		t.Errorf("said:\n%s\nwant:\n%s", out.String(), want)
	}
}

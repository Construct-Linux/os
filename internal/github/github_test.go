package github

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serve is a GitHub whose every answer is handle's, and a client of it with token.
func serve(t *testing.T, token string, handle http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handle)
	t.Cleanup(srv.Close)
	return &Client{Base: srv.URL, Token: token, HTTP: srv.Client()}
}

// Every request asks for the API's one version in its JSON form, with the token when there is
// one, and a repository is read as GitHub describes it, its parent included.
func TestARequestAsksForTheVersionWithTheToken(t *testing.T) {
	c := serve(t, "the-token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/Construct-Linux/thefork" ||
			r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != version ||
			r.Header.Get("Authorization") != "Bearer the-token" || r.Header.Get("Content-Type") != "" {
			t.Errorf("asked %s %s with %v", r.Method, r.URL, r.Header)
		}
		_, _ = io.WriteString(w, `{"full_name":"Construct-Linux/thefork","default_branch":"gnome-51","parent":{"full_name":"upstream/thefork","clone_url":"https://example.com/thefork.git"}}`)
	})
	r, err := c.Repo(t.Context(), "Construct-Linux/thefork")
	if err != nil || r.FullName != "Construct-Linux/thefork" || r.DefaultBranch != "gnome-51" ||
		r.Parent == nil || r.Parent.FullName != "upstream/thefork" || r.Parent.CloneURL != "https://example.com/thefork.git" {
		t.Errorf("read %+v %v", r, err)
	}
}

// What is given is sent as JSON, said to be JSON; without a token the request is anonymous; and
// any 2xx is an answer, one with no body when none is read.
func TestARequestSendsItsBodyAsJSON(t *testing.T) {
	c := serve(t, "", func(w http.ResponseWriter, r *http.Request) {
		var got map[string]string
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got["title"] != "fork: thefork" ||
			r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "" {
			t.Errorf("sent %v %v with %v", got, err, r.Header)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if err := c.Do(t.Context(), http.MethodPatch, "/repos/o/r/pulls/1", map[string]string{"title": "fork: thefork"}, nil); err != nil {
		t.Error(err)
	}
	if err := c.Do(t.Context(), http.MethodPost, "/x", func() {}, nil); err == nil {
		t.Error("a body that is no JSON was sent")
	}
}

// An answer that is no 2xx is an error naming the request, the status and what GitHub said; one
// that is no JSON is an error, not an empty answer.
func TestAnAnswerThatIsNoSuccessIsAnError(t *testing.T) {
	c := serve(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "<html>a proxy's page</html>")
	})
	var out map[string]any
	err := c.Do(t.Context(), http.MethodGet, "/missing", nil, &out)
	if err == nil || !strings.Contains(err.Error(), "GET /missing: 404 Not Found: {\"message\":\"Not Found\"}") {
		t.Errorf("a 404: %v", err)
	}
	if err := c.Do(t.Context(), http.MethodGet, "/page", nil, &out); err == nil || !strings.HasPrefix(err.Error(), "GET /page: ") {
		t.Errorf("an answer of HTML: %v, read %v", err, out)
	}
}

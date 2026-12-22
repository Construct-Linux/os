package taskfile

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// A push to main has its recipes compared with the commit before it alone (CONSTRUCT_BASE_REF,
// github.event.before), so a push whose check run another cancels, or replaces while it waits,
// has its recipes compared by no check. check.yml's runs for two pushes never share a concurrency
// group; a pull request's runs do, the newer cancelling the older, whose result nobody reads.
func TestNoPushToMainHasItsCheckCancelled(t *testing.T) {
	c := concurrency(t, "../../.github/workflows/check.yml")
	push := func(sha string) map[string]string {
		return map[string]string{"github.event_name": "push", "github.ref": "refs/heads/main", "github.sha": sha}
	}
	pr := func(sha string) map[string]string {
		return map[string]string{"github.event_name": "pull_request", "github.ref": "refs/pull/7/merge", "github.sha": sha}
	}
	if a, b := evalTemplate(t, c["group"], push("a")), evalTemplate(t, c["group"], push("b")); a == b {
		t.Errorf("two pushes to main share the group %q: the second's run cancels the first's, or replaces it while it waits", a)
	}
	a, b := evalTemplate(t, c["group"], pr("a")), evalTemplate(t, c["group"], pr("b"))
	if cancel := evalTemplate(t, c["cancel-in-progress"], pr("b")); a != b || cancel != "true" {
		t.Errorf("a pull request's newer run does not cancel its older: groups %q and %q, cancel-in-progress %q", a, b, cancel)
	}
}

// concurrency is the workflow's own concurrency (the top-level key), by setting.
func concurrency(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		l := strings.TrimSpace(line)
		switch {
		case l == "" || strings.HasPrefix(l, "#"):
		case line == "concurrency:":
			in = true
		case in && strings.HasPrefix(line, "  "):
			k, v, ok := strings.Cut(l, ": ")
			if !ok {
				t.Fatalf("%s: concurrency's %q is no setting", path, l)
			}
			got[k] = v
		default:
			in = false
		}
	}
	if got["group"] == "" {
		t.Fatalf("%s has no concurrency group", path)
	}
	return got
}

// evalTemplate is s with each ${{ }} in it evaluated in ctx as GitHub Actions evaluates the
// expressions check.yml writes: == (strings ignoring case), && and || - each answering one of its
// operands - over 'strings', true, false and ctx's names, words apart. Anything else fails the
// test, so an expression it cannot read is never taken for one it can.
func evalTemplate(t *testing.T, s string, ctx map[string]string) string {
	t.Helper()
	for {
		start, end := strings.Index(s, "${{"), strings.Index(s, "}}")
		if start < 0 {
			return s
		}
		if end < start {
			t.Fatalf("an expression not closed in %q", s)
		}
		s = s[:start] + fmt.Sprint(evalExpr(t, strings.Fields(s[start+3:end]), ctx)) + s[end+2:]
	}
}

// evalExpr is the value of an expression's words: split at the operator that binds loosest.
func evalExpr(t *testing.T, words []string, ctx map[string]string) any {
	t.Helper()
	truthy := func(v any) bool { return v != false && v != "" }
	for _, op := range []string{"||", "&&", "=="} {
		if i := slices.Index(words, op); i >= 0 {
			l, r := evalExpr(t, words[:i], ctx), evalExpr(t, words[i+1:], ctx)
			ls, lok := l.(string)
			rs, rok := r.(string)
			switch {
			case op == "==":
				return l == r || lok && rok && strings.EqualFold(ls, rs)
			case truthy(l) == (op == "||"):
				return l
			}
			return r
		}
	}
	if len(words) != 1 {
		t.Fatalf("an expression this test cannot read: %q", words)
	}
	w := words[0]
	if v, ok := ctx[w]; ok {
		return v
	}
	if w == "true" || w == "false" {
		return w == "true"
	}
	if len(w) < 2 || w[0] != '\'' || w[len(w)-1] != '\'' {
		t.Fatalf("%s: a word this test cannot read", w)
	}
	return w[1 : len(w)-1]
}

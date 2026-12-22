package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// What task mutate mutates: the functions of the working tree that are new since the base or
// changed in their syntax, by the names gremlins gives their mutants, two inits as one; not one
// whose comment or layout alone changed, one deleted, or a test.
func TestChangedFuncsAreTheOnesTheChangeTouched(t *testing.T) {
	const a = `package x

type T struct{}

var v = 1

// kept is not touched.
func kept() int { return 1 }

func body() int { return 1 }

// comment says one thing.
func comment() int { return 1 }

func layout() int { return 1 }

func (t *T) method() int { return 1 }

func deleted() int { return 1 }

func init() { println(1) }

func init() { println(2) }
`
	repo := gitRepo(t, byContent(map[string]string{
		"internal/x/a.go":      a,
		"internal/x/a_test.go": "package x\n",
		"internal/x/c.go":      "package x\n\nfunc c() int { return 1 }\n",
	}))
	base := gitIn(t, repo, "rev-parse", "HEAD")
	// Committed after the base, and changed in the working tree beside what is not committed.
	commitFiles(t, repo, byContent(map[string]string{"internal/x/c.go": "package x\n\nfunc c() int { return 2 }\n"}), "c")
	writeFile(t, filepath.Join(repo, "internal/x/a.go"), []byte(`package x

type T struct{}

var v = 2

// kept is not touched.
func kept() int { return 1 }

func body() int { return 2 }

// comment says another thing.
func comment() int { return 1 }

func layout() int {
	return 1
}

func (t *T) method() int { return 2 }

func added() int { return 1 }

func init() { println(3) }

func init() { println(2) }
`))
	writeFile(t, filepath.Join(repo, "internal/x/a_test.go"), []byte("package x\n\nfunc helper() {}\n"))
	writeFile(t, filepath.Join(repo, "internal/x/b.go"), []byte("package x\n\nfunc b() {}\n")) // untracked
	got, err := changedFuncs(repo, base)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"internal/x/a.go": {"T.method", "added", "body", "init", "v"},
		"internal/x/b.go": {"b"},
		"internal/x/c.go": {"c"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changed functions %v, want %v", got, want)
	}
}

// The gate's verdict: the tests killed every mutant of the changed functions that compiles, or
// a //nomutant: directive says why one changes nothing; a mutant that lived, timed out, errored,
// or has no verdict at all fails it, named, and what it changed is shown.
func TestJudgeMutantsPassesOnlyWhatTheTestsKilled(t *testing.T) {
	cases := []struct {
		name, status, reason string
		summary              string
		pass                 bool
	}{
		{"killed", "KILLED", "", "2 mutants: 2 killed", true},
		{"not viable", "NOT VIABLE", "", "2 mutants: 1 killed, 1 not viable", true},
		{"suppressed by a directive", "SKIPPED", "suppressed", "2 mutants: 1 killed, 1 suppressed", true},
		{"lived", "LIVED", "", "2 mutants: 1 killed, 1 lived", false},
		{"timed out", "TIMED OUT", "", "2 mutants: 1 killed, 1 timed out", false},
		{"its run timed out", "RUN TIMED OUT", "timeout", "2 mutants: 1 killed, 1 run timed out", false},
		{"errored", "ERRORED", "signal", "2 mutants: 1 errored, 1 killed", false},
		{"skipped, its run stopped", "SKIPPED", "", "2 mutants: 1 killed, 1 skipped", false},
		{"not covered", "NOT COVERED", "", "2 mutants: 1 killed, 1 not covered", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			killed := mutant{ID: "internal/x/a.go:f:CONDITIONALS_NEGATION#1", Status: "KILLED"}
			m := mutant{ID: "internal/x/a.go:f:CONDITIONALS_BOUNDARY#1", Status: c.status, Reason: c.reason, Line: 3, Original: "\tif a < b {", Mutated: "\tif a <= b {"}
			var said strings.Builder
			err := judgeMutants(&said, []string{killed.ID, m.ID}, []mutant{killed, m})
			if c.pass && err != nil {
				t.Errorf("failed: %v", err)
			}
			if !c.pass && (err == nil || !strings.Contains(err.Error(), m.ID) || strings.Contains(err.Error(), killed.ID)) {
				t.Errorf("%v, want a failure naming %s alone", err, m.ID)
			}
			if !strings.Contains(said.String(), "\n"+c.summary+"\n") {
				t.Errorf("said %q, want %q", said.String(), c.summary)
			}
			changed := m.ID + ", line 3: if a < b { -> if a <= b {\n"
			if shown := strings.Contains(said.String(), changed); shown == c.pass {
				t.Errorf("said %q: %q shown %v, want %v", said.String(), changed, shown, !c.pass)
			}
		})
	}
	selected := []string{"internal/x/a.go:f:CONDITIONALS_NEGATION#1", "internal/x/a.go:f:CONDITIONALS_NEGATION#2"}
	var said strings.Builder
	err := judgeMutants(&said, selected, []mutant{{ID: selected[0], Status: "KILLED"}})
	if err == nil || !strings.Contains(err.Error(), selected[1]) || !strings.Contains(said.String(), "\n2 mutants: 1 killed, 1 no verdict\n") {
		t.Errorf("a mutant gremlins gave no verdict: %v, said %q, want a failure naming it", err, said.String())
	}
}

// mutateSince hands gremlins the mutants of the changed functions alone, each bounded by the time
// the dry run gave the package's tests, and fails naming the mutant the tests let live.
func TestMutateRunsTheChangedFunctionsMutantsAlone(t *testing.T) {
	repo := gitRepo(t, byContent(map[string]string{"internal/x/a.go": "package x\n\nfunc f() int { return 1 }\n\nfunc g() int { return 1 }\n"}))
	base := gitIn(t, repo, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(repo, "internal/x/a.go"), []byte("package x\n\nfunc f() int { return 2 }\n\nfunc g() int { return 1 }\n"))
	// The fake lists what gremlins.listed holds, and kills the first mutant it is given alone. Past
	// its tenth run it writes no report, which fails mutateSince at once: batches that grew a run
	// a mutant would take thousands of runs.
	gremlins := filepath.Join(t.TempDir(), "gremlins")
	writeFile(t, gremlins, []byte(`#!/bin/sh
echo "$@" >> "$0.args"
[ "$(wc -l < "$0.args")" -gt 10 ] && exit 1
for a; do [ "$prev" = -o ] && out=$a; prev=$a; done
case "$*" in
*--dry-run*) cat "$0.listed" > "$out" ;;
*) printf '%s\n' "$@" | sed -n 's/^--mutant=//p' | tr , '\n' | awk '
	BEGIN { printf "{\"files\": [{\"mutations\": [" }
	{ printf "%s{\"id\": \"%s\", \"status\": \"%s\"}", (NR > 1 ? ", " : ""), $0, (NR > 1 ? "LIVED" : "KILLED") }
	END { print "]}]}" }' > "$out" ;;
esac
`))
	must(t, os.Chmod(gremlins, 0o755))
	listed := func(ids ...string) {
		var ms []string
		for _, id := range ids {
			ms = append(ms, `{"id": "`+id+`", "status": "RUNNABLE"}`)
		}
		writeFile(t, gremlins+".listed", []byte(`{"timeout": 7, "files": [{"mutations": [`+strings.Join(ms, ", ")+`]}]}`))
	}
	const f1, f2, g1 = "internal/x/a.go:f:ARITHMETIC_BASE#1", "internal/x/a.go:f:ARITHMETIC_BASE#2", "internal/x/a.go:g:ARITHMETIC_BASE#1"
	listed(f1, g1, f2)
	err := mutateSince(repo, base, gremlins, filepath.Join(t.TempDir(), "reports"), nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "1 of 2 mutants not killed by the tests: "+f2) {
		t.Errorf("%v, want %s named as not killed, of f's two", err, f2)
	}
	args, err := os.ReadFile(gremlins + ".args")
	must(t, err)
	runs := strings.Split(strings.TrimSpace(string(args)), "\n")
	if len(runs) != 2 || !strings.Contains(runs[0], "--dry-run") || !strings.HasSuffix(runs[0], " ./internal/x") ||
		!strings.HasPrefix(runs[1], "unleash --mutant="+f1+","+f2+" ") || !strings.HasSuffix(runs[1], " --timeout-min=7s") {
		t.Errorf("gremlins ran with %q, want a dry run of ./internal/x, then f's mutants alone bounded by 7s", runs)
	}

	must(t, os.Remove(gremlins+".args"))
	if err := mutateSince(repo, base, gremlins, t.TempDir(), []string{"./internal/y"}, io.Discard); err != nil {
		t.Errorf("narrowed to a package nothing changed in: %v", err)
	}
	if _, err := os.Stat(gremlins + ".args"); err == nil {
		t.Error("narrowed to a package nothing changed in, gremlins ran")
	}

	// gremlins naming its mutants another way would select none, and pass on nothing.
	for _, id := range []string{"f#1", "internal/x/a.go:f"} {
		listed(id)
		if err := mutateSince(repo, base, gremlins, t.TempDir(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "named a mutant "+strconv.Quote(id)) {
			t.Errorf("a mutant named %s: %v, want it refused", id, err)
		}
	}

	// More mutants than one argument holds take more than one run, each argument under the bound.
	var many []string
	for i := range 3000 {
		many = append(many, fmt.Sprintf("internal/x/a.go:f:ARITHMETIC_BASE#%d", i+1))
	}
	listed(many...)
	must(t, os.Remove(gremlins+".args"))
	if err := mutateSince(repo, base, gremlins, t.TempDir(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("of %d mutants not killed", len(many))) {
		t.Errorf("%d mutants: %v", len(many), err)
	}
	args, err = os.ReadFile(gremlins + ".args")
	must(t, err)
	var ran []string
	for _, run := range strings.Split(strings.TrimSpace(string(args)), "\n")[1:] {
		arg, _, _ := strings.Cut(strings.TrimPrefix(run, "unleash --mutant="), " ")
		if len(arg) > mutantArgs {
			t.Errorf("a --mutant of %d bytes, over %d", len(arg), mutantArgs)
		}
		ran = append(ran, strings.Split(arg, ",")...)
	}
	if !slices.Equal(ran, many) || strings.Count(string(args), "--mutant=") < 2 {
		t.Errorf("%d runs gave gremlins %d mutants, want %d in more than one run", strings.Count(string(args), "--mutant="), len(ran), len(many))
	}
}

// task mutate fails before it mutates anything without a base to compare with, or without the
// gremlins build/gremlins pins: run on nothing, it would pass on nothing.
func TestMutateNeedsItsBaseAndItsGremlins(t *testing.T) {
	t.Setenv("CONSTRUCT_BASE_REF", "HEAD")
	t.Chdir(t.TempDir())
	if err := mutate(nil); err == nil || !strings.Contains(err.Error(), "no base to compare with") {
		t.Errorf("outside a checkout: %v, want no base", err)
	}
	t.Chdir(gitRepo(t, byContent(map[string]string{"internal/x/a.go": "package x\n"})))
	if err := mutate(nil); err == nil || !strings.Contains(err.Error(), "go -C") {
		t.Errorf("without build/gremlins: %v, want go's error", err)
	}
}

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/forks"
)

const vitalsRecipe = `package:
  name: gnome-shell-extension-vitals
  version: 84

pipeline:
  # v84 plus the fork's fixes.
  - uses: git-checkout
    with:
      repository: https://github.com/Construct-Linux/Vitals
      branch: gnome-51
      expected-commit: f78845bf89b14272ceec46da4d5b370aa9bfee76
`

const brandRecipe = `package:
  name: construct-brand
  version: 1

pipeline:
  - uses: git-checkout
    with:
      repository: https://github.com/Construct-Linux/brand
      branch: main
      expected-commit: 32b719201ebc44bf6971c0b875d920cec041bd80
`

const caffeineRecipe = `package:
  name: gnome-shell-extension-caffeine
  version: 58

pipeline:
  - uses: git-checkout
    with:
      repository: https://github.com/Construct-Linux/gnome-shell-extension-caffeine.git
      branch: gnome-51
      expected-commit: 29bec135ba6eb5c0f99b1b8eefc7112ac529a349
  - uses: git-checkout
    with:
      repository: https://github.com/eonpatapon/other
      branch: main
      expected-commit: 0000000000000000000000000000000000000000
`

func forkRecipes(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"gnome-shell-extension-vitals.yaml": vitalsRecipe, "construct-brand.yaml": brandRecipe, "gnome-shell-extension-caffeine.yaml": caffeineRecipe} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func commit(sha, date, subject string, parents ...string) string {
	var ps []string
	for _, p := range parents {
		ps = append(ps, `{"sha": "`+p+`"}`)
	}
	return `{"sha": "` + sha + `", "html_url": "https://github.com/Construct-Linux/Vitals/commit/` + sha + `", "parents": [` + strings.Join(ps, ", ") + `],
		"commit": {"message": "` + subject + `\n\nthe body", "committer": {"date": "` + date + `T10:00:00Z"}}}`
}

// A fork whose pin lacks upstream's commits is an issue listing them, newest first and without
// the merges; one at upstream's head is none; a repository with no parent has no upstream.
func TestForksCheck(t *testing.T) {
	src := serve(t, map[string]string{
		"/repos/Construct-Linux/Vitals": `{"parent": {"full_name": "corecoding/Vitals", "default_branch": "main"}}`,
		"/repos/Construct-Linux/Vitals/compare/f78845bf89b14272ceec46da4d5b370aa9bfee76...corecoding:main": `{"ahead_by": 3, "behind_by": 27,
			"html_url": "https://github.com/Construct-Linux/Vitals/compare/f78845b...corecoding:Vitals:main", "commits": [` +
			commit("753810fb074290841af84e2b4571da32a8704133", "2026-02-25", "Add support to drivetemp kernel module", "a") + `, ` +
			commit("f535963aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "2026-10-12", "Fall back to /proc/cpuinfo | cpufreq", "b") + `, ` +
			commit("cb1c68c0000000000000000000000000000000000", "2026-10-17", "Merge pull request #610 from corecoding/develop", "c", "d") + `]}`,
		"/repos/Construct-Linux/brand":                          `{"parent": null}`,
		"/repos/Construct-Linux/gnome-shell-extension-caffeine": `{"parent": {"full_name": "eonpatapon/gnome-shell-extension-caffeine", "default_branch": "master"}}`,
		"/repos/Construct-Linux/gnome-shell-extension-caffeine/compare/29bec135ba6eb5c0f99b1b8eefc7112ac529a349...eonpatapon:master": `{"ahead_by": 0, "behind_by": 22, "commits": []}`,
	})
	dir := forkRecipes(t)
	fs, err := src.forksCheck(dir).find(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 {
		t.Fatalf("%d findings, want Vitals alone: %+v", len(fs), fs)
	}
	f := fs[0]
	if f.key != "forks:Vitals" || f.title != "update: Vitals is 3 commit(s) behind corecoding/Vitals" {
		t.Errorf("%q %q", f.key, f.title)
	}
	labelled(t, "a fork behind", f.labels, "update", "area:desktop")
	cpufreq := strings.Index(f.body, "| 2026-10-12 | [`f535963`](https://github.com/Construct-Linux/Vitals/commit/f535963aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa) | Fall back to /proc/cpuinfo \\| cpufreq |")
	drivetemp := strings.Index(f.body, "| 2026-02-25 | [`753810f`]")
	if cpufreq < 0 || drivetemp < 0 || cpufreq > drivetemp {
		t.Errorf("the commits, newest first:\n%s", f.body)
	}
	if strings.Contains(f.body, "Merge pull request") || !strings.Contains(f.body, "27 commit(s) of its own") || !strings.Contains(f.body, "corecoding/Vitals's main has 3 commit(s)") {
		t.Errorf("the body:\n%s", f.body)
	}
	// What the issue tells a person to run names the fork the way cmd/fork finds it.
	tasks := map[string]bool{}
	for _, m := range regexp.MustCompile("`task (fork:[a-z]+)(?: -- ([^`]*))?`").FindAllStringSubmatch(f.body, -1) {
		tasks[m[1]] = true
		if p, err := forks.Find(dir, m[2]); err != nil || p.Name != "Vitals" {
			t.Errorf("`task %s -- %s` finds %q: %v", m[1], m[2], p.Name, err)
		}
	}
	if !tasks["fork:sync"] || !tasks["fork:check"] || !tasks["fork:pin"] {
		t.Errorf("the issue names %v, want fork:sync, fork:check and fork:pin:\n%s", tasks, f.body)
	}
}

// Upstream not answering for one fork fails the check, which leaves every fork's issue as it is.
func TestForksCheckUpstreamDown(t *testing.T) {
	src := serve(t, map[string]string{"/repos/Construct-Linux/brand": `{"parent": null}`})
	_, err := src.forksCheck(forkRecipes(t)).find(t.Context())
	if err == nil || !strings.Contains(err.Error(), "Vitals") {
		t.Errorf("Vitals unanswered: %v", err)
	}
}

// An issue lists the newest of upstream's commits, as many as listed, and points at the compare
// for the rest.
func TestForksCheckListsTheNewest(t *testing.T) {
	var commits []string
	for n := range listed + 1 {
		commits = append(commits, commit(fmt.Sprintf("%07d%033d", n, 0), "2026-10-12", fmt.Sprintf("change %d", n), "a"))
	}
	src := serve(t, map[string]string{
		"/repos/Construct-Linux/Vitals": `{"parent": {"full_name": "corecoding/Vitals", "default_branch": "main"}}`,
		"/repos/Construct-Linux/Vitals/compare/f78845bf89b14272ceec46da4d5b370aa9bfee76...corecoding:main": `{"ahead_by": 51, "commits": [` + strings.Join(commits, ", ") + `]}`,
	})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gnome-shell-extension-vitals.yaml"), []byte(vitalsRecipe), 0o644); err != nil {
		t.Fatal(err)
	}
	fs, err := src.forksCheck(dir).find(t.Context())
	if err != nil || len(fs) != 1 {
		t.Fatalf("%+v, %v", fs, err)
	}
	b := fs[0].body
	if strings.Count(b, "| 2026-10-12 |") != listed || strings.Contains(b, "| change 0 |") || !strings.Contains(b, fmt.Sprintf("| change %d |", listed)) ||
		!strings.Contains(b, "... and the rest, at the compare") {
		t.Errorf("the body:\n%s", b)
	}
}

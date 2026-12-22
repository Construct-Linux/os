package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// labelled fails t unless what is labelled want, each a label the repository's .github/labels.json
// makes: GitHub makes one it lacks on the first issue that carries it, with no color, no
// description and in no group. Each check's test asks it of its findings' labels.
func labelled(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s is labelled %v, want %v", what, got, want)
	}
	made, err := readLabels("../../.github/labels.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range got {
		if !slices.ContainsFunc(made, func(l Label) bool { return l.Name == name }) {
			t.Errorf("%s is labelled %s, which .github/labels.json does not make", what, name)
		}
	}
}

// formLabels is an issue form's labels line: labels: [bug, "area:desktop"].
var formLabels = regexp.MustCompile(`(?m)^labels:\s*\[(.*)\]\s*$`)

// An issue form that names a label the file does not list makes issues GitHub labels with
// nothing: every form's labels are in the file.
func TestIssueFormsUseTheLabels(t *testing.T) {
	labels, err := readLabels("../../.github/labels.json")
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, l := range labels {
		have[l.Name] = true
	}
	forms, err := filepath.Glob("../../.github/ISSUE_TEMPLATE/*.yml")
	if err != nil || len(forms) == 0 {
		t.Fatalf("no issue forms: %v", err)
	}
	for _, f := range forms {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		m := formLabels.FindSubmatch(b)
		if m == nil {
			continue
		}
		for _, name := range strings.Split(string(m[1]), ",") {
			if name = strings.Trim(strings.TrimSpace(name), `"'`); !have[name] {
				t.Errorf("%s: label %q is not in labels.json", filepath.Base(f), name)
			}
		}
	}
}

func TestReadLabelsRefuses(t *testing.T) {
	for name, file := range map[string]string{
		"twice, by case": `[{"group":"type","labels":[{"name":"bug","color":"d73a4a","description":"a"},{"name":"Bug","color":"d73a4a","description":"b"}]}]`,
		"a color with #": `[{"group":"type","labels":[{"name":"bug","color":"#d73a4a","description":"a"}]}]`,
		"no description": `[{"group":"type","labels":[{"name":"bug","color":"d73a4a","description":""}]}]`,
		"too long":       `[{"group":"type","labels":[{"name":"bug","color":"d73a4a","description":"` + strings.Repeat("x", 101) + `"}]}]`,
		"empty":          `[]`,
	} {
		p := filepath.Join(t.TempDir(), "labels.json")
		if err := os.WriteFile(p, []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readLabels(p); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
}

// A missing label is created, one that differs - in color or description, or only in its name's
// case - updated, one that matches left alone, and one the file does not list kept.
func TestApplyLabels(t *testing.T) {
	gh := &fakeGitHub{labels: []Label{
		{Name: "Bug", Color: "d73a4a", Description: "Something does not work"},
		{Name: "look", Color: "D876E3", Description: "visual"},
		{Name: "question", Color: "cc317c", Description: "a person's"},
	}}
	want := []Label{
		{Name: "bug", Color: "d73a4a", Description: "Something does not work"},
		{Name: "look", Color: "d876e3", Description: "visual"},
		{Name: "area:boot", Color: "c5def5", Description: "boot"},
	}
	if err := applyLabels(t.Context(), gh, want); err != nil {
		t.Fatal(err)
	}
	if gh.writes != 2 {
		t.Errorf("%d writes, want 2 (bug's case, area:boot)", gh.writes)
	}
	got := map[string]Label{}
	for _, l := range gh.labels {
		got[l.Name] = l
	}
	if _, ok := got["question"]; !ok {
		t.Error("a label the file does not list was deleted")
	}
	if _, ok := got["bug"]; !ok {
		t.Errorf("Bug was not renamed bug: %v", gh.labels)
	}
	if _, ok := got["area:boot"]; !ok {
		t.Error("area:boot was not created")
	}
}

// A dry run writes nothing, and says what it would.
func TestApplyLabelsDryRun(t *testing.T) {
	gh := &fakeGitHub{}
	var out strings.Builder
	if err := applyLabels(t.Context(), logged{gh: gh, out: &out, dry: true}, []Label{{Name: "bug", Color: "d73a4a", Description: "x"}}); err != nil {
		t.Fatal(err)
	}
	if gh.writes != 0 || !strings.Contains(out.String(), "would create label bug") {
		t.Errorf("%d writes; said %q", gh.writes, out.String())
	}
}

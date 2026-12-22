package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/grype"
)

// Commits group by the area their subject starts with, the busiest area first; a subject without
// one is "other".
func TestByArea(t *testing.T) {
	areas, by := byArea([]string{
		"gdm: a slow display's timeout quits Plymouth with the transition",
		"harness: a greeter in front of the live session fails the run",
		"gdm: another",
		"Merge the thing nobody named",
	})
	if strings.Join(areas, ",") != "gdm,harness,other" {
		t.Errorf("areas %v", areas)
	}
	if len(by["gdm"]) != 2 || by["other"][0] != "Merge the thing nobody named" {
		t.Errorf("by %v", by)
	}
}

// The package diff names what was added, removed and updated, each sorted.
func TestDiffPackages(t *testing.T) {
	added, removed, updated := diffPackages(
		map[string]string{"gdm": "51.0-r2", "mesa": "26.2.1-r0", "cantarell": "0.303-r1"},
		map[string]string{"gdm": "51.0-r3", "mesa": "26.2.1-r0", "nss-mdns": "0.15.1-r0"})
	if len(added) != 1 || added[0].Name != "nss-mdns" || len(removed) != 1 || removed[0].Name != "cantarell" ||
		len(updated) != 1 || updated[0] != (pkgChange{"gdm", "51.0-r2", "51.0-r3"}) {
		t.Errorf("added %v removed %v updated %v", added, removed, updated)
	}
}

// packages.txt, a release's asset, holds each package the root installed at its version, and the
// next release's notes read it back so.
func TestPackagesListIsWhatTheNextNotesRead(t *testing.T) {
	dir := t.TempDir()
	installed, list := filepath.Join(dir, "installed"), filepath.Join(dir, "packages.txt")
	writeFile(t, installed, []byte("P:mesa\nV:26.2.1-r0\nA:x86_64\n\nP:gdm\nV:51.0-r3\n"))
	must(t, writePackages(installed, list))
	got, err := readPackages(list)
	if err != nil || len(got) != 2 || got["gdm"] != "51.0-r3" || got["mesa"] != "26.2.1-r0" {
		t.Errorf("read back %v, %v", got, err)
	}
}

// The notes carry each section a release needs: a first release without a package diff, a later
// one with it, and the harness's runs, each saying what failed or was skipped only when something
// was. A release no harness ran says nothing of what was checked.
func TestWriteNotes(t *testing.T) {
	var g grype.Report
	m := grype.Match{}
	m.Vulnerability.ID, m.Vulnerability.Severity = "CVE-2026-1", "High"
	m.Vulnerability.Fix.Versions = []string{"3.5.1-r0"}
	m.Artifact.Name, m.Artifact.Version = "openssl", "3.5.0-r0"
	g.Matches = []grype.Match{m}
	for _, c := range []struct {
		in        notesInput
		want, not []string
	}{
		{notesInput{
			Version: "20261004.1", Date: time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC),
			Commits:  []string{"gdm: x"},
			Packages: map[string]string{"linux": "7.2.8-r0", "gnome-shell": "51.0-r1"},
			Grype:    &g,
			Tests: []testRun{{Name: "test", Passed: 450, Total: 454, Failed: []string{"suspend and resume"}},
				{Name: "lifecycle", Passed: 3, Total: 3}},
			DLURL: "https://dl.example",
		}, []string{"# CONSTRUCT 20261004.1", "kernel 7.2.8-r0", "The first release", "**gdm**",
			"2 packages; `packages.txt` lists them.", "| High | 1 | 0 | 0 |",
			"- **test**: 450 of 454 checks passed; failed: suspend and resume\n", "- **lifecycle**: 3 of 3 checks passed\n",
			"https://dl.example/construct_20261004.1.raw.xz", "gpg --verify SHA256SUMS.gpg"}, nil},
		{notesInput{
			Version: "20261005.1", Prev: "v20261004.1", Commits: []string{"gdm: y"},
			Packages:     map[string]string{"linux": "7.2.9-r0", "gnome-shell": "51.0-r1"},
			PrevPackages: map[string]string{"linux": "7.2.8-r0", "gnome-shell": "51.0-r1"},
		}, []string{"1 changes since v20261004.1", "2 packages: 1 updated, 0 added, 0 removed.", "linux 7.2.8-r0 → 7.2.9-r0"},
			[]string{"`packages.txt` lists them", "## Security", "## Checked"}},
	} {
		var b strings.Builder
		writeNotes(&b, c.in)
		s := b.String()
		for _, want := range c.want {
			if !strings.Contains(s, want) {
				t.Errorf("no %q in:\n%s", want, s)
			}
		}
		for _, not := range c.not {
			if strings.Contains(s, not) {
				t.Errorf("%q in:\n%s", not, s)
			}
		}
	}
}

// The notes count what Grype found as the scan report counts it: a vulnerability a rule of
// build/grype.yaml keeps has a fix, and is not one nobody has fixed yet.
func TestNotesCountAsTheScanReport(t *testing.T) {
	var g grype.Report
	if err := json.Unmarshal([]byte(`{
		"matches": [{"vulnerability": {"id": "CVE-1", "severity": "High", "fix": {"versions": ["2.0"]}}, "artifact": {"name": "mesa", "version": "1.0"}}],
		"ignoredMatches": [
			{"vulnerability": {"id": "CVE-2", "severity": "High"}, "artifact": {"name": "glibc", "version": "2.44"}},
			{"vulnerability": {"id": "CVE-3", "severity": "High", "fix": {"versions": ["3.55.0-r3"]}}, "artifact": {"name": "task", "version": "3.55.0-r0"},
			 "appliedIgnoreRules": [{"vulnerability": "CVE-3", "reason": "the binary carries the fix"}]}
		]}`), &g); err != nil {
		t.Fatal(err)
	}
	var notes, report strings.Builder
	writeNotes(&notes, notesInput{Version: "20261004.1", Packages: map[string]string{}, Grype: &g})
	writeScanReport(&report, g, nil)
	// The table of counts: its header, and a row a severity.
	counts := func(md string) []string {
		var rows []string
		for _, l := range strings.Split(md, "\n") {
			first, _, _ := strings.Cut(strings.TrimPrefix(l, "| "), " |")
			if first == "severity" || slices.Contains(severities, first) {
				rows = append(rows, l)
			}
		}
		return rows
	}
	if n, r := counts(notes.String()), counts(report.String()); !slices.Equal(n, r) {
		t.Errorf("the notes count\n%s\nthe scan report\n%s", strings.Join(n, "\n"), strings.Join(r, "\n"))
	}
}

// The notes say what the harness checked as it wrote it down: a check whose name holds ": " (the
// lifecycle's "refuse a stick: <case>") by its whole name, a detail of many lines as one check's
// whatever its lines start with, and a check that could not run as neither a pass nor silence.
func TestReleaseNotesReadTheHarness(t *testing.T) {
	t.Chdir(t.TempDir())
	tGit(t, ".", "init", "-q")
	tGit(t, ".", "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-q", "--allow-empty", "-m", "image: a change")
	r := &report{dir: filepath.Join(out, "lifecycle")}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.add("boot", true, "first line\nPASS not a check")
	r.add("refuse a stick: unsigned SHA256SUMS", false, "updated: v2")
	r.skip("the TPM's PIN", "no TPM")
	_ = r.write(nil)
	if err := os.WriteFile("packages.txt", []byte("linux 7.2.8-r0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := releaseNotes([]string{"-version", "20261004.1", "-packages", "packages.txt", "-o", "notes.md"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("notes.md")
	if err != nil {
		t.Fatal(err)
	}
	const want = "- **lifecycle**: 1 of 2 checks passed; failed: refuse a stick: unsigned SHA256SUMS; skipped: the TPM's PIN\n"
	if _, checked, _ := strings.Cut(string(b), "## Checked\n"); !strings.Contains(checked, want) {
		t.Errorf("the notes say\n%s\nwant %q", checked, want)
	}
}

// release-notes needs the version and the packages; it reads the previous release's packages and
// Grype's report when they are there, and fails on one it cannot read rather than leave its part
// out of the notes.
func TestReleaseNotesReadWhatTheyAreGiven(t *testing.T) {
	t.Chdir(t.TempDir())
	tGit(t, ".", "init", "-q")
	tGit(t, ".", "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-q", "--allow-empty", "-m", "image: a change")
	writeFile(t, "packages.txt", []byte("linux 7.2.9-r0\n"))
	writeFile(t, "prev.txt", []byte("linux 7.2.8-r0\n"))
	writeFile(t, filepath.Join(out, "scan", "grype.json"), []byte(`{"matches": []}`))
	notes := func(args ...string) (string, error) {
		_ = os.Remove("notes.md")
		if err := releaseNotes(append([]string{"-o", "notes.md"}, args...)); err != nil {
			return "", err
		}
		b, err := os.ReadFile("notes.md")
		return string(b), err
	}
	s, err := notes("-version", "20261005.1", "-packages", "packages.txt", "-prev-packages", "prev.txt")
	if err != nil || !strings.Contains(s, "1 packages: 1 updated") || !strings.Contains(s, "## Security") {
		t.Errorf("notes with the previous packages and Grype's report: %v\n%s", err, s)
	}
	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"-version", "20261005.1"}, "required"},
		{[]string{"-packages", "packages.txt"}, "required"},
		{[]string{"-version", "20261005.1", "-packages", "packages.txt", "-prev-packages", "gone.txt"}, "no such file"},
	} {
		if _, err := notes(c.args...); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("release-notes %q: %v, want %q", c.args, err, c.says)
		}
	}
	writeFile(t, filepath.Join(out, "scan", "grype.json"), []byte(`{"matches": [`))
	if _, err := notes("-version", "20261005.1", "-packages", "packages.txt"); err == nil || !strings.Contains(err.Error(), "grype.json") {
		t.Errorf("a Grype report that does not read: %v", err)
	}
}

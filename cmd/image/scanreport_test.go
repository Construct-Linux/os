package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/grype"
)

// The counts split what a version fixes from what nobody has and from what a rule of
// build/grype.yaml keeps, with the rule's reason; each row of the first two says whose package it
// is: a recipe's is updated, a Wolfi package's is fixed by rebuilding the root.
func TestScanReport(t *testing.T) {
	var g grype.Report
	if err := json.Unmarshal([]byte(`{
		"matches": [{"vulnerability": {"id": "CVE-1", "severity": "High", "fix": {"versions": ["2.0"]}}, "artifact": {"name": "mesa", "version": "1.0"}}],
		"ignoredMatches": [
			{"vulnerability": {"id": "CVE-2", "severity": "Medium", "epss": [{"epss": 0.01}]}, "artifact": {"name": "glibc-2.44", "version": "2.44"}},
			{"vulnerability": {"id": "CVE-3", "severity": "Medium", "epss": [{"epss": 0.5}]}, "artifact": {"name": "glibc-2.44", "version": "2.44"}},
			{"vulnerability": {"id": "CVE-4", "severity": "Weird"}, "artifact": {"name": "x", "version": "1"}},
			{"vulnerability": {"id": "GHSA-5", "severity": "High", "fix": {"versions": ["9.0.21"]}}, "artifact": {"name": "Pkcs", "version": "9.0.5"},
			 "appliedIgnoreRules": [{"vulnerability": "GHSA-5", "reason": "only its vendor rebuilds it"}]}
		]}`), &g); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	writeScanReport(&b, g, map[string]bool{"mesa": true})
	md := b.String()
	for _, want := range []string{
		"| High | 1 | 0 | 1 |", "| Medium | 0 | 2 | 0 |", "| Unknown | 0 | 1 | 0 |",
		"| CVE-1 | mesa | 1.0 | 2.0 | recipes/ |",
		"| CVE-2 | glibc-2.44 | 2.44 |  | Wolfi | 1.00% |",
		"## Kept by a rule in build/grype.yaml: High", "| GHSA-5 | Pkcs | 9.0.5 | 9.0.21 | only its vendor rebuilds it |",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q in\n%s", want, md)
		}
	}
	// The likeliest to be exploited first.
	if strings.Index(md, "CVE-3") > strings.Index(md, "CVE-2") {
		t.Errorf("CVE-3 (EPSS 50%%) should come before CVE-2 (1%%)")
	}
}

// task scan's output names what fails it, and only that: the release that fails is read in the
// builder's log, where the report is not.
func TestScanSummaryNamesWhatFailsTheScan(t *testing.T) {
	var g grype.Report
	if err := json.Unmarshal([]byte(`{
		"matches": [
			{"vulnerability": {"id": "CVE-1", "severity": "High", "fix": {"versions": ["2.0"]}}, "artifact": {"name": "mesa", "version": "1.0"}},
			{"vulnerability": {"id": "CVE-6", "severity": "Critical", "fix": {"versions": ["3.1"]}}, "artifact": {"name": "curl", "version": "3.0"}},
			{"vulnerability": {"id": "CVE-7", "severity": "Medium", "fix": {"versions": ["5.1"]}}, "artifact": {"name": "zlib", "version": "5.0"}}],
		"ignoredMatches": [{"vulnerability": {"id": "CVE-2", "severity": "High"}, "artifact": {"name": "glibc-2.44", "version": "2.44"}}]}`), &g); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	writeScanReport(&b, g, map[string]bool{"mesa": true})
	got := scanSummary(b.String())
	for _, want := range []string{"| High | 1 | 1 | 0 |", "| CVE-1 | mesa | 1.0 | 2.0 | recipes/ |", "| CVE-6 | curl | 3.0 | 3.1 | Wolfi |"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	for _, not := range []string{"CVE-7", "CVE-2"} {
		if strings.Contains(got, not) {
			t.Errorf("%s fails no scan, and is in\n%s", not, got)
		}
	}
}

// Whose a vulnerable package is, the locks say: what they pin from packages/ is recipes/', a
// subpackage melange names from a range or a variable too (mesa's drivers, the shell's
// extensions), and is fixed by updating its recipe; a data list's name is no package, and what
// the locks pin from Wolfi is Wolfi's.
func TestScanReportTakesRecipesPackagesFromTheLocks(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"recipes/mesa.yaml": "package:\n  name: mesa\n  version: 26.3.0\n  epoch: 1\n\ndata:\n  - name: libs\n    items:\n      libgallium: libgallium\n\nsubpackages:\n  - range: libs\n    name: mesa-${{range.key}}\n",
		"image/apko.lock.yaml": "include: image/apko.yaml\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n    - mesa-libgallium=26.3.0-r1 # mesa\n" +
			"    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - libs=1-r0\n    - zlib=1.3.1-r0\n",
		"image/initrd/apko.lock.yaml": "include: image/initrd/apko.yaml\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n" +
			"    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n",
		"build/tools/apko.lock.yaml": "include: build/tools/apko.yaml\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n" +
			"    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n",
		"_output/scan/grype.json": `{"matches": [
			{"vulnerability": {"id": "CVE-1", "severity": "High", "fix": {"versions": ["26.3.1"]}}, "artifact": {"name": "mesa-libgallium", "version": "26.3.0-r1"}},
			{"vulnerability": {"id": "CVE-2", "severity": "High", "fix": {"versions": ["2-r0"]}}, "artifact": {"name": "libs", "version": "1-r0"}},
			{"vulnerability": {"id": "CVE-3", "severity": "High", "fix": {"versions": ["1.3.2-r0"]}}, "artifact": {"name": "zlib", "version": "1.3.1-r0"}}]}`,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	if err := scanReport(nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(out, "scan", "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| CVE-1 | mesa-libgallium | 26.3.0-r1 | 26.3.1 | recipes/ |",
		"| CVE-2 | libs | 1-r0 | 2-r0 | Wolfi |",
		"| CVE-3 | zlib | 1.3.1-r0 | 1.3.2-r0 | Wolfi |",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q in\n%s", want, b)
		}
	}
	// A report it cannot write fails the scan, rather than leave the last one's to be read.
	report := filepath.Join(out, "scan", "report.md")
	if err := os.Remove(report); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(report, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := scanReport(nil); err == nil {
		t.Error("a report.md it could not write passed")
	}
}

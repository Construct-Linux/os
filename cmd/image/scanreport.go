package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/Construct-Linux/os/internal/grype"
	"github.com/Construct-Linux/os/internal/lock"
)

// severities in the order a report lists them.
var severities = []string{"Critical", "High", "Medium", "Low", "Negligible", "Unknown"}

// scanReport writes what task scan's Grype found as Markdown, by severity: the vulnerabilities a
// version already fixes - Critical and High fail the scan (build/grype.yaml) - and those nobody
// has fixed yet, which Grype keeps under ignoredMatches. Each says whether the package is Wolfi's,
// fixed by rebuilding the root, or one of recipes/, fixed by updating its recipe.
func scanReport(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("scan-report takes no arguments")
	}
	// Where task scan leaves Grype's JSON, and the Markdown beside it.
	in := filepath.Join(out, "scan", "grype.json")
	to := filepath.Join(out, "scan", "report.md")
	b, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	var g grype.Report
	if err := json.Unmarshal(b, &g); err != nil {
		return fmt.Errorf("%s: %w", in, err)
	}
	ours, err := lock.RecipePackages(".")
	if err != nil {
		return err
	}
	var md strings.Builder
	writeScanReport(&md, g, ours)
	if err := os.WriteFile(to, []byte(md.String()), 0o644); err != nil {
		return err
	}
	fmt.Print(scanSummary(md.String()))
	fmt.Printf("\nThe whole report: %s\n", to)
	return nil
}

// scanSummary is what task scan's output shows of the report: the counts, and the rows that fail
// the scan, which name what to rebuild or update. The builder's log is where a failed release is
// read, and the report itself stays on the builder's disk.
func scanSummary(md string) string {
	parts := strings.Split(md, "\n## ")
	summary := parts[0]
	for _, p := range parts[1:] {
		if strings.HasPrefix(p, "A version fixes it: Critical\n") || strings.HasPrefix(p, "A version fixes it: High\n") {
			summary += "\n## " + p
		}
	}
	return summary
}

func writeScanReport(w io.Writer, g grype.Report, ours map[string]bool) {
	fmt.Fprintln(w, "# Vulnerabilities in the image")
	fmt.Fprintln(w)
	v := g.Verdicts()
	writeCounts(w, v)
	fixed, unfixedBy, keptBy := bySeverity(v.Fixed), bySeverity(v.Unfixed), bySeverity(v.Kept)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "A Critical or High that a version fixes fails `task scan`: a Wolfi package's by rebuilding the root, a recipe's by updating it.")
	for _, part := range []struct {
		title string
		by    map[string][]grype.Match
		why   bool
	}{{"A version fixes it", fixed, false}, {"Nobody has fixed it yet", unfixedBy, false}, {"Kept by a rule in build/grype.yaml", keptBy, true}} {
		for _, s := range severities {
			if len(part.by[s]) == 0 {
				continue
			}
			fmt.Fprintf(w, "\n## %s: %s\n\n", part.title, s)
			if part.why {
				fmt.Fprintln(w, "| vulnerability | package | installed | fixed in | why it is kept |")
				fmt.Fprintln(w, "|---|---|---|---|---|")
			} else {
				fmt.Fprintln(w, "| vulnerability | package | installed | fixed in | from | EPSS |")
				fmt.Fprintln(w, "|---|---|---|---|---|---:|")
			}
			for _, m := range part.by[s] {
				fixedIn := strings.Join(m.Vulnerability.Fix.Versions, ", ")
				if part.why {
					fmt.Fprintf(w, "| %s | %s | %s | %s | %s |\n", m.Vulnerability.ID, m.Artifact.Name, m.Artifact.Version, fixedIn, m.Kept())
					continue
				}
				from := "Wolfi"
				if ours[m.Artifact.Name] {
					from = "recipes/"
				}
				fmt.Fprintf(w, "| %s | %s | %s | %s | %s | %s |\n", m.Vulnerability.ID, m.Artifact.Name, m.Artifact.Version, fixedIn, from, m.EPSSPercent())
			}
		}
	}
}

// writeCounts is the table of how many of each severity a version fixes, nobody has fixed yet,
// and a rule of build/grype.yaml keeps - a fix exists, in a library a third party's binary embeds,
// and the rule says why: the scan report's and the release notes' alike.
func writeCounts(w io.Writer, v grype.Verdicts) {
	fixed, unfixed, kept := bySeverity(v.Fixed), bySeverity(v.Unfixed), bySeverity(v.Kept)
	fmt.Fprintln(w, "| severity | a version fixes it | nobody has yet | kept by build/grype.yaml |")
	fmt.Fprintln(w, "|---|---:|---:|---:|")
	for _, s := range severities {
		fmt.Fprintf(w, "| %s | %d | %d | %d |\n", s, len(fixed[s]), len(unfixed[s]), len(kept[s]))
	}
}

// bySeverity groups matches by Grype's severity, each group by the likeliest to be exploited
// first (EPSS), then by name.
func bySeverity(ms []grype.Match) map[string][]grype.Match {
	by := map[string][]grype.Match{}
	for _, m := range ms {
		s := m.Vulnerability.Severity
		if !slices.Contains(severities, s) {
			s = "Unknown"
		}
		by[s] = append(by[s], m)
	}
	for _, list := range by {
		sort.SliceStable(list, func(i, j int) bool {
			if a, b := list[i].EPSS(), list[j].EPSS(); a != b {
				return a > b
			}
			return list[i].Artifact.Name+list[i].Vulnerability.ID < list[j].Artifact.Name+list[j].Vulnerability.ID
		})
	}
	return by
}

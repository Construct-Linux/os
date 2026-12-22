package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Construct-Linux/os/internal/github"
)

// finding is something worth an issue: a security fix, a big upstream change, or a newer version
// of something the repository pins. What a release picks up by itself - Wolfi's rebuilds, its
// packages' point releases - is never one.
type finding struct {
	// key names the finding across runs: the issue carries it as a hidden marker, so a later run
	// finds the issue again. Its first part is the check's: security:openssl, kernel.
	key    string
	title  string
	labels []string
	body   string // without the marker
}

// marker is key as an issue carries it, escaped: a key is a check's and a name it was given (an
// SBOM's package, a harness check's), which can hold a space or "-->", and a key the marker could
// not read back opened an issue every run.
func marker(key string) string { return "<!-- watch:" + url.PathEscape(key) + " -->" }

var markerRE = regexp.MustCompile(`<!-- watch:(\S+) -->`)

// markerKey is the key of the marker in body. A marker written before keys were escaped holds the
// key as it is, which unescaping leaves alone: no name it was written for holds a %.
func markerKey(body string) (string, bool) {
	m := markerRE.FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	if key, err := url.PathUnescape(m[1]); err == nil {
		return key, true
	}
	return m[1], true
}

// check is one source of findings: every key it finds starts with scope, and an open issue in its
// scope it no longer finds was resolved, which gone says.
type check struct {
	scope string
	gone  string
	find  func(context.Context) ([]finding, error)
}

func (c check) owns(key string) bool {
	return key == c.scope || strings.HasPrefix(key, c.scope+":")
}

// reconcile runs each check and brings the repository's issues to what they found: an issue
// opened for each new finding, the open one updated for each known one, and the open issues of a
// check that no longer finds them closed. A check that fails touches none of its issues; the
// others go on, and the error is answered at the end. A finding a person closed as not planned
// is not opened again.
func reconcile(ctx context.Context, gh GitHub, checks []check, out io.Writer) error {
	issues, err := gh.Issues(ctx)
	if err != nil {
		return err
	}
	open, closed := byKey(issues)
	var errs []error
	for _, c := range checks {
		found, err := c.find(ctx)
		if err != nil {
			fmt.Fprintf(out, "%s: %v: its issues are left as they are\n", c.scope, err)
			errs = append(errs, fmt.Errorf("%s: %w", c.scope, err))
			continue
		}
		fmt.Fprintf(out, "%s: %d finding(s)\n", c.scope, len(found))
		seen := map[string]bool{}
		for _, f := range found {
			seen[f.key] = true
			if err := file(ctx, gh, f, open, closed, out); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", f.key, err))
			}
		}
		for key, i := range open {
			if !c.owns(key) || seen[key] {
				continue
			}
			if err := gh.CloseIssue(ctx, i.Number, c.gone); err != nil {
				errs = append(errs, fmt.Errorf("%s: closing #%d: %w", key, i.Number, err))
			}
		}
	}
	return errors.Join(errs...)
}

// byKey is the issues watch filed, by the key of their marker: the open one of each key, and the
// newest closed one.
func byKey(issues []Issue) (open, closed map[string]Issue) {
	open, closed = map[string]Issue{}, map[string]Issue{}
	for _, i := range issues {
		key, ok := markerKey(i.Body)
		if !ok {
			continue
		}
		if i.Open {
			// Two open issues of one key are a person's doing; the older is the one kept current.
			if cur, ok := open[key]; !ok || i.Number < cur.Number { //nomutant:conditionals-boundary an issue number is one issue's: no two are equal
				open[key] = i
			}
		} else if cur, ok := closed[key]; !ok || i.Number > cur.Number { //nomutant:conditionals-boundary an issue number is one issue's: no two are equal
			closed[key] = i
		}
	}
	return open, closed
}

// file opens f's issue, or updates the open one when it says something else.
func file(ctx context.Context, gh GitHub, f finding, open, closed map[string]Issue, out io.Writer) error {
	body := marked(f.body, f.key)
	if i, ok := open[f.key]; ok {
		// The labels a person added stay; a severity the finding no longer has goes, or a High
		// that became Critical would carry both.
		labels := slices.DeleteFunc(slices.Clone(i.Labels), func(l string) bool {
			return strings.HasPrefix(l, "severity:") && !slices.Contains(f.labels, l)
		})
		for _, l := range f.labels {
			if !slices.Contains(labels, l) {
				labels = append(labels, l)
			}
		}
		if i.Title == f.title && i.Body == body && slices.Equal(labels, i.Labels) {
			fmt.Fprintf(out, "  #%d %s: as it is\n", i.Number, f.title)
			return nil
		}
		return gh.UpdateIssue(ctx, i.Number, f.title, body, labels)
	}
	return create(ctx, gh, closed, f.key, f.title, f.body, f.labels, out)
}

func marked(body, key string) string {
	return strings.TrimRight(body, "\n") + "\n\n" + marker(key) + "\n"
}

// create opens key's issue, for watch run's findings and the harness's checks alike, unless a
// person closed its last one as not planned: a wontfix or a known flake stays quiet until a
// person reopens it.
func create(ctx context.Context, gh GitHub, closed map[string]Issue, key, title, body string, labels []string, out io.Writer) error {
	if i, ok := closed[key]; ok && i.NotPlanned {
		fmt.Fprintf(out, "  #%d %s: closed as not planned, not opened again\n", i.Number, title)
		return nil
	}
	_, err := gh.CreateIssue(ctx, title, marked(body, key), labels)
	return err
}

func runCmd(ctx context.Context, args []string, out io.Writer) error {
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	grypeJSON := fl.String("grype", "", "Grype's JSON report of the latest release's SBOM; without it security issues are left as they are")
	release := fl.String("release", "", "the release the Grype report is of, which the issues name")
	dry := fl.Bool("dry-run", false, "print the findings and what would be done, change nothing")
	if err := fl.Parse(args); err != nil {
		return err
	}
	// Run from the repository's root, as task watch and the workflow do.
	const recipes = "recipes"
	pinned, err := readEnv("build/versions.env")
	if err != nil {
		return err
	}
	host, err := readEnv("build/host.env")
	if err != nil {
		return err
	}
	maps.Copy(pinned, host)
	gh, err := repository(*dry, out)
	if err != nil {
		return err
	}
	src := sources{client: &http.Client{Timeout: time.Minute}, gh: github.New(os.Getenv("GITHUB_TOKEN")), kernel: kernelReleases, gnome: gnomeShellCache,
		goDL: goReleases, gitlab: gitlabAPI}
	checks := []check{
		src.kernelCheck(pinned["KERNEL_VERSION"]),
		src.gnomeCheck(recipes),
		src.microcodeCheck(pinned["INTEL_MICROCODE_VERSION"]),
		src.pinsCheck(pinned),
		src.forksCheck(recipes),
	}
	if *grypeJSON != "" {
		checks = append([]check{securityCheck(*grypeJSON, *release, ".")}, checks...)
	} else {
		fmt.Fprintln(out, "security: no Grype report given: its issues are left as they are")
	}
	return reconcile(ctx, gh, checks, out)
}

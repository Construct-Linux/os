package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/harness"
)

// found is a check of scope that finds fs.
func found(scope string, fs ...finding) check {
	return check{scope: scope, gone: scope + " resolved", find: func(context.Context) ([]finding, error) { return fs, nil }}
}

var openssl = finding{key: "security:openssl", title: "security: openssl 3.5.0 - 1 fixable (High)",
	labels: []string{"security", "severity:high", "area:packages"}, body: "one High"}

// A finding with no issue opens one, carrying its marker; the next run finds it by the marker and
// leaves it as it is, whatever else the repository holds.
func TestReconcileOpensOnceAndDedupesByMarker(t *testing.T) {
	gh := &fakeGitHub{issues: []Issue{
		{Number: 1, Title: "a person's bug", Body: "it crashes", Open: true},
		{Number: 2, Title: "openssl is old", Body: "no marker here: a person's issue about openssl", Open: true},
	}}
	for range 2 {
		if err := reconcile(t.Context(), gh, []check{found("security", openssl)}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if len(gh.issues) != 3 || gh.writes != 1 {
		t.Fatalf("%d issues after %d writes, want 3 after 1", len(gh.issues), gh.writes)
	}
	i := gh.issues[2]
	if !strings.Contains(i.Body, "<!-- watch:security:openssl -->") || i.Title != openssl.title || strings.Join(i.Labels, ",") != "security,severity:high,area:packages" {
		t.Errorf("opened %+v", i)
	}
}

// A key with the characters of a Go module's or an npm package's name, or an SBOM's name with
// spaces, is found again by its marker: one issue, however many runs.
func TestReconcileMarkerKeys(t *testing.T) {
	for _, key := range []string{"security:golang.org/x/net", "security:@scope/pkg", "security:Visual Studio Code", "security:a-->b"} {
		gh := &fakeGitHub{}
		f := finding{key: key, title: "security: " + key, labels: []string{"security"}, body: "one High"}
		for range 2 {
			if err := reconcile(t.Context(), gh, []check{found("security", f)}, io.Discard); err != nil {
				t.Fatal(err)
			}
		}
		if len(gh.issues) != 1 || gh.writes != 1 {
			t.Errorf("%s: %d issues after %d writes, want 1 after 1", key, len(gh.issues), gh.writes)
		}
	}
}

// The markers issues already carry, as earlier runs wrote them, still name their keys: a security
// key as it was, a harness check's name escaped.
func TestMarkersFiledBefore(t *testing.T) {
	gh := &fakeGitHub{issues: []Issue{
		{Number: 1, Open: true, Body: "one High\n\n<!-- watch:security:golang.org/x/net -->\n"},
		{Number: 2, Open: true, Body: "failed\n\n<!-- watch:harness:test:lifecycle:the%20key%27s%20touch%20is%20sudo%27s%20password -->\n"},
	}}
	f := finding{key: "security:golang.org/x/net", title: "security: golang.org/x/net", body: "one High"}
	if err := reconcile(t.Context(), gh, []check{found("security", f)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	run := lifecycleRun("end\n", harness.Check{Name: sudoKey, Status: harness.Fail, Detail: "rc=1"})
	if err := fileHarness(t.Context(), gh, []harnessRun{run}, onBuilder("4444ddd"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(gh.issues) != 2 || !gh.issues[0].Open || len(gh.comments[2]) != 1 {
		t.Errorf("issues %+v, comments on #2 %q", gh.issues, gh.comments[2])
	}
}

// A finding that changed updates its open issue, keeping the labels a person added; one whose
// body alone changed is updated too.
func TestReconcileUpdates(t *testing.T) {
	glibc := finding{key: "security:glibc", title: "security: glibc 2.44 - 1 fixable (High)", labels: []string{"security"}, body: "two High"}
	gh := &fakeGitHub{issues: []Issue{
		{Number: 7, Title: "old title", Open: true, Body: "old\n\n<!-- watch:security:openssl -->\n", Labels: []string{"security", "agent-ready"}},
		{Number: 8, Title: glibc.title, Open: true, Body: "one High\n\n<!-- watch:security:glibc -->\n", Labels: glibc.labels},
	}}
	if err := reconcile(t.Context(), gh, []check{found("security", openssl, glibc)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	i := gh.issues[0]
	if len(gh.issues) != 2 || i.Title != openssl.title || !strings.HasPrefix(i.Body, "one High") {
		t.Fatalf("not updated: %+v", gh.issues)
	}
	if got := strings.Join(i.Labels, ","); got != "security,agent-ready,severity:high,area:packages" {
		t.Errorf("labels %s", got)
	}
	if b := gh.issues[1].Body; !strings.HasPrefix(b, "two High") {
		t.Errorf("the body alone changed, and the issue says %q", b)
	}
}

// Of two open issues of one key the older is kept current, and of a key's closed issues the
// newest says whether a person closed it as not planned.
func TestReconcileTwoIssuesOfOneKey(t *testing.T) {
	kernel := finding{key: "kernel", title: "update: kernel 7.2 -> 7.3", body: "newer"}
	microcode := finding{key: "microcode", title: "security: Intel microcode", body: "newer"}
	gh := &fakeGitHub{issues: []Issue{
		{Number: 3, Open: true, Body: "old\n\n<!-- watch:security:openssl -->\n"},
		{Number: 5, Open: true, Body: "old\n\n<!-- watch:security:openssl -->\n"},
		{Number: 1, Body: "<!-- watch:kernel -->"},
		{Number: 2, Body: "<!-- watch:kernel -->", NotPlanned: true},
		{Number: 4, Body: "<!-- watch:microcode -->", NotPlanned: true},
		{Number: 6, Body: "<!-- watch:microcode -->"},
	}}
	checks := []check{found("security", openssl), found("kernel", kernel), found("microcode", microcode)}
	if err := reconcile(t.Context(), gh, checks, io.Discard); err != nil {
		t.Fatal(err)
	}
	if gh.issue(3).Title != openssl.title || gh.issue(5).Title != "" {
		t.Errorf("updated %+v and %+v, want #3 alone", *gh.issue(3), *gh.issue(5))
	}
	var opened []string
	for _, i := range gh.issues[6:] {
		opened = append(opened, i.Title)
	}
	if len(opened) != 1 || opened[0] != microcode.title {
		t.Errorf("opened %q, want the microcode's alone: its newest close was no person's not planned", opened)
	}
}

// A finding whose severity changed takes the new one's label and drops the old one's.
func TestReconcileSeverityChanges(t *testing.T) {
	gh := &fakeGitHub{issues: []Issue{{Number: 7, Title: openssl.title, Open: true,
		Body: "one High\n\n<!-- watch:security:openssl -->\n", Labels: []string{"security", "severity:high", "area:packages", "agent-ready"}}}}
	critical := openssl
	critical.labels = []string{"security", "severity:critical", "area:packages"}
	if err := reconcile(t.Context(), gh, []check{found("security", critical)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(gh.issues[0].Labels, ","); got != "security,area:packages,agent-ready,severity:critical" {
		t.Errorf("labels %s", got)
	}
}

// An open issue whose finding is gone is closed with its check's reason; another check's issues,
// and those of a check that failed, are left alone.
func TestReconcileClosesWhatIsResolved(t *testing.T) {
	gh := &fakeGitHub{issues: []Issue{
		{Number: 1, Body: "<!-- watch:security:openssl -->", Open: true},
		{Number: 2, Body: "<!-- watch:security:glibc -->", Open: true},
		{Number: 3, Body: "<!-- watch:kernel -->", Open: true},
		{Number: 4, Body: "<!-- watch:gnome -->", Open: true},
	}}
	failing := check{scope: "kernel", find: func(context.Context) ([]finding, error) { return nil, errors.New("kernel.org is down") }}
	err := reconcile(t.Context(), gh, []check{found("security", openssl), failing}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "kernel.org is down") {
		t.Errorf("the failed check's error: %v", err)
	}
	for n, open := range map[int]bool{1: true, 2: false, 3: true, 4: true} {
		if gh.issue(n).Open != open {
			t.Errorf("#%d open = %v, want %v", n, gh.issue(n).Open, open)
		}
	}
	if c := gh.comments[2]; len(c) != 1 || c[0] != "security resolved" {
		t.Errorf("#2's comments: %q", c)
	}
}

// A finding a person closed as not planned stays closed; one watch closed as resolved that comes
// back opens a new issue.
func TestReconcileAfterClose(t *testing.T) {
	gh := &fakeGitHub{issues: []Issue{
		{Number: 1, Body: "<!-- watch:security:openssl -->", NotPlanned: true},
		{Number: 2, Body: "<!-- watch:kernel -->"},
	}}
	kernel := finding{key: "kernel", title: "update: kernel 7.2 -> 7.3", labels: []string{"update", "area:kernel"}, body: "newer"}
	if err := reconcile(t.Context(), gh, []check{found("security", openssl), found("kernel", kernel)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(gh.issues) != 3 || gh.issues[2].Title != kernel.title || !gh.issues[2].Open {
		t.Errorf("issues %+v", gh.issues)
	}
}

// A dry run says what it would do and writes nothing.
func TestReconcileDryRun(t *testing.T) {
	gh := &fakeGitHub{issues: []Issue{{Number: 1, Body: "<!-- watch:security:glibc -->", Open: true}}}
	var out strings.Builder
	if err := reconcile(t.Context(), logged{gh: gh, out: &out, dry: true}, []check{found("security", openssl)}, &out); err != nil {
		t.Fatal(err)
	}
	if gh.writes != 0 {
		t.Errorf("%d writes", gh.writes)
	}
	for _, want := range []string{`would open "security: openssl`, "would close #1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}

// A run writes to the repository only when the environment names it and its token; a dry run
// needs neither.
func TestRepositoryFromEnv(t *testing.T) {
	for _, c := range []struct {
		repo, token string
		ok          bool
	}{{"o/r", "tok", true}, {"o/r", "", false}, {"", "tok", false}} {
		t.Setenv("GITHUB_REPOSITORY", c.repo)
		t.Setenv("GITHUB_TOKEN", c.token)
		if _, err := repository(false, io.Discard); (err == nil) != c.ok {
			t.Errorf("GITHUB_REPOSITORY=%q GITHUB_TOKEN=%q: %v", c.repo, c.token, err)
		}
		if _, err := repository(true, io.Discard); err != nil {
			t.Errorf("a dry run, GITHUB_REPOSITORY=%q GITHUB_TOKEN=%q: %v", c.repo, c.token, err)
		}
	}
}

// watch run reads the pins from the checkout's build/ and, given Grype's report, files its
// findings first; without one it leaves the security issues as they are. The context is cancelled
// so that no upstream is asked: each of those checks fails, and leaves its issues.
func TestRunCmd(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("GITHUB_TOKEN", "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runCmd(ctx, []string{"-dry-run"}, io.Discard); err == nil {
		t.Error("no build/versions.env was no error")
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("build/versions.env", "KERNEL_VERSION=7.2.8\n")
	if err := runCmd(ctx, []string{"-dry-run"}, io.Discard); err == nil {
		t.Error("no build/host.env was no error")
	}
	write("build/host.env", "GO_VERSION=1.27.3\n")
	if err := runCmd(ctx, nil, io.Discard); err == nil {
		t.Error("a run with no repository to write was no error")
	}
	if err := runCmd(ctx, []string{"-no-such-flag"}, io.Discard); err == nil {
		t.Error("an unknown flag was no error")
	}
	for _, root := range []string{"image", "image/initrd", "build/tools"} {
		write(root+"/apko.lock.yaml", "contents:\n  packages:\n    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n")
	}
	write("grype.json", `{"matches": [{"vulnerability": {"id": "CVE-2", "severity": "High", "fix": {"versions": ["1.3.2-r0"]}}, "artifact": {"name": "zlib", "version": "1.3.1-r0"}}]}`)
	for _, c := range []struct {
		args     []string
		want     string
		security bool
	}{
		{[]string{"-dry-run", "-grype", "grype.json", "-release", "v20261220.1"}, `would open "security: zlib 1.3.1-r0 - 1 fixable (High)"`, true},
		{[]string{"-dry-run"}, "security: no Grype report given", false},
	} {
		var out strings.Builder
		err := runCmd(ctx, c.args, &out)
		if err == nil || !strings.Contains(err.Error(), "kernel") {
			t.Errorf("%q: the kernel's check, its upstream not asked: %v", c.args, err)
		}
		said := out.String()
		if !strings.Contains(said, c.want) || strings.Contains(said, "v20261220.1's SBOM") != c.security {
			t.Errorf("%q said:\n%s", c.args, said)
		}
		if err != nil && strings.Contains(err.Error(), "security") {
			t.Errorf("%q: %v", c.args, err)
		}
	}
}

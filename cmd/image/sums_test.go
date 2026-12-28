package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// upstream serves each path's own name, so that a digest says which file was fetched; a path with
// "gone" in it is not there.
func upstream(t *testing.T) (url string, sum func(path string) string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "gone") {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func(path string) string {
		h := sha256.Sum256([]byte(path))
		return hex.EncodeToString(h[:])
	}
}

// A recipe's new version takes its series, epoch 0 and the digest of each fetch the version is in;
// a fetch it is not in, and a series that is not the version's, stay. A second run changes nothing.
func TestSumsFollowARecipesVersion(t *testing.T) {
	url, sum := upstream(t)
	recipe := func(version, epoch, series, digest string) string {
		return "# why\npackage:\n  name: foo\n  version: " + version + "\n  epoch: " + epoch + "\n\npipeline:\n  - uses: fetch\n    with:\n" +
			"      uri: " + url + "/${{vars.series}}/foo-${{package.version}}.tar.xz\n      expected-sha256: " + digest + "\n\n" +
			"  - uses: fetch\n    with:\n      uri: " + url + "/data.tar.xz\n      expected-sha256: " + strings.Repeat("d", 64) + "\n\nvars:\n  series: \"" + series + "\"\n"
	}
	old := strings.Repeat("a", 64)
	for _, c := range []struct{ was, series, now, wantSeries, path string }{
		{"3.8.1", "3.8", "3.8.2", "3.8", "/3.8/foo-3.8.2.tar.xz"},
		{"3.8.1", "3.8", "3.10.0", "3.10", "/3.10/foo-3.10.0.tar.xz"},
		{"51.2", "51", "52.0", "52", "/52/foo-52.0.tar.xz"},
		{"51.2", "5", "52.0", "5", "/5/foo-52.0.tar.xz"},
	} {
		was, now := recipe(c.was, "3", c.series, old), recipe(c.now, "3", c.series, old)
		want := recipe(c.now, "0", c.wantSeries, sum(c.path))
		for run, text := range []string{now, want} {
			if got, err := recipeSums(t.Context(), was, text); err != nil || got != want {
				t.Errorf("%s to %s, run %d: %v\n%s\nwant:\n%s", c.was, c.now, run+1, err, got, want)
			}
		}
	}
	for name, now := range map[string]string{
		"a version upstream does not serve": recipe("gone", "3", "3.8", old),
		"a digest that is another's too":    recipe("3.8.2", "3", "3.8", strings.Repeat("d", 64)),
		"a fetch HEAD does not have":        strings.Replace(recipe("3.8.2", "3", "3.8", old), "\nvars:", "\n  - uses: fetch\n    with:\n      uri: "+url+"/x\n\nvars:", 1),
		"a fetch with no SHA-256":           strings.Replace(recipe("3.8.2", "3", "3.8", old), "expected-sha256: "+old, "expected-sha512: "+old, 1),
	} {
		if got, err := recipeSums(t.Context(), recipe("3.8.1", "3", "3.8", old), now); err == nil {
			t.Errorf("%s passed:\n%s", name, got)
		}
	}
}

// A tag's commit follows the version, an annotated tag's the commit it names; a fork's branch,
// whose commit moved and version did not, takes the next epoch.
func TestSumsFollowACheckout(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=a", "-c", "user.email=a@a"}, args...)...).Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "one")
	one := git("rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "two")
	two := git("rev-parse", "HEAD")
	git("tag", "-a", "-m", "v2", "v2")
	recipe := func(version, epoch, ref, commit string) string {
		return "package:\n  name: foo\n  version: \"" + version + "\"\n  epoch: " + epoch + "\n\npipeline:\n  - uses: git-checkout\n    with:\n      repository: " + repo +
			"\n      " + ref + "\n      expected-commit: " + commit + "\n"
	}
	const tag, branch = "tag: v${{package.version}}", "branch: main"
	if got, err := recipeSums(t.Context(), recipe("1", "4", tag, one), recipe("2", "4", tag, one)); err != nil || got != recipe("2", "0", tag, two) {
		t.Errorf("a new tag: %v\n%s", err, got)
	}
	if got, err := recipeSums(t.Context(), recipe("1", "4", tag, one), recipe("3", "4", tag, one)); err == nil {
		t.Errorf("a tag the remote lacks passed:\n%s", got)
	}
	for _, epoch := range []string{"4", "5"} {
		if got, err := recipeSums(t.Context(), recipe("1", "4", branch, one), recipe("1", epoch, branch, two)); err != nil || got != recipe("1", "5", branch, two) {
			t.Errorf("a fork's new head, at epoch %s: %v\n%s", epoch, err, got)
		}
	}
}

// image sums FILE... compares each file with HEAD's: in a dotenv file, the digest beside each
// version that moved and no other, and a pin with no digest as it is.
func TestSumsCmdFollowsAPin(t *testing.T) {
	url, sum := upstream(t)
	was := sumURL["GH"]
	sumURL["GH"] = func(v string) string { return url + "/gh-" + v }
	t.Cleanup(func() { sumURL["GH"] = was })
	t.Chdir(t.TempDir())
	must(t, os.MkdirAll("build", 0o755))
	file := filepath.Join("build", "host.env")
	env := func(gh, digest string) string {
		return "# gh\nGH_VERSION=" + gh + "\nGH_SHA256=" + digest + "\nTASK_VERSION=3.55.0\nTASK_SHA256=bb\nDOCKER_VERSION=" + gh + "\n"
	}
	other := filepath.Join("build", "versions.env")
	writeFile(t, file, []byte(env("1.0", "aa")))
	writeFile(t, other, []byte(env("1.0", "aa")))
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=a", "-c", "user.email=a@a", "commit", "-q", "-m", "pins"}} {
		must(t, exec.Command("git", args...).Run())
	}
	writeFile(t, file, []byte(env("1.1", "aa")))
	writeFile(t, other, []byte(env("1.2", "aa")))
	for range 2 {
		must(t, sumsCmd([]string{file, other}))
		for f, v := range map[string]string{file: "1.1", other: "1.2"} {
			if got, err := os.ReadFile(f); err != nil || string(got) != env(v, sum("/gh-"+v)) {
				t.Fatalf("%s: %v\n%s", f, err, got)
			}
		}
	}
	for _, bad := range [][]string{nil, {"build/none.env"}} {
		if err := sumsCmd(bad); err == nil {
			t.Errorf("sums %q passed", bad)
		}
	}
}

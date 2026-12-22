package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/github"
	"github.com/Construct-Linux/os/internal/grype"
)

// serve answers each path with its body: kernel.org, GNOME's downloads and GitHub, in a test.
func serve(t *testing.T, bodies map[string]string) sources {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(b))
	}))
	t.Cleanup(srv.Close)
	return sources{client: srv.Client(), gh: &github.Client{Base: srv.URL, HTTP: srv.Client()}, kernel: srv.URL + "/releases.json", gnome: srv.URL + "/cache.json",
		goDL: srv.URL + "/dl/?mode=json", gitlab: srv.URL}
}

func TestSecurityFindings(t *testing.T) {
	var r grype.Report
	if err := json.Unmarshal([]byte(`{"matches": [
		{"vulnerability": {"id": "CVE-1", "severity": "High", "fix": {"versions": ["3.5.1"]}, "epss": [{"epss": 0.02}]}, "artifact": {"name": "openssl", "version": "3.5.0"}},
		{"vulnerability": {"id": "CVE-2", "severity": "Critical", "fix": {"versions": ["3.5.1"]}}, "artifact": {"name": "openssl", "version": "3.5.0"}},
		{"vulnerability": {"id": "CVE-2", "severity": "Critical", "fix": {"versions": ["3.5.1"]}}, "artifact": {"name": "openssl", "version": "3.5.0"}},
		{"vulnerability": {"id": "CVE-3", "severity": "Medium", "fix": {"versions": ["2"]}}, "artifact": {"name": "zlib", "version": "1"}},
		{"vulnerability": {"id": "CVE-4", "severity": "High", "fix": {"versions": []}}, "artifact": {"name": "glibc", "version": "2.44"}},
		{"vulnerability": {"id": "CVE-5", "severity": "High", "fix": {"versions": ["7.2.9"]}}, "artifact": {"name": "linux-kernel", "version": "7.2.8"}},
		{"vulnerability": {"id": "CVE-6", "severity": "High", "fix": {"versions": ["51.1"]}}, "artifact": {"name": "gnome-shell", "version": "51.0"}},
		{"vulnerability": {"id": "CVE-11", "severity": "High", "fix": {"versions": ["2.15"]}}, "artifact": {"name": "libxml2", "version": "2.14"}},
		{"vulnerability": {"id": "CVE-10", "severity": "High", "fix": {"versions": ["2.15"]}}, "artifact": {"name": "libxml2", "version": "2.14"}},
		{"vulnerability": {"id": "CVE-12", "severity": "High", "fix": {"versions": ["2.15"]}, "epss": [{"epss": 0.1}]}, "artifact": {"name": "libxml2", "version": "2.14"}}
	], "ignoredMatches": [
		{"vulnerability": {"id": "CVE-7", "severity": "High", "fix": {"versions": []}}, "artifact": {"name": "curl", "version": "8"}, "appliedIgnoreRules": [{"fix-state": "unknown"}]},
		{"vulnerability": {"id": "GHSA-8", "severity": "High", "fix": {"versions": ["9.0.21"]}}, "artifact": {"name": "Pkcs", "version": "9.0.5"}, "appliedIgnoreRules": [{"vulnerability": "GHSA-8", "reason": "only its vendor rebuilds it"}]}
	]}`), &r); err != nil {
		t.Fatal(err)
	}
	fs := securityFindings(r, "v20261004.1", map[string]bool{"gnome-shell": true})
	by := map[string]finding{}
	for _, f := range fs {
		by[f.key] = f
	}
	if len(fs) != 5 {
		t.Fatalf("%d findings, want openssl, libxml2, the kernel, gnome-shell and the kept Pkcs (a Medium and an unfixed High are none): %+v", len(fs), fs)
	}
	// Of one severity, the likeliest exploited first, then by name.
	if b := by["security:libxml2"].body; !strings.Contains(b, "| CVE-12 | High | 2.15 | 10.00% |\n| CVE-10 | High | 2.15 |  |\n| CVE-11 |") {
		t.Errorf("libxml2's body:\n%s", b)
	}
	if k := by["security:Pkcs"]; !strings.Contains(k.body, "only its vendor rebuilds it") || !strings.Contains(k.body, "Drop the rule") {
		t.Errorf("the kept one's body:\n%s", k.body)
	}
	o := by["security:openssl"]
	if o.title != "security: openssl 3.5.0 - 2 fixable (Critical)" {
		t.Errorf("openssl: %q", o.title)
	}
	labelled(t, "openssl", o.labels, "security", "severity:critical", "area:packages")
	if !strings.Contains(o.body, "| CVE-2 | Critical | 3.5.1 |  |\n| CVE-1 | High | 3.5.1 | 2.00% |") || !strings.Contains(o.body, "Wolfi's") || !strings.Contains(o.body, "v20261004.1") {
		t.Errorf("openssl's body:\n%s", o.body)
	}
	labelled(t, "the kernel", by["security:linux-kernel"].labels, "security", "severity:high", "area:kernel")
	if g := by["security:gnome-shell"]; !strings.Contains(g.body, "recipes/") {
		t.Errorf("gnome-shell is a recipe's:\n%s", g.body)
	}
}

// Whose a vulnerable package is, the locks say: what they pin from packages/ is recipes/', a
// subpackage melange names from a range or a variable too (mesa's drivers, the shell's
// extensions), and is updated in its recipe; what they pin from Wolfi is task lock -- -all's.
func TestSecurityCheckTakesRecipesPackagesFromTheLocks(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"recipes/mesa.yaml": "package:\n  name: mesa\n  version: 26.3.0\n  epoch: 1\n\ndata:\n  - name: libs\n    items:\n      libgallium: libgallium\n\nsubpackages:\n  - range: libs\n    name: mesa-${{range.key}}\n",
		"image/apko.lock.yaml": "include: image/apko.yaml\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n    - mesa-libgallium=26.3.0-r1 # mesa\n" +
			"    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n",
		"image/initrd/apko.lock.yaml": "include: image/initrd/apko.yaml\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n" +
			"    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n",
		"build/tools/apko.lock.yaml": "include: build/tools/apko.yaml\ncontents:\n  packages:\n    # recipes/' packages, at their build in packages/.\n" +
			"    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all.\n    - zlib=1.3.1-r0\n",
		"grype.json": `{"matches": [
			{"vulnerability": {"id": "CVE-1", "severity": "High", "fix": {"versions": ["26.3.1"]}}, "artifact": {"name": "mesa-libgallium", "version": "26.3.0-r1"}},
			{"vulnerability": {"id": "CVE-2", "severity": "High", "fix": {"versions": ["1.3.2-r0"]}}, "artifact": {"name": "zlib", "version": "1.3.1-r0"}}]}`,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fs, err := securityCheck(filepath.Join(dir, "grype.json"), "v20261220.1", dir).find(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]string{}
	for _, f := range fs {
		by[f.key] = f.body
	}
	if b := by["security:mesa-libgallium"]; !strings.Contains(b, "`mesa-libgallium` is built by recipes/") {
		t.Errorf("mesa-libgallium is a recipe's:\n%s", b)
	}
	if b := by["security:zlib"]; !strings.Contains(b, "`zlib` is Wolfi's") {
		t.Errorf("zlib is Wolfi's:\n%s", b)
	}
}

const kernelJSON = `{"releases": [
	{"moniker": "mainline", "version": "7.4-rc5", "iseol": false},
	{"moniker": "stable", "version": "7.3.2", "iseol": false},
	{"moniker": "stable", "version": "7.2.9", "iseol": %s},
	{"moniker": "longterm", "version": "6.18.55", "iseol": false},
	{"moniker": "linux-next", "version": "next-20261002", "iseol": false}
]}`

func kernelFindings(t *testing.T, eol, pinned string) []finding {
	t.Helper()
	src := serve(t, map[string]string{"/releases.json": strings.Replace(kernelJSON, "%s", eol, 1)})
	fs, err := src.kernelCheck(pinned).find(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

// A point release of the pinned series is an issue of its own, as is a newer series or the pinned
// one's end; a release candidate is neither.
func TestKernelCheck(t *testing.T) {
	byKey := func(fs []finding) map[string]finding {
		m := map[string]finding{}
		for _, f := range fs {
			m[f.key] = f
		}
		return m
	}
	if fs := kernelFindings(t, "false", "7.3.2"); len(fs) != 0 {
		t.Errorf("7.3.2, the newest (7.4-rc5 is no release): %+v", fs)
	}
	fs := byKey(kernelFindings(t, "false", "7.3.1"))
	if p, ok := fs["kernel:point"]; len(fs) != 1 || !ok || p.title != "update: kernel 7.3.1 -> 7.3.2" || !strings.Contains(p.body, "ChangeLog-7.3.2") {
		t.Errorf("7.3.2 over 7.3.1: %+v", fs)
	}
	fs = byKey(kernelFindings(t, "false", "7.2.8"))
	if k := fs["kernel"]; len(fs) != 2 || k.title != "update: kernel 7.2 -> 7.3" || strings.Contains(k.body, "ended") {
		t.Errorf("7.2.8 under 7.2.9 and 7.3: %+v", fs)
	}
	labelled(t, "a newer series", fs["kernel"].labels, "update", "area:kernel")
	if fs["kernel:point"].title != "update: kernel 7.2.8 -> 7.2.9" {
		t.Errorf("7.2.8 under 7.2.9: %+v", fs)
	}
	if fs := byKey(kernelFindings(t, "true", "7.2.9")); len(fs) != 1 || !strings.Contains(fs["kernel"].body, "ended the 7.2 series") {
		t.Errorf("7.2 at its end: %+v", fs)
	}
	if fs := byKey(kernelFindings(t, "false", "7.1.5")); len(fs) != 1 || !strings.Contains(fs["kernel"].body, "ended the 7.1 series") || fs["kernel"].title != "update: kernel 7.1 -> 7.3" {
		t.Errorf("7.1, which kernel.org no longer lists: %+v", fs)
	}
}

// The day kernel.org releases a series it lists it as mainline, with no -rc in its version and
// no stable entry yet: a kernel pinned at it is at the newest, not at an end (issue #18, 7.3 on
// 2026-10-19); a release candidate there stays no release.
func TestKernelCheckOnReleaseDay(t *testing.T) {
	src := serve(t, map[string]string{"/releases.json": `{"releases": [
	{"moniker": "mainline", "version": "7.3", "iseol": false},
	{"moniker": "stable", "version": "7.2.11", "iseol": false},
	{"moniker": "longterm", "version": "6.18.57", "iseol": false}
]}`})
	fs, err := src.kernelCheck("7.3").find(t.Context())
	if err != nil || len(fs) != 0 {
		t.Errorf("7.3 on its release day: %+v, %v", fs, err)
	}
	fs, err = src.kernelCheck("7.2.11").find(t.Context())
	if err != nil || len(fs) != 1 || fs[0].title != "update: kernel 7.2 -> 7.3" || !strings.Contains(fs[0].body, "7.3 (mainline)") {
		t.Errorf("7.2.11 under a 7.3 just released: %+v, %v", fs, err)
	}
}

func gnomeCache(versions ...string) string {
	files := map[string]map[string]map[string]string{"gnome-shell": {}}
	for _, v := range versions {
		files["gnome-shell"][v] = map[string]string{"tar.xz": v + "/gnome-shell-" + v + ".tar.xz"}
	}
	b, _ := json.Marshal([]any{4, files, map[string][]string{"gnome-shell": versions}, map[string]any{}})
	return string(b)
}

// A new major is an issue; its alphas, betas and release candidates, and point releases of the
// built major, are not.
func TestGnomeCheck(t *testing.T) {
	recipes := t.TempDir()
	if err := os.WriteFile(filepath.Join(recipes, "gnome-shell.yaml"), []byte("package:\n  name: gnome-shell\n  version: \"51.0\"\n  epoch: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		versions []string
		want     string
	}{
		{"point releases and the next major's previews", []string{"50.5", "51.0", "51.1", "51.2", "52.alpha", "52.beta", "52.rc", "52.rc.1"}, ""},
		{"the next major's previews alone", []string{"52.alpha"}, ""},
		{"a new major", []string{"51.2", "52.alpha", "52.0", "52.1"}, "update: GNOME 51 -> 52"},
	} {
		src := serve(t, map[string]string{"/cache.json": gnomeCache(c.versions...)})
		fs, err := src.gnomeCheck(recipes).find(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case c.want == "" && len(fs) != 0:
			t.Errorf("%s: %+v", c.name, fs)
		case c.want != "" && (len(fs) != 1 || fs[0].title != c.want || !strings.Contains(fs[0].body, "gnome-shell 52.1")):
			t.Errorf("%s: %+v", c.name, fs)
		case c.want != "":
			labelled(t, c.name, fs[0].labels, "update", "area:desktop")
		}
	}
}

// Of cache.json, the check reads its format and its files, and nothing after them.
func TestGnomeCheckReadsTheFiles(t *testing.T) {
	recipes := t.TempDir()
	if err := os.WriteFile(filepath.Join(recipes, "gnome-shell.yaml"), []byte("package:\n  name: gnome-shell\n  version: \"51.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fs, err := serve(t, map[string]string{"/cache.json": `[4, {"gnome-shell": {"52.0": {}}}]`}).gnomeCheck(recipes).find(t.Context())
	if err != nil || len(fs) != 1 || fs[0].title != "update: GNOME 51 -> 52" {
		t.Errorf("%+v, %v", fs, err)
	}
}

// Every Intel microcode release is a security issue; the pinned one is none.
func TestMicrocodeCheck(t *testing.T) {
	src := serve(t, map[string]string{"/repos/" + microcodeRepo + "/releases/latest": `{"tag_name": "microcode-20261111", "html_url": "https://example/notes"}`})
	if fs, err := src.microcodeCheck("microcode-20261111").find(t.Context()); err != nil || len(fs) != 0 {
		t.Errorf("the pinned release: %+v, %v", fs, err)
	}
	fs, err := src.microcodeCheck("microcode-20260925").find(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 || fs[0].title != "security: Intel microcode microcode-20260925 -> microcode-20261111" {
		t.Fatalf("%+v", fs)
	}
	labelled(t, "a newer microcode", fs[0].labels, "security", "area:hardware")
}

func TestReadEnv(t *testing.T) {
	p := filepath.Join(t.TempDir(), "versions.env")
	if err := os.WriteFile(p, []byte("# the kernel\nKERNEL_VERSION=7.2.8\n\nGRYPE_IMAGE=anchore/grype:latest@sha256:8c=\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env, err := readEnv(p)
	if err != nil || env["KERNEL_VERSION"] != "7.2.8" || env["GRYPE_IMAGE"] != "anchore/grype:latest@sha256:8c=" {
		t.Errorf("%v, %v", env, err)
	}
}

// upstream answers each pin's source: Go's downloads, GitHub's latest releases, GitLab's tags.
var upstream = map[string]string{
	"/dl/":                                `[{"version": "go1.27.3", "stable": true}, {"version": "go1.28rc1", "stable": false}, {"version": "go1.26.10", "stable": true}]`,
	"/repos/go-task/task/releases/latest": `{"tag_name": "v3.54.0"}`,
	"/repos/cli/cli/releases/latest":      `{"tag_name": "v2.102.0"}`,
	"/projects/kernel-firmware/linux-firmware/repository/tags": `[{"name": "20260916"}, {"name": "20261010"}]`,
	"/projects/qemu-project/qemu/repository/tags":              `[{"name": "v11.0.5"}, {"name": "v11.2.0-rc1"}, {"name": "v11.1.2"}, {"name": "v10.2.4"}]`,
}

// One issue lists the pins behind - a release candidate is no release - and none behind is none.
func TestPinsCheck(t *testing.T) {
	src := serve(t, upstream)
	current := map[string]string{"GO_VERSION": "1.27.3", "TASK_VERSION": "3.54.0", "GH_VERSION": "2.102.0", "LINUX_FIRMWARE_VERSION": "20261010", "QEMU_VERSION": "11.1.2"}
	if fs, err := src.pinsCheck(current).find(t.Context()); err != nil || len(fs) != 0 {
		t.Fatalf("every pin current: %+v %v", fs, err)
	}
	behind := maps.Clone(current)
	behind["GH_VERSION"], behind["QEMU_VERSION"] = "2.46.0", "10.2.4"
	fs, err := src.pinsCheck(behind).find(t.Context())
	if err != nil || len(fs) != 1 {
		t.Fatalf("%+v %v", fs, err)
	}
	f := fs[0]
	labelled(t, "the pins behind", f.labels, "update", "area:build")
	if f.key != "pins" || f.title != "update: 2 pin(s) behind upstream" ||
		!strings.Contains(f.body, "| 2.46.0 | 2.102.0 |") || !strings.Contains(f.body, "| 10.2.4 | 11.1.2 |") || strings.Contains(f.body, "rc") {
		t.Errorf("gh and QEMU behind:\n%+v", f)
	}
}

// An upstream that does not answer fails the check, which leaves its issue as it is.
func TestPinsCheckUpstreamDown(t *testing.T) {
	down := maps.Clone(upstream)
	delete(down, "/repos/cli/cli/releases/latest")
	if _, err := serve(t, down).pinsCheck(map[string]string{}).find(t.Context()); err == nil || !strings.Contains(err.Error(), "gh") {
		t.Errorf("gh's release unanswered: %v", err)
	}
}

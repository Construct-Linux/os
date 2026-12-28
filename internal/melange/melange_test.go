package melange

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gdm.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// A recipe's package, version and epoch come from its package block; its needs from its runtime
// dependencies and build environment, constraints and comments dropped, vars substituted; what it
// makes from its package and the subpackages it declares, named literally, from the package's
// name or once for each item of a data range, whichever key comes first; its sources from each
// git-checkout, var-transforms applied, whichever key of its step comes first, a later step's
// inputs its own; its patches from each patch step. A pipeline step's name is no package, and the
// text of a block scalar is no structure, whatever it looks like, even as an item's first key.
func TestRead(t *testing.T) {
	r, err := Read(write(t, `# A header comment.
package:
  name: gdm
  description: >-
    The GNOME display manager
  version: "51.0" # GNOME 51
  epoch: 3
  dependencies:
    runtime:
      - gnome-shell
      - glib>=2.80
    provides:
      - display-manager=51.0

vars:
  py: "3.13"
  abi: ""

var-transforms:
  - from: ${{package.version}}
    match: \.
    replace: _
    to: tag

data:
  - name: greeters
    items:
      "wayland": "the Wayland greeter"
      x11: the X11 greeter

environment:
  contents:
    packages:
      - accountsservice-dev # for the user list
      - py${{vars.py}}${{vars.abi}}-docutils

pipeline:
  - uses: git-checkout
    with:
      repository: https://gitlab.gnome.org/GNOME/gdm.git
      tag: GDM_${{vars.tag}}
      expected-commit: 0123456789abcdef0123456789abcdef01234567
  - name: build it
    runs: |
      - uses: git-checkout
      - name: not-a-package
      make
  - name: the greeter's theme
    uses: git-checkout
    with:
      branch: gnome-51
      repository: https://github.com/Construct-Linux/gdm-theme
  - uses: oci/push
    with:
      tag: latest
  - runs: |
      - uses: git-checkout
  - uses: patch
    with:
      patches: ${{package.name}}-wayland.patch  fix-x11.patch

subpackages:
  - name: "${{package.name}}-dev"
    pipeline:
      - name: also-not-a-package
        uses: split/dev
  - range: greeters
    name: gdm-greeter-${{range.key}}
  - name: libgdm-${{range.key}}
    range: greeters
  - description: |
      The manual.
    name: gdm-doc

test:
  pipeline:
    - name: version
      runs: gdm --version
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ what, got, want string }{
		{"package", r.File + " " + r.Name + " " + r.PkgVer() + " " + r.APK(), "gdm gdm 51.0-r3 gdm-51.0-r3.apk"},
		{"needs", strings.Join(r.Needs, ","), "gnome-shell,glib,accountsservice-dev,py3.13-docutils"},
		{"makes", strings.Join(r.Makes, ","), "gdm,gdm-dev,gdm-greeter-wayland,gdm-greeter-x11,libgdm-wayland,libgdm-x11,gdm-doc"},
	} {
		if c.got != c.want {
			t.Errorf("%s: %q, want %q", c.what, c.got, c.want)
		}
	}
	want := []Checkout{
		{Repository: "https://gitlab.gnome.org/GNOME/gdm.git", Tag: "GDM_51_0", Commit: "0123456789abcdef0123456789abcdef01234567"},
		{Repository: "https://github.com/Construct-Linux/gdm-theme", Branch: "gnome-51"},
	}
	if len(r.Checkouts) != len(want) || r.Checkouts[0] != want[0] || r.Checkouts[1] != want[1] {
		t.Errorf("checkouts: %+v, want %+v", r.Checkouts, want)
	}
	if got := strings.Join(r.Patches, ","); got != "gdm-wayland.patch,fix-x11.patch" {
		t.Errorf("patches: %q", got)
	}
}

// The package's name, version and epoch are its block's, in whatever order the recipe and the
// block hold their keys, and whatever else in the recipe is named so.
func TestReadPackageBlock(t *testing.T) {
	for _, body := range []string{`vars:
  name: glib
  version: "2.80"
data:
  - name: greeters
    items:
      wayland: the Wayland greeter
subpackages:
  - range: greeters
    name: gdm-greeter-${{range.key}}
package:
  epoch: 3
  version: "51.0"
  name: gdm
`, `package:
  epoch: 3
  version: "51.0"
  name: gdm
vars:
  epoch: 1
`} {
		r, err := Read(write(t, body))
		if err != nil || r.Name != "gdm" || r.PkgVer() != "51.0-r3" {
			t.Errorf("%s: %+v, %v", body, r, err)
		}
	}
}

// A layout the reader does not take is no crash: subpackages indented past melange's two spaces.
func TestReadOddLayout(t *testing.T) {
	_, _ = Read(write(t, "package:\n  name: gdm\n  version: 51.0\nsubpackages:\n    - name: gdm-dev\n"))
}

// What the reader cannot make, it refuses instead of guessing: a name or a source with a ${{...}}
// it does not substitute or none at all, a range the recipe's data does not hold, a git-checkout with no
// repository or with both a branch and a tag, no package name, an epoch that is no number.
func TestReadRefuses(t *testing.T) {
	const pkg = "package:\n  name: gdm\n  version: 51.0\n  epoch: 0\n"
	for why, body := range map[string]string{
		"a subpackage's name":        pkg + "subpackages:\n  - name: gdm-${{build.arch}}\n",
		"a range with no data":       pkg + "subpackages:\n  - range: none\n    name: gdm-${{range.key}}\n",
		"a need":                     pkg + "environment:\n  contents:\n    packages:\n      - py${{vars.py}}\n",
		"a need with no name":        pkg + "environment:\n  contents:\n    packages:\n      - =1.0\n",
		"a branch":                   pkg + "pipeline:\n  - uses: git-checkout\n    with:\n      repository: https://x\n      branch: ${{vars.branch}}\n",
		"a branch and a tag":         pkg + "pipeline:\n  - uses: git-checkout\n    with:\n      repository: https://x\n      branch: main\n      tag: v1\n",
		"a checkout's repository":    pkg + "pipeline:\n  - uses: git-checkout\n    with:\n      branch: main\n",
		"a fetch's version":          pkg + "pipeline:\n  - uses: fetch\n    with:\n      uri: https://x/${{vars.none}}\n",
		"a fetch of nothing":         pkg + "pipeline:\n  - uses: fetch\n    with:\n      expected-sha256: aa\n",
		"no name":                    "package:\n  version: 1\n",
		"an epoch that is no number": "package:\n  name: gdm\n  version: 51.0\n  epoch: three\n",
	} {
		if r, err := Read(write(t, body)); err == nil {
			t.Errorf("%s: read %+v", why, r)
		}
	}
}

// Every recipe in recipes/ reads: openssh's tag is a var-transform of its version, and mesa
// checks out a tag and a branch.
func TestReadEveryRecipe(t *testing.T) {
	recipes, err := ReadDir("../../recipes")
	if err != nil || len(recipes) == 0 {
		t.Fatalf("recipes: %d, %v", len(recipes), err)
	}
	by := map[string]Recipe{}
	for _, r := range recipes {
		by[r.File] = r
	}
	if got := by["openssh"].Checkouts; len(got) != 1 || !regexp.MustCompile(`^V_\d+_\d+_P\d+$`).MatchString(got[0].Tag) {
		t.Errorf("openssh: %+v, want a tag V_<major>_<minor>_P<patch>", got)
	}
	if got := by["mesa"].Checkouts; len(got) < 2 {
		t.Errorf("mesa: %+v, want its translator's tag and the headers' branch", got)
	}
}

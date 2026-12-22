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
// git-checkout, var-transforms applied, whichever key of its step comes first. A pipeline step's
// name is no package, and the text of a block scalar is no structure, whatever it looks like,
// even as an item's first key.
func TestRead(t *testing.T) {
	r, err := Read(write(t, `# A header comment.
package:
  name: gdm
  version: "51.0" # GNOME 51
  epoch: 3
  dependencies:
    runtime:
      - gnome-shell
      - glib>=2.80

vars:
  py: "3.13"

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
      - py${{vars.py}}-docutils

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
}

// What the reader cannot make, it refuses instead of guessing: a name or a source with a ${{...}}
// it does not substitute, a range the recipe's data does not hold, a git-checkout with no
// repository or with both a branch and a tag, no package name, an epoch that is no number.
func TestReadRefuses(t *testing.T) {
	const pkg = "package:\n  name: gdm\n  version: 51.0\n  epoch: 0\n"
	for why, body := range map[string]string{
		"a subpackage's name":        pkg + "subpackages:\n  - name: gdm-${{build.arch}}\n",
		"a range with no data":       pkg + "subpackages:\n  - range: none\n    name: gdm-${{range.key}}\n",
		"a need":                     pkg + "environment:\n  contents:\n    packages:\n      - py${{vars.py}}\n",
		"a branch":                   pkg + "pipeline:\n  - uses: git-checkout\n    with:\n      repository: https://x\n      branch: ${{vars.branch}}\n",
		"a branch and a tag":         pkg + "pipeline:\n  - uses: git-checkout\n    with:\n      repository: https://x\n      branch: main\n      tag: v1\n",
		"a checkout's repository":    pkg + "pipeline:\n  - uses: git-checkout\n    with:\n      branch: main\n",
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

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// git runs git in dir for a test, failing it on an error.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A world is an upstream repository, the fork cloned from it on gnome-51 with upstream as a
// remote, a recipe pinning the fork's head, the four in a directory of their own.
type world struct {
	upstream, fork, forks, recipes string
}

// checks are the arguments of a command on a checkout.
func (w world) checks(name string) []string {
	return []string{name, "-recipes", w.recipes, "-forks", w.forks}
}

func setup(t *testing.T) world {
	t.Helper()
	root := t.TempDir()
	// No signing, hooks or identity from the person's own configuration.
	cfg := filepath.Join(root, "gitconfig")
	write(t, root, "gitconfig", "[user]\n\tname = test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	w := world{upstream: filepath.Join(root, "upstream"), forks: filepath.Join(root, "forks"), recipes: filepath.Join(root, "recipes")}
	w.fork = filepath.Join(w.forks, "thefork")
	for _, d := range []string{w.upstream, w.forks, w.recipes} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, w.upstream, "init", "-q")
	write(t, w.upstream, "a.txt", "one\ntwo\nthree\n")
	write(t, w.upstream, "metadata.json", "{\n  \"version\": 1,\n  \"uuid\": \"thefork@example.com\",\n  \"name\": \"The fork\",\n  \"shell-version\": [\"49\", \"50\", \"51\"]\n}\n")
	write(t, w.upstream, "ci.yml", "upstream's CI\n")
	git(t, w.upstream, "add", "-A")
	git(t, w.upstream, "commit", "-q", "-m", "base")
	git(t, w.forks, "clone", "-q", w.upstream, "thefork")
	git(t, w.fork, "remote", "rename", "origin", "upstream")
	git(t, w.fork, "checkout", "-q", "-b", "gnome-51")
	// The fork: 51 alone, upstream's CI gone, and one fix of its own on a.txt's first line.
	write(t, w.fork, "metadata.json", "{\n  \"version\": 1,\n  \"uuid\": \"thefork@example.com\",\n  \"name\": \"The fork\",\n  \"shell-version\": [\"51\"]\n}\n")
	git(t, w.fork, "rm", "-q", "ci.yml")
	git(t, w.fork, "commit", "-q", "-a", "-m", "metadata: declare GNOME Shell 51 only, drop upstream's CI")
	write(t, w.fork, "a.txt", "one, the fork's way\ntwo\nthree\n")
	git(t, w.fork, "commit", "-q", "-a", "-m", "a: fix the first line the fork's way")
	write(t, w.recipes, "thefork.yaml", "package:\n  name: thefork\n  version: \"1\"\n  epoch: 2\n\npipeline:\n  - uses: git-checkout\n    with:\n      repository: https://github.com/Construct-Linux/thefork\n      branch: gnome-51\n      expected-commit: "+git(t, w.fork, "rev-parse", "HEAD")+"\n")
	return w
}

// check refuses a merge left in conflict, then its markers added as they are, and takes the
// resolution, noting what the merge brought back that the fork had removed.
func TestCheckRefusesAnUnresolvedMerge(t *testing.T) {
	w := setup(t)
	write(t, w.upstream, "a.txt", "one, upstream's way\ntwo\nthree\n")
	write(t, w.upstream, "ci.yml", "upstream's CI, changed\n")
	git(t, w.upstream, "commit", "-q", "-a", "-m", "a: upstream's fix")
	git(t, w.fork, "fetch", "-q", "upstream")
	c := exec.Command("git", "merge", "upstream/main")
	c.Dir = w.fork
	if out, err := c.CombinedOutput(); err == nil {
		t.Fatalf("the merge did not conflict:\n%s", out)
	}
	check := func() (string, error) {
		var out bytes.Buffer
		err := checkCmd(t.Context(), w.checks("thefork"), &out)
		return out.String(), err
	}
	if out, err := check(); err == nil || !strings.Contains(out, "unresolved in the index: a.txt") {
		t.Errorf("in conflict: %v\n%s", err, out)
	}
	git(t, w.fork, "add", "-A")
	if out, err := check(); err == nil || !strings.Contains(out, "conflict markers left in: a.txt") {
		t.Errorf("markers added: %v\n%s", err, out)
	}
	write(t, w.fork, "a.txt", "one, both ways\ntwo\nthree\n")
	git(t, w.fork, "add", "-A")
	for _, when := range []string{"resolved", "committed"} {
		if out, err := check(); err != nil || !strings.Contains(out, "ci.yml: the fork had removed it") {
			t.Errorf("%s: %v\n%s", when, err, out)
		}
		if when == "resolved" {
			git(t, w.fork, "commit", "-q", "-m", "merge")
		}
	}
}

// check tries every patch of a patch step's list, as melange applies them: the second one no
// longer applying fails it. A build script's text that reads as a patch step's is the script's.
func TestCheckEveryPatch(t *testing.T) {
	w := setup(t)
	write(t, w.recipes, "one.patch", "diff --git a/new.txt b/new.txt\nnew file mode 100644\n--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1 @@\n+new\n")
	write(t, w.recipes, "two.patch", "--- a/gone.txt\n+++ b/gone.txt\n@@ -1 +1 @@\n-x\n+y\n")
	recipe, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
	write(t, w.recipes, "thefork.yaml", string(recipe)+"  - uses: patch\n    with:\n      patches: one.patch two.patch\n"+
		"  - runs: |\n      cat > schema.yaml <<EOF\n        patches: none.patch\n      EOF\n")
	var out bytes.Buffer
	err := checkCmd(context.Background(), w.checks("thefork"), &out)
	if err == nil || !strings.Contains(out.String(), "two.patch no longer applies") || strings.Contains(out.String(), "one.patch") || strings.Contains(out.String(), "none.patch") {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// check parses a fork's TypeScript with the esbuild on PATH and never runs a program the tree
// carries: an upstream's commit that adds node_modules/.bin/esbuild would run as whoever checks
// the merge.
func TestCheckRunsNoProgramTheTreeCarries(t *testing.T) {
	w := setup(t)
	tools := t.TempDir()
	for dir, ran := range map[string]string{filepath.Join(w.fork, "node_modules", ".bin"): "the tree's", tools: "PATH's"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\necho \"" + ran + "\" >> " + filepath.Join(tools, "ran") + "\n"
		if err := os.WriteFile(filepath.Join(dir, "esbuild"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	write(t, w.fork, "extension.ts", "export const x: number = 1;\n")
	git(t, w.fork, "add", "-A", "-f")
	git(t, w.fork, "commit", "-q", "-m", "upstream: TypeScript, and an esbuild of its own")
	var out bytes.Buffer
	_ = checkCmd(context.Background(), w.checks("thefork"), &out)
	if ran, _ := os.ReadFile(filepath.Join(tools, "ran")); string(ran) != "PATH's\n" {
		t.Errorf("extension.ts was parsed by %q, want PATH's esbuild alone\n%s", ran, out.String())
	}
}

// metadata that lists every shell fails the check; the fork's 51 alone passes.
func TestShell51(t *testing.T) {
	if err := shell51([]byte(`{"shell-version": ["50", "51"]}`)); err == nil {
		t.Error("two shells passed")
	}
	if err := shell51([]byte(`{"shell-version": ["51"]}`)); err != nil {
		t.Error(err)
	}
	if err := shell51([]byte(`{"version": 3}`)); err != nil {
		t.Error("metadata without shell-version is not an extension's:", err)
	}
}

// Each command takes the flags its usage line names, and no other: a flag it took and never read
// - a report directory for a command that writes none - would leave a person looking for what it
// never made.
func TestEachCommandTakesTheFlagsItsUsageNames(t *testing.T) {
	commands := map[string]func(context.Context, []string, io.Writer) error{
		"check": checkCmd, "propose": proposeCmd, "brand": brandCmd,
	}
	named := map[string]map[string]bool{}
	takesRecipe := map[string]bool{}
	for _, line := range strings.Split(usage, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "fork" {
			continue
		}
		named[f[1]], takesRecipe[f[1]] = map[string]bool{}, strings.Contains(line, "<recipe>")
		for _, m := range regexp.MustCompile(`\[-([a-z]+)`).FindAllStringSubmatch(line, -1) {
			named[f[1]][m[1]] = true
		}
	}
	if len(named) != len(commands) {
		t.Fatalf("the usage names %d commands, the test %d", len(named), len(commands))
	}
	empty := t.TempDir()
	for name, run := range commands {
		flags, ok := named[name]
		if !ok {
			t.Errorf("the usage has no line for %s", name)
			continue
		}
		for _, flag := range []string{"recipes", "forks", "out"} {
			// A recipe no directory holds stops each command that takes one before it does anything.
			args := []string{"-recipes", empty}
			if takesRecipe[name] {
				args = append([]string{"nosuch"}, args...)
			}
			args = append(args, "-"+flag, t.TempDir())
			err := run(t.Context(), args, io.Discard)
			if refused := err != nil && strings.Contains(err.Error(), "flag provided but not defined"); refused == flags[flag] {
				said, _, _ := strings.Cut(fmt.Sprint(err), "\n")
				t.Errorf("fork %s -%s: %s; its usage names it: %v", name, flag, said, flags[flag])
			}
		}
	}
}

// check skips what is not the fork's to parse - what a package manager vendored or a build
// made, an icon theme's links, tsconfig's JSON with comments - and applies the recipe's patches
// from a -recipes given relative to where it runs.
func TestCheckSkipsWhatIsNotItsToParse(t *testing.T) {
	w := setup(t)
	for _, d := range []string{"node_modules/x", "dist", "links"} {
		if err := os.MkdirAll(filepath.Join(w.fork, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, w.fork, "node_modules/x/package.json", "not JSON")
	write(t, w.fork, "dist/bundle.json", "not JSON")
	write(t, w.fork, "tsconfig.json", "{\n  // comments\n}\n")
	if err := os.Symlink("../nowhere.svg", filepath.Join(w.fork, "links", "a.svg")); err != nil {
		t.Fatal(err)
	}
	git(t, w.fork, "add", "-A", "-f")
	git(t, w.fork, "commit", "-q", "-m", "what check leaves alone")
	write(t, w.recipes, "new.patch", "diff --git a/new.txt b/new.txt\nnew file mode 100644\n--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1 @@\n+new\n")
	recipe, _ := os.ReadFile(filepath.Join(w.recipes, "thefork.yaml"))
	write(t, w.recipes, "thefork.yaml", string(recipe)+"  - uses: patch\n    with:\n      patches: new.patch\n")
	t.Chdir(filepath.Dir(w.recipes))
	var out bytes.Buffer
	if err := checkCmd(t.Context(), []string{"thefork", "-recipes", "recipes", "-forks", w.forks}, &out); err != nil {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// check fails each file that does not parse, by the tool that parses it, and metadata that
// declares more than GNOME Shell 51.
func TestCheckFailsWhatDoesNotParse(t *testing.T) {
	w := setup(t)
	tools := t.TempDir()
	for tool, said := range map[string]string{"node": "SyntaxError: js", "esbuild": "ERROR: ts", "glib-compile-schemas": "no such key"} {
		write(t, tools, tool, "#!/bin/sh\necho '"+said+"' >&2\nexit 1\n")
		if err := os.Chmod(filepath.Join(tools, tool), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.Mkdir(filepath.Join(w.fork, "schemas"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, w.fork, "bad.js", "export const x =;\n")
	write(t, w.fork, "bad.ts", "export const x: =;\n")
	write(t, w.fork, "bad.json", "{\n")
	write(t, w.fork, "bad.ui", "<interface>\n")
	write(t, w.fork, "schemas/org.example.gschema.xml", "<schemalist/>\n")
	write(t, w.fork, "metadata.json", `{"shell-version": ["50", "51"]}`)
	git(t, w.fork, "add", "-A")
	git(t, w.fork, "commit", "-q", "-m", "what does not parse")
	var out bytes.Buffer
	err := checkCmd(t.Context(), w.checks("thefork"), &out)
	for _, want := range []string{"FAIL: bad.js: does not parse:\nSyntaxError: js", "FAIL: bad.ts: does not parse:\nERROR: ts", "FAIL: bad.json: not valid JSON",
		"FAIL: bad.ui: not well-formed XML", "FAIL: " + filepath.Join(w.fork, "schemas") + ": no such key", "FAIL: metadata.json: shell-version"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
	if err == nil {
		t.Error("check passed")
	}
}

// fork's status is 2 for no command, 1 for one that failed and 0 for one that did its work: no
// recipes, no fork to propose to.
func TestRunsStatus(t *testing.T) {
	for _, c := range []struct {
		args []string
		rc   int
		says string
	}{
		{nil, 2, usage},
		{[]string{"nosuch"}, 1, `unknown command "nosuch"`},
		{[]string{"propose", "-recipes", "["}, 1, "fork:"},
		{[]string{"propose", "-recipes", t.TempDir()}, 0, ""},
	} {
		var said strings.Builder
		if rc := run(t.Context(), c.args, io.Discard, &said); rc != c.rc || !strings.Contains(said.String(), c.says) || (rc == 0) != (said.String() == "") {
			t.Errorf("fork %q exits %d: %s", c.args, rc, said.String())
		}
	}
}

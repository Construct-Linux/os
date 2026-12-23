package main

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// byContent is files by their content, "" for one removed, as commitFiles takes them.
func byContent(files map[string]string) map[string][]byte {
	b := map[string][]byte{}
	for name, content := range files {
		b[name] = nil
		if content != "" {
			b[name] = []byte(content)
		}
	}
	return b
}

// What the check fails on: an area's code or tests grown past what the commits' Grows: trailers
// declare. Every case starts from the same base and commits what it lists.
func TestGrowthNeedsATrailerForWhatGrew(t *testing.T) {
	base := map[string]string{
		"cmd/image/a.go":      "package main\n\nfunc a() int {\n\treturn 1\n}\n",
		"cmd/image/a_test.go": "package main\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
		"internal/x/x.go":     "package x\n\nfunc X() {\n\tprintln(1)\n\tprintln(2)\n}\n",
		"Taskfile.yml":        "version: \"3\"\ntasks:\n  a:\n    cmds: [true]\n",
		"docs/notes.md":       "notes\n",
	}
	const a3 = "package main\n\nfunc a() int {\n\tb := 1\n\tc := b\n\td := c\n\treturn d\n}\n" // a.go and 3 lines
	type commit struct {
		files   map[string]string
		message string
	}
	cases := []struct {
		name    string
		commits []commit
		want    string // what the error says; "" passes
	}{
		{"code grown with no trailer fails", []commit{{map[string]string{"cmd/image/a.go": a3}, "a"}}, "cmd/image code grew by 3 lines, 0 declared"},
		{"a trailer that covers it passes", []commit{{map[string]string{"cmd/image/a.go": a3}, "a\n\nGrows: cmd/image code 3 the reason"}}, ""},
		{"a trailer short of it fails", []commit{{map[string]string{"cmd/image/a.go": a3}, "a\n\nGrows: cmd/image code 2 the reason"}}, "cmd/image code grew by 3 lines, 2 declared"},
		{"tests declared do not cover code", []commit{{map[string]string{"cmd/image/a.go": a3}, "a\n\nGrows: cmd/image tests 3 the reason"}}, "cmd/image code grew by 3"},
		{"a test file grows the tests", []commit{{map[string]string{"cmd/image/a_test.go": "package main\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.Log(1)\n}\n"}, "a"}}, "cmd/image tests grew by 2 lines, 0 declared"},
		{"testdata grows the tests", []commit{{map[string]string{"internal/x/testdata/in.json": "{}\n"}, "x"}}, "internal/x tests grew by 1"},
		{"an internal package is an area of its own", []commit{{map[string]string{"internal/x/y.go": "package x\n\nvar Y = 1\n"}, "x\n\nGrows: internal code 2 the reason"}}, "internal/x code grew by 2 lines, 0 declared"},
		{"trailers of several commits add up", []commit{
			{map[string]string{"cmd/image/a.go": "package main\n\nfunc a() int {\n\tb := 1\n\treturn b\n}\n"}, "a\n\nGrows: cmd/image code 1 one"},
			{map[string]string{"cmd/image/a.go": a3}, "a\n\nGrows: cmd/image code 2 two\nCo-Authored-By: someone <someone@example.com>"},
		}, ""},
		{"blank lines and comments are not lines", []commit{{map[string]string{
			"cmd/image/a.go": "package main\n\n// a is one.\n\n/*\nIt is.\n*/\nfunc a() int {\n\treturn 1 // one\n}\n",
			"Taskfile.yml":   "version: \"3\"\n\n# The tasks.\ntasks:\n  a:\n    cmds: [true]\n",
		}, "comments"}}, ""},
		{"a raw string's lines, // and all, are code", []commit{{map[string]string{"cmd/image/b.go": "package main\n\nvar b = `\n// in the string\n`\n"}, "b\n\nGrows: cmd/image code 3 the reason"}}, "cmd/image code grew by 4 lines, 3 declared"},
		{"a lock is task lock's, in no area", []commit{{map[string]string{
			"image/apko.lock.yaml": "contents:\n  packages:\n    - a=1\n    - b=2\n", "build/tools/apko.lock.yaml": "x\n",
		}, "lock"}}, ""},
		{"an area that shrank needs nothing", []commit{{map[string]string{"internal/x/x.go": "package x\n\nfunc X() {}\n"}, "x"}}, ""},
		{"lines moved grow the area they went to", []commit{{map[string]string{
			"internal/x/x.go": "package x\n\nfunc X() {}\n",
			"cmd/image/a.go":  a3,
		}, "moved"}}, "cmd/image code grew by 3"},
		{"a file removed and its lines elsewhere", []commit{{map[string]string{
			"internal/x/x.go": "",
			"internal/x/z.go": "package x\n\nfunc X() {\n\tprintln(1)\n\tprintln(2)\n}\n",
		}, "renamed"}}, ""},
		{"the Taskfile, the recipes, the image and .github are areas", []commit{{map[string]string{
			"Taskfile.yml":             "version: \"3\"\ntasks:\n  a:\n    cmds: [true]\n  b:\n    cmds: [true]\n",
			"recipes/r.yaml":           "package:\n  name: r\n",
			"image/rootfs/etc/x.conf":  "x=1\n",
			".github/workflows/ci.yml": "on: push\n",
		}, "more\n\nGrows: Taskfile.yml code 2 b\nGrows: recipes code 2 r\nGrows: image/ code 1 x\nGrows: .github code 1 ci"}}, ""},
		{"the Taskfile, the recipes, the image and .github grown with no trailer fail", []commit{{map[string]string{
			"Taskfile.yml":             "version: \"3\"\ntasks:\n  a:\n    cmds: [true]\n  b:\n    cmds: [true]\n",
			"recipes/r.yaml":           "package:\n  name: r\n",
			"image/rootfs/etc/x.conf":  "x=1\n",
			".github/workflows/ci.yml": "on: push\n",
		}, "more"}}, ".github code grew by 1 lines, 0 declared; Taskfile.yml code grew by 2 lines, 0 declared; image code grew by 1 lines, 0 declared; recipes code grew by 2 lines, 0 declared"},
		{"a binary file has no lines", []commit{{map[string]string{"image/rootfs/usr/share/x.png": "\x00\x01\nPNG\n"}, "png"}}, ""},
		{"a path outside the areas is not counted", []commit{{map[string]string{"docs/notes.md": "notes\nmore notes\n", "build/x.env": "X=1\n"}, "docs"}}, ""},
		{"a trailer that says no count fails", []commit{{map[string]string{"cmd/image/a.go": a3}, "a\n\nGrows: cmd/image code many lines"}}, "Grows: cmd/image code many lines: want <area> <code|tests> <lines> <why>"},
		{"a trailer that says no why fails", []commit{{map[string]string{"cmd/image/a.go": a3}, "a\n\nGrows: cmd/image code 3"}}, "want <area> <code|tests> <lines> <why>"},
		{"a trailer of another kind fails", []commit{{map[string]string{"cmd/image/a.go": a3}, "a\n\nGrows: cmd/image docs 3 the reason"}}, "want <area> <code|tests> <lines> <why>"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := gitRepo(t, byContent(base))
			t.Setenv("CONSTRUCT_BASE_REF", gitIn(t, repo, "rev-parse", "HEAD"))
			for _, cm := range c.commits {
				commitFiles(t, repo, byContent(cm.files), cm.message)
			}
			err := checkGrowth(repo, io.Discard)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("failed: %v", err)
			case c.want != "" && err == nil:
				t.Errorf("passed, want it to fail with %q", c.want)
			case c.want != "" && !strings.Contains(err.Error(), c.want):
				t.Errorf("failed with %q, want %q", err, c.want)
			}
		})
	}
}

// Without CONSTRUCT_BASE_REF the base is where the branch left origin/main, so what main already
// holds is not the branch's growth; with it, the commits after the one it names are judged alone.
func TestGrowthIsJudgedFromTheBase(t *testing.T) {
	upstream := gitRepo(t, byContent(map[string]string{"cmd/image/a.go": "package main\n"}))
	commitFiles(t, upstream, byContent(map[string]string{"cmd/image/b.go": "package main\n\nvar b = 1\n"}), "main grew, before the trailers")
	clone := filepath.Join(t.TempDir(), "clone")
	gitIn(t, upstream, "clone", "-q", upstream, clone)
	t.Setenv("CONSTRUCT_BASE_REF", "")
	if err := checkGrowth(clone, io.Discard); err != nil {
		t.Fatalf("a branch at origin/main: %v", err)
	}
	commitFiles(t, clone, byContent(map[string]string{"cmd/image/c.go": "package main\n\nvar c = 1\n"}), "c")
	if err := checkGrowth(clone, io.Discard); err == nil || !strings.Contains(err.Error(), "cmd/image code grew by 2 lines") {
		t.Fatalf("the branch's commit, against origin/main: %v, want cmd/image code grew by 2", err)
	}
	t.Setenv("CONSTRUCT_BASE_REF", gitIn(t, clone, "rev-parse", "HEAD"))
	commitFiles(t, clone, byContent(map[string]string{"cmd/image/d.go": "package main\n\nvar d = 1\n"}), "d\n\nGrows: cmd/image code 2 d")
	if err := checkGrowth(clone, io.Discard); err != nil {
		t.Errorf("after CONSTRUCT_BASE_REF: %v", err)
	}
}

// A base named that HEAD does not descend from - main moved on since the branch left it, or a
// push rewrote what it replaced - is judged from where the two parted: what main did since is
// not the branch's growth.
func TestGrowthIsJudgedFromWhereTheBranchLeftTheBase(t *testing.T) {
	repo := gitRepo(t, byContent(map[string]string{"internal/x/x.go": "package x\n\nvar a = 1\nvar b = 2\n"}))
	left := gitIn(t, repo, "rev-parse", "HEAD")
	commitFiles(t, repo, byContent(map[string]string{"internal/x/x.go": "package x\n"}), "main loses two lines")
	main := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-q", "-b", "branch", left)
	commitFiles(t, repo, byContent(map[string]string{"cmd/image/a.go": "package main\n"}), "a\n\nGrows: cmd/image code 1 a")
	t.Setenv("CONSTRUCT_BASE_REF", main)
	if err := checkGrowth(repo, io.Discard); err != nil {
		t.Errorf("a branch from before main's last commit: %v", err)
	}
}

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A cached build's key takes the pins its build reads from build/versions.env, each as its
// line, and refuses a pin the file does not set; every cacheable's pins are set there.
func TestPinLines(t *testing.T) {
	env := "# pins\nKERNEL_VERSION=7.2.10\nGRYPE_IMAGE=anchore/grype:latest@sha256:0\nKERNEL_SHA256=abc\n"
	got, err := pinLines(env, []string{"KERNEL_SHA256", "KERNEL_VERSION"})
	if err != nil || strings.Join(got, " ") != "KERNEL_SHA256=abc KERNEL_VERSION=7.2.10" {
		t.Errorf("pinLines: %v, %v", got, err)
	}
	if _, err := pinLines(env, []string{"QEMU_VERSION"}); err == nil {
		t.Error("a pin the file does not set passed")
	}
	t.Chdir("../..")
	for _, c := range cacheable {
		if _, err := cacheKey(c); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// cacheCheckout is a clone with what every cached output is built from committed - a recipe, and
// env as build/versions.env - and aws and docker on PATH as scripts that write their arguments to
// the file it answers, and succeed: the bucket has everything.
func cacheCheckout(t *testing.T, env []byte) (clone, calls string) {
	t.Helper()
	tree := map[string][]byte{"build/versions.env": env, "build/x86-64-v3.env": []byte("CFLAGS=-march=x86-64-v3\n"),
		"kernel/desktop.config": []byte("CONFIG_X=y\n"), "firmware/Dockerfile": []byte("FROM x\n"), "build/qemu/Dockerfile": []byte("FROM x\n"),
		"recipes/glib.yaml": []byte("package:\n  name: glib\n  version: 2.91.1\n  epoch: 1\n")}
	clone, _ = pushedRepo(t, tree, map[string][]byte{"recipes/glib.yaml": []byte("package:\n  name: glib\n  version: 2.91.1\n  epoch: 2\n")})
	bin := t.TempDir()
	calls = filepath.Join(bin, "calls")
	for _, cmd := range []string{"aws", "docker"} {
		writeFile(t, filepath.Join(bin, cmd), []byte("#!/bin/sh\necho "+cmd+" \"$@\" >> "+calls+"\n"))
		must(t, os.Chmod(filepath.Join(bin, cmd), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CONSTRUCT_PACKAGES_BUCKET", "bucket")
	return clone, calls
}

// cache push stores packages/ only as the committed recipes build it: the builder takes an apk
// by its name, so a build of a recipe edited and not committed, or of one never committed, would
// be its hit for the committed recipe. It is refused before anything is stored; a checkout whose
// recipes are committed stores packages/.
func TestCachePushRefusesPackagesOfUncommittedRecipes(t *testing.T) {
	env, err := os.ReadFile("../../build/versions.env")
	must(t, err)
	for why, edit := range map[string]string{
		"a recipe edited":         "recipes/glib.yaml",
		"a recipe not yet in git": "recipes/new.yaml",
	} {
		clone, calls := cacheCheckout(t, env)
		writeFile(t, filepath.Join(clone, edit), []byte("package:\n  name: x\n  version: 1\n  epoch: 0\npipeline:\n  - runs: make\n"))
		t.Chdir(clone)
		if err := cacheCmd([]string{"push"}); err == nil || !strings.Contains(err.Error(), edit) {
			t.Errorf("%s: cache push answered %v; want a refusal naming %s", why, err, edit)
		}
		if b, _ := os.ReadFile(calls); strings.Contains(string(b), "aws s3") {
			t.Errorf("%s: cache push stored before it refused:\n%s", why, b)
		}
	}
	clone, calls := cacheCheckout(t, env)
	t.Chdir(clone)
	if err := cacheCmd([]string{"push"}); err != nil {
		t.Fatalf("a checkout whose recipes are committed: %v", err)
	}
	if b, _ := os.ReadFile(calls); !strings.Contains(string(b), "aws s3 sync --only-show-errors --delete packages/ s3://bucket/packages/") {
		t.Errorf("a checkout whose recipes are committed did not store packages/:\n%s", b)
	}
}

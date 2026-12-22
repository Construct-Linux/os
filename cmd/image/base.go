package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// baseCommit is the commit a change in dir is judged against. CONSTRUCT_BASE_REF names it when it
// is set: on a push, check.yml gives the commit the branch was at before it (origin/main is then
// the commit pushed, and its merge-base would compare nothing), all zeros for a push that made the
// branch, whose last commit is then compared with its parent. Otherwise it is where the branch
// left origin/main, as a pull request's is.
func baseCommit(dir string) (string, error) {
	ref := os.Getenv("CONSTRUCT_BASE_REF")
	if ref != "" && strings.Trim(ref, "0") == "" {
		ref = "HEAD~1"
	}
	args := []string{"merge-base", "HEAD", "origin/main"}
	if ref != "" {
		args = []string{"rev-parse", "--verify", "--end-of-options", ref + "^{commit}"}
	}
	base, err := gitOutput(dir, args...)
	if err != nil {
		return "", fmt.Errorf("no base to compare with (CONSTRUCT_BASE_REF %q, else the merge-base with origin/main): %w", ref, err)
	}
	return base, nil
}

// gitOutput is what git printed in dir, or its error with what it said.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return output(cmd)
}

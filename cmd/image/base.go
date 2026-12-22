package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// baseCommit is the commit a change in dir is judged against: where HEAD left the commit
// CONSTRUCT_BASE_REF names, else where it left origin/main, as a pull request's branch did. On a
// push, check.yml names the commit the branch was at before it (origin/main is then the commit
// pushed, and would compare nothing), or all zeros for a push that made the branch, whose last
// commit is then compared with its parent. Where HEAD left it rather than the commit itself, so
// that what main did after the branch left it, or what a push rewrote, is not the branch's.
func baseCommit(dir string) (string, error) {
	ref := os.Getenv("CONSTRUCT_BASE_REF")
	switch {
	case ref == "":
		ref = "origin/main"
	case strings.Trim(ref, "0") == "":
		ref = "HEAD~1"
	}
	base, err := gitOutput(dir, "merge-base", "HEAD", ref)
	if err != nil {
		return "", fmt.Errorf("no base to compare with (CONSTRUCT_BASE_REF, else origin/main: %s): %w", ref, err)
	}
	return base, nil
}

// gitOutput is what git printed in dir, or its error with what it said.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return output(cmd)
}

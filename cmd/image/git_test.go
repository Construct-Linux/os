package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitIn runs git in dir with no signing, hooks or identity from the person's own configuration.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@construct", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitRepo is a throwaway repository on main, its first commit holding files.
func gitRepo(t *testing.T, files map[string][]byte) string {
	t.Helper()
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main")
	commitFiles(t, repo, files, "base")
	return repo
}

// commitFiles writes files, removing a nil one, and commits them with message.
func commitFiles(t *testing.T, repo string, files map[string][]byte, message string) {
	t.Helper()
	for name, b := range files {
		if b == nil {
			gitIn(t, repo, "rm", "-q", name)
		} else {
			writeFile(t, filepath.Join(repo, name), b)
		}
	}
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", message)
}

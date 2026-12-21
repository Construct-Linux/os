package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// taskWorld runs the real task on a copy of Taskfile.yml, in a directory that holds what a test
// puts there, with stand-ins on PATH for every program a task starts: what a task does is what it
// asks of docker, go, task and the rest, and none of them may run for real in a test. The rest of
// PATH is tools that only read and make files; a command that is neither fails the task.
type taskWorld struct {
	t        *testing.T
	task     string
	dir, bin string
	log      string
	env      []string
}

func newTaskWorld(t *testing.T) *taskWorld {
	t.Helper()
	task, err := exec.LookPath("task")
	if err != nil {
		t.Skip("no task on PATH; task check, which CI runs, has it")
	}
	root := t.TempDir()
	w := &taskWorld{t: t, task: task, dir: filepath.Join(root, "checkout"), bin: filepath.Join(root, "bin"), log: filepath.Join(root, "calls")}
	w.env = []string{"PATH=" + w.bin, "HOME=" + filepath.Join(root, "home"), "TASK_LOG=" + w.log, "TEST_UID=1000", "TEST_GID=1000"}
	if err := os.MkdirAll(w.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"Taskfile.yml", "build/versions.env"} {
		data, err := os.ReadFile(filepath.Join("../..", f))
		if err != nil {
			t.Fatal(err)
		}
		w.file(f, string(data))
	}
	for _, c := range []string{"basename", "bash", "cat", "cp", "dirname", "flock", "head", "ls", "mkdir", "mv", "rm", "sed", "sh", "sort", "tail", "touch"} {
		p, err := exec.LookPath(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, filepath.Join(w.bin, c)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []string{"aws", "chown", "gh", "git", "go", "openssl", "task", "xz"} {
		w.stub(c, "")
	}
	w.stub("id", `case "$1" in -u) echo "$TEST_UID" ;; -g) echo "$TEST_GID" ;; *) exit 1 ;; esac`)
	// A container of construct-tools, whose entrypoint is bash, or of wolfi-base runs its
	// command here, in the checkout as /work is; any other image's is only recorded.
	w.stub("docker", `[ "$1" = run ] || exit 0
args=("$@")
for i in "${!args[@]}"; do
  case "${args[$i]}" in
  construct-tools) exec bash "${args[@]:i+1}" ;;
  *wolfi-base*) exec "${args[@]:i+1}" ;;
  esac
done`)
	return w
}

// file writes content to path under the checkout.
func (w *taskWorld) file(path, content string) {
	w.t.Helper()
	p := filepath.Join(w.dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		w.t.Fatal(err)
	}
}

// stub puts a stand-in for name on PATH that records its command line, then runs script.
func (w *taskWorld) stub(name, script string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.bin, name), []byte(standIn+script+"\n"), 0o755); err != nil {
		w.t.Fatal(err)
	}
}

// standIn records a stand-in's name and arguments, \x1f after each and \x1e after the call, in
// one write.
const standIn = "#!/bin/bash\nrec=$(printf '%s\\x1f' \"${0##*/}\" \"$@\")\nprintf '%s\\x1e' \"$rec\" >> \"$TASK_LOG\"\n"

// run runs task with args in the checkout, returning what it printed.
func (w *taskWorld) run(args ...string) (string, error) {
	w.t.Helper()
	cmd := exec.Command(w.task, args...)
	cmd.Dir = w.dir
	cmd.Env = w.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// calls is every recorded command line of the stand-in name, in order.
func (w *taskWorld) calls(name string) [][]string {
	w.t.Helper()
	data, err := os.ReadFile(w.log)
	if err != nil && !os.IsNotExist(err) {
		w.t.Fatal(err)
	}
	var calls [][]string
	for _, rec := range strings.Split(string(data), "\x1e") {
		args := strings.Split(strings.TrimSuffix(rec, "\x1f"), "\x1f")
		if args[0] == name {
			calls = append(calls, args[1:])
		}
	}
	return calls
}

// testKeys are the harness's throwaway keys, there already: keygen:test makes none.
func (w *taskWorld) testKeys() {
	for _, f := range []string{".cache/test-keys/release.pgp", ".cache/test-keys/pcr.pem", ".cache/test-keys/secureboot/db.crt"} {
		w.file(f, "")
	}
}

// A release of test:lifecycle's that fails to build says why where the run's output is read: the
// end of its build's log, as task build shows a recipe's, and nothing after it runs.
func TestALifecycleReleaseThatFailsToBuildShowsItsLog(t *testing.T) {
	w := newTaskWorld(t)
	w.testKeys()
	w.stub("task", `for ((i = 1; i <= 60; i++)); do echo "usb line $i"; done; exit 1`)
	out, err := w.run("test:lifecycle")
	if err == nil {
		t.Fatalf("test:lifecycle passed with a release that does not build:\n%s", out)
	}
	if !strings.Contains(out, "usb line 60\n") {
		t.Errorf("test:lifecycle shows nothing of the failed build's log:\n%s", out)
	}
	if n := len(w.calls("task")); n != 1 {
		t.Errorf("test:lifecycle built %d releases, want it to stop at the first", n)
	}
	if d := w.calls("docker"); len(d) != 0 {
		t.Errorf("test:lifecycle ran %q after a release failed", d)
	}
}

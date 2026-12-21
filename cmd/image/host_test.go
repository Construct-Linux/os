package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The builder installs build/host.env's Go (build/host-tools.sh); go.mod asks for the same one, a
// full version, which GOTOOLCHAIN can fetch - a bare "1.27" is no toolchain's name.
func TestHostGoIsGoMod(t *testing.T) {
	env, err := os.ReadFile("../../build/host.env")
	if err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	host := regexp.MustCompile(`(?m)^GO_VERSION=(\S+)$`).FindSubmatch(env)
	gomod := regexp.MustCompile(`(?m)^go (\S+)$`).FindSubmatch(mod)
	if host == nil || gomod == nil || string(host[1]) != string(gomod[1]) {
		t.Errorf("host.env's Go %q, go.mod's %q: want one version", host, gomod)
	}
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).Match(gomod[1]) {
		t.Errorf("go.mod's go %s is not a full version", gomod[1])
	}
}

// CI runs the Task the release builder runs, build/host.env's: a workflow with a Task of its own
// checks the Taskfile with another version than releases are built with, and cmd/watch, which
// watches host.env's pin, never says that one fell behind. Each workflow's steps before its first
// task command run here against stand-ins that record what they are asked to fetch.
func TestWorkflowsInstallHostTask(t *testing.T) {
	env, err := os.ReadFile("../../build/host.env")
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`(?m)^TASK_VERSION=(\S+)$`).FindSubmatch(env)
	digest := regexp.MustCompile(`(?m)^TASK_SHA256=(\S+)$`).FindSubmatch(env)
	if version == nil || digest == nil {
		t.Fatal("build/host.env pins no TASK_VERSION and TASK_SHA256")
	}
	want := "https://github.com/go-task/task/releases/download/v" + string(version[1]) + "/task_linux_amd64.tar.gz"
	workflows, err := filepath.Glob("../../.github/workflows/*.yml")
	if err != nil {
		t.Fatal(err)
	}
	runsTask := regexp.MustCompile(`(?m)^\s*task\s`)
	checked := 0
	for _, wf := range workflows {
		steps := workflowSteps(t, wf)
		first := slices.IndexFunc(steps, func(s workflowStep) bool { return runsTask.MatchString(s.run) })
		if first < 0 {
			continue
		}
		checked++
		t.Run(filepath.Base(wf), func(t *testing.T) {
			log := runSteps(t, steps[:first])
			var fetched []string
			for _, line := range strings.Split(log, "\n") {
				if !strings.Contains(line, "go-task") {
					continue
				}
				f := strings.Fields(line)
				if f[0] != "curl" {
					t.Errorf("installs Task with %q, not build/host.env's release", line)
					continue
				}
				fetched = append(fetched, slices.DeleteFunc(f[1:], func(a string) bool { return !strings.Contains(a, "go-task") })...)
			}
			if !slices.Equal(fetched, []string{want}) {
				t.Errorf("fetches Task from %q, want build/host.env's %s", fetched, want)
			}
			if !strings.Contains(log, "sha256sum< "+string(digest[1])+"  ") {
				t.Errorf("checks Task against no digest of build/host.env's: %s", log)
			}
		})
	}
	if checked == 0 {
		t.Fatal("no workflow runs task")
	}
}

// workflowStep is a step of a workflow as runSteps sees it: an action, or a script.
type workflowStep struct{ uses, run string }

var stepKey = regexp.MustCompile(`^\s*(?:- +)?(run|uses): *(.*)$`)

// workflowSteps reads a workflow's steps in order from their run and uses keys; a run's literal
// block (|) is the lines indented past its key.
func workflowSteps(t *testing.T, path string) []workflowStep {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	var steps []workflowStep
	for i := 0; i < len(lines); i++ {
		m := stepKey.FindStringSubmatch(lines[i])
		switch {
		case m == nil:
		case m[1] == "uses":
			steps = append(steps, workflowStep{uses: strings.Fields(m[2])[0]})
		case m[2] == "|":
			col := strings.Index(lines[i], "run:")
			var block []string
			for i+1 < len(lines) && (strings.TrimSpace(lines[i+1]) == "" || len(lines[i+1])-len(strings.TrimLeft(lines[i+1], " ")) > col) {
				i++
				block = append(block, lines[i])
			}
			steps = append(steps, workflowStep{run: strings.Join(block, "\n")})
		case strings.HasPrefix(m[2], "|") || strings.HasPrefix(m[2], ">"):
			t.Fatalf("%s: a run of the form %q, which workflowSteps does not read", path, m[2])
		default:
			steps = append(steps, workflowStep{run: m[2]})
		}
	}
	return steps
}

// runSteps runs steps' scripts as a runner does (bash -e), in a directory that holds
// build/host-tools.sh and build/host.env, and returns what they ran of curl, sha256sum, sudo, tar,
// go, apt-get, gh, docker and task: stand-ins that record their command line, curl writing the
// file it is asked for, sha256sum recording what it checks, and sudo running its command. Nothing
// else is on PATH but tools that read and make files, so a step that would fetch Task another way
// fails here; so does an action, which this cannot run, but checkout's and setup-go's.
func runSteps(t *testing.T, steps []workflowStep) string {
	t.Helper()
	dir := t.TempDir()
	bin, work, tmp := filepath.Join(dir, "bin"), filepath.Join(dir, "work"), filepath.Join(dir, "tmp")
	for _, d := range []string{bin, filepath.Join(work, "build"), tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"build/host-tools.sh", "build/host.env"} {
		data, err := os.ReadFile(filepath.Join("../..", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, f), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const record = "#!/bin/bash\necho \"${0##*/} $*\" >> \"$STEPS_LOG\"\n"
	stubs := map[string]string{
		"curl":      record + `while [ $# -gt 0 ]; do if [ "$1" = -o ]; then : > "$2"; fi; shift; done`,
		"sha256sum": record + `sed 's/^/sha256sum< /' >> "$STEPS_LOG"`,
		"sudo":      record + `exec "$@"`,
	}
	for _, c := range []string{"tar", "go", "apt-get", "gh", "docker", "task"} {
		stubs[c] = record
	}
	for c, s := range stubs {
		if err := os.WriteFile(filepath.Join(bin, c), []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []string{"cat", "dirname", "mkdir", "mktemp", "rm", "sed"} {
		p, err := exec.LookPath(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, filepath.Join(bin, c)); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(dir, "steps.log")
	for _, s := range steps {
		if s.uses != "" {
			if !strings.HasPrefix(s.uses, "actions/checkout@") && !strings.HasPrefix(s.uses, "actions/setup-go@") {
				t.Errorf("uses %s before task, which this test cannot run", s.uses)
			}
			continue
		}
		cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-c", s.run)
		cmd.Dir = work
		cmd.Env = []string{
			"PATH=" + bin, "HOME=" + tmp, "TMPDIR=" + tmp, "RUNNER_TEMP=" + tmp, "STEPS_LOG=" + log,
			"GITHUB_OUTPUT=" + filepath.Join(tmp, "output"), "GITHUB_STEP_SUMMARY=" + filepath.Join(tmp, "summary"),
			"GITHUB_REPOSITORY=owner/repo",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", s.run, err, out)
		}
	}
	data, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

package taskfile

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// CI runs the Task the release builder runs, build/host.env's: a workflow with a Task of its own
// checks the Taskfile with another version than releases are built with, and cmd/watch, which
// watches host.env's pin, never says that one fell behind. Each workflow's steps before its first
// task command run here in a world (newWorld), whose stand-ins record what they are asked to
// fetch; an action there but checkout's and setup-go's is one this cannot run, and fails it.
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
			t.Parallel()
			w := newWorld(t)
			for _, s := range steps[:first] {
				if s.uses != "" {
					if !strings.HasPrefix(s.uses, "actions/checkout@") && !strings.HasPrefix(s.uses, "actions/setup-go@") {
						t.Errorf("uses %s before task, which this test cannot run", s.uses)
					}
					continue
				}
				if out, err := w.script(s.run); err != nil {
					t.Fatalf("%s: %v\n%s", s.run, err, out)
				}
			}
			var fetched []string
			for _, r := range w.records() {
				if !slices.ContainsFunc(r, func(a string) bool { return strings.Contains(a, "go-task") }) {
					continue
				}
				if r[0] != "curl" {
					t.Errorf("installs Task with %q, not build/host.env's release", r)
					continue
				}
				fetched = append(fetched, slices.DeleteFunc(r[1:], func(a string) bool { return !strings.Contains(a, "go-task") })...)
			}
			if !slices.Equal(fetched, []string{want}) {
				t.Errorf("fetches Task from %q, want build/host.env's %s", fetched, want)
			}
			checks := w.calls("sha256sum<")
			if !slices.ContainsFunc(checks, func(c []string) bool { return strings.HasPrefix(c[0], string(digest[1])+"  ") }) {
				t.Errorf("checks Task against no digest of build/host.env's: %q", checks)
			}
		})
	}
	if checked == 0 {
		t.Fatal("no workflow runs task")
	}
}

// workflowStep is a step of a workflow: an action, which a test cannot run, or a script.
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

// A workflow runs the repository's programs through their tasks, as people and agents do: a step
// that runs go or a script of its own beside them is a second copy of what a task does, which
// drifts from it. Each step's script runs in a world, whose go and python3 are stand-ins that
// record being asked; a step that fails there, reading what an earlier step would have made, is
// still a step that asked.
func TestWorkflowsRunProgramsThroughTasks(t *testing.T) {
	workflows, err := filepath.Glob("../../.github/workflows/*.yml")
	if err != nil || len(workflows) == 0 {
		t.Fatalf("no workflows: %v", err)
	}
	for _, wf := range workflows {
		t.Run(filepath.Base(wf), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.stub("python3", "")
			for _, s := range workflowSteps(t, wf) {
				if s.run != "" {
					_, _ = w.script(s.run)
				}
			}
			for _, name := range []string{"go", "python3"} {
				for _, c := range w.calls(name) {
					t.Errorf("runs %s %s, not a task", name, strings.Join(c, " "))
				}
			}
		})
	}
}

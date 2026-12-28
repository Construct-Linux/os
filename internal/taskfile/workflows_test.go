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
// checks the Taskfile with another version than releases are built with, and Renovate,
// which moves host.env's pin, leaves that one behind. Each workflow's steps before its first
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
					if !strings.HasPrefix(s.uses, "actions/checkout@") && !strings.HasPrefix(s.uses, "actions/setup-go@") && !strings.HasPrefix(s.uses, "aws-actions/configure-aws-credentials@") {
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

// workflowStep is a step of a workflow: an action, which a test cannot run, or a script; and the
// variables its env gives it, each as the workflow writes it.
type workflowStep struct {
	uses, run string
	env       map[string]string
}

var (
	stepKey = regexp.MustCompile(`^\s*(?:- +)?(run|uses): *(.*)$`)
	envKey  = regexp.MustCompile(`^(\s*)env: *$`)
)

// workflowSteps reads a workflow's steps in order from their run and uses keys; a run's literal
// block (|) is the lines indented past its key. An env block is the step's whose run or uses
// follows it: each workflow's is a step's, written before its run.
func workflowSteps(t *testing.T, path string) []workflowStep {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	var steps []workflowStep
	var env map[string]string
	for i := 0; i < len(lines); i++ {
		if e := envKey.FindStringSubmatch(lines[i]); e != nil {
			env = map[string]string{}
			for i+1 < len(lines) && len(lines[i+1])-len(strings.TrimLeft(lines[i+1], " ")) > len(e[1]) {
				i++
				if k, v, ok := strings.Cut(strings.TrimSpace(lines[i]), ": "); ok {
					env[k] = strings.Trim(v, `"`)
				}
			}
			continue
		}
		m := stepKey.FindStringSubmatch(lines[i])
		switch {
		case m == nil:
			continue
		case m[1] == "uses":
			steps = append(steps, workflowStep{uses: strings.Fields(m[2])[0], env: env})
		case m[2] == "|":
			col := strings.Index(lines[i], "run:")
			var block []string
			for i+1 < len(lines) && (strings.TrimSpace(lines[i+1]) == "" || len(lines[i+1])-len(strings.TrimLeft(lines[i+1], " ")) > col) {
				i++
				block = append(block, lines[i])
			}
			steps = append(steps, workflowStep{run: strings.Join(block, "\n"), env: env})
		case strings.HasPrefix(m[2], "|") || strings.HasPrefix(m[2], ">"):
			t.Fatalf("%s: a run of the form %q, which workflowSteps does not read", path, m[2])
		default:
			steps = append(steps, workflowStep{run: m[2], env: env})
		}
		env = nil
	}
	return steps
}

// A push to main is checked against the commit before it: check.yml's step that runs task check
// gives it github.event.before as CONSTRUCT_BASE_REF, which the recipes' bump check and the growth
// check compare with. Given nothing, or the commit pushed, they would compare the push with
// itself - on a push the checkout's origin/main is the commit pushed - and pass whatever it
// changed. A pull request's is given nothing: its base is the merge-base with origin/main. The
// step runs in a world whose task says what it was given.
func TestAPushIsCheckedAgainstTheCommitBeforeIt(t *testing.T) {
	steps := workflowSteps(t, "../../.github/workflows/check.yml")
	i := slices.IndexFunc(steps, func(s workflowStep) bool { return regexp.MustCompile(`(?m)^\s*task check\b`).MatchString(s.run) })
	if i < 0 {
		t.Fatal("check.yml runs no task check")
	}
	const before, pushed = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	for event, want := range map[string]string{"push": before, "pull_request": ""} {
		ctx := map[string]string{"github.event_name": event, "github.event.before": before, "github.sha": pushed}
		w := newWorld(t)
		w.stub("task", `rec=$(printf '%s\x1f' "task-base" "${CONSTRUCT_BASE_REF-unset}")
printf '%s\x1e' "$rec" >> "$STANDIN_LOG"`)
		for k, v := range steps[i].env {
			w.env = append(w.env, k+"="+evalTemplate(t, v, ctx))
		}
		if out, err := w.script(steps[i].run); err != nil {
			t.Fatalf("%s: %v\n%s", steps[i].run, err, out)
		}
		if got := w.calls("task-base"); len(got) != 1 || got[0][0] != want {
			t.Errorf("on a %s, task check is given CONSTRUCT_BASE_REF %q, want %q", event, got, want)
		}
	}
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

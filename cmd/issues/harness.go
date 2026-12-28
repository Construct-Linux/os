package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Construct-Linux/os/internal/harness"
)

// harnessTasks are the harness's tasks release:check runs: the directory each writes its report
// in, and the log release:check keeps of its output (Taskfile.yml tees it there). infra's builder
// copies both to the logs bucket, the report's directory under its base name.
var harnessTasks = []struct{ task, dir, log string }{
	{"test:usb", harness.TestDir, "_output/logs/test-usb.log"},
	{"test:lifecycle", harness.LifecycleDir, "_output/logs/test-lifecycle.log"},
}

// maxNewIssues is the most issues one task's run opens. A change that breaks many checks at
// once - a session that never starts, the theme - is one cause, which an issue per check would
// bury and GitHub's secondary rate limit would cut short; past it, the task's own issue lists them.
const maxNewIssues = 10

// harnessLabels are a harness issue's: a check the image fails is a bug of the image's.
var harnessLabels = []string{"bug"}

// harnessRun is one harness task as release:check left it.
type harnessRun struct {
	task, dir, logFile string
	output             string
	// checks is its report; nil when the task stopped before the harness wrote one.
	checks []harness.Check
}

// checkRun is the release:check the runs were part of.
type checkRun struct {
	commit string
	// builder is the instance that ran it, whose reports release:log reads; "" from a shell.
	builder string
}

// verdict is what one test came to in a run, as its issue hears it.
type verdict struct {
	key, title string
	failed     bool
	// text is a failure's account, for a new issue's body or a comment on the open one; for a
	// pass, the comment its open issue is closed with.
	text string
}

// fileHarness brings the issues of the harness's tests to what the runs found: a test that failed
// opens its issue, or comments on the open one, unless a person closed it as not planned; a test that passed closes its open issue, naming
// the commit. A test no run reached - its task did not start, or stopped before it - is left as it
// is, and so is the open issue of a check a report no longer has.
func fileHarness(ctx context.Context, gh GitHub, runs []harnessRun, at checkRun, out io.Writer) error {
	issues, err := gh.Issues(ctx)
	if err != nil {
		return err
	}
	open, closed := byKey(issues)
	var errs []error
	for _, run := range runs {
		if run.checks == nil {
			fmt.Fprintf(out, "%s: stopped before its report\n", run.task)
		} else {
			failed := 0
			for _, c := range run.checks {
				if c.Status == harness.Fail {
					failed++
				}
			}
			fmt.Fprintf(out, "%s: %d of %d checks failed\n", run.task, failed, len(run.checks))
		}
		for _, v := range verdicts(run, at, open) {
			if err := fileVerdict(ctx, gh, v, open, closed, out); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", v.key, err))
			}
		}
	}
	return errors.Join(errs...)
}

func fileVerdict(ctx context.Context, gh GitHub, v verdict, open, closed map[string]Issue, out io.Writer) error {
	i, isOpen := open[v.key]
	switch {
	case v.failed && isOpen:
		return gh.Comment(ctx, i.Number, v.text)
	case v.failed:
		if c, ok := closed[v.key]; ok && c.NotPlanned {
			fmt.Fprintf(out, "  #%d %s: closed as not planned, not opened again\n", c.Number, v.title)
			return nil
		}
		body := v.text + "\n\nA later release:check that passes it closes this issue.\n\n" + marker(v.key) + "\n"
		_, err := gh.CreateIssue(ctx, v.title, body, harnessLabels)
		return err
	case isOpen:
		return gh.CloseIssue(ctx, i.Number, v.text)
	}
	return nil
}

// verdicts are a run's tests: each check it passed or failed, and the task as a whole, which
// fails when it stopped before its report or failed more checks than get an issue each.
func verdicts(run harnessRun, at checkRun, open map[string]Issue) []verdict {
	whole := verdict{key: "harness:" + run.task, title: "release:check: task " + run.task + " fails"}
	if run.checks == nil {
		whole.failed = true
		whole.text = at.failure(run, "`task "+run.task+"` stopped before the harness wrote its report: "+
			"the image or its sticks did not build, or the harness could not go on.")
		return []verdict{whole}
	}
	// A name the run checked twice is one test, failed if either failed.
	var tests []harness.Check
	idx := map[string]int{}
	for _, c := range run.checks {
		if c.Status == harness.Skip {
			continue
		}
		if j, ok := idx[c.Name]; !ok {
			idx[c.Name] = len(tests)
			tests = append(tests, c)
		} else if c.Status == harness.Fail {
			tests[j] = c
		}
	}
	var vs, fresh []verdict
	var list strings.Builder
	for _, c := range tests {
		v := verdict{key: whole.key + ":" + c.Name, title: fmt.Sprintf("release:check: %s fails %q", run.task, c.Name)}
		if c.Status == harness.Pass {
			v.text = "Passes at " + at.commit + at.on() + "."
		} else {
			v.failed = true
			v.text = at.failure(run, fmt.Sprintf("`task %s` fails the check **%s**:\n\n%s", run.task, c.Name, indent(c.Detail)))
			if _, ok := open[v.key]; !ok {
				fresh = append(fresh, v)
				fmt.Fprintf(&list, "- **%s**: %s\n", c.Name, oneLine(c.Detail))
				continue
			}
		}
		vs = append(vs, v)
	}
	if len(fresh) <= maxNewIssues {
		whole.text = "`task " + run.task + "` ran to its report at " + at.commit + at.on() + ", and each check it fails has an issue of its own."
		return append(append(vs, fresh...), whole)
	}
	whole.failed = true
	whole.text = at.failure(run, fmt.Sprintf("`task %s` fails %d checks that have no issue, too many to open one each (%d at most): likely one cause.\n\n%s",
		run.task, len(fresh), maxNewIssues, strings.TrimRight(list.String(), "\n")))
	return append(vs, whole)
}

// on says which builder ran the check, when one did.
func (at checkRun) on() string {
	if at.builder == "" {
		return ""
	}
	return " (builder " + at.builder + ")"
}

// failure is what a failed test's issue or comment says: the commit, what failed, the end of the
// task's log, and where the builder's reports are.
func (at checkRun) failure(run harnessRun, what string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "release:check of %s%s: %s\n\nThe end of `task %s`'s log:\n\n```\n%s\n```", at.commit, at.on(), what, run.task, tail(run.output, 30, 6<<10))
	switch {
	case at.builder == "":
	case run.checks == nil:
		fmt.Fprintf(&b, "\n\nIts log: `task release:log -- -id %s -file logs/%s`.", at.builder, filepath.Base(run.logFile))
	default:
		fmt.Fprintf(&b, "\n\nIts report and log: `task release:log -- -id %s -file %s/report.txt` (or `-file logs/%s`).",
			at.builder, filepath.Base(run.dir), filepath.Base(run.logFile))
	}
	return b.String()
}

// tail is the last n lines of s, and of those no more than size bytes, cut at a line.
func tail(s string, n, size int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	t := strings.Join(lines[max(0, len(lines)-n):], "\n")
	if len(t) > size {
		t = t[len(t)-size:]
		if i := strings.IndexByte(t, '\n'); i >= 0 {
			t = t[i+1:]
		}
	}
	return t
}

// oneLine is s on one line, cut short: a list item per check.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// readRuns are the harness tasks release:check started in this job, each with its log and its
// report; a task with no log did not start, and is left out.
func readRuns() ([]harnessRun, error) {
	var runs []harnessRun
	for _, t := range harnessTasks {
		output, err := os.ReadFile(t.log)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		checks, err := harness.Read(t.dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		runs = append(runs, harnessRun{task: t.task, dir: t.dir, logFile: t.log, output: string(output), checks: checks})
	}
	return runs, nil
}

func harnessCmd(ctx context.Context, args []string, out io.Writer) error {
	fl := flag.NewFlagSet("issues", flag.ContinueOnError)
	commit := fl.String("commit", "", "the commit release:check checked, which the issues name")
	builder := fl.String("builder", "", "the builder instance that checked it, whose reports release:log reads")
	dry := fl.Bool("dry-run", false, "print what would be done, change nothing")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *commit == "" {
		return errors.New("-commit is required")
	}
	// Run from the repository's root, as release:check does.
	runs, err := readRuns()
	if err != nil {
		return err
	}
	gh, err := repository(*dry, out)
	if err != nil {
		return err
	}
	return fileHarness(ctx, gh, runs, checkRun{commit: *commit, builder: *builder}, out)
}

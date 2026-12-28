package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/harness"
)

const sudoKey = "the key's touch is sudo's password"

func lifecycleRun(log string, checks ...harness.Check) harnessRun {
	return harnessRun{task: "test:lifecycle", dir: "_output/lifecycle", logFile: "_output/logs/test-lifecycle.log", output: log, checks: checks}
}

func onBuilder(commit string) checkRun { return checkRun{commit: commit, builder: "i-0123"} }

// A check that fails opens one issue naming the commit, the check, its detail and the end of its
// task's log; failing again comments on it; passing closes it, naming the commit that fixed it.
// A check that passes with no issue writes nothing.
func TestHarnessFailsThenPasses(t *testing.T) {
	gh := &fakeGitHub{issues: []Issue{{Number: 1, Title: "a person's bug", Body: "it crashes", Open: true}}}
	failing := harness.Check{Name: sudoKey, Status: harness.Fail, Detail: "rc=1 pam_u2f: no device"}
	boot := harness.Check{Name: "boot the disk", Status: harness.Pass}
	log := strings.Repeat("noise\n", 50) + "FAIL the key's touch is sudo's password rc=1\n7/8 passed\n"

	if err := fileHarness(t.Context(), gh, []harnessRun{lifecycleRun(log, boot, failing)}, onBuilder("aaaa111"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(gh.issues) != 2 || gh.writes != 1 {
		t.Fatalf("%d issues after %d writes, want 2 after 1", len(gh.issues), gh.writes)
	}
	opened := gh.issues[1]
	for _, want := range []string{"aaaa111", "test:lifecycle", sudoKey, "rc=1 pam_u2f: no device", "7/8 passed",
		"task release:log -- -id i-0123 -file lifecycle/report.txt", "-file logs/test-lifecycle.log"} {
		if !strings.Contains(opened.Body, want) {
			t.Errorf("the issue's body lacks %q:\n%s", want, opened.Body)
		}
	}
	if strings.Count(opened.Body, "noise") != 28 {
		t.Errorf("the body quotes %d lines of noise, want the log's last 30 lines:\n%s", strings.Count(opened.Body, "noise"), opened.Body)
	}
	if !strings.Contains(opened.Title, sudoKey) || !strings.Contains(opened.Title, "test:lifecycle") {
		t.Errorf("opened %q", opened.Title)
	}
	if !slices.Equal(opened.Labels, []string{"bug"}) {
		t.Errorf("a check that fails is labelled %v, want bug", opened.Labels)
	}

	if err := fileHarness(t.Context(), gh, []harnessRun{lifecycleRun(log, boot, failing)}, onBuilder("bbbb222"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(gh.issues) != 2 || len(gh.comments[2]) != 1 || !strings.Contains(gh.comments[2][0], "bbbb222") || !gh.issues[1].Open {
		t.Fatalf("a second failure: %d issues, comments %q", len(gh.issues), gh.comments[2])
	}

	failing.Status = harness.Pass
	if err := fileHarness(t.Context(), gh, []harnessRun{lifecycleRun(log, boot, failing)}, onBuilder("cccc333"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if gh.issues[1].Open || len(gh.comments[2]) != 2 || !strings.Contains(gh.comments[2][1], "cccc333") {
		t.Errorf("a pass left #2 open=%v, comments %q", gh.issues[1].Open, gh.comments[2])
	}
	if !gh.issues[0].Open || gh.writes != 3 {
		t.Errorf("a person's issue open=%v; %d writes, want 3", gh.issues[0].Open, gh.writes)
	}
}

// What a run did not reach keeps its issue: a task that did not start, a check a stopped run's
// report does not have, a check skipped. A check named twice fails if either failed.
func TestHarnessLeavesWhatDidNotRun(t *testing.T) {
	issue := func(n int, task, check string) Issue {
		return Issue{Number: n, Open: true, Body: "failed\n\n" + marker(verdictKey(task, check)) + "\n"}
	}
	gh := &fakeGitHub{issues: []Issue{
		issue(1, "test:lifecycle", sudoKey),
		issue(2, "test:usb", "secure boot"),
		issue(3, "test:usb", "wifi"),
		issue(4, "test:usb", "journal errors"),
	}}
	usb := harnessRun{task: "test:usb", dir: "_output/test", output: "1/3 passed\n", checks: []harness.Check{
		{Name: "boot", Status: harness.Pass},
		{Name: "wifi", Status: harness.Skip, Detail: "no radio"},
		{Name: "journal errors", Status: harness.Pass},
		{Name: "journal errors", Status: harness.Fail, Detail: "2 in journal-errors.txt"},
	}}
	var out strings.Builder
	if err := fileHarness(t.Context(), gh, []harnessRun{usb}, onBuilder("dddd444"), &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "test:usb: 1 of 4 checks failed\n" {
		t.Errorf("said %q", out.String())
	}
	for _, i := range gh.issues {
		if !i.Open || (i.Number != 4 && len(gh.comments[i.Number]) > 0) {
			t.Errorf("#%d open=%v: %q", i.Number, i.Open, gh.comments[i.Number])
		}
	}
	if len(gh.issues) != 4 || len(gh.comments[4]) != 1 || !strings.Contains(gh.comments[4][0], "2 in journal-errors.txt") {
		t.Errorf("%d issues; the check failed once of twice: comments %q", len(gh.issues), gh.comments[4])
	}
}

// verdictKey is the marker's key of a task's check, as an issue filed before carries it.
func verdictKey(task, check string) string {
	for _, v := range verdicts(harnessRun{task: task, checks: []harness.Check{{Name: check, Status: harness.Pass}}}, checkRun{}, nil) {
		if v.key != "harness:"+task {
			return v.key
		}
	}
	panic("no check's verdict")
}

// A check whose issue a person closed as not planned (a known flake, a wontfix) stays closed when
// it fails again; one closed as fixed that fails again opens anew.
func TestHarnessAfterClose(t *testing.T) {
	closed := func(n int, check string, notPlanned bool) Issue {
		return Issue{Number: n, Body: "failed\n\n" + marker(verdictKey("test:lifecycle", check)) + "\n", NotPlanned: notPlanned}
	}
	gh := &fakeGitHub{issues: []Issue{closed(1, "flaky", true), closed(2, sudoKey, false)}}
	run := lifecycleRun("end\n", harness.Check{Name: "flaky", Status: harness.Fail, Detail: "rc=1"}, harness.Check{Name: sudoKey, Status: harness.Fail, Detail: "rc=1"})
	if err := fileHarness(t.Context(), gh, []harnessRun{run}, onBuilder("3333ccc"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(gh.issues) != 3 || !strings.Contains(gh.issues[2].Title, sudoKey) || !gh.issues[2].Open || gh.issues[0].Open {
		t.Errorf("issues %+v", gh.issues)
	}
}

// A task that stopped before its report is a failure of its own, quoting the end of its log; the
// next run that writes its report closes it.
func TestHarnessStoppedBeforeItsReport(t *testing.T) {
	gh := &fakeGitHub{}
	stopped := harnessRun{task: "test:usb", dir: "_output/test", output: "task: Failed to run task \"usb\": exit status 1\n"}
	var out strings.Builder
	if err := fileHarness(t.Context(), gh, []harnessRun{stopped}, onBuilder("eeee555"), &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "test:usb: stopped before its report\n" {
		t.Errorf("said %q", out.String())
	}
	if len(gh.issues) != 1 || !strings.Contains(gh.issues[0].Title, "test:usb") || !strings.Contains(gh.issues[0].Body, `Failed to run task "usb"`) {
		t.Fatalf("opened %+v", gh.issues)
	}
	stopped.checks = []harness.Check{{Name: "boot", Status: harness.Pass}}
	if err := fileHarness(t.Context(), gh, []harnessRun{stopped}, onBuilder("ffff666"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if gh.issues[0].Open || !strings.Contains(strings.Join(gh.comments[1], ""), "ffff666") {
		t.Errorf("a run with its report left #1 open=%v, comments %q", gh.issues[0].Open, gh.comments[1])
	}
}

// More fresh failures at once than maxNewIssues open one issue for the task, listing them, while
// a failing check that has its issue is commented on; once fewer fail, each opens its own and the
// task's closes. maxNewIssues of them still open one each.
func TestHarnessTooManyFailuresOpenOne(t *testing.T) {
	var most []harness.Check
	for n := range maxNewIssues {
		most = append(most, harness.Check{Name: fmt.Sprintf("lf: rule %d", n), Status: harness.Fail, Detail: "differs"})
	}
	each := &fakeGitHub{}
	if err := fileHarness(t.Context(), each, []harnessRun{{task: "test:usb", dir: "_output/test", checks: most}}, onBuilder("1111aaa"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(each.issues) != maxNewIssues {
		t.Fatalf("%d fresh failures opened %+v", maxNewIssues, each.issues)
	}

	gh := &fakeGitHub{issues: []Issue{{Number: 1, Open: true, Body: "failed\n\n" + marker(verdictKey("test:usb", "shell")) + "\n"}}}
	checks := []harness.Check{{Name: "shell", Status: harness.Fail, Detail: "Eval never answered"}}
	for n := range maxNewIssues + 1 {
		checks = append(checks, harness.Check{Name: fmt.Sprintf("lf: rule %d", n), Status: harness.Fail, Detail: "differs"})
	}
	run := harnessRun{task: "test:usb", dir: "_output/test", output: "end\n", checks: checks}
	if err := fileHarness(t.Context(), gh, []harnessRun{run}, onBuilder("1111aaa"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(gh.issues) != 2 || len(gh.comments[1]) != 1 {
		t.Fatalf("%d issues (want #1 and the task's), comments on #1 %q", len(gh.issues), gh.comments[1])
	}
	whole := gh.issues[1]
	if !strings.Contains(whole.Title, "test:usb") || !strings.Contains(whole.Body, fmt.Sprintf("lf: rule %d", maxNewIssues)) || strings.Contains(whole.Body, "**shell**") {
		t.Errorf("the task's issue: %q\n%s", whole.Title, whole.Body)
	}
	run.checks = checks[:3]
	if err := fileHarness(t.Context(), gh, []harnessRun{run}, onBuilder("2222bbb"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(gh.issues) != 4 || gh.issues[1].Open || !gh.issues[2].Open || !gh.issues[3].Open {
		t.Errorf("after 3 failures: %+v", gh.issues)
	}
}

// From the files release:check leaves: a task with a log and a report, one with a log alone (it
// stopped), none for one that did not start; a dry run says what it would open and writes nothing.
func TestHarnessCmdReadsWhatReleaseCheckLeft(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("GITHUB_TOKEN", "")
	for _, d := range []string{"_output/test", "_output/logs"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := harness.Write("_output/test", []harness.Check{{Name: "secure boot", Status: harness.Fail, Detail: "SecureBoot disabled"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("_output/logs", "test-usb.log"), []byte("0/1 passed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := harnessCmd(t.Context(), []string{"-commit", "3333ccc", "-dry-run"}, &out); err != nil {
		t.Fatal(err)
	}
	said := out.String()
	if !strings.Contains(said, `would open "release:check: test:usb fails \"secure boot\""`) || strings.Contains(said, "test:lifecycle") {
		t.Errorf("said:\n%s", said)
	}

	if err := os.WriteFile(filepath.Join("_output/logs", "test-lifecycle.log"), []byte("no v1.version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runs, err := readRuns()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[1].task != "test:lifecycle" || runs[1].checks != nil || len(runs[0].checks) != 1 {
		t.Errorf("read %+v", runs)
	}
	if err := harnessCmd(t.Context(), []string{"-dry-run"}, io.Discard); err == nil {
		t.Error("no -commit was no error")
	}
}

// release:harness keeps each harness task's output where harness reads it, and the task's status:
// one of its own commands, not a comment or another task's.
func TestReleaseCheckKeepsTheHarnessLogs(t *testing.T) {
	cmds := taskCmds(t, "../../Taskfile.yml", "release:harness")
	for _, h := range harnessTasks {
		if want := "set -o pipefail; task " + h.task + " 2>&1 | tee " + h.log; !slices.Contains(cmds, want) {
			t.Errorf("release:harness has no command %q; its commands:\n%s", want, strings.Join(cmds, "\n"))
		}
	}
}

// taskCmds are the one-line commands of a task in a Taskfile laid out as this repository's is: the
// task a two-space key under tasks:, its cmds: at four, each command a "- " item at six. A command
// of more lines, a task: or a defer: is left out, and so is a comment.
func taskCmds(t *testing.T, file, task string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	inTasks, inTask, inCmds, found := false, false, false, false
	for line := range strings.Lines(string(b)) {
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "tasks:":
			inTasks = true
		case !inTasks:
		case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":"):
			inTask = strings.TrimSuffix(strings.TrimSpace(line), ":") == task
			found = found || inTask
			inCmds = false
		case !inTask:
		case strings.HasPrefix(line, "    ") && !strings.HasPrefix(line, "     "):
			inCmds = line == "    cmds:"
		case inCmds && strings.HasPrefix(line, "      - "):
			cmd := strings.TrimPrefix(line, "      - ")
			if !strings.HasPrefix(cmd, "task:") && !strings.HasPrefix(cmd, "defer:") && cmd != ">-" {
				cmds = append(cmds, cmd)
			}
		}
	}
	if !found {
		t.Fatalf("%s has no task %s", file, task)
	}
	return cmds
}

// What an issue quotes is cut to size: a log to its last lines, whole ones, and a check's detail to
// one line of 200 bytes; and the builder is named when one ran the check.
func TestWhatAnIssueQuotes(t *testing.T) {
	for _, c := range []struct {
		log     string
		n, size int
		want    string
	}{
		{"a\nb\nc\n\n", 2, 99, "b\nc"},
		{"a\nb", 9, 99, "a\nb"},
		{"ab\ncd", 9, 5, "ab\ncd"},
		{"ab\ncd", 9, 4, "cd"},
		{"ab\ncd", 9, 3, "cd"},
		{"abcdef", 9, 3, "def"},
	} {
		if got := tail(c.log, c.n, c.size); got != c.want {
			t.Errorf("tail(%q, %d, %d) = %q, want %q", c.log, c.n, c.size, got, c.want)
		}
	}
	whole := strings.Repeat("x", 200)
	if got := oneLine(whole); got != whole {
		t.Errorf("200 bytes became %q", got)
	}
	if got := oneLine("a\n b" + whole); got != "a b"+whole[:197]+"..." {
		t.Errorf("a long detail became %q", got)
	}
	if got := (checkRun{}).on() + onBuilder("").on(); got != " (builder i-0123)" {
		t.Errorf("the builder is named %q", got)
	}
}

// issues' status says whether it filed what it was asked to.
func TestRunsStatus(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GITHUB_REPOSITORY", "")
	var said strings.Builder
	if rc := run(t.Context(), []string{"-commit", "abc", "-dry-run"}, io.Discard, &said); rc != 0 || said.String() != "" {
		t.Errorf("a dry run exits %d: %s", rc, said.String())
	}
	if rc := run(t.Context(), nil, io.Discard, &said); rc != 1 || said.String() != "issues: -commit is required\n" {
		t.Errorf("no commit exits %d: %s", rc, said.String())
	}
}

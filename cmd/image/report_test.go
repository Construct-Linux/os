package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/account"
	"github.com/Construct-Linux/os/internal/harness"
)

// A run's report says what became of each check as cmd/issues reads it - a skip never a pass - and
// the run fails on the check that did. The file's own round trip is internal/harness's.
func TestReportWritesItsChecks(t *testing.T) {
	r := &report{dir: t.TempDir()}
	r.add("boot", true, "sshd over vsock answered")
	r.skip("boot film", "no Plymouth")
	r.add("journal errors", false, "2 in journal-errors.txt")
	if err := r.write(nil); err == nil {
		t.Error("a run with a failed check wrote no error")
	}
	got, err := harness.Read(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	// Their times are TestReportTimesEachCheck's.
	for i := range got {
		got[i].Seconds = 0
	}
	want := []harness.Check{
		{Name: "boot", Status: harness.Pass, Detail: "sshd over vsock answered"},
		{Name: "boot film", Status: harness.Skip, Detail: "no Plymouth"},
		{Name: "journal errors", Status: harness.Fail, Detail: "2 in journal-errors.txt"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v, want %+v", got, want)
	}
}

// report.json says how long the run took to each check from the one before it, from the run's
// start for the first: a slow check is found by its own seconds, not by a builder's log read every
// five minutes, and the seconds add up to the run, never to more.
func TestReportTimesEachCheck(t *testing.T) {
	written := func(r *report) (got []harness.Check, total float64) {
		t.Helper()
		if err := r.write(nil); err != nil {
			t.Fatal(err)
		}
		got, err := harness.Read(r.dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range got {
			total += c.Seconds
		}
		return got, total
	}
	began := time.Now()
	time.Sleep(100 * time.Millisecond)
	r := &report{dir: t.TempDir(), last: began}
	r.add("boot", true, "")
	r.add("shell", true, "")
	time.Sleep(200 * time.Millisecond)
	r.skip("boot film", "no Plymouth")
	got, total := written(r)
	if len(got) != 3 || got[0].Seconds < 0.1 || got[1].Seconds >= 0.1 || got[2].Seconds < 0.2 {
		t.Errorf("checks timed %+v, want boot at 0.1 s or more, shell under it, and the skip at 0.2 s or more", got)
	}
	if took := time.Since(began).Seconds(); total > took {
		t.Errorf("the checks' %.3f s are more than the run's %.3f s", total, took)
	}

	// Each rounded to the ms alone, these checks' seconds would add up to 0.303 s of a 0.3015 s run.
	_, total = written(&report{dir: t.TempDir(), results: []result{
		{name: "boot", ok: true, took: 100500 * time.Microsecond},
		{name: "shell", ok: true, took: 500 * time.Microsecond},
		{name: "boot film", ok: true, skipped: true, took: 200500 * time.Microsecond},
	}})
	if total < 0.3005 || total > 0.3015 {
		t.Errorf("checks of 0.3015 s add up to %.4f s, want 0.301", total)
	}
}

// A run that left core dumps and journal errors keeps the boot's whole journal and the errors'
// context in it, from one fetch: the whole journal over ssh is the largest thing a run reads.
func TestTheWholeJournalIsFetchedOnce(t *testing.T) {
	bin := t.TempDir()
	fetches := filepath.Join(bin, "fetches")
	ssh := "#!/bin/sh\nfor a; do last=$a; done\ncase $last in\n" +
		"'journalctl -b -q --no-pager -o short-monotonic') echo >> " + fetches + "; printf '[   11.000000] construct y[2]: before it\\n[   12.000000] construct x[1]: an error\\n' ;;\n" +
		"'journalctl -b -p err -q --no-pager -o short-monotonic') echo '[   12.000000] construct x[1]: an error' ;;\n" +
		"*'coredumpctl --no-pager --no-legend list'*) echo '      1 /usr/bin/gnome-shell' ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := &report{dir: t.TempDir()}
	r.system(&guest{cid: 1})
	b, _ := os.ReadFile(fetches)
	if n := strings.Count(string(b), "\n"); n != 1 {
		t.Errorf("the whole journal was fetched %d times", n)
	}
	for file, want := range map[string]string{"journal.txt": "before it", "journal-context.txt": "before it"} {
		if b, err := os.ReadFile(filepath.Join(r.dir, file)); err != nil || !strings.Contains(string(b), want) {
			t.Errorf("%s: %q, %v", file, b, err)
		}
	}
}

// A file the report names for a person to read - the boot's times, the journal's errors - and
// cannot write is a failure of its own, as a screenshot it cannot take is: a run whose logs went
// nowhere said nothing of it.
func TestAReportFileNotWrittenFails(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A directory that is a file: nothing can be written under it.
	dir := filepath.Join(t.TempDir(), "test")
	if err := os.WriteFile(dir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := &report{dir: dir}
	r.system(&guest{cid: 1})
	for _, file := range []string{"boot.txt", "journal-errors.txt"} {
		if !slices.ContainsFunc(r.results, func(x result) bool { return x.name == "file "+file && !x.ok }) {
			t.Errorf("%s was not written, and no check failed for it", file)
		}
	}
}

// A shell warning names the code that caused it: GJS logs an object used after its disposal and,
// on the lines after, the JavaScript stack that used it, whose frame in an extension says which
// one. Only the warnings count; their stacks are kept beside them in shell-log.txt.
func TestTheShellLogNamesTheExtension(t *testing.T) {
	bin := t.TempDir()
	ssh := "#!/bin/sh\nfor a; do last=$a; done\ncase $last in\n" +
		"*_COMM=gnome-shell*) printf 'GNOME Shell started\\n" +
		"Object Gio.DBusProxy (0x55d0), has been already disposed — impossible to access it.\\n" +
		"== Stack trace for context 0x55a1 ==\\n" +
		"#0   7ffd1 b   resource:///org/gnome/shell/misc/signalTracker.js:41 (3a1 @ 25)\\n" +
		"#1   7ffd2 b   file:///usr/share/gnome-shell/extensions/x@y.org/indicator.js:88 (3a2 @ 9)\\n" +
		"Window manager warning: unrelated\\n' ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := &report{dir: t.TempDir()}
	r.system(&guest{cid: 1})
	i := slices.IndexFunc(r.results, func(x result) bool { return x.name == "shell log" })
	if i < 0 {
		t.Fatal("no shell log check")
	}
	got := r.results[i]
	if got.ok || !strings.HasPrefix(got.detail, "1 lines") || !strings.Contains(got.detail, "x@y.org/indicator.js:88") {
		t.Errorf("shell log: ok %v, %q; want a failure of 1 line naming x@y.org/indicator.js:88", got.ok, got.detail)
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir, "shell-log.txt")); !strings.Contains(string(b), "signalTracker.js:41") || strings.Contains(string(b), "unrelated") {
		t.Errorf("shell-log.txt: %q, want the warning with its stack and nothing else", b)
	}
}

// reportStdio runs f with the process's standard output and error going to files, and answers what
// f wrote to each: what a person running the harness reads.
func reportStdio(t *testing.T, f func()) (stdout, stderr string) {
	t.Helper()
	var files [2]*os.File
	for i := range files {
		var err error
		if files[i], err = os.CreateTemp(t.TempDir(), "std"); err != nil {
			t.Fatal(err)
		}
	}
	func() {
		out, errs := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = files[0], files[1]
		defer func() { os.Stdout, os.Stderr = out, errs }()
		f()
	}()
	var got [2]string
	for i, f := range files {
		b, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		got[i] = string(b)
	}
	return got[0], got[1]
}

// The run's last line counts what ran, a skip not among them, and what of it passed.
func TestReportSaysWhatPassed(t *testing.T) {
	r := &report{dir: t.TempDir()}
	r.add("boot", true, "")
	r.add("shell", true, "")
	r.skip("boot film", "no Plymouth")
	r.add("journal errors", false, "")
	out, _ := reportStdio(t, func() { _ = r.write(nil) })
	if want := "2/3 passed, 1 skipped;"; !strings.Contains(out, want) {
		t.Errorf("the run said\n%s\nwant %q", out, want)
	}
}

// A guest's file is copied into the report as it is in the guest; one the guest cannot give, or
// gives garbled, fails a check that names it.
func TestAGuestFileIsCopied(t *testing.T) {
	newFakeVM(t, func(script string) (string, int) {
		switch script {
		case "base64 -w0 /etc/os-release":
			return "SUQ9Y29uc3RydWN0Cg==", 0
		case "base64 -w0 /etc/garbled":
			return "not base64!", 0
		}
		return "", 1
	})
	r := &report{dir: t.TempDir()}
	g := &guest{cid: 3}
	r.guestFile("/etc/os-release", "os-release", g)
	if b, err := os.ReadFile(filepath.Join(r.dir, "os-release")); err != nil || string(b) != "ID=construct\n" || len(r.results) != 0 {
		t.Errorf("os-release copied as %q (%v), checks %+v", b, err, r.results)
	}
	r.guestFile("/etc/gone", "gone", g)
	r.guestFile("/etc/garbled", "garbled", g)
	var failed []string
	for _, x := range r.results {
		if !x.ok {
			failed = append(failed, x.name)
		}
	}
	if !slices.Equal(failed, []string{"file gone", "file garbled"}) {
		t.Errorf("failed %v, want the gone file's and the garbled one's", failed)
	}
}

// systemAnswer is what the machine says, for TestTheSystemChecksNeedAnAnswer, to each command
// report.system runs: its name there, or "" for one the test does not answer.
func systemAnswer(script string) string {
	for _, c := range []struct{ name, has string }{
		{"failed", "systemctl --failed"}, {"user", "systemctl --user"}, {"dumps", "coredumpctl --no-pager --no-legend list"},
		{"errs", "journalctl -b -p err"}, {"pam", "unable to open config for"}, {"boot", "systemd-analyze time"},
		{"session", "systemd-analyze --user time"}, {"plymouth", "cat /var/log/plymouth-debug.log"},
	} {
		if strings.Contains(script, c.has) {
			return c.name
		}
	}
	if script == "journalctl -b --no-pager -o cat _COMM=gnome-shell" {
		return "shell"
	}
	return ""
}

// Each of the system's checks passes on an answer that names nothing wrong, fails on one that names
// something, and fails without an answer: a guest that no longer answers says nothing, which is not
// that nothing failed.
func TestTheSystemChecksNeedAnAnswer(t *testing.T) {
	checks := []string{"shell log", "system units", "user units", "core dumps", "pam", "journal errors", "boot time"}
	for _, c := range []struct {
		name    string
		answers map[string]string
		code    int
		// passed are the checks that pass; plymouth is what plymouth-debug.log holds, "" none.
		passed   []string
		plymouth string
	}{
		{"nothing wrong", map[string]string{"boot": "Startup finished in 5.1s\n", "session": "Startup finished in 2.2s\n"}, 0, checks, ""},
		{"something wrong", map[string]string{
			"failed": "a.service\n", "user": "b.service\n", "dumps": "      1 /usr/bin/x\n", "pam": "unable to open config for sudo\n",
			"errs": "[    1.000000] construct x[1]: one\n[    2.000000] construct y[2]: two\n", "shell": "JS ERROR: TypeError: x is null\n",
			"boot": "Startup finished in 5.1s\n", "plymouth": "plymouth's log\n",
		}, 0, []string{"boot time"}, "plymouth's log\n"},
		// A plymouth-debug.log read off a guest that then failed is no log.
		{"no answer", map[string]string{"plymouth": "half a log"}, 1, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			newFakeVM(t, func(script string) (string, int) { return c.answers[systemAnswer(script)], c.code })
			r := &report{dir: t.TempDir(), user: &account.Live}
			r.system(&guest{cid: 3})
			var passed []string
			for _, x := range r.results {
				if slices.Contains(checks, x.name) && x.ok {
					passed = append(passed, x.name)
				}
			}
			if !slices.Equal(passed, c.passed) {
				t.Errorf("passed %v, want %v: %+v", passed, c.passed, r.results)
			}
			b, err := os.ReadFile(filepath.Join(r.dir, "plymouth-debug.log"))
			if string(b) != c.plymouth || (c.plymouth == "") != (err != nil) {
				t.Errorf("plymouth-debug.log %q (%v), want %q", b, err, c.plymouth)
			}
		})
	}
}

// boot.txt holds the system's boot and, below it, the session's; the journal errors' check counts
// every line of them.
func TestTheSystemsReportFiles(t *testing.T) {
	newFakeVM(t, func(script string) (string, int) {
		return map[string]string{
			"boot": "Startup finished in 5.1s\n", "session": "Startup finished in 2.2s\n",
			"errs": "[    1.000000] construct x[1]: one\n[    2.000000] construct y[2]: two\n",
		}[systemAnswer(script)], 0
	})
	r := &report{dir: t.TempDir(), user: &account.Live}
	r.system(&guest{cid: 3})
	if b, _ := os.ReadFile(filepath.Join(r.dir, "boot.txt")); !strings.HasPrefix(string(b), "Startup finished in 5.1s\n") ||
		!strings.Contains(string(b), "== the session (live) ==\nStartup finished in 2.2s") {
		t.Errorf("boot.txt:\n%s", b)
	}
	i := slices.IndexFunc(r.results, func(x result) bool { return x.name == "journal errors" })
	if i < 0 || !strings.HasPrefix(r.results[i].detail, "2 in journal-errors.txt: [ 1.000000] construct x[1]: one") {
		t.Errorf("journal errors: %+v", r.results)
	}
}

// The shell log keeps each bug with the stack logged after it and counts the bugs; where names the
// first frame in an extension's file, from the extensions directory down, else the stack's first
// frame. A frame line too short to name a file names none.
func TestShellLog(t *testing.T) {
	for _, c := range []struct {
		name, journal string
		bugs          int
		where         string
	}{
		{"two extensions", "JS ERROR: TypeError: x is null\n" +
			"== Stack trace for context 0x55a1 ==\n" +
			"#0   7ffd1 b   resource:///org/gnome/shell/misc/signalTracker.js:41 (3a1 @ 25)\n" +
			"#1   7ffd2 b   file:///usr/share/gnome-shell/extensions/x@y.org/indicator.js:88 (3a2 @ 9)\n" +
			"#2   7ffd3 b   file:///usr/share/gnome-shell/extensions/z@w.org/extension.js:12 (3a3 @ 1)\n",
			1, "x@y.org/indicator.js:88"},
		{"the shell's own", "Could not load cursor\n" +
			"== Stack trace for context 0x55a1 ==\n" +
			"#0   7ffd1 b\n" +
			"#1   7ffd1 b   resource:///org/gnome/shell/ui/main.js:7 (3a1 @ 25)\n" +
			"#2   7ffd1 b   resource:///org/gnome/shell/ui/init.js:3 (3a1 @ 25)\n" +
			"at line 4, col 9\n",
			2, "resource:///org/gnome/shell/ui/main.js:7"},
		{"none", "GNOME Shell started\n", 0, ""},
	} {
		_, bugs, where := shellLog(c.journal)
		if bugs != c.bugs || where != c.where {
			t.Errorf("%s: %d bugs at %q, want %d at %q", c.name, bugs, where, c.bugs, c.where)
		}
	}
}

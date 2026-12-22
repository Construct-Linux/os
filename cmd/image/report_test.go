package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/harness"
)

// A run's report says what became of each check as cmd/watch reads it - a skip never a pass - and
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

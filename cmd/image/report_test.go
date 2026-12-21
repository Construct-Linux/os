package main

import (
	"reflect"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/harness"
)

// A run's report reads back through the harness package as cmd/watch reads it - every check, a
// name with ": " in it whole, a skip never a pass - and the run fails on the check that did.
func TestReportWritesItsChecks(t *testing.T) {
	r := &report{dir: t.TempDir()}
	r.add("boot", true, "sshd over vsock answered")
	r.skip("boot film", "no Plymouth")
	r.add("refuse a stick: unsigned SHA256SUMS", false, "updated: v2")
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
		{Name: "refuse a stick: unsigned SHA256SUMS", Status: harness.Fail, Detail: "updated: v2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v, want %+v", got, want)
	}
}

// report.json says how long the run took to each check from the one before it, from the run's
// start for the first: a slow check is found by its own seconds, not by a builder's log read every
// five minutes, and the seconds add up to the run.
func TestReportTimesEachCheck(t *testing.T) {
	began := time.Now()
	time.Sleep(100 * time.Millisecond)
	r := &report{dir: t.TempDir(), last: began}
	r.add("boot", true, "")
	r.add("shell", true, "")
	time.Sleep(200 * time.Millisecond)
	r.skip("boot film", "no Plymouth")
	if err := r.write(nil); err != nil {
		t.Fatal(err)
	}
	got, err := harness.Read(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Seconds < 0.1 || got[1].Seconds >= 0.1 || got[2].Seconds < 0.2 {
		t.Errorf("checks timed %+v, want boot at 0.1 s or more, shell under it, and the skip at 0.2 s or more", got)
	}
	total := 0.0
	for _, c := range got {
		total += c.Seconds
	}
	if took := time.Since(began).Seconds(); total > took {
		t.Errorf("the checks' %.3f s are more than the run's %.3f s", total, took)
	}
}

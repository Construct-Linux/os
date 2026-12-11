package main

import (
	"reflect"
	"testing"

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
	want := []harness.Check{
		{Name: "boot", Status: harness.Pass, Detail: "sshd over vsock answered"},
		{Name: "boot film", Status: harness.Skip, Detail: "no Plymouth"},
		{Name: "refuse a stick: unsigned SHA256SUMS", Status: harness.Fail, Detail: "updated: v2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v, want %+v", got, want)
	}
}

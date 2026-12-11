package harness

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// A report reads back as written, a name with ": " in it whole; a run that wrote none says so as
// fs.ErrNotExist, and a status no writer makes is refused.
func TestReport(t *testing.T) {
	dir := t.TempDir()
	checks := []Check{
		{Name: "refuse a stick: unsigned SHA256SUMS", Status: Fail, Detail: "updated: v2"},
		{Name: "boot", Status: Pass, Detail: "sshd over vsock answered"},
		{Name: "boot film", Status: Skip, Detail: "no Plymouth"},
	}
	if _, err := Read(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no report read as %v, want fs.ErrNotExist", err)
	}
	if err := Write(dir, checks); err != nil {
		t.Fatal(err)
	}
	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, checks) {
		t.Errorf("read %+v, want %+v", got, checks)
	}
	if err := os.WriteFile(filepath.Join(dir, File), []byte(`[{"name":"boot","status":"ok"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); err == nil {
		t.Error(`status "ok" was read`)
	}
}

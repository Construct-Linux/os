package fsx

import (
	"os"
	"path/filepath"
	"testing"
)

// The file is replaced whole, with its mode, its directory made; nothing is left beside it.
func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "etc", "shadow")
	if err := WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("new\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "new\n" {
		t.Fatalf("%q %v", b, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o400 {
		t.Errorf("mode %v", fi.Mode())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("left beside it: %v", entries)
	}
}

// A kernel's file holds one value and a newline: the value is read alone, from the path's
// elements joined, and one the kernel does not give reads as none.
func TestReadValue(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "product_name"), []byte(" 21VVCTO1WW \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ReadValue(dir, "product_name"); got != "21VVCTO1WW" {
		t.Errorf("ReadValue = %q", got)
	}
	if got := ReadValue(dir, "product_sku"); got != "" {
		t.Errorf("a file that is not there reads %q", got)
	}
}

package main

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// A directory keeps the first layer's header: the package that made /etc/sudoers.d private keeps
// it private when an overlay puts a file in it.
func TestMergeKeepsTheFirstLayersDirectory(t *testing.T) {
	a := tree(t, map[string]string{"etc/sudoers.d/base": "a"})
	b := tree(t, map[string]string{"etc/sudoers.d/overlay": "b"})
	if err := os.Chmod(filepath.Join(a, "etc/sudoers.d"), 0o750); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "root.tar")
	if err := merge([]layer{dirLayer{dir: a}, dirLayer{dir: b}}, dst); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			t.Fatal("etc/sudoers.d/ is not in the tar")
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "etc/sudoers.d/" {
			if h.Mode&0o777 != 0o750 {
				t.Errorf("etc/sudoers.d/ has mode %o, want the first layer's 750", h.Mode&0o777)
			}
			return
		}
	}
}

// A root merged onto a full disk is an error, not a tar cut short.
func TestMergeFailsOnAFullDisk(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip(err)
	}
	a := tree(t, map[string]string{"etc/os-release": "base"})
	if err := merge([]layer{dirLayer{dir: a}}, "/dev/full"); err == nil {
		t.Error("merge onto /dev/full passed")
	}
}

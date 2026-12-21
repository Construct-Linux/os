package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/qemu"
)

// The themes reach the guest as built: their files, directories and links, named from the
// build's top.
func TestTarGz(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "Dark", "gtk-4.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dark", "gtk-4.0", "gtk.css"), []byte("a{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Dark", filepath.Join(dir, "Default")); err != nil {
		t.Fatal(err)
	}
	enc, err := tarGz(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		got[h.Name] = string(rune(h.Typeflag)) + h.Linkname + string(body)
	}
	want := map[string]string{
		"Dark/":                string(rune(tar.TypeDir)),
		"Dark/gtk-4.0/":        string(rune(tar.TypeDir)),
		"Dark/gtk-4.0/gtk.css": string(rune(tar.TypeReg)) + "a{}",
		"Default":              string(rune(tar.TypeSymlink)) + "Dark",
	}
	if len(got) != len(want) {
		t.Errorf("entries %q, want %q", got, want)
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s: %q, want %q", n, got[n], w)
		}
	}
}

// A dev-up killed hard leaves its vm.json: no dev-up holds the directory any more, so the machine
// is gone, and dev-down says so and clears it rather than failing to reach its QMP socket. While a
// dev-up holds it, dev-down asks its machine to stop.
func TestDevDownAfterADevUpWasKilled(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	vm := []byte(`{"cid": 4, "qmp": "` + filepath.Join(devDir, "qmp.sock") + `", "scale": 2}`)
	if err := os.WriteFile(devState, vm, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := devDown(nil); err == nil || !strings.Contains(err.Error(), "no machine up") {
		t.Errorf("dev-down after a killed dev-up: %v", err)
	}
	if _, err := os.Stat(devState); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the killed dev-up's %s is left: %v", devState, err)
	}
	up, err := qemu.LockDir(devDir)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Unlock()
	if err := os.WriteFile(devState, vm, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := devDown(nil); err == nil || strings.Contains(err.Error(), "no machine up") || !strings.Contains(err.Error(), "qmp.sock") {
		t.Errorf("dev-down with a dev-up running asked no machine: %v", err)
	}
}

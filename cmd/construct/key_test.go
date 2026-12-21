package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePrograms puts first on PATH a shell script for each name, its body the script's.
func fakePrograms(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The Settings app runs construct key list --json as its person, whom device-mapper refuses
// (cryptsetup status needs root): whether /var is encrypted - whether adding a key asks for the
// password - is said all the same, from whether /dev/mapper/var is there.
func TestKeyListTellsItsPersonWhetherVarIsEncrypted(t *testing.T) {
	fakePrograms(t, map[string]string{
		"cryptsetup": "echo 'Cannot initialize device-mapper, running as non-root user.' >&2; exit 1",
	})
	for _, encrypted := range []bool{true, false} {
		root := t.TempDir()
		if encrypted {
			mapper := filepath.Join(root, "dev", "mapper")
			if err := os.MkdirAll(mapper, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(mapper, "var"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		if err := keyList(t.Context(), []string{"--json"}, &out, root); err != nil {
			t.Fatalf("encrypted %v: %v", encrypted, err)
		}
		var got struct {
			Encrypted bool `json:"encrypted"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Encrypted != encrypted {
			t.Errorf("encrypted %v: %s %v", encrypted, out.String(), err)
		}
	}
}

// Off until turned on; on and off again; removed does nothing while it is off.
func TestLockOnRemoval(t *testing.T) {
	etc := t.TempDir()
	say := func() string {
		var b strings.Builder
		if err := keyLockOnRemoval(nil, &b, etc); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(b.String())
	}
	if say() != "off" {
		t.Error("on before it was asked for")
	}
	if err := keyRemoved(t.Context(), etc); err != nil {
		t.Errorf("removed while off: %v", err)
	}
	if err := keyLockOnRemoval([]string{"on"}, io.Discard, etc); err != nil || say() != "on" {
		t.Errorf("on: %v %s", err, say())
	}
	if err := keyLockOnRemoval([]string{"off"}, io.Discard, etc); err != nil || say() != "off" {
		t.Errorf("off: %v %s", err, say())
	}
	if err := keyLockOnRemoval([]string{"maybe"}, io.Discard, etc); err == nil {
		t.Error("maybe passed")
	}
}

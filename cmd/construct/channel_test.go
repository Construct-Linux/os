package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A machine follows testing, where every release goes, until it is told otherwise; another channel
// is one the root has transfers for, written as construct-update.service's --component, and
// testing again removes it.
func TestChannel(t *testing.T) {
	root := t.TempDir()
	// As the image lays them (cmd/image transfers.go): the default component, and every channel's own.
	for _, d := range []string{"usr/lib/sysupdate.d", "usr/lib/sysupdate.stable.d", "usr/lib/sysupdate.testing.d"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := channelCmd(nil, &out, root); err != nil || out.String() != "testing (of stable, testing)\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
	if err := channelCmd([]string{"nightly"}, &out, root); err == nil {
		t.Error("a channel without transfers: no error")
	}
	if err := channelCmd([]string{"stable"}, &out, root); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, channelFile))
	if !strings.Contains(string(b), "SYSUPDATE_COMPONENT=--component=stable\n") || currentChannel(root) != "stable" {
		t.Errorf("following stable: %q", b)
	}
	if err := channelCmd([]string{"testing"}, &out, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, channelFile)); !os.IsNotExist(err) || currentChannel(root) != "testing" {
		t.Errorf("back to testing: %v", err)
	}
}

package main

import (
	"io"
	"maps"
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

// defaultComponent is the default component's transfers as systemd-sysupdate finds them
// (sysupdate.d(5)), each by its source's URL: in /etc, /run, /usr/local/lib and /usr/lib's
// sysupdate.d, a name in an earlier one hides the later ones', and a link to /dev/null masks it.
func defaultComponent(t *testing.T, root string) map[string]string {
	t.Helper()
	got, seen := map[string]string{}, map[string]bool{}
	for _, dir := range []string{"etc", "run", "usr/local/lib", "usr/lib"} {
		files, _ := filepath.Glob(filepath.Join(root, dir, "sysupdate.d", "*.transfer"))
		for _, f := range files {
			name := filepath.Base(f)
			if seen[name] {
				continue
			}
			seen[name] = true
			if target, err := os.Readlink(f); err == nil {
				if target == "/dev/null" {
					continue
				}
				f = filepath.Join(root, target)
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(b), "\n") {
				if url, ok := strings.CutPrefix(line, "Path="); ok {
					got[name] = url
				}
			}
		}
	}
	return got
}

// GNOME Software updates the machine through systemd-sysupdated's host target, which reads the
// default component alone: whatever channel the machine follows, the default component is that
// channel's transfers, a person's override of one included, and none of another channel's - also
// once a boot has emptied /run, from each start of systemd-sysupdated (construct channel --link).
func TestChannelLeadsTheDefaultComponent(t *testing.T) {
	root := t.TempDir()
	transfer := func(dir, name, url string) {
		p := filepath.Join(root, dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("[Source]\nType=url-file\nPath="+url+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	names := []string{"10-root-verity.transfer", "20-root.transfer", "90-uki.transfer"}
	for _, n := range names {
		transfer("usr/lib/sysupdate.d", n, "https://u.example/testing")
		transfer("usr/lib/sysupdate.testing.d", n, "https://u.example/testing")
		transfer("usr/lib/sysupdate.stable.d", n, "https://u.example/stable")
	}
	// One of the default's that no channel has, and a person's own source for stable's root.
	transfer("usr/lib/sysupdate.d", "30-old.transfer", "https://u.example/testing")
	transfer("etc/sysupdate.stable.d", "20-root.transfer", "https://mirror.example/stable")
	of := func(urls ...string) map[string]string {
		m := map[string]string{}
		for i, n := range names {
			m[n] = urls[i]
		}
		return m
	}
	onStable := of("https://u.example/stable", "https://mirror.example/stable", "https://u.example/stable")
	onTesting := of("https://u.example/testing", "https://u.example/testing", "https://u.example/testing")
	for _, step := range []struct {
		args []string
		want map[string]string
	}{
		{[]string{"stable"}, onStable},
		{[]string{"testing"}, onTesting},
		{[]string{"stable"}, onStable},
	} {
		if err := channelCmd(step.args, io.Discard, root); err != nil {
			t.Fatal(err)
		}
		if got := defaultComponent(t, root); !maps.Equal(got, step.want) {
			t.Errorf("following %s, the default component reads %v", step.args[0], got)
		}
	}
	// A boot: /run is empty until systemd-sysupdated starts.
	if err := os.RemoveAll(filepath.Join(root, "run")); err != nil {
		t.Fatal(err)
	}
	if err := channelCmd([]string{"--link"}, io.Discard, root); err != nil {
		t.Fatal(err)
	}
	if got := defaultComponent(t, root); !maps.Equal(got, onStable) {
		t.Errorf("after a boot, following stable, the default component reads %v", got)
	}
}

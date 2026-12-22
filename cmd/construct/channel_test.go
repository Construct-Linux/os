package main

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	out.Reset()
	if err := channelCmd([]string{"stable"}, &out, root); err != nil || !strings.HasPrefix(out.String(), "following stable: ") {
		t.Fatalf("%q %v", out.String(), err)
	}
	b, _ := os.ReadFile(filepath.Join(root, channelFile))
	if ch, err := currentChannel(root); !strings.Contains(string(b), "SYSUPDATE_COMPONENT=--component=stable\n") || ch != "stable" || err != nil {
		t.Errorf("following stable: %q %v", b, err)
	}
	if err := channelCmd([]string{"testing"}, &out, root); err != nil {
		t.Fatal(err)
	}
	if ch, err := currentChannel(root); err != nil || ch != "testing" {
		t.Errorf("back to testing: %s %v", ch, err)
	}
	if _, err := os.Stat(filepath.Join(root, channelFile)); !os.IsNotExist(err) {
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

// laidRoot is a root with the transfers cmd/image lays: the default component and each channel's
// own, every transfer reading its channel's index.
func laidRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for dir, url := range map[string]string{
		"usr/lib/sysupdate.d":         "https://u.example/testing",
		"usr/lib/sysupdate.testing.d": "https://u.example/testing",
		"usr/lib/sysupdate.stable.d":  "https://u.example/stable",
	} {
		for _, n := range []string{"10-root-verity.transfer", "20-root.transfer", "90-uki.transfer"} {
			writeFile(t, filepath.Join(root, dir, n), []byte("[Source]\nType=url-file\nPath="+url+"\n"))
		}
	}
	return root
}

// The channel file is construct channel's, and only construct channel reads it: what it did not
// write - a value in quotes, a second assignment, another setting - is refused, by construct
// channel and by --link before systemd-sysupdated or construct-update.service read the default
// component, rather than read as one channel or another. Following a channel writes it again.
func TestAChannelFileConstructChannelDidNotWriteIsRefused(t *testing.T) {
	for name, body := range map[string]string{
		"quoted":         "SYSUPDATE_COMPONENT=\"--component=stable\"\n",
		"single-quoted":  "SYSUPDATE_COMPONENT='--component=stable'\n",
		"assigned twice": "SYSUPDATE_COMPONENT=--component=stable\nSYSUPDATE_COMPONENT=--component=testing\n",
		"another":        "SYSUPDATE_COMPONENT=--component=stable\nSYSUPDATE_DEFINITIONS=/var/tmp\n",
		"none":           "# stable\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := laidRoot(t)
			writeFile(t, filepath.Join(root, channelFile), []byte(body))
			if err := channelCmd(nil, io.Discard, root); err == nil {
				t.Error("construct channel read it")
			}
			if err := channelCmd([]string{"--link"}, io.Discard, root); err == nil {
				t.Errorf("--link read it, and linked the default component to %v", defaultComponent(t, root))
			}
			if err := channelCmd([]string{"stable"}, io.Discard, root); err != nil {
				t.Fatal(err)
			}
			if got := defaultComponent(t, root)["20-root.transfer"]; got != "https://u.example/stable" {
				t.Errorf("following stable again, the default component's root reads %s", got)
			}
		})
	}
}

// systemd-sysupdated's start and construct-update.service's each link the default component
// (construct channel --link), and may at the same moment: each makes every link, and neither
// fails on the other's half-made one.
func TestLinksMadeAtOnceAreEachMade(t *testing.T) {
	root := laidRoot(t)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			for range 100 {
				if err := channelCmd([]string{"--link"}, io.Discard, root); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := defaultComponent(t, root); len(got) != 3 || got["20-root.transfer"] != "https://u.example/testing" {
		t.Errorf("the default component reads %v", got)
	}
}

// The channel file names a channel releases are offered on (update.Channels), or it is refused: a
// name of any other - a path out of the sysupdate directories among them - would have the host
// target read transfers from wherever it points, filled by whoever may write there with a source
// systemd-sysupdate takes unchecked.
func TestTheChannelFileNamesAChannelReleasesAreOfferedOn(t *testing.T) {
	for _, ch := range []string{"/../../var/tmp/evil", "beta", `"stable"`} {
		root := laidRoot(t)
		writeFile(t, filepath.Join(root, "var/tmp/evil.d/20-root.transfer"), []byte("[Source]\nType=regular-file\nPath=/var/tmp\n"))
		writeFile(t, filepath.Join(root, channelFile), []byte(channelLine+ch+"\n"))
		if err := channelCmd(nil, io.Discard, root); err == nil {
			t.Errorf("%s: construct channel read it", ch)
		}
		if err := channelCmd([]string{"--link"}, io.Discard, root); err == nil {
			t.Errorf("%s: --link read it, and linked the default component to %v", ch, defaultComponent(t, root))
		}
	}
}

// --link leaves the default component nothing but the channel's links: one to a transfer the
// channel no longer has goes, every one of them, and a link a cut-off --link left half-made is
// replaced by the whole one.
func TestLinkingTakesOutWhatTheChannelHasNot(t *testing.T) {
	root := laidRoot(t)
	at := filepath.Join(root, linkedDefault)
	for _, name := range []string{"30-old.transfer", "40-older.transfer", ".20-root.transfer.new"} {
		if err := os.MkdirAll(at, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/usr/lib/sysupdate.stable.d/"+name, filepath.Join(at, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := channelCmd([]string{"--link"}, io.Discard, root); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(at)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "10-root-verity.transfer 20-root.transfer 90-uki.transfer" {
		t.Errorf("the default component holds %v", names)
	}
	if got := defaultComponent(t, root)["20-root.transfer"]; got != "https://u.example/testing" {
		t.Errorf("the default component's root reads %s", got)
	}
}

// The machine's own channel is root's to change, and root changes it: following one writes the
// machine's /etc and links its /run.
func TestRootFollowsTheMachinesChannel(t *testing.T) {
	if !asRoot(t) {
		return
	}
	usr, etc, run := over(t, "/usr/lib"), over(t, "/etc"), over(t, "/run")
	for _, dir := range []string{"sysupdate.d", "sysupdate.stable.d", "sysupdate.testing.d"} {
		writeFile(t, filepath.Join(usr, dir, "20-root.transfer"), []byte("[Source]\nType=url-file\nPath=https://u.example/"+dir+"\n"))
	}
	var out strings.Builder
	if err := channelCmd([]string{"stable"}, &out, "/"); err != nil {
		t.Fatalf("root following stable: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(etc, "construct/channel")); err != nil || !strings.Contains(string(b), channelLine+"stable\n") {
		t.Errorf("the channel file: %q %v", b, err)
	}
	if target, err := os.Readlink(filepath.Join(run, "sysupdate.d/20-root.transfer")); err != nil || target != "/usr/lib/sysupdate.stable.d/20-root.transfer" {
		t.Errorf("the default component's root: %q %v", target, err)
	}
}

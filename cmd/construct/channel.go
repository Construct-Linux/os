package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/Construct-Linux/os/internal/fsx"
	"github.com/Construct-Linux/os/internal/update"
)

// A machine follows a channel: testing, the default sysupdate component (usr/lib/sysupdate.d), or
// another the image has transfers for (usr/lib/sysupdate.<channel>.d, cmd/image transfers.go).
// construct-update.service reads which from channelFile: systemd-sysupdate's --component, or
// nothing for testing. GNOME Software reads none of it: it updates through systemd-sysupdated's
// host target, the default component, which linkDefault makes the followed channel's.

const channelFile = "etc/construct/channel"

// channelCmd prints the channel the machine follows and those it could, or, given one, follows it
// from the next check on.
func channelCmd(args []string, w io.Writer, root string) error {
	if len(args) == 1 && args[0] == "--link" {
		return linkDefault(root)
	}
	available, err := channelsOf(root)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		fmt.Fprintf(w, "%s (of %s)\n", currentChannel(root), strings.Join(available, ", "))
		return nil
	}
	ch := args[0]
	if !slices.Contains(available, ch) {
		return fmt.Errorf("no channel %q: this release has %s", ch, strings.Join(available, ", "))
	}
	// The machine's own /etc is root's to write: said before a permission error says it less well.
	if root == "/" && os.Geteuid() != 0 {
		return errors.New("following a channel changes the machine's updates: sudo construct channel " + ch)
	}
	file := filepath.Join(root, channelFile)
	if ch == update.DefaultChannel {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		// construct-update.service reads it at every check: one cut short by a power cut would
		// have the machine follow the default channel without a word.
		body := "# Written by construct channel: the channel construct-update.service follows.\n" +
			"SYSUPDATE_COMPONENT=--component=" + ch + "\n"
		if err := fsx.WriteFile(file, []byte(body), 0o644); err != nil {
			return err
		}
	}
	if err := linkDefault(root); err != nil {
		return err
	}
	fmt.Fprintf(w, "following %s: the next check (construct-update.timer) takes its newest release\n", ch)
	return nil
}

// channelsOf are the channels the root has transfers for: each its own component, the default's
// too (cmd/image transfers.go).
func channelsOf(root string) ([]string, error) {
	dirs, err := filepath.Glob(filepath.Join(root, "usr/lib/sysupdate.*.d"))
	if err != nil {
		return nil, err
	}
	var chs []string
	for _, d := range dirs {
		chs = append(chs, strings.TrimSuffix(strings.TrimPrefix(filepath.Base(d), "sysupdate."), ".d"))
	}
	sort.Strings(chs)
	return chs, nil
}

// currentChannel is the channel channelFile names, the default without it.
func currentChannel(root string) string {
	b, err := os.ReadFile(filepath.Join(root, channelFile))
	if err != nil {
		return update.DefaultChannel
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "SYSUPDATE_COMPONENT=--component="); ok && v != "" {
			return v
		}
	}
	return update.DefaultChannel
}

// linkedDefault is where linkDefault puts the default component's transfers: /run's sysupdate.d,
// which outranks the image's own and is gone at each boot; /etc's, which outranks it, stays the
// person's.
const linkedDefault = "run/sysupdate.d"

// sysupdateDirs are where systemd-sysupdate finds a component's transfers (sysupdate.d(5)): the
// first that has a name holds the one it reads.
var sysupdateDirs = []string{"etc", "run", "usr/local/lib", "usr/lib"}

// linkDefault makes the default component - systemd-sysupdated's host target, which GNOME Software
// updates through and downloads for by itself - the followed channel's transfers: in linkedDefault,
// a link to each of the channel's, the one systemd-sysupdate reads for it, and one to /dev/null,
// a mask, for each of the image's own the channel has not. systemd-sysupdated's drop-in runs it
// before each start (construct channel --link), for the release booted.
func linkDefault(root string) error {
	links := map[string]string{}
	for _, dir := range []string{"usr/local/lib", "usr/lib"} {
		own, err := filepath.Glob(filepath.Join(root, dir, "sysupdate.d", "*.transfer"))
		if err != nil {
			return err
		}
		for _, f := range own {
			links[filepath.Base(f)] = "/dev/null"
		}
	}
	// The channel's from the last-ranked directory up: a name an earlier one has is the one read.
	for i := len(sysupdateDirs) - 1; i >= 0; i-- {
		dir := filepath.Join(sysupdateDirs[i], "sysupdate."+currentChannel(root)+".d")
		files, err := filepath.Glob(filepath.Join(root, dir, "*.transfer"))
		if err != nil {
			return err
		}
		for _, f := range files {
			links[filepath.Base(f)] = "/" + filepath.Join(dir, filepath.Base(f))
		}
	}
	at := filepath.Join(root, linkedDefault)
	if err := os.MkdirAll(at, 0o755); err != nil {
		return err
	}
	// Each link replaced whole: a systemd-sysupdate reading the directory meanwhile finds each
	// transfer the old channel's or the new one's, never none.
	for name, target := range links {
		tmp := filepath.Join(at, "."+name+".new")
		if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Symlink(target, tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, filepath.Join(at, name)); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(at)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, ok := links[e.Name()]; !ok {
			if err := os.Remove(filepath.Join(at, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

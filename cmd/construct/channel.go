package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/Construct-Linux/os/internal/fsx"
	"github.com/Construct-Linux/os/internal/update"
)

// A machine follows a channel: testing, the default sysupdate component (usr/lib/sysupdate.d), or
// another the image has transfers for (usr/lib/sysupdate.<channel>.d, cmd/image transfers.go),
// named in channelFile. Only construct reads the file: both updaters - construct-update.service,
// and GNOME Software through systemd-sysupdated's host target - read the default component, which
// linkDefault makes the followed channel's before each starts.

const channelFile = "etc/construct/channel"

// channelLine is how channelFile names the channel, the one line construct channel writes, in the
// form machines that follow stable already keep in their /etc.
const channelLine = "SYSUPDATE_COMPONENT=--component="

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
		ch, err := currentChannel(root)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "%s (of %s)\n", ch, strings.Join(available, ", "))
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
		// Read before every check: one cut short by a power cut would stop the machine's updates.
		body := "# Written by construct channel: the channel this machine's updates follow.\n" + channelLine + ch + "\n"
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

// currentChannel is the channel channelFile names, the default without it. A file construct
// channel did not write - a value in quotes, a second line, another setting, a name not of
// update.Channels - is refused, not read as one channel or another: linkDefault joins the name
// into the directory it links the host target's transfers from.
func currentChannel(root string) (string, error) {
	file := filepath.Join(root, channelFile)
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return update.DefaultChannel, nil
	}
	if err != nil {
		return "", err
	}
	var named []string
	for _, line := range strings.Split(string(b), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			named = append(named, line)
		}
	}
	if len(named) == 1 {
		if ch, ok := strings.CutPrefix(named[0], channelLine); ok && slices.Contains(update.Channels, ch) {
			return ch, nil
		}
	}
	return "", fmt.Errorf("%s is not as construct channel writes it: sudo construct channel <channel> writes it again", file)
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
// a mask, for each of the image's own the channel has not. systemd-sysupdated's drop-in and
// construct-update.service run it before each start (construct channel --link), for the release
// booted.
func linkDefault(root string) error {
	at := filepath.Join(root, linkedDefault)
	if err := os.MkdirAll(at, 0o755); err != nil {
		return err
	}
	// systemd-sysupdated's start and construct-update.service's can link at the same moment: one
	// at a time, the channel read and linked, or each removes the other's half-made link.
	d, err := os.Open(at)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := unix.Flock(int(d.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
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
	ch, err := currentChannel(root)
	if err != nil {
		return err
	}
	// The channel's from the last-ranked directory up: a name an earlier one has is the one read.
	for i := len(sysupdateDirs) - 1; i >= 0; i-- {
		dir := filepath.Join(sysupdateDirs[i], "sysupdate."+ch+".d")
		files, err := filepath.Glob(filepath.Join(root, dir, "*.transfer"))
		if err != nil {
			return err
		}
		for _, f := range files {
			links[filepath.Base(f)] = "/" + filepath.Join(dir, filepath.Base(f))
		}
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

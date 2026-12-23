package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Construct-Linux/os/internal/fsx"
	"github.com/Construct-Linux/os/internal/update"
)

// A machine follows a channel: testing, the default sysupdate component (usr/lib/sysupdate.d), or
// another the image has transfers for (usr/lib/sysupdate.<channel>.d, cmd/image transfers.go),
// named in channelFile. Only construct reads the file: both updaters - construct-update.service,
// and GNOME Software through systemd-sysupdated's host target - read the default component, which
// linkDefault makes the followed channel's before each starts, and checkDefault holds its index to
// the channel.

const channelFile = "etc/construct/channel"

// channelLine is how channelFile names the channel, the one line construct channel writes, in the
// form machines that follow stable already keep in their /etc.
const channelLine = "SYSUPDATE_COMPONENT=--component="

// channelCmd prints the channel the machine follows and those it could, or, given one, follows it
// from the next check on; --link and --check are the updaters' (linkDefault, checkDefault).
func channelCmd(args []string, w io.Writer, root string) error {
	if len(args) == 1 && args[0] == "--link" {
		return linkDefault(root, false)
	}
	if len(args) == 1 && args[0] == "--check" {
		return checkDefault(root, time.Now())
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
	if err := linkDefault(root, false); err != nil {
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
// booted. With mask, every link is to /dev/null: the default component reads none of the channel's
// transfers until the next --link.
func linkDefault(root string, mask bool) error {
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
	if mask {
		for name := range links {
			links[name] = "/dev/null"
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

// checkDefault refuses the default component's index unless it is the followed channel's and
// current (update.CheckChannel): each url-file source's, as systemd-sysupdate finds the component's
// transfers, at now. An index it cannot fetch or refuses leaves the default component masked
// (linkDefault) and is its error. construct-update.service runs it after linkDefault, and stops on
// its error; systemd-sysupdated's start too, but starts on the mask, with no transfer to read:
// failing would fail the unit whenever the machine is offline. A person's own transfer in
// /etc/sysupdate.d outranks the mask, as it outranks the links. systemd-sysupdate reads the index again, and refuses it past its day by
// itself; what it read between the two reads is the residue of the channel's check, which only
// names in the index that sysupdate matches would close (internal/update index.go).
func checkDefault(root string, now time.Time) error {
	ch, err := currentChannel(root)
	if err != nil {
		return err
	}
	sources, err := defaultSources(root)
	if err != nil {
		return err
	}
	keys, err := update.ReadKeyring(filepath.Join(root, update.KeyringPath))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, url := range sources {
		if err := update.CheckChannel(ctx, update.URLFetch(http.DefaultClient, url), keys, ch, now); err != nil {
			return errors.Join(fmt.Errorf("%s: %w", url, err), linkDefault(root, true))
		}
	}
	return nil
}

// defaultSources are the url-file sources' Path= of the default component's transfers, as
// systemd-sysupdate reads them (sysupdate.d(5)): by name, the first of sysupdateDirs that has it,
// a link followed inside root and one to /dev/null a mask.
func defaultSources(root string) ([]string, error) {
	seen, urls := map[string]bool{}, map[string]bool{}
	for _, dir := range sysupdateDirs {
		files, err := filepath.Glob(filepath.Join(root, dir, "sysupdate.d", "*.transfer"))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if seen[filepath.Base(f)] {
				continue
			}
			seen[filepath.Base(f)] = true
			if target, err := os.Readlink(f); err == nil {
				if target == "/dev/null" {
					continue
				}
				if filepath.IsAbs(target) {
					f = filepath.Join(root, target)
				}
			}
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			if url := urlSource(string(b)); url != "" {
				urls[url] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(urls)), nil
}

// urlSource is a transfer's [Source] Path= when its Type= is url-file, "" otherwise.
func urlSource(transfer string) string {
	section, typ, path := "", "", ""
	for _, line := range strings.Split(transfer, "\n") {
		line = strings.TrimSpace(line)
		switch k, v, _ := strings.Cut(line, "="); {
		case strings.HasPrefix(line, "["):
			section = line
		case section == "[Source]" && k == "Type":
			typ = v
		case section == "[Source]" && k == "Path":
			path = v
		}
	}
	if typ != "url-file" {
		return ""
	}
	return path
}

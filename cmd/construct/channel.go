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

	"github.com/ProtonMail/go-crypto/openpgp"
	"golang.org/x/sys/unix"

	"github.com/Construct-Linux/os/internal/fsx"
	"github.com/Construct-Linux/os/internal/update"
)

// A machine follows a channel: testing, the default sysupdate component (usr/lib/sysupdate.d), or
// another the image has transfers for (usr/lib/sysupdate.<channel>.d, cmd/image transfers.go),
// named in channelFile. Only construct reads the file: both updaters - construct-update.service,
// and GNOME Software through systemd-sysupdated's host target - read the default component, which
// linkChannels makes the followed channel's before each starts, once its index is the channel's.

const channelFile = "etc/construct/channel"

// channelLine is how channelFile names the channel, the one line construct channel writes, in the
// form machines that follow stable already keep in their /etc.
const channelLine = "SYSUPDATE_COMPONENT=--component="

// channelCmd prints the channel the machine follows and those it could, or, given one, follows it
// from the next check on; --link and --mask are the updaters' (linkChannels, maskChannels).
func channelCmd(args []string, w io.Writer, root string) error {
	if len(args) == 1 && args[0] == "--link" {
		return linkChannels(root, w, time.Now())
	}
	if len(args) == 1 && args[0] == "--mask" {
		return withLinksLocked(root, func() error { return maskChannels(root) })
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
	if err := linkChannels(root, w, time.Now()); err != nil {
		return fmt.Errorf("following %s, whose updates wait for an index this machine takes: %w", ch, err)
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
// update.Channels - is refused, not read as one channel or another: linkChannels joins the name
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

// linkedDefault is where linkChannels puts the default component's transfers: /run's sysupdate.d,
// which outranks the image's own and is gone at each boot; /etc's, which outranks it, stays the
// person's.
const linkedDefault = "run/sysupdate.d"

// sysupdateDirs are where systemd-sysupdate finds a component's transfers (sysupdate.d(5)): the
// first that has a name holds the one it reads.
var sysupdateDirs = []string{"etc", "run", "usr/local/lib", "usr/lib"}

// imageDirs are those of sysupdateDirs the image lays transfers in.
var imageDirs = []string{"usr/local/lib", "usr/lib"}

// links are a component's transfers in /run, each name's target: another transfer, or /dev/null,
// a mask.
type links map[string]string

// withLinksLocked runs change under the lock every change of /run's links is made under:
// systemd-sysupdated's start and construct-update.service's can link at the same moment, and each
// would remove the other's half-made links.
func withLinksLocked(root string, change func() error) error {
	at := filepath.Join(root, linkedDefault)
	if err := os.MkdirAll(at, 0o755); err != nil {
		return err
	}
	d, err := os.Open(at)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := unix.Flock(int(d.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	return change()
}

// linkChannels makes the components the machine's updaters read the followed channel's, each
// index they read checked first. Every component is masked first (maskChannels), which only a
// check that takes all of its indexes lifts: the default component, systemd-sysupdated's host target,
// which GNOME Software updates through and downloads for by itself, and construct-update.service
// updates, becomes the followed channel's transfers (in linkedDefault, a link to each of the
// channel's, and a mask over each of the image's own the channel has not); each channel's own
// component, which systemd-sysupdated offers as a target too, its own transfers again. Each index
// is the one systemd-sysupdate will read, from each url-file source (componentSources), and is
// taken only signed, naming the component's channel, and before its best-before day
// (update.CheckChannel). An index refused or out of reach leaves its component masked, and any
// other error - a channel file construct did not write, a keyring or transfer it cannot read -
// every one, until a linkChannels that takes their indexes: no component reads an index it has not
// checked. systemd-sysupdated's drop-in and construct-update.service run it before each start
// (construct channel --link), for the release booted.
func linkChannels(root string, w io.Writer, now time.Time) error {
	return withLinksLocked(root, func() error { return checkAndLink(root, w, now) })
}

// checkAndLink is linkChannels' change, under its lock.
func checkAndLink(root string, w io.Writer, now time.Time) error {
	if err := maskChannels(root); err != nil {
		return err
	}
	ch, err := currentChannel(root)
	if err != nil {
		return err
	}
	channels, err := channelsOf(root)
	if err != nil {
		return err
	}
	linked := map[string]links{"sysupdate.d": {}}
	for _, name := range transferNames(root, imageDirs, "sysupdate.d") {
		linked["sysupdate.d"][name] = "/dev/null"
	}
	// The channel's from the last-ranked directory up: a name an earlier one has is the one read.
	// /run's own are linkChannels', and are not a channel's.
	for i := len(sysupdateDirs) - 1; i >= 0; i-- {
		if sysupdateDirs[i] == "run" {
			continue
		}
		dir := filepath.Join(sysupdateDirs[i], "sysupdate."+ch+".d")
		for _, name := range transferNames(root, sysupdateDirs[i:i+1], "sysupdate."+ch+".d") {
			linked["sysupdate.d"][name] = "/" + filepath.Join(dir, name)
		}
	}
	// The channel each component's indexes must name: the default component's the followed
	// channel, each channel's own its own.
	component := map[string]string{"sysupdate.d": ch}
	for _, c := range channels {
		component["sysupdate."+c+".d"] = c
		linked["sysupdate."+c+".d"] = links{}
	}
	sources := map[string][]string{}
	for dir := range component {
		if sources[dir], err = componentSources(root, dir, linked[dir]); err != nil {
			return err
		}
	}
	var keys openpgp.KeyRing
	if slices.ContainsFunc(slices.Collect(maps.Values(sources)), func(urls []string) bool { return len(urls) > 0 }) {
		if keys, err = update.ReadKeyring(filepath.Join(root, update.KeyringPath)); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// A component whose index is refused stays masked, and the others are linked: a channel with
	// no index yet - stable, before its first release - keeps no other from the machine. Only the
	// default component's is an error, the updaters' own.
	var refused error
	for _, dir := range slices.Sorted(maps.Keys(component)) {
		err := checkSources(ctx, sources[dir], keys, component[dir], now)
		switch {
		case err == nil:
			err = setLinks(root, dir, linked[dir])
		case dir == "sysupdate.d":
			refused, err = err, nil
		default:
			fmt.Fprintf(w, "%s's own component stays masked: %v\n", component[dir], err)
			err = nil
		}
		if err != nil {
			return err
		}
	}
	return refused
}

// checkSources is nil when the index at each of urls is channel's and current at now
// (update.CheckChannel).
func checkSources(ctx context.Context, urls []string, keys openpgp.KeyRing, channel string, now time.Time) error {
	for _, url := range urls {
		if err := update.CheckChannel(ctx, update.URLFetch(http.DefaultClient, url), keys, channel, now); err != nil {
			return fmt.Errorf("%s: %w", url, err)
		}
	}
	return nil
}

// maskChannels masks every transfer of every component the image has, the default and each
// channel's, in /run: none reads an index until linkChannels has checked them all. It reads
// nothing construct channel wrote, so that nothing it could not read keeps the mask from being
// made; it is made under withLinksLocked.
func maskChannels(root string) error {
	dirs := map[string]bool{}
	for _, at := range imageDirs {
		found, err := filepath.Glob(filepath.Join(root, at, "sysupdate*.d"))
		if err != nil {
			return err
		}
		for _, d := range found {
			dirs[filepath.Base(d)] = true
		}
	}
	// The default component's own names masked, and every other link of /run's taken away: one to a
	// channel's transfer whose name the default has not reads nothing once it is gone.
	masks := map[string]links{"sysupdate.d": {}}
	for dir := range dirs {
		masks[dir] = links{}
		for _, name := range transferNames(root, imageDirs, dir) {
			masks[dir][name] = "/dev/null"
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(masks)) {
		if err := setLinks(root, dir, masks[dir]); err != nil {
			return err
		}
	}
	return nil
}

// transferNames are the names of the transfers of component dir in the directories at.
func transferNames(root string, at []string, dir string) []string {
	var names []string
	for _, a := range at {
		files, _ := filepath.Glob(filepath.Join(root, a, dir, "*.transfer"))
		for _, f := range files {
			names = append(names, filepath.Base(f))
		}
	}
	return names
}

// setLinks makes /run's transfers of component dir the links given, and nothing else: one to a
// transfer the component no longer has goes, and so does one a cut-off run left half-made. Each
// link is replaced whole: a systemd-sysupdate reading the directory meanwhile finds each transfer
// the old one or the new one, never none.
func setLinks(root, dir string, want links) error {
	at := filepath.Join(root, "run", dir)
	if err := os.MkdirAll(at, 0o755); err != nil {
		return err
	}
	for name, target := range want {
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
		if _, ok := want[e.Name()]; !ok {
			if err := os.Remove(filepath.Join(at, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// componentSources are the url-file sources' Path= of component dir's transfers as
// systemd-sysupdate will read them once /run holds run (sysupdate.d(5)): by name, the first of
// sysupdateDirs that has it, then its drop-ins (dropIns), each a link followed inside root and one
// to /dev/null a mask.
func componentSources(root, dir string, run links) ([]string, error) {
	seen, urls := map[string]bool{}, map[string]bool{}
	for _, at := range sysupdateDirs {
		// Each name's transfer, as a path inside root.
		found := run
		if at != "run" {
			found = links{}
			for _, name := range transferNames(root, []string{at}, dir) {
				found[name] = inRoot(root, "/"+filepath.Join(at, dir, name))
			}
		}
		for name, f := range found {
			if seen[name] {
				continue
			}
			seen[name] = true
			if f == "/dev/null" {
				continue
			}
			files, err := dropIns(root, dir, name)
			if err != nil {
				return nil, err
			}
			var texts []string
			for _, f := range append([]string{f}, files...) {
				b, err := os.ReadFile(filepath.Join(root, f))
				if err != nil {
					return nil, err
				}
				texts = append(texts, string(b))
			}
			url, err := urlSource(texts...)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			if url != "" {
				urls[url] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(urls)), nil
}

// inRoot is the file systemd-sysupdate reads for f, a path inside root: the target of an
// absolute link, /dev/null for a mask, or f itself, whose relative link the read follows.
func inRoot(root, f string) string {
	if target, err := os.Readlink(filepath.Join(root, f)); err == nil && filepath.IsAbs(target) {
		return target
	}
	return f
}

// dropIns are the drop-ins systemd-sysupdate reads after transfer name of component dir, in its
// order (sysupdate-transfer.c's config_parse_many_full): each <name>.d/*.conf of the component's
// sysupdateDirs, by file name, the first of the directories that has it, one masked to /dev/null
// left out.
func dropIns(root, dir, name string) ([]string, error) {
	first := map[string]string{}
	for _, at := range sysupdateDirs {
		files, err := filepath.Glob(filepath.Join(root, at, dir, name+".d", "*.conf"))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if _, ok := first[filepath.Base(f)]; !ok {
				first[filepath.Base(f)] = inRoot(root, "/"+filepath.Join(at, dir, name+".d", filepath.Base(f)))
			}
		}
	}
	var files []string
	for _, base := range slices.Sorted(maps.Keys(first)) {
		if first[base] != "/dev/null" {
			files = append(files, first[base])
		}
	}
	return files, nil
}

// urlSource is the [Source] Path= that the transfer and its drop-ins, read in order, leave when
// their Type= is url-file, "" otherwise. A line continued on the next, which systemd joins, is
// refused rather than read otherwise than it does.
func urlSource(files ...string) (string, error) {
	typ, path := "", ""
	for _, file := range files {
		section := ""
		for _, line := range strings.Split(file, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasSuffix(line, "\\") {
				return "", fmt.Errorf("a line continued: %q", line)
			}
			k, v, _ := strings.Cut(line, "=")
			switch k, v = strings.TrimSpace(k), strings.TrimSpace(v); {
			case strings.HasPrefix(line, "["):
				section = line
			case section == "[Source]" && k == "Type":
				typ = v
			case section == "[Source]" && k == "Path":
				path = v
			}
		}
	}
	if typ != "url-file" {
		return "", nil
	}
	return path, nil
}

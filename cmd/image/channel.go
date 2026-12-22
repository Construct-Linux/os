package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/Construct-Linux/os/internal/update"
)

// A channel is what machines that follow it may take: a SHA256SUMS that lists the files of a few
// releases, signed with the release key, at <updates>/<channel>/ (infra updates.tf). systemd-
// sysupdate reads it as a release's own SHA256SUMS and takes the newest version it lists; a
// version taken out of it is withdrawn (CoreOS's dead end), and promoting a release is adding its
// lines to the next channel's index. The files themselves are each release's, under
// <updates>/releases/<version>/, which the CDN redirects a channel's file to, so an index is the
// only thing a channel holds.

// channels are the channels machines follow, each its own sysupdate component
// (sysupdate.<channel>.d, construct channel). The first is also the default component, which a
// machine that names none follows: testing, which every release goes to (release:publish); stable
// has only what a person promoted, and a machine following a channel no release reaches never
// updates.
var channels = []string{"testing", "stable"}

// stickName is a version's stick at dl.<domain>, one file a version, which dl's SHA256SUMS lists
// as a channel's index lists releases.
func stickName(version string) string { return update.ImageID + "_" + version + ".raw.xz" }

// stickVersion is the version a stick's name carries (stickName), and whether name is one.
func stickVersion(name string) (string, bool) {
	v, ok := strings.CutPrefix(name, update.ImageID+"_")
	if !ok {
		return "", false
	}
	return strings.CutSuffix(v, ".raw.xz")
}

// indexKind is an index channel-index writes: the version of each file it may list, and what a
// version's files must be.
type indexKind struct {
	fileVersion func(name string) (string, bool)
	release     func(files map[string]string) error
	// owns is whether the index is the only one that names its files, so that those it no longer
	// names can go (dropped): dl's sticks; a channel's releases are in the other channels' too.
	owns bool
}

var (
	// A channel's versions are releases, each what a machine takes for one (update.Find): a root,
	// its hash tree and a kernel image, a version kept or dropped by its files' names.
	channelKind = indexKind{update.FileVersion, func(files map[string]string) error {
		_, err := update.Find(files)
		return err
	}, false}
	// dl's are sticks, one a version: a stick's name is its version's alone, and update.ParseSums
	// refuses a name twice.
	dlKind     = indexKind{stickVersion, func(map[string]string) error { return nil }, true}
	indexKinds = map[string]indexKind{"channel": channelKind, "dl": dlKind}
)

// index is a channel's SHA256SUMS: the lines of each version it lists.
type index map[string][]string

// parseIndex reads a SHA256SUMS as a machine reads a release's (update.ParseSums), by the file's
// version. A line naming anything but a file the index's kind lists is refused, and so is a version
// whose files are not one of the kind's: an index lists releases and nothing else.
func parseIndex(raw []byte, kind indexKind) (index, error) {
	sums, err := update.ParseSums(raw)
	if err != nil {
		return nil, err
	}
	versions := map[string]map[string]string{}
	for name, sum := range sums {
		v, ok := kind.fileVersion(name)
		if !ok {
			return nil, fmt.Errorf("index: %q is not a release's file", name)
		}
		// A version a build made: a release's, or a test build's time, which test:lifecycle's
		// CDN lists; KMS's release key signs no build's time (refuseKMS).
		if _, err := builtAt(v); err != nil {
			return nil, fmt.Errorf("index: %q: %w", name, err)
		}
		if versions[v] == nil {
			versions[v] = map[string]string{}
		}
		versions[v][name] = sum
	}
	idx := index{}
	for v, files := range versions {
		if err := kind.release(files); err != nil {
			return nil, fmt.Errorf("index: %s: %w", v, err)
		}
		for name, sum := range files {
			idx[v] = append(idx[v], sum+"  "+name)
		}
	}
	return idx, nil
}

// readSignedIndex is the index at path, once the signature beside it (path.gpg, as signSums
// writes one) is keys': what channel-index writes is signed with the release key, so what it reads
// must already be, or a line whoever may write the bucket put in it would come out signed.
func readSignedIndex(path string, keys openpgp.KeyRing, kind indexKind) (index, error) {
	sums, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sig, err := os.ReadFile(path + ".gpg")
	if err != nil {
		return nil, err
	}
	if err := update.Verify(keys, sums, sig); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	idx, err := parseIndex(sums, kind)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return idx, nil
}

// versions are the index's versions, newest first, compared as systemd-sysupdate does: segment
// by segment, numerically.
func (idx index) versions() []string {
	vs := make([]string, 0, len(idx))
	for v := range idx {
		vs = append(vs, v)
	}
	sort.Slice(vs, func(i, j int) bool { return update.Compare(vs[i], vs[j]) > 0 })
	return vs
}

// String is the index as SHA256SUMS, newest version first.
func (idx index) String() string {
	var b strings.Builder
	for _, v := range idx.versions() {
		lines := append([]string(nil), idx[v]...)
		sort.Strings(lines)
		for _, l := range lines {
			b.WriteString(l + "\n")
		}
	}
	return b.String()
}

// indexVersions is how many versions an index keeps (index.keep).
const indexVersions = 3

// drop takes version v out of the index, and returns its files.
func (idx index) drop(v string) (files []string) {
	for _, l := range idx[v] {
		files = append(files, strings.Fields(l)[1])
	}
	delete(idx, v)
	return files
}

// keep drops all but the newest n versions: what a machine might still need, a release to take
// and the one before it to go back to, and no more for systemd-sysupdate to consider. It returns
// the files of the versions it dropped.
func (idx index) keep(n int) (dropped []string) {
	for i, v := range idx.versions() {
		if i >= n {
			dropped = append(dropped, idx.drop(v)...)
		}
	}
	sort.Strings(dropped)
	return dropped
}

// channelIndex writes a channel's index: the current one (-current, or -new for a channel's first)
// with a release added (-add, a release's SHA256SUMS or another channel's index, with -version) or a
// version withdrawn (-withdraw), and the newest indexVersions kept; each index it reads is the
// release key's (-pubring, readSignedIndex). task release:publish and release:promote sign it
// (image sign-release) and upload it. -kind dl is the same for the sticks at dl.<domain>: its
// "dropped" lists the sticks the index no longer names, kept out or withdrawn, which the task
// deletes only after the new index is up.
func channelIndex(args []string) error {
	fl := flag.NewFlagSet("channel-index", flag.ExitOnError)
	kindName := fl.String("kind", "channel", "the index: a channel's (channel), or the sticks' at dl.<domain> (dl)")
	current := fl.String("current", "", "the channel's index now")
	first := fl.Bool("new", false, "the channel has no index yet: this is its first")
	add := fl.String("add", "", "a SHA256SUMS whose -version lines to add: a release's own, or another channel's index")
	version := fl.String("version", "", "the version -add brings, or -withdraw takes out")
	withdraw := fl.Bool("withdraw", false, "take -version out instead of adding it")
	to := fl.String("o", "", "where the new index goes (a directory: its SHA256SUMS)")
	pubring := fl.String("pubring", "", "the release key's public half (release.pgp): every index read is to be signed by it, its signature beside it (<index>.gpg)")
	_ = fl.Parse(args)
	if *version == "" || *to == "" || *pubring == "" || (*add == "") == !*withdraw {
		return errors.New("channel-index: -version, -o and -pubring, and -add or -withdraw")
	}
	// A channel is new only when someone says so: an index that could not be fetched, taken as
	// empty, would be replaced by one listing a single release, and the versions machines fall
	// back to would be gone.
	if (*current == "") == !*first {
		return errors.New("channel-index: -current, or -new for a channel's first index")
	}
	kind, ok := indexKinds[*kindName]
	if !ok {
		return fmt.Errorf("channel-index: -kind %q is neither channel nor dl", *kindName)
	}
	raw, err := os.ReadFile(*pubring)
	if err != nil {
		return err
	}
	keys, err := update.ParseKeyring(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", *pubring, err)
	}
	idx := index{}
	if *current != "" {
		if idx, err = readSignedIndex(*current, keys, kind); err != nil {
			return err
		}
	}
	var dropped []string
	if *withdraw {
		if _, ok := idx[*version]; !ok {
			return fmt.Errorf("the index does not list %s", *version)
		}
		dropped = idx.drop(*version)
	} else {
		from, err := readSignedIndex(*add, keys, kind)
		if err != nil {
			return err
		}
		lines, ok := from[*version]
		if !ok {
			return fmt.Errorf("%s does not list %s", *add, *version)
		}
		idx[*version] = lines
		dropped = idx.keep(indexVersions)
		// Older than every version kept, it was dropped at once: the index is the one already up,
		// and signing and uploading it again would say the release was offered.
		if _, ok := idx[*version]; !ok {
			return fmt.Errorf("%s is older than the %d versions the index keeps", *version, indexVersions)
		}
	}
	if err := os.MkdirAll(*to, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*to, "SHA256SUMS"), []byte(idx.String()), 0o644); err != nil {
		return err
	}
	if !kind.owns {
		return nil
	}
	var b strings.Builder
	for _, f := range dropped {
		b.WriteString(f + "\n")
	}
	return os.WriteFile(filepath.Join(*to, "dropped"), []byte(b.String()), 0o644)
}

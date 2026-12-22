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

// stickName is a version's stick at dl.<domain>, one file a version, which dl's SHA256SUMS lists
// as a channel's index lists releases.
func stickName(version string) string { return update.Label(version) + ".raw.xz" }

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

// releasePubring is the release key's public half that channel-index holds every index it reads
// to, and checks its own signature against: the repository's, which machines trust, never one its
// caller names, since what it signs with the release key is then whatever that keyring signed.
const releasePubring = "keys/release.pgp"

// channelIndex writes a channel's index: the current one (-current, or -new for a channel's first)
// with a release added (-add, a release's SHA256SUMS or another channel's index, with -version) or a
// version withdrawn (-withdraw), and the newest indexVersions kept; each index it reads is the
// release key's (releasePubring, readSignedIndex), and what it writes it signs with that key (-key)
// beside it. task release:upload-index uploads it. -kind dl is the same for the sticks at
// dl.<domain>: its "dropped" lists the sticks the index no longer names, kept out or withdrawn,
// which the task deletes only after the new index is up.
func channelIndex(args []string) error {
	c, err := indexArgs(args)
	if err != nil {
		return err
	}
	return writeIndex(c, releasePubring)
}

// indexChange is a change to a channel's index, as channel-index's flags say it.
type indexChange struct {
	kind                            indexKind
	current, add, version, out, key string
	withdraw                        bool
}

// indexArgs is the change channel-index's flags, args, ask for.
func indexArgs(args []string) (indexChange, error) {
	fl := flag.NewFlagSet("channel-index", flag.ExitOnError)
	kindName := fl.String("kind", "channel", "the index: a channel's (channel), or the sticks' at dl.<domain> (dl)")
	current := fl.String("current", "", "the channel's index now")
	first := fl.Bool("new", false, "the channel has no index yet: this is its first")
	add := fl.String("add", "", "a SHA256SUMS whose -version lines to add: a release's own, or another channel's index")
	version := fl.String("version", "", "the version -add brings, or -withdraw takes out")
	withdraw := fl.Bool("withdraw", false, "take -version out instead of adding it")
	to := fl.String("o", "", "where the new index goes (a directory: its SHA256SUMS, and SHA256SUMS.gpg)")
	ref := fl.String("key", "", "the release key, which signs the new index: a PEM file, or kms:<key>")
	_ = fl.Parse(args)
	if *version == "" || *to == "" || *ref == "" || (*add == "") == !*withdraw {
		return indexChange{}, errors.New("channel-index: -version, -o and -key, and -add or -withdraw")
	}
	// A channel is new only when someone says so: an index that could not be fetched, taken as
	// empty, would be replaced by one listing a single release, and the versions machines fall
	// back to would be gone.
	if (*current == "") == !*first {
		return indexChange{}, errors.New("channel-index: -current, or -new for a channel's first index")
	}
	kind, ok := indexKinds[*kindName]
	if !ok {
		return indexChange{}, fmt.Errorf("channel-index: -kind %q is neither channel nor dl", *kindName)
	}
	return indexChange{kind: kind, current: *current, add: *add, version: *version, out: *to, key: *ref, withdraw: *withdraw}, nil
}

// writeIndex makes c's index, each index it reads held to pubring's key, and signs it with c's
// key, checked against pubring: channel-index's against the repository's release key, the
// lifecycle harness's against its test build's.
func writeIndex(c indexChange, pubring string) error {
	raw, err := os.ReadFile(pubring)
	if err != nil {
		return err
	}
	keys, err := update.ParseKeyring(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", pubring, err)
	}
	idx := index{}
	if c.current != "" {
		if idx, err = readSignedIndex(c.current, keys, c.kind); err != nil {
			return err
		}
	}
	var dropped []string
	if c.withdraw {
		if _, ok := idx[c.version]; !ok {
			return fmt.Errorf("the index does not list %s", c.version)
		}
		dropped = idx.drop(c.version)
	} else {
		from, err := readSignedIndex(c.add, keys, c.kind)
		if err != nil {
			return err
		}
		lines, ok := from[c.version]
		if !ok {
			return fmt.Errorf("%s does not list %s", c.add, c.version)
		}
		idx[c.version] = lines
		dropped = idx.keep(indexVersions)
		// Older than every version kept, it was dropped at once: the index is the one already up,
		// and signing and uploading it again would say the release was offered.
		if _, ok := idx[c.version]; !ok {
			return fmt.Errorf("%s is older than the %d versions the index keeps", c.version, indexVersions)
		}
	}
	if err := os.MkdirAll(c.out, 0o755); err != nil {
		return err
	}
	sums := filepath.Join(c.out, update.SumsFile)
	if err := os.WriteFile(sums, []byte(idx.String()), 0o644); err != nil {
		return err
	}
	if err := signSums(c.key, pubring, sums); err != nil {
		return err
	}
	if !c.kind.owns {
		return nil
	}
	var b strings.Builder
	for _, f := range dropped {
		b.WriteString(f + "\n")
	}
	return os.WriteFile(filepath.Join(c.out, "dropped"), []byte(b.String()), 0o644)
}

package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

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
	// bound is whether the index names its channel (channelMarker): a channel's do, since every
	// channel's is signed with the one release key, and one copied to another channel's place
	// verifies there as well; dl's is the only one of its kind.
	bound bool
}

var (
	// A channel's versions are releases, each what a machine takes for one (update.Find): a root,
	// its hash tree and a kernel image, a version kept or dropped by its files' names.
	channelKind = indexKind{update.FileVersion, func(files map[string]string) error {
		_, err := update.Find(files)
		return err
	}, false, true}
	// dl's are sticks, one a version: a stick's name is its version's alone, and update.ParseSums
	// refuses a name twice.
	dlKind     = indexKind{stickVersion, func(map[string]string) error { return nil }, true, false}
	indexKinds = map[string]indexKind{"channel": channelKind, "dl": dlKind}
)

// index is a channel's SHA256SUMS: the lines of each version it lists.
type index map[string][]string

// channelMarker starts the line that names a channel's index's channel, inside what the release
// key signs: CONSTRUCT-CHANNEL-<channel>, with the digest of an empty file, as systemd-sysupdate's
// own BEST-BEFORE-<date> markers carry. systemd-sysupdate takes from SHA256SUMS only the names a
// transfer's MatchPattern matches, and no transfer matches this one: a machine checks nothing of
// it, and what refuses another channel's index as this one's is channel-index, which would
// otherwise sign it.
const channelMarker = "CONSTRUCT-CHANNEL-"

// emptySum is the SHA-256 of nothing, the digest of a marker line.
const emptySum = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// parseIndex reads a SHA256SUMS as a machine reads a release's (update.ParseSums), by the file's
// version, and the channel a bound kind's names. A line naming anything but a file the index's kind
// lists or its one channel is refused, and so is a version whose files are not one of the kind's: an
// index lists releases and nothing else. A channel's index that names no channel is testing's: every
// one signed before indexes named their channel was, since stable never had an index then; it can
// go once testing's index names it.
func parseIndex(raw []byte, kind indexKind) (index, string, error) {
	sums, err := update.ParseSums(raw)
	if err != nil {
		return nil, "", err
	}
	channel := ""
	versions := map[string]map[string]string{}
	for name, sum := range sums {
		if ch, ok := strings.CutPrefix(name, channelMarker); ok && kind.bound {
			if !slices.Contains(update.Channels, ch) || sum != emptySum || channel != "" {
				return nil, "", fmt.Errorf("index: %q does not name its one channel", name)
			}
			channel = ch
			continue
		}
		v, ok := kind.fileVersion(name)
		if !ok {
			return nil, "", fmt.Errorf("index: %q is not a release's file", name)
		}
		// A version a build made: a release's, or a test build's time, which test:lifecycle's
		// CDN lists; KMS's release key signs no build's time (refuseKMS).
		if _, err := builtAt(v); err != nil {
			return nil, "", fmt.Errorf("index: %q: %w", name, err)
		}
		if versions[v] == nil {
			versions[v] = map[string]string{}
		}
		versions[v][name] = sum
	}
	idx := index{}
	for v, files := range versions {
		if err := kind.release(files); err != nil {
			return nil, "", fmt.Errorf("index: %s: %w", v, err)
		}
		for name, sum := range files {
			idx[v] = append(idx[v], sum+"  "+name)
		}
	}
	if kind.bound && channel == "" {
		channel = update.DefaultChannel
	}
	return idx, channel, nil
}

// readSignedIndex is the index at path, once the signature beside it (path.gpg, as signSums
// writes one) is keys': what channel-index writes is signed with the release key, so what it reads
// must already be, or a line whoever may write the bucket put in it would come out signed. It
// answers the channel the index names too (parseIndex).
func readSignedIndex(path string, keys openpgp.KeyRing, kind indexKind) (index, string, error) {
	sums, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	sig, err := os.ReadFile(path + ".gpg")
	if err != nil {
		return nil, "", err
	}
	if err := update.Verify(keys, sums, sig); err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	idx, channel, err := parseIndex(sums, kind)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	return idx, channel, nil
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

// sums is the index as SHA256SUMS, newest version first, and after them the line naming channel,
// when the index is a channel's.
func (idx index) sums(channel string) string {
	var b strings.Builder
	for _, v := range idx.versions() {
		lines := append([]string(nil), idx[v]...)
		sort.Strings(lines)
		for _, l := range lines {
			b.WriteString(l + "\n")
		}
	}
	if channel != "" {
		b.WriteString(emptySum + "  " + channelMarker + channel + "\n")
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

// channelIndex writes a channel's index (-channel): the current one (-current, or -new for a channel's first)
// with a release added (-add, a release's SHA256SUMS or another channel's index, with -version) or a
// version withdrawn (-withdraw), and the newest indexVersions kept; each index it reads is the
// release key's (releasePubring, readSignedIndex), and what it writes it signs with that key (-key)
// beside it. -kind dl is the same for the sticks at dl.<domain>: its "dropped" lists the sticks the
// index no longer names, kept out or withdrawn. With -bucket it changes the index the dist bucket
// holds, at updates/<channel> or dl, as task release:index does (putIndex); -check makes the index and signs and writes
// nothing, refusing what the change would refuse.
func channelIndex(args []string) error {
	c, err := indexArgs(args)
	if err != nil {
		return err
	}
	if c.bucket != "" {
		return putIndex(c, releasePubring)
	}
	return writeIndex(c, releasePubring)
}

// indexChange is a change to a channel's index, as channel-index's flags say it.
type indexChange struct {
	kind                            indexKind
	current, add, version, out, key string
	// channel is the channel whose index it is, which the index it is made from must name and the
	// one it makes names; none for dl's.
	channel string
	// bucket and at are where the index is in the dist bucket, with -bucket.
	bucket, at             string
	withdraw, first, check bool
	// withdrawn are the versions no index is signed with again (withdrawnVersions).
	withdrawn map[string]bool
}

// indexArgs is the change channel-index's flags, args, ask for.
func indexArgs(args []string) (indexChange, error) {
	fl := flag.NewFlagSet("channel-index", flag.ExitOnError)
	kindName := fl.String("kind", "channel", "the index: a channel's (channel), or the sticks' at dl.<domain> (dl)")
	channel := fl.String("channel", "", "the channel whose index it is, with -kind channel")
	current := fl.String("current", "", "the channel's index now")
	first := fl.Bool("new", false, "the channel has no index yet: this is its first")
	add := fl.String("add", "", "a SHA256SUMS whose -version lines to add: a release's own, or another channel's index")
	version := fl.String("version", "", "the version -add brings, or -withdraw takes out")
	withdraw := fl.Bool("withdraw", false, "take -version out instead of adding it")
	to := fl.String("o", "", "where the new index goes (a directory: its SHA256SUMS, and SHA256SUMS.gpg)")
	ref := fl.String("key", "", "the release key, which signs the new index: a PEM file, or kms:<key>")
	bucket := fl.String("bucket", "", "the dist bucket whose index to change, instead of -current's")
	check := fl.Bool("check", false, "make the index, refusing what the change would, and sign and write nothing")
	_ = fl.Parse(args)
	if *version == "" || *to == "" || (*ref == "" && !*check) || (*add == "") == !*withdraw {
		return indexChange{}, errors.New("channel-index: -version, -o and -key (but with -check), and -add or -withdraw")
	}
	// A channel is new only when someone says so: an index that could not be fetched, taken as
	// empty, would be replaced by one listing a single release, and the versions machines fall
	// back to would be gone.
	switch {
	case *bucket != "" && *current != "":
		return indexChange{}, errors.New("channel-index: -bucket reads the index it changes, not -current")
	case *bucket == "" && (*current == "") == !*first:
		return indexChange{}, errors.New("channel-index: -current, or -new for a channel's first index")
	}
	kind, ok := indexKinds[*kindName]
	if !ok {
		return indexChange{}, fmt.Errorf("channel-index: -kind %q is neither channel nor dl", *kindName)
	}
	at := "dl"
	if kind.bound {
		if !slices.Contains(update.Channels, *channel) {
			return indexChange{}, fmt.Errorf("channel-index: -channel %q is none of %s", *channel, strings.Join(update.Channels, ", "))
		}
		at = "updates/" + *channel
	} else if *channel != "" {
		return indexChange{}, errors.New("channel-index: -channel names a channel's index, not dl's")
	}
	return indexChange{kind: kind, current: *current, add: *add, version: *version, out: *to, key: *ref, channel: *channel,
		bucket: *bucket, at: at, withdraw: *withdraw, first: *first, check: *check}, nil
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
		var channel string
		if idx, channel, err = readSignedIndex(c.current, keys, c.kind); err != nil {
			return err
		}
		// Another channel's index, signed and copied to this one's place, would come out signed
		// as this one's with the other's releases in it.
		if channel != c.channel {
			return fmt.Errorf("%s is %s's index, not %s's", c.current, channel, c.channel)
		}
	}
	var dropped []string
	if c.withdraw {
		if _, ok := idx[c.version]; !ok {
			return fmt.Errorf("the index does not list %s", c.version)
		}
		dropped = idx.drop(c.version)
	} else {
		from, _, err := readSignedIndex(c.add, keys, c.kind)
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
	for _, v := range idx.versions() {
		if c.withdrawn[v] {
			return fmt.Errorf("the index would list %s, which was withdrawn (refs/tags/withdrawn/v%s): the one it is made from is from before, put back; task release:withdraw VERSION=%s takes it out again", v, v, v)
		}
	}
	if c.check {
		return nil
	}
	if err := os.MkdirAll(c.out, 0o755); err != nil {
		return err
	}
	sums := filepath.Join(c.out, update.SumsFile)
	if err := os.WriteFile(sums, []byte(idx.sums(c.channel)), 0o644); err != nil {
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

// indexTries is how many times putIndex reads an index and makes its change before it gives up:
// once more each time another change went up between its read and its write, or the index it read
// was between its writer's two puts.
const indexTries = 6

// indexPause is how long putIndex waits before it reads again an index its signature is not over,
// doubled each time: the other writer's put of a signature, a kilobyte, takes well under the
// pauses' 3 s.
const indexPause = 100 * time.Millisecond

// indexSleep is time.Sleep, which a test of putIndex's pauses records them by instead.
var indexSleep = time.Sleep

// putIndex makes c's change to the index the bucket holds at c.at and puts it up only over the
// index it was made from, with S3's conditional writes: a change made from an index another change
// replaced meanwhile - a withdrawal, a release published or promoted at once - would undo that
// change, so it is made again from the index that replaced it. SHA256SUMS goes up first, on that
// condition, and its signature after it: a reader between the two gets a pair that does not
// verify, which a machine refuses and tries again later, and which putIndex reads again until it
// does. A channel's first index (-new) goes up only where there is none. dl's sticks the index no
// longer names go once it and its signature are up.
func putIndex(c indexChange, pubring string) error {
	raw, err := os.ReadFile(pubring)
	if err != nil {
		return err
	}
	keys, err := update.ParseKeyring(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", pubring, err)
	}
	if err := os.MkdirAll(c.out, 0o755); err != nil {
		return err
	}
	if c.withdrawn, err = withdrawnVersions(); err != nil {
		return err
	}
	where := "s3://" + c.bucket + "/" + c.at
	sums, sig := path.Join(c.at, update.SumsFile), path.Join(c.at, update.SignatureFile)
	pause := indexPause
	// last is why the try before this one made no change: the last try's is putIndex's error.
	var last error
	for range indexTries {
		if errors.Is(last, errUnsigned) {
			indexSleep(pause)
			pause *= 2
		}
		condition := []string{"--if-none-match", "*"}
		if !c.first {
			c.current = filepath.Join(c.out, "current")
			etag, err := readBucketIndex(c.bucket, sums, sig, c.current, keys)
			if err != nil {
				last = fmt.Errorf("%s: %w", where, err)
				if errors.Is(err, errUnsigned) {
					continue
				}
				return last
			}
			condition = []string{"--if-match", etag}
		}
		if err := writeIndex(c, pubring); err != nil || c.check {
			return err
		}
		err := s3Put(c.bucket, sums, filepath.Join(c.out, update.SumsFile), condition...)
		if errors.Is(err, errIndexChanged) {
			if c.first {
				return fmt.Errorf("%s has an index: -new is a channel's first", where)
			}
			// Read again at once: the index that replaced it is up, its signature at most a put
			// behind it.
			last = err
			continue
		}
		if err != nil {
			return err
		}
		if err := s3Put(c.bucket, sig, filepath.Join(c.out, update.SignatureFile)); err != nil {
			return err
		}
		if !c.kind.owns {
			return nil
		}
		dropped, err := os.ReadFile(filepath.Join(c.out, "dropped"))
		if err != nil {
			return err
		}
		for _, f := range strings.Fields(string(dropped)) {
			if err := s3Delete(c.bucket, path.Join(c.at, f)); err != nil {
				return err
			}
		}
		return nil
	}
	return last
}

// withdrawnVersions are the versions release:withdraw took out, as it records them in the
// repository's tags (refs/tags/withdrawn/v<version>): an index is signed, and so is the one from
// before a withdrawal, which whoever may write the bucket can put back, and a builder keeps nothing
// of what it last signed. The tags are GitHub's, out of the bucket's reach. With no answer, no
// index is made.
func withdrawnVersions() (map[string]bool, error) {
	said, err := output(exec.Command("git", "ls-remote", "--tags", "origin", "refs/tags/withdrawn/v*"))
	if err != nil {
		return nil, fmt.Errorf("the withdrawn versions: %w", err)
	}
	withdrawn := map[string]bool{}
	for _, line := range strings.Split(said, "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			if v, ok := strings.CutPrefix(strings.TrimSuffix(f[1], "^{}"), "refs/tags/withdrawn/v"); ok {
				withdrawn[v] = true
			}
		}
	}
	return withdrawn, nil
}

// errUnsigned is an index in the bucket whose signature beside it is missing or not over it.
var errUnsigned = errors.New("the index and its signature do not verify together")

// readBucketIndex fetches the index at key sums and its signature at sig into file and file.gpg,
// and answers the index's ETag once the signature is over it: an index another change replaced
// after it was read has another.
func readBucketIndex(bucket, sums, sig, file string, keys openpgp.KeyRing) (string, error) {
	etag, found, err := s3Get(bucket, sums, file)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("no index: -new for a channel's first")
	}
	if _, found, err := s3Get(bucket, sig, file+".gpg"); err != nil || !found {
		return "", cmp.Or(err, fmt.Errorf("%w: no %s", errUnsigned, sig))
	}
	index, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	signature, err := os.ReadFile(file + ".gpg")
	if err != nil {
		return "", err
	}
	if err := update.Verify(keys, index, signature); err != nil {
		return "", fmt.Errorf("%w: %v", errUnsigned, err)
	}
	return etag, nil
}

// errIndexChanged is a put on a condition the object no longer met: S3's 412, or the 409 of a
// conditional put that raced another.
var errIndexChanged = errors.New("changed since it was read")

// s3Get fetches s3://bucket/key into file and answers its ETag, and whether there is one.
func s3Get(bucket, key, file string) (etag string, found bool, err error) {
	said, err := output(exec.Command("aws", "s3api", "get-object", "--bucket", bucket, "--key", key, "--output", "json", file))
	if err != nil {
		if strings.Contains(err.Error(), "(NoSuchKey)") {
			return "", false, nil
		}
		return "", false, err
	}
	var obj struct{ ETag string }
	if err := json.Unmarshal([]byte(said), &obj); err != nil || obj.ETag == "" {
		return "", false, fmt.Errorf("s3://%s/%s: no ETag in %q", bucket, key, said)
	}
	return obj.ETag, true, nil
}

// s3Put puts file at s3://bucket/key, on condition (aws s3api put-object's --if-match or
// --if-none-match), or on none.
func s3Put(bucket, key, file string, condition ...string) error {
	args := append([]string{"s3api", "put-object", "--bucket", bucket, "--key", key, "--body", file, "--output", "json"}, condition...)
	if _, err := output(exec.Command("aws", args...)); err != nil {
		if strings.Contains(err.Error(), "(PreconditionFailed)") || strings.Contains(err.Error(), "(ConditionalRequestConflict)") {
			return fmt.Errorf("s3://%s/%s: %w", bucket, key, errIndexChanged)
		}
		return err
	}
	return nil
}

func s3Delete(bucket, key string) error {
	_, err := output(exec.Command("aws", "s3api", "delete-object", "--bucket", bucket, "--key", key, "--output", "json"))
	return err
}

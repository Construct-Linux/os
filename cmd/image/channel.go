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
	// bound is whether the index names its channel (update.Markers): a channel's do, since every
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

// parseIndex reads a SHA256SUMS as a machine reads a release's (update.ParseSums), by the file's
// version, and the markers a bound kind's carries (update.TakeMarkers). A line naming anything but
// a file the index's kind lists or a bound kind's markers is refused, and so is a version whose
// files are not one of the kind's: an index lists releases and nothing else. A channel's index that
// names no channel is testing's: every one signed before indexes named their channel was, since
// stable never had an index then. It goes once testing's live index is dated: writeIndex takes an
// undated one only while it lists the newest release, which none does once a dated one lists a
// newer.
func parseIndex(raw []byte, kind indexKind) (index, update.Markers, error) {
	sums, err := update.ParseSums(raw)
	if err != nil {
		return nil, update.Markers{}, err
	}
	var markers update.Markers
	if kind.bound {
		if markers, err = update.TakeMarkers(sums); err != nil {
			return nil, update.Markers{}, fmt.Errorf("index: %w", err)
		}
	}
	versions := map[string]map[string]string{}
	for name, sum := range sums {
		v, ok := kind.fileVersion(name)
		if !ok {
			return nil, update.Markers{}, fmt.Errorf("index: %q is not a release's file", name)
		}
		// A version a build made: a release's, or a test build's time, which test:lifecycle's
		// CDN lists; KMS's release key signs no build's time (refuseKMS).
		if _, err := builtAt(v); err != nil {
			return nil, update.Markers{}, fmt.Errorf("index: %q: %w", name, err)
		}
		if versions[v] == nil {
			versions[v] = map[string]string{}
		}
		versions[v][name] = sum
	}
	idx := index{}
	for v, files := range versions {
		if err := kind.release(files); err != nil {
			return nil, update.Markers{}, fmt.Errorf("index: %s: %w", v, err)
		}
		for name, sum := range files {
			idx[v] = append(idx[v], sum+"  "+name)
		}
	}
	if kind.bound && markers.Channel == "" {
		markers.Channel = update.DefaultChannel
	}
	return idx, markers, nil
}

// readSignedIndex is the index at path, once the signature beside it (path.gpg, as signSums
// writes one) is keys': what channel-index writes is signed with the release key, so what it reads
// must already be, or a line whoever may write the bucket put in it would come out signed. It
// answers the index's markers too (parseIndex).
func readSignedIndex(path string, keys openpgp.KeyRing, kind indexKind) (index, update.Markers, error) {
	sums, err := os.ReadFile(path)
	if err != nil {
		return nil, update.Markers{}, err
	}
	sig, err := os.ReadFile(path + ".gpg")
	if err != nil {
		return nil, update.Markers{}, err
	}
	if err := update.Verify(keys, sums, sig); err != nil {
		return nil, update.Markers{}, fmt.Errorf("%s: %w", path, err)
	}
	idx, markers, err := parseIndex(sums, kind)
	if err != nil {
		return nil, update.Markers{}, fmt.Errorf("%s: %w", path, err)
	}
	return idx, markers, nil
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

// sums is the index as SHA256SUMS, newest version first, and after them, when the index is a
// channel's, its markers (update.Markers).
func (idx index) sums(markers update.Markers) string {
	var b strings.Builder
	for _, v := range idx.versions() {
		lines := append([]string(nil), idx[v]...)
		sort.Strings(lines)
		for _, l := range lines {
			b.WriteString(l + "\n")
		}
	}
	if markers.Channel != "" {
		b.WriteString(markers.Lines())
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

// channelIndex writes a channel's index (-channel): the current one (-current, or -new for a
// channel's first) with a release added (-add, a release's SHA256SUMS or another channel's index,
// with -version), a version withdrawn (-withdraw), or as it is (-resign), and the newest
// indexVersions kept, current for update.IndexLife; a version the index does not list is withdrawn
// already, and nothing is written. Each index it reads is the release key's (releasePubring,
// readSignedIndex), and what it writes it signs with that key (-key) beside it. -kind dl is the
// same for the sticks at dl.<domain>: its "dropped" lists the sticks the index no longer names,
// kept out or withdrawn. With -bucket it changes the index the dist bucket holds, at
// updates/<channel> or dl, as image release does (putIndex); -check makes the index and signs and
// writes nothing, refusing what the change would refuse.
func channelIndex(args []string) error {
	c, err := indexArgs(args)
	if err != nil {
		return err
	}
	if c.bucket != "" {
		err = putIndex(c, releasePubring)
	} else {
		err = writeIndex(c, releasePubring)
	}
	if errors.Is(err, errNotListed) {
		fmt.Printf("channel-index: %v: nothing to take out\n", err)
		return nil
	}
	return err
}

// errNotListed is a withdrawal of a version the index does not list: one that never reached it, a
// publish that failed after its record, or one taken out before.
var errNotListed = errors.New("the index does not list it")

// indexChange is a change to a channel's index, as channel-index's flags say it.
type indexChange struct {
	kind                            indexKind
	current, add, version, out, key string
	// channel is the channel whose index it is, which the index it is made from must name and the
	// one it makes names; none for dl's.
	channel string
	// bucket and at are where the index is in the dist bucket, with -bucket.
	bucket, at string
	// resign signs the index again as it is, with a new best-before day: a channel no release or
	// withdrawal reaches for update.IndexLife would otherwise be refused by every machine.
	withdraw, resign, first, check bool
	// record is what the repository's tags say each channel was given and what was withdrawn
	// (recordedReleases); the lifecycle harness's indexes, which no tag records, have none.
	record releaseRecord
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
	resign := fl.Bool("resign", false, "sign the index again as it is, without -version, -add or -withdraw")
	to := fl.String("o", "", "where the new index goes (a directory: its SHA256SUMS, and SHA256SUMS.gpg)")
	ref := fl.String("key", "", "the release key, which signs the new index: a PEM file, or kms:<key>")
	bucket := fl.String("bucket", "", "the dist bucket whose index to change, instead of -current's")
	check := fl.Bool("check", false, "make the index, refusing what the change would, and sign and write nothing")
	_ = fl.Parse(args)
	if *to == "" || (*ref == "" && !*check) || (*version == "") != *resign || *resign == (*add != "" || *withdraw) || *add != "" && *withdraw {
		return indexChange{}, errors.New("channel-index: -o and -key (but with -check), and -add or -withdraw with -version, or -resign alone")
	}
	// A channel is new only when someone says so: an index that could not be fetched, taken as
	// empty, would be replaced by one listing a single release, and the versions machines fall
	// back to would be gone.
	switch {
	case *bucket != "" && *current != "":
		return indexChange{}, errors.New("channel-index: -bucket reads the index it changes, not -current")
	case *bucket == "" && (*current == "") == !*first:
		return indexChange{}, errors.New("channel-index: -current, or -new for a channel's first index")
	case *resign && *first:
		return indexChange{}, errors.New("channel-index: -resign signs an index there is, not a first")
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
	} else if *resign {
		return indexChange{}, errors.New("channel-index: -resign is a channel's: dl's index names no best-before day")
	}
	return indexChange{kind: kind, current: *current, add: *add, version: *version, out: *to, key: *ref, channel: *channel,
		bucket: *bucket, at: at, withdraw: *withdraw, resign: *resign, first: *first, check: *check}, nil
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
		var markers update.Markers
		if idx, markers, err = readSignedIndex(c.current, keys, c.kind); err != nil {
			return err
		}
		// Another channel's index, signed and copied to this one's place, would come out signed
		// as this one's with the other's releases in it.
		if markers.Channel != c.channel {
			return fmt.Errorf("%s is %s's index, not %s's", c.current, markers.Channel, c.channel)
		}
		if c.kind.bound {
			if err := c.record.holds(c.channel, c.version, idx, markers); err != nil {
				return fmt.Errorf("%s: %w", c.current, err)
			}
		}
	}
	var dropped []string
	switch {
	case c.resign:
	case c.withdraw:
		if _, ok := idx[c.version]; !ok {
			return fmt.Errorf("%s: %w", c.version, errNotListed)
		}
		dropped = idx.drop(c.version)
	default:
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
		if c.record.withdrawn[v] {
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
	if err := os.WriteFile(sums, []byte(idx.sums(update.MarkersAt(c.channel, time.Now()))), 0o644); err != nil {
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
	if c.record, err = recordedReleases(); err != nil {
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

// releaseRecord is what the repository's tags say of the releases, out of reach of whoever may
// write the bucket: an index is signed, and so is every one from before, which they can put back,
// and a builder keeps nothing of what it last signed.
type releaseRecord struct {
	// offered are the versions each channel was given, each recorded as <channel>/v<version> just
	// before its index went up: testing's by publish, another's by promote.
	offered map[string][]string
	// reserved are the versions publish took (v<version>), recorded before anything is uploaded,
	// so a publish that fails after it leaves a version no index lists: a reservation is not a
	// release given. It is the record of an index from before indexes were dated (holds).
	reserved []string
	// withdrawn are the versions release:withdraw took out (withdrawn/v<version>), which no index
	// is signed with again.
	withdrawn map[string]bool
}

// recordTag is the tag that records version given to channel (releaseRecord).
func recordTag(channel, version string) string { return "refs/tags/" + channel + "/v" + version }

// recordedReleases is the record origin's tags hold. With no answer, no index is made.
func recordedReleases() (releaseRecord, error) {
	said, err := output(exec.Command("git", "ls-remote", "--tags", "origin"))
	if err != nil {
		return releaseRecord{}, fmt.Errorf("the releases' record: %w", err)
	}
	r := releaseRecord{offered: map[string][]string{}, withdrawn: map[string]bool{}}
	for _, line := range strings.Split(said, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || strings.HasSuffix(f[1], "^{}") {
			continue
		}
		if v, ok := strings.CutPrefix(f[1], "refs/tags/withdrawn/v"); ok {
			r.withdrawn[v] = true
			continue
		}
		if v, ok := strings.CutPrefix(f[1], "refs/tags/v"); ok {
			r.reserved = append(r.reserved, v)
			continue
		}
		for _, ch := range update.Channels {
			if v, ok := strings.CutPrefix(f[1], recordTag(ch, "")); ok {
				r.offered[ch] = append(r.offered[ch], v)
			}
		}
	}
	return r, nil
}

// holds is nil when idx, channel's index now, lists a release no older than the newest the record
// says channel was given, not withdrawn and other than adding, the version a change brings: an
// index put back from before that release does not, and a change made from it would sign it again
// as current, rolling machines back past it or, every release since added to it, keeping them from
// it. A version is recorded given just before its index goes up, so that a change that fails
// earlier leaves none: only a failed put of the index itself leaves a record the index lacks, which
// release:withdraw of the version clears.
//
// An index from before indexes were dated (no best-before day) is testing's, signed when every
// version reserved went into it, so it is held to the reservations instead, and taken only with
// one: it is then the last index signed undated, since every index since lists a newer release.
// That is how testing's live index, signed before, gets its first dated one; stable had none.
func (r releaseRecord) holds(channel, adding string, idx index, markers update.Markers) error {
	record, recorded := r.offered[channel], recordTag(channel, "")
	if markers.BestBefore.IsZero() {
		if channel != update.DefaultChannel {
			return fmt.Errorf("an index from before indexes were dated at %s's place, which never had one", channel)
		}
		record, recorded = r.reserved, "refs/tags/v"
	}
	given := slices.DeleteFunc(slices.Clone(record), func(v string) bool { return r.withdrawn[v] || v == adding })
	if len(given) == 0 {
		if markers.BestBefore.IsZero() {
			return fmt.Errorf("an index from before indexes were dated, and no release recorded given to %s", channel)
		}
		return nil
	}
	newest := slices.MaxFunc(given, update.Compare)
	if vs := idx.versions(); len(vs) == 0 || update.Compare(vs[0], newest) < 0 {
		return fmt.Errorf("the index lists nothing as new as %s, the newest release given to %s (%s): it is from before, put back, or the release never reached it, a change that failed (task release:withdraw VERSION=%s CHANNEL=%s records it withdrawn)",
			newest, channel, strings.TrimPrefix(recorded+newest, "refs/tags/"), newest, channel)
	}
	return nil
}

// errNoIndex is a channel with no index in the bucket.
var errNoIndex = errors.New("no index: -new for a channel's first")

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
		return "", errNoIndex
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

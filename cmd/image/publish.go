package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Construct-Linux/os/internal/update"
)

// What a release's builder and a person change in the dist bucket and on GitHub: a release
// published, promoted from one channel to the next, or withdrawn, and every channel's index signed
// again as it is. aws and gh are the only programs
// they run; each index goes through channel-index, which reads it, changes it and puts it up only
// over the index it read (putIndex).

// releaseChange is a release's change, as the flags of image release say it.
type releaseChange struct {
	version, bucket, key string
	// first is whether the indexes the change adds to have none yet (-new).
	first bool
	// token is whether gh asks construct-github-token for its GH_TOKEN, as the builder's gh does,
	// a token a call: the builder's installation token lasts an hour, and a publish compresses a
	// stick and uploads gigabytes between its first gh call and its last.
	token bool
}

// releaseCmd runs image release publish, promote, withdraw or resign.
func releaseCmd(args []string) error {
	if len(args) < 1 { //nomutant:conditionals-boundary one argument alone lacks the flags every change requires, and is refused for them
		return errors.New("release publish|promote|withdraw|resign")
	}
	fl := flag.NewFlagSet("release "+args[0], flag.ExitOnError)
	version := fl.String("version", "", "the release's version, without the v")
	bucket := fl.String("bucket", "", "the dist bucket (infra output buckets.dist)")
	key := fl.String("key", "", "the release key, which signs the indexes: a PEM file, or kms:<key>")
	first := fl.Bool("new", false, "the indexes the release goes into have none yet: this is their first")
	from := fl.String("from", update.DefaultChannel, "promote: the channel the release is offered on")
	to := fl.String("to", "stable", "promote: the channel to offer it on")
	channel := fl.String("channel", "", "withdraw: the channel to take it out of, or dl for its stick alone")
	_ = fl.Parse(args[1:])
	if (*version == "") != (args[0] == "resign") || *bucket == "" || *key == "" {
		return fmt.Errorf("release %s: -version, -bucket and -key are required, and resign takes no -version", args[0])
	}
	c := releaseChange{version: *version, bucket: *bucket, key: *key, first: *first}
	switch args[0] {
	case "publish":
		c.token = true
		return c.publish()
	case "promote":
		return c.promote(*from, *to)
	case "withdraw":
		if *channel == "" {
			return errors.New("release withdraw: -channel is required")
		}
		return c.withdraw(*channel)
	case "resign":
		return c.resign()
	}
	return fmt.Errorf("release %q is neither publish, promote, withdraw nor resign", args[0])
}

// cdnFile is whether a release's file goes to the update CDN rather than its GitHub Release: what
// machines download, the root past a GitHub asset's 2 GiB, and the repository private. The CDN
// redirects a channel's file to it (infra updates/redirect.js).
func cdnFile(name string) bool {
	return strings.HasSuffix(name, ".raw.xz") || strings.HasSuffix(name, ".efi")
}

// publish publishes the release task usb just built: its files on the update CDN, its other files
// and notes as GitHub Release v<version>, its stick at dl with dl's index, the public keys at
// keys.<domain>, and the release in the first channel's index, last.
func (c releaseChange) publish() error {
	// The version's tag first, before anything is uploaded: GitHub refuses a ref that exists, so a
	// second builder that took the same version - release-version reads the tags hours before this
	// - stops here instead of overwriting the files the first one's signed index names. The version
	// is spent even if a later step fails: some of its files may be up. It reserves the version and
	// no more: testing is given it by its own tag, before its index (releaseRecord).
	head, err := output(exec.Command("git", "rev-parse", "HEAD"))
	if err != nil {
		return err
	}
	if _, err := c.gh("api", "--silent", "--method", "POST", "repos/{owner}/{repo}/git/refs", "-f", "ref=refs/tags/v"+c.version, "-f", "sha="+head); err != nil {
		return fmt.Errorf("the tag v%s: %w", c.version, err)
	}
	rel := releaseDir(c.version)
	assets, cdn, err := c.assets(rel)
	if err != nil {
		return err
	}
	// Every signature but the indexes' before anything is published, and each index made as it
	// will be changed: a signing step refused, an index refused, or KMS out of reach leaves nothing
	// half out - a GitHub Release, a stick at dl, files no index lists. The stick, compressed, is
	// larger than a GitHub asset may be; dl's SHA256SUMS lists the three newest, signed as a
	// release's SHA256SUMS is, as its build's own (usb-xz records it in built.json).
	if err := usbXZ(nil); err != nil {
		return err
	}
	stick := filepath.Join(out, "stick")
	if err := signRelease([]string{"-key", c.key, "-pubring", releasePubring, "-dir", stick}); err != nil {
		return err
	}
	stickSums, relSums := filepath.Join(stick, update.SumsFile), filepath.Join(rel, update.SumsFile)
	if err := c.index("dl", "-check", "-add", stickSums); err != nil {
		return err
	}
	if err := c.index(update.DefaultChannel, "-check", "-add", relSums); err != nil {
		return err
	}
	for _, f := range cdn {
		if err := c.s3("cp", f, "updates/releases/"+c.version+"/"+filepath.Base(f)); err != nil {
			return err
		}
	}
	notes := filepath.Join(out, "publish", "notes.md")
	create := append([]string{"release", "create", "v" + c.version, "--verify-tag", "--title", "CONSTRUCT " + c.version, "--notes-file", notes}, assets...)
	if _, err := c.gh(create...); err != nil {
		return err
	}
	if err := c.s3("cp", filepath.Join(stick, stickName(c.version)), "dl/"+stickName(c.version)); err != nil {
		return err
	}
	// The public keys at keys.<domain>, whose addresses do not move: the same files every release,
	// the PCR key's half among them.
	if err := c.s3("sync", "keys/", "keys/"); err != nil {
		return err
	}
	// The indexes last, once all they name is up, each read, changed and put up in one step: an
	// index read before the uploads would undo a withdrawal put up during them. dl's first, and the
	// channel machines follow last.
	if err := c.index("dl", "-key", c.key, "-add", stickSums); err != nil {
		return err
	}
	if err := c.record(recordTag(update.DefaultChannel, c.version)); err != nil {
		return err
	}
	return c.index(update.DefaultChannel, "-key", c.key, "-add", relSums)
}

// assets lays the GitHub Release's files in _output/publish - the release's files but those for
// the CDN, the release key's public half, packages.txt, the SBOM and Grype's report as task scan
// left them, and the notes - and answers them, notes.md aside, and the CDN's, each sorted.
func (c releaseChange) assets(rel string) (assets, cdn []string, err error) {
	pub := filepath.Join(out, "publish")
	if err := os.RemoveAll(pub); err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(rel)
	if err != nil {
		return nil, nil, err
	}
	copies := map[string]string{releasePubring: "release.pgp",
		filepath.Join(out, "scan", "sbom.spdx.json"): "sbom.spdx.json",
		filepath.Join(out, "scan", "grype.json"):     "grype.json",
		filepath.Join(out, "scan", "report.md"):      "grype.md"}
	for _, e := range entries {
		if f := filepath.Join(rel, e.Name()); cdnFile(e.Name()) {
			cdn = append(cdn, f)
		} else {
			copies[f] = e.Name()
		}
	}
	if err := os.MkdirAll(pub, 0o755); err != nil {
		return nil, nil, err
	}
	for from, name := range copies {
		data, err := os.ReadFile(from)
		if err != nil {
			return nil, nil, err
		}
		writeTo := filepath.Join(pub, name)
		if err := os.WriteFile(writeTo, data, 0o644); err != nil {
			return nil, nil, err
		}
		assets = append(assets, writeTo)
	}
	packages := filepath.Join(pub, "packages.txt")
	if err := packagesList([]string{"-o", packages}); err != nil {
		return nil, nil, err
	}
	assets = append(assets, packages)
	// The notes compare with the newest release published, the one before this.
	prev, err := c.gh("release", "list", "--exclude-drafts", "--exclude-pre-releases", "--limit", "1", "--json", "tagName", "--jq", `.[0].tagName // ""`)
	if err != nil {
		return nil, nil, err
	}
	notes := []string{"-version", c.version, "-prev", prev, "-packages", packages, "-o", filepath.Join(pub, "notes.md")}
	if prev != "" {
		at := filepath.Join(out, "prev")
		if _, err := c.gh("release", "download", prev, "-p", "packages.txt", "-D", at, "--clobber"); err != nil {
			return nil, nil, err
		}
		notes = append(notes, "-prev-packages", filepath.Join(at, "packages.txt"))
	}
	if err := releaseNotes(notes); err != nil {
		return nil, nil, err
	}
	slices.Sort(assets)
	slices.Sort(cdn)
	return assets, cdn, nil
}

// promote offers the release on channel to as channel from offers it: from's lines of it, which
// the release key signed. The promotion is recorded first, as the tag <to>/v<version>, which
// channel-index holds to's index to from then on (releaseRecord).
func (c releaseChange) promote(from, to string) error {
	// from names a key in the bucket and a file here: a name no channel has, ../dl, would read
	// another index as a channel's and write outside _output/channel; to names a tag.
	for flag, ch := range map[string]string{"-from": from, "-to": to} {
		if !slices.Contains(update.Channels, ch) {
			return fmt.Errorf("release promote: %s %q is none of %s", flag, ch, strings.Join(update.Channels, ", "))
		}
	}
	at := filepath.Join(out, "channel", from+".from")
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		return err
	}
	for key, file := range map[string]string{update.SumsFile: at, update.SignatureFile: at + ".gpg"} {
		if _, found, err := s3Get(c.bucket, path.Join("updates", from, key), file); err != nil || !found {
			return cmp.Or(err, fmt.Errorf("s3://%s/updates/%s: no %s", c.bucket, from, key))
		}
	}
	if err := c.record(recordTag(to, c.version)); err != nil {
		return err
	}
	return c.index(to, "-key", c.key, "-add", at)
}

// withdraw takes the release out of channel, so machines that have not taken it never will, and
// its stick out of dl's index and the bucket, so no new machine installs it; channel dl takes the
// stick alone.
func (c releaseChange) withdraw(channel string) error {
	// The withdrawal recorded first: channel-index signs no index that lists a version recorded
	// withdrawn, so an index put back from before this one is not signed again. Machines take one
	// put back until its best-before day all the same: against whoever may write the bucket, the
	// withdrawal holds only once every index signed before it is past its day (update.IndexLife).
	if err := c.record("refs/tags/withdrawn/v" + c.version); err != nil {
		return err
	}
	// The machines' channel first, and up before dl's index is changed: if dl's step fails - it
	// keeps three sticks, and may no longer list this one - the release is already offered to
	// none. Unlike a release's publishing, each index a withdrawal puts up offers it to fewer.
	if err := c.index(channel, "-key", c.key, "-withdraw"); err != nil || channel == "dl" {
		return err
	}
	return c.index("dl", "-key", c.key, "-withdraw")
}

// resign signs every channel's index that is in the bucket again as it is (channel-index -resign),
// each held to the record as any change is: a channel no release reaches for update.IndexLife -
// stable between promotions, testing when its releases stop - would be refused by every machine
// once its index is past its day. A channel with no index is left without one.
func (c releaseChange) resign() error {
	var errs []error
	for _, ch := range update.Channels {
		err := c.index(ch, "-key", c.key, "-resign")
		switch {
		case errors.Is(err, errNoIndex):
			fmt.Printf("release resign: %s has no index: nothing to sign\n", ch)
		case err != nil:
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// record records a change to the release on GitHub, out of reach of whoever may write the bucket,
// as the tag ref on the release's commit (releaseRecord): before the index it changes goes up, so
// that no index put back from before is signed again. A record there already is the change tried
// before, and taken.
func (c releaseChange) record(ref string) error {
	sha, err := c.gh("api", "repos/{owner}/{repo}/git/ref/tags/v"+c.version, "--jq", ".object.sha")
	if err == nil {
		_, err = c.gh("api", "--silent", "--method", "POST", "repos/{owner}/{repo}/git/refs", "-f", "ref="+ref, "-f", "sha="+sha)
	}
	if err != nil {
		if _, before := c.gh("api", "--silent", "repos/{owner}/{repo}/git/ref/"+strings.TrimPrefix(ref, "refs/")); before != nil {
			return fmt.Errorf("%s is not recorded: %w", ref, err)
		}
	}
	return nil
}

// index changes the index at where - a channel's, or dl, the sticks' - in the bucket with
// channel-index, change its flags: -check, or -key, and -add or -withdraw.
func (c releaseChange) index(where string, change ...string) error {
	args := []string{"-bucket", c.bucket, "-version", c.version, "-o", filepath.Join(out, "channel", where)}
	if where == "dl" {
		args = append(args, "-kind", "dl")
	} else {
		args = append(args, "-channel", where)
	}
	if c.first && !slices.Contains(change, "-withdraw") {
		args = append(args, "-new")
	}
	if err := channelIndex(append(args, change...)); err != nil {
		return fmt.Errorf("%s's index: %w", where, err)
	}
	return nil
}

// s3 copies (cp) a file, or syncs a directory, to key in the bucket: aws s3, which uploads a file
// past S3's 5 GiB put in parts.
func (c releaseChange) s3(op, from, key string) error {
	_, err := output(exec.Command("aws", "s3", op, "--only-show-errors", from, "s3://"+c.bucket+"/"+key))
	return err
}

// gh runs gh with args, with the builder's token when c says so, and answers what it printed.
func (c releaseChange) gh(args ...string) (string, error) {
	cmd := exec.Command("gh", args...)
	if c.token {
		token, err := output(exec.Command("construct-github-token"))
		if err != nil {
			return "", err
		}
		cmd.Env = append(os.Environ(), "GH_TOKEN="+token)
	}
	return output(cmd)
}

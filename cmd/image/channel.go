package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/Construct-Linux/os/internal/update"
)

// A channel is what machines that follow it may take: a SHA256SUMS that lists the files of a few
// releases, signed with the release key, at <updates>/<channel>/ (infra sites.tf). systemd-
// sysupdate reads it as a release's own SHA256SUMS and takes the newest version it lists. The
// files themselves are each release's, under <updates>/releases/<version>/, which the CDN
// redirects a channel's file to, so an index is the only thing a channel holds. dl.<domain>'s is
// the same over the releases' USB sticks.
//
// An index is made, never changed: the repository's tags say which releases it lists (record), and
// each release's own SHA256SUMS, signed when it was built, what their lines are. So nothing is read
// back from the bucket, whose writer could put any index signed before in its place, and making
// every index again is how one is renewed, repaired or changed.

// sticks is dl's name where a channel's goes: its index lists sticks.
const sticks = "dl"

// stickSumsFile is a stick's SHA256SUMS as an asset of its GitHub Release, beside the release's own.
const stickSumsFile = update.SumsFile + ".stick"

// stickName is a version's stick at dl.<domain>.
func stickName(version string) string { return update.Label(version) + ".raw.xz" }

// indexVersions is how many versions an index lists: a release to take and what a machine might go
// back to, and no more for systemd-sysupdate to consider.
const indexVersions = 3

// record is what the repository's tags say of the releases, which whoever may write the bucket
// cannot change. v<version>, which publish takes first, only reserves the version.
type record struct {
	// offered are the versions each channel was given: <channel>/v<version>.
	offered map[string][]string
	// withdrawn are the versions taken out of every index: withdrawn/v<version>.
	withdrawn map[string]bool
}

const withdrawnTag = "withdrawn"

// recordTag is the tag that records version given to channel, or withdrawn.
func recordTag(channel, version string) string { return "refs/tags/" + channel + "/v" + version }

// readRecord is the record origin's tags hold.
func readRecord() (record, error) {
	said, err := output(exec.Command("git", "ls-remote", "--refs", "--tags", "origin"))
	if err != nil {
		return record{}, fmt.Errorf("the releases' record: %w", err)
	}
	r := record{offered: map[string][]string{}, withdrawn: map[string]bool{}}
	for _, line := range strings.Split(said, "\n") {
		_, ref, _ := strings.Cut(line, "\t")
		if v, ok := strings.CutPrefix(ref, recordTag(withdrawnTag, "")); ok {
			r.withdrawn[v] = true
		}
		for _, ch := range update.Channels {
			if v, ok := strings.CutPrefix(ref, recordTag(ch, "")); ok {
				r.offered[ch] = append(r.offered[ch], v)
			}
		}
	}
	return r, nil
}

// lists are the versions where's index lists, newest first: the newest given to the channel and
// not withdrawn. dl's are the sticks of the first channel's, which every release goes to.
func (r record) lists(where string) []string {
	if where == sticks {
		where = update.DefaultChannel
	}
	vs := slices.DeleteFunc(slices.Clone(r.offered[where]), func(v string) bool { return r.withdrawn[v] })
	slices.SortFunc(vs, func(a, b string) int { return update.Compare(b, a) })
	return vs[:min(len(vs), indexVersions)]
}

// writeIndex makes where's index of versions in dir, from the SHA256SUMS at sums(version) of each,
// and signs it with key, whose public half is in pubring. Every line it signs that key signed
// before, when the release was built. A channel's names the channel and the day it stops being
// current (update.Markers), since every channel's is signed with the one key.
func writeIndex(dir, where string, versions []string, sums func(version string) string, key, pubring string) error {
	raw, err := os.ReadFile(pubring)
	if err != nil {
		return err
	}
	keys, err := update.ParseKeyring(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", pubring, err)
	}
	var b strings.Builder
	for _, v := range versions {
		lines, err := signedLines(sums(v), where, v, keys)
		if err != nil {
			return fmt.Errorf("%s: %w", v, err)
		}
		b.WriteString(lines)
	}
	if where != sticks {
		b.WriteString(update.MarkersAt(where, time.Now()).Lines())
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	to := filepath.Join(dir, update.SumsFile)
	if err := os.WriteFile(to, []byte(b.String()), 0o644); err != nil {
		return err
	}
	return signSums(key, pubring, to)
}

// signedLines are the lines version has in where's index, out of the SHA256SUMS at path, once the
// signature beside it is keys': its stick's, or its files', which must be a release as a machine
// takes one (update.Find). A version that is not in it is refused, so a signed SHA256SUMS of
// another release in this one's place is too.
func signedLines(path, where, version string, keys openpgp.KeyRing) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sig, err := os.ReadFile(path + ".gpg")
	if err != nil {
		return "", err
	}
	if err := update.Verify(keys, raw, sig); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	sums, err := update.ParseSums(raw)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	names := []string{stickName(version)}
	if where != sticks {
		rel, err := update.Find(sums)
		if err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
		}
		if rel.Version != version {
			return "", fmt.Errorf("%s is %s's", path, rel.Version)
		}
		names = []string{rel.Root.Name, rel.Verity.Name, rel.UKI.Name}
		slices.Sort(names)
	}
	var b strings.Builder
	for _, name := range names {
		if sums[name] == "" {
			return "", fmt.Errorf("%s does not list %s", path, name)
		}
		b.WriteString(sums[name] + "  " + name + "\n")
	}
	return b.String(), nil
}

// indexes makes every index the record says and puts it up, and again while the record moved
// meanwhile: of two changes at once, each recorded before it reads the record, the last to put an
// index up either read both or finds the other here.
func (c releaseChange) indexes() error {
	r, err := readRecord()
	if err != nil {
		return err
	}
	for {
		if err := c.putIndexes(r); err != nil {
			return err
		}
		now, err := readRecord()
		if err != nil {
			return err
		}
		if now.same(r) {
			return nil
		}
		r = now
	}
}

func (r record) same(o record) bool {
	for _, where := range append(slices.Clone(update.Channels), sticks) {
		if !slices.Equal(r.lists(where), o.lists(where)) {
			return false
		}
	}
	return true
}

// putIndexes puts up every index r says, going on past one that fails: a release withdrawn goes
// out of each it can. A channel that was given nothing has none.
func (c releaseChange) putIndexes(r record) error {
	var errs []error
	for _, ch := range update.Channels {
		if len(r.offered[ch]) == 0 {
			fmt.Printf("release: %s was given no release, and has no index\n", ch)
			continue
		}
		errs = append(errs, c.putIndex(ch, "updates/"+ch, r.lists(ch)))
	}
	if err := c.putIndex(sticks, sticks, r.lists(sticks)); err != nil {
		return errors.Join(append(errs, err)...)
	}
	return errors.Join(append(errs, c.dropSticks(r))...)
}

// putIndex puts where's index of versions up at at, its signature after it: a machine that reads
// between the two gets a pair that does not verify, refuses it and tries again later.
func (c releaseChange) putIndex(where, at string, versions []string) error {
	fetched, dir := filepath.Join(out, "channel", "releases"), filepath.Join(out, "channel", where)
	file := update.SumsFile
	if where == sticks {
		file = stickSumsFile
	}
	for _, v := range versions {
		if _, err := c.gh("release", "download", "v"+v, "-p", file, "-p", file+".gpg", "-D", filepath.Join(fetched, v), "--clobber"); err != nil {
			return fmt.Errorf("%s's index: %s's %s: %w", where, v, file, err)
		}
	}
	sums := func(v string) string { return filepath.Join(fetched, v, file) }
	if err := writeIndex(dir, where, versions, sums, c.key, releasePubring); err != nil {
		return fmt.Errorf("%s's index: %w", where, err)
	}
	for _, f := range []string{update.SumsFile, update.SignatureFile} {
		if err := c.s3("cp", filepath.Join(dir, f), at+"/"+f); err != nil {
			return fmt.Errorf("%s's index: %w", where, err)
		}
	}
	fmt.Printf("release: %s lists %s\n", where, strings.Join(versions, " "))
	return nil
}

// dropSticks deletes the sticks of the releases dl's index, now up, does not list. Named one by one:
// another in the bucket is one a publish put up and has not recorded yet.
func (c releaseChange) dropSticks(r record) error {
	args := []string{"s3", "rm", "--only-show-errors", "--recursive", "s3://" + c.bucket + "/dl/", "--exclude", "*"}
	kept := r.lists(sticks)
	gone := slices.AppendSeq(slices.Clone(r.offered[update.DefaultChannel]), maps.Keys(r.withdrawn))
	slices.Sort(gone)
	for _, v := range slices.Compact(gone) {
		if !slices.Contains(kept, v) {
			args = append(args, "--include", stickName(v))
		}
	}
	_, err := output(exec.Command("aws", args...))
	return err
}

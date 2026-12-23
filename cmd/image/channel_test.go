package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/sign"
	"github.com/Construct-Linux/os/internal/update"
)

// releaseSums is a release's SHA256SUMS: its root, verity and kernel image.
func releaseSums(v string) string {
	h := strings.Repeat("a", 64)
	return fmt.Sprintf("%s  construct_%s_11111111-2222-3333-4444-555555555555.root.raw.xz\n"+
		"%s  construct_%s_66666666-7777-8888-9999-000000000000.verity.raw.xz\n%s  construct_%s.efi\n", h, v, h, v, h, v)
}

// testRelease is a release key as image release signs with one: its private half, a file
// signSums takes, and its public half, release.pgp.
type testRelease struct{ key, pubring string }

func newTestRelease(t *testing.T) testRelease {
	t.Helper()
	dir := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	r := testRelease{filepath.Join(dir, "release.pem"), filepath.Join(dir, "release.pgp")}
	if err := os.WriteFile(r.key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := sign.NewKey(priv, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pubring, err := k.Export("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.pubring, pubring, 0o644); err != nil {
		t.Fatal(err)
	}
	return r
}

// sign signs the SHA256SUMS at path beside it, as sign-release does.
func (r testRelease) sign(t *testing.T, path string) {
	t.Helper()
	if err := signSums(r.key, r.pubring, path); err != nil {
		t.Fatal(err)
	}
}

// heldTo runs channel-index with args as it runs from the image command, but holding the indexes
// it reads, and its own signature, to r's key rather than the repository's.
func (r testRelease) heldTo(args ...string) error {
	c, err := indexArgs(args)
	if err != nil {
		return err
	}
	return writeIndex(c, r.pubring)
}

// index runs channel-index as image release does - r the release key, which signed the indexes it
// reads and signs what it writes - for tests of what an index holds rather than of its signature.
func (r testRelease) index(t *testing.T, args []string) error {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-current" || args[i] == "-add" {
			if _, err := os.Stat(args[i+1]); err == nil {
				r.sign(t, args[i+1])
			}
		}
	}
	return r.heldTo(append([]string{"-key", r.key}, args...)...)
}

// channel-index signs the index it writes with the release key, from the one the bucket holds:
// whoever may write the bucket but not sign must not get a line of theirs signed. So every index
// channel-index reads - the channel's now (-current), and the one a release is added from (-add,
// another channel's on a promotion) - is checked against the release key first, as a machine
// checks it, and a change to it, no signature or another key's stops the release before anything
// is written to sign. What it writes is signed as a machine checks it.
func TestChannelIndexReadsOnlySigned(t *testing.T) {
	rel, other := newTestRelease(t), newTestRelease(t)
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := write("rel-20261004.1", releaseSums("20261004.1"))
	rel.sign(t, first)
	ch := filepath.Join(dir, "testing")
	if err := rel.heldTo("-channel", "testing", "-key", rel.key, "-new", "-add", first, "-version", "20261004.1", "-o", ch); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(ch, "SHA256SUMS")
	pubring, err := os.ReadFile(rel.pubring)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := update.ParseKeyring(pubring)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := readSignedIndex(current, keys, channelKind); err != nil {
		t.Errorf("the index channel-index wrote, read as a machine reads it: %v", err)
	}
	next := write("rel-20261005.1", releaseSums("20261005.1"))
	rel.sign(t, next)
	n := 0
	index := func(cur, add string) (string, error) {
		n++
		out := filepath.Join(dir, fmt.Sprint("out", n))
		return filepath.Join(out, "SHA256SUMS"), rel.heldTo("-channel", "testing", "-key", rel.key, "-current", cur, "-add", add, "-version", "20261005.1", "-o", out)
	}
	if _, err := index(current, next); err != nil {
		t.Fatalf("a signed index and a signed release: %v", err)
	}
	// What the bucket could hold instead of what the release key signed: the same file with a
	// version added after it was signed, the file with no signature, and one another key signed.
	forgeries := func(of string) map[string]string {
		b, err := os.ReadFile(of)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := os.ReadFile(of + ".gpg")
		if err != nil {
			t.Fatal(err)
		}
		base := filepath.Base(of)
		added := write(base+".added", string(b)+releaseSums("20261003.1"))
		write(base+".added.gpg", string(sig))
		others := write(base+".other", string(b))
		other.sign(t, others)
		return map[string]string{"with a version added": added, "unsigned": write(base+".unsigned", string(b)), "signed by another key": others}
	}
	for what, cur := range forgeries(current) {
		if sums, err := index(cur, next); err == nil {
			t.Errorf("the channel's index %s: taken", what)
		} else if _, serr := os.Stat(sums); serr == nil {
			t.Errorf("the channel's index %s: refused (%v), and an index written to sign", what, err)
		}
	}
	for what, add := range forgeries(next) {
		if sums, err := index(current, add); err == nil {
			t.Errorf("the index a release is added from %s: taken", what)
		} else if _, serr := os.Stat(sums); serr == nil {
			t.Errorf("the index a release is added from %s: refused (%v), and an index written to sign", what, err)
		}
	}
}

// A key that is not the release key signs no index: channel-index checks its signature against
// the release key's public half before it writes it.
func TestChannelIndexSignsOnlyWithTheReleaseKey(t *testing.T) {
	rel, other := newTestRelease(t), newTestRelease(t)
	add := filepath.Join(t.TempDir(), "SHA256SUMS")
	writeFile(t, add, []byte(releaseSums("20261004.1")))
	rel.sign(t, add)
	ch := filepath.Join(t.TempDir(), "testing")
	if err := rel.heldTo("-channel", "testing", "-key", other.key, "-new", "-add", add, "-version", "20261004.1", "-o", ch); err == nil {
		t.Error("signed with another key")
	}
	if _, err := os.Stat(filepath.Join(ch, "SHA256SUMS.gpg")); err == nil {
		t.Error("SHA256SUMS.gpg written")
	}
}

// An index whose lines only a stranger's key signed never reaches the release key, however the
// image command is asked: channel-index checks what it reads against the repository's key and no
// keyring its caller names, and sign-release signs no index that did not come through it.
func TestAnIndexAStrangerSignedReachesNoReleaseKey(t *testing.T) {
	trusted, err := os.ReadFile("../../keys/release.pgp")
	if err != nil {
		t.Fatal(err)
	}
	inOutput(t, built{Version: "20261004.1", Release: true, RootHash: testRootHash})
	co, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(co, "keys", "release.pgp"), trusted)
	stranger := newTestRelease(t)
	add := filepath.Join(t.TempDir(), "SHA256SUMS")
	writeFile(t, add, []byte(releaseSums("20261004.1")))
	stranger.sign(t, add)
	const kms = "kms:alias/construct-release"
	index := func(name string) string { return filepath.Join(out, "channel", name) }
	// The stranger's keyring named, then the index it made signed.
	if _, err := runImage(t, co, "channel-index", "-channel", "testing", "-pubring", stranger.pubring, "-new", "-add", add, "-version", "20261004.1", "-o", index("named")); err == nil {
		// release.pgp is not there: a step let by stops at reading it, before the key.
		said, err := runImage(t, co, "sign-release", "-key", kms, "-pubring", "release.pgp", "-index", "-dir", index("named"))
		if err == nil || strings.Contains(said, "open release.pgp") {
			t.Errorf("an index channel-index made under a stranger's keyring reached the release key: %s", said)
		}
	}
	// The repository's key, which channel-index signs with as it writes.
	if said, err := runImage(t, co, "channel-index", "-channel", "testing", "-key", kms, "-new", "-add", add, "-version", "20261004.1", "-o", index("trusted")); err == nil {
		t.Errorf("channel-index took a stranger's release: %s", said)
	}
	if _, err := os.Stat(filepath.Join(index("trusted"), "SHA256SUMS")); err == nil {
		t.Error("channel-index wrote an index of a stranger's release, to sign")
	}
}

// An index is read as a machine reads a release's SHA256SUMS (update.ParseSums, update.Find): each
// line a lowercase SHA-256 and a name, no name twice, and each version a release - one root, one
// hash tree, one kernel image. Anything else, in the release added or the index it joins, is
// refused rather than signed into an index machines would refuse or take a root without its tree
// from.
func TestChannelIndexTakesOnlyReleases(t *testing.T) {
	dir, key := t.TempDir(), newTestRelease(t)
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	const root = "construct_20261004.1_11111111-2222-3333-4444-555555555555.root.raw.xz"
	const verity = "construct_20261004.1_66666666-7777-8888-9999-000000000000.verity.raw.xz"
	broken := map[string]string{
		"its root twice":                  a + "  " + root + "\n" + b + "  " + root + "\n" + a + "  construct_20261004.1.efi\n",
		"two roots and no hash tree":      a + "  " + root + "\n" + a + "  construct_20261004.1_99999999-2222-3333-4444-555555555555.root.raw.xz\n" + a + "  construct_20261004.1.efi\n",
		"a digest that is no SHA-256":     strings.Repeat("Z", 64) + "  " + root + "\n" + a + "  " + verity + "\n" + a + "  construct_20261004.1.efi\n",
		"an upper-case digest":            strings.ToUpper(a) + "  " + root + "\n" + a + "  " + verity + "\n" + a + "  construct_20261004.1.efi\n",
		"its root and tree one partition": a + "  " + root + "\n" + a + "  construct_20261004.1_11111111-2222-3333-4444-555555555555.verity.raw.xz\n" + a + "  construct_20261004.1.efi\n",
	}
	next := write("rel-20261005.1", releaseSums("20261005.1"))
	for what, sums := range broken {
		add := write("add", sums)
		if err := key.index(t, []string{"-channel", "testing", "-new", "-add", add, "-version", "20261004.1", "-o", filepath.Join(dir, "added")}); err == nil {
			t.Errorf("a release with %s: added", what)
		}
		current := write("current", sums)
		if err := key.index(t, []string{"-channel", "testing", "-current", current, "-add", next, "-version", "20261005.1", "-o", filepath.Join(dir, "joined")}); err == nil {
			t.Errorf("an index listing a release with %s: taken", what)
		}
	}
	stick := write("stick", strings.Repeat("Z", 64)+"  construct_20261004.1.raw.xz\n")
	if err := key.index(t, []string{"-new", "-kind", "dl", "-add", stick, "-version", "20261004.1", "-o", filepath.Join(dir, "dl")}); err == nil {
		t.Error("a stick whose digest is no SHA-256: added")
	}
}

// An index lists the versions a build makes - a release's, YYYYMMDD.N from .1 on a day of the
// calendar, or a test build's time, which test:lifecycle's CDN lists - and nothing else of their
// shape: what image usb could not have built is refused, in a channel's index and in dl's.
func TestChannelIndexTakesOnlyBuiltVersions(t *testing.T) {
	dir, key := t.TempDir(), newTestRelease(t)
	for v, built := range map[string]bool{
		"20261004.1": true, "20261004.12": true, "20261004.093015": true, "20261004.142233": true,
		"20261004.0": false, "20261004.01": false, "20261340.1": false, "20260230.1": false,
	} {
		for kind, sums := range map[string]string{"channel": releaseSums(v), "dl": strings.Repeat("b", 64) + "  construct_" + v + ".raw.xz\n"} {
			add := filepath.Join(dir, kind+"-"+v)
			if err := os.WriteFile(add, []byte(sums), 0o644); err != nil {
				t.Fatal(err)
			}
			args := []string{"-new", "-kind", kind, "-add", add, "-version", v, "-o", filepath.Join(dir, "out", kind, v)}
			if kind == "channel" {
				args = append(args, "-channel", "testing")
			}
			err := key.index(t, args)
			if built && err != nil {
				t.Errorf("%s's index refused %s: %v", kind, v, err)
			} else if !built && err == nil {
				t.Errorf("%s's index took %s, which no build makes", kind, v)
			}
		}
	}
}

// A channel's index gains a release, keeps the newest versions, and loses a withdrawn one; a
// release with a missing file is refused.
func TestChannelIndex(t *testing.T) {
	dir, key := t.TempDir(), newTestRelease(t)
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ch := filepath.Join(dir, "testing")
	for i, v := range []string{"20261004.1", "20261004.9", "20261004.10", "20261005.1"} {
		rel := write("rel-"+v, releaseSums(v))
		from := []string{"-current", filepath.Join(ch, "SHA256SUMS")}
		if i == 0 {
			from = []string{"-new"}
		}
		if err := key.index(t, append(from, "-channel", "testing", "-add", rel, "-version", v, "-o", ch)); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(ch, "SHA256SUMS"))
	idx, _, err := parseIndex(b, channelKind)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(idx.versions(), " "); got != "20261005.1 20261004.10 20261004.9" {
		t.Errorf("kept %s", got)
	}
	if !strings.HasPrefix(string(b), strings.Repeat("a", 64)+"  construct_20261005.1") {
		t.Errorf("the newest is not first:\n%s", b)
	}
	old := write("rel-20261003.1", releaseSums("20261003.1"))
	if err := key.index(t, []string{"-channel", "testing", "-current", filepath.Join(ch, "SHA256SUMS"), "-add", old, "-version", "20261003.1", "-o", ch}); err == nil {
		t.Error("a release older than every version kept: no error")
	}
	if err := key.index(t, []string{"-channel", "testing", "-current", filepath.Join(ch, "SHA256SUMS"), "-withdraw", "-version", "20261005.1", "-o", ch}); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(ch, "SHA256SUMS"))
	if idx, _, _ := parseIndex(b, channelKind); idx["20261005.1"] != nil || len(idx) != 2 {
		t.Errorf("after the withdrawal: %v", idx.versions())
	}
	short := write("short", strings.Join(strings.Split(releaseSums("20261006.1"), "\n")[:2], "\n"))
	if err := key.index(t, []string{"-channel", "testing", "-new", "-add", short, "-version", "20261006.1", "-o", ch}); err == nil {
		t.Error("a release without its kernel image: no error")
	}
	// An index that could not be fetched is not a new channel: only -new starts one.
	rel := write("rel-20261007.1", releaseSums("20261007.1"))
	for _, from := range [][]string{{"-current", filepath.Join(dir, "missing")}, {}, {"-new", "-current", filepath.Join(ch, "SHA256SUMS")}} {
		if err := key.index(t, append(from, "-channel", "testing", "-add", rel, "-version", "20261007.1", "-o", ch)); err == nil {
			t.Errorf("%v: no error", from)
		}
	}
	if _, _, err := parseIndex([]byte(strings.Repeat("a", 64)+"  evil.sh\n"), channelKind); err == nil {
		t.Error("an index naming another file: no error")
	}
}

// dl's index keeps the newest sticks by version, as a channel's keeps releases, and names the
// sticks it dropped so they are deleted only once the index no longer lists them.
func TestDLIndex(t *testing.T) {
	dir, key := t.TempDir(), newTestRelease(t)
	out := filepath.Join(dir, "dl")
	h := strings.Repeat("b", 64)
	for i, v := range []string{"20261004.9", "20261004.10", "20261005.1", "20261005.2"} {
		add := filepath.Join(dir, "stick-"+v)
		if err := os.WriteFile(add, []byte(h+"  construct_"+v+".raw.xz\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		from := []string{"-current", filepath.Join(out, "SHA256SUMS")}
		if i == 0 {
			from = []string{"-new"}
		}
		if err := key.index(t, append(from, "-kind", "dl", "-add", add, "-version", v, "-o", out)); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(out, "SHA256SUMS"))
	idx, _, err := parseIndex(b, dlKind)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(idx.versions(), " "); got != "20261005.2 20261005.1 20261004.10" {
		t.Errorf("kept %s", got)
	}
	if d, _ := os.ReadFile(filepath.Join(out, "dropped")); string(d) != "construct_20261004.9.raw.xz\n" {
		t.Errorf("dropped %q", d)
	}
	if _, _, err := parseIndex(b, channelKind); err == nil {
		t.Error("a stick read as a channel's release: no error")
	}
}

// A release withdrawn is withdrawn from new machines too: its stick leaves dl's index, and is named
// among those to delete once the index that no longer lists it is up.
func TestDLIndexWithdraws(t *testing.T) {
	dir, key := t.TempDir(), newTestRelease(t)
	out := filepath.Join(dir, "dl")
	for i, v := range []string{"20261004.1", "20261005.1"} {
		add := filepath.Join(dir, "stick-"+v)
		if err := os.WriteFile(add, []byte(strings.Repeat("b", 64)+"  construct_"+v+".raw.xz\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		from := []string{"-current", filepath.Join(out, "SHA256SUMS")}
		if i == 0 {
			from = []string{"-new"}
		}
		if err := key.index(t, append(from, "-kind", "dl", "-add", add, "-version", v, "-o", out)); err != nil {
			t.Fatal(err)
		}
	}
	if err := key.index(t, []string{"-current", filepath.Join(out, "SHA256SUMS"), "-kind", "dl", "-withdraw", "-version", "20261005.1", "-o", out}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(out, "SHA256SUMS"))
	if idx, _, err := parseIndex(b, dlKind); err != nil || strings.Join(idx.versions(), " ") != "20261004.1" {
		t.Errorf("dl lists %v (%v) after the withdrawal", idx.versions(), err)
	}
	if d, _ := os.ReadFile(filepath.Join(out, "dropped")); string(d) != "construct_20261005.1.raw.xz\n" {
		t.Errorf("dropped %q, want the withdrawn stick", d)
	}
}

// Every channel's index is signed with the one release key, so the channel's name is in what it
// signs: whoever may write the bucket could otherwise copy testing's index to stable's place,
// where it verifies as well, and the next promotion would sign stable's from it with testing's
// releases kept. An index made from another channel's is refused with nothing written; one that
// names no channel, as every index signed before they named one, is testing's.
func TestAChannelsIndexNamesItsChannel(t *testing.T) {
	dir, key := t.TempDir(), newTestRelease(t)
	pubring, err := os.ReadFile(key.pubring)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := update.ParseKeyring(pubring)
	if err != nil {
		t.Fatal(err)
	}
	release := func(v string) string {
		p := filepath.Join(dir, "rel-"+v)
		writeFile(t, p, []byte(releaseSums(v)))
		return p
	}
	mk := func(channel string, from []string, v string) (string, error) {
		out := filepath.Join(dir, channel+"-"+v)
		args := append([]string{"-channel", channel, "-add", release(v), "-version", v, "-o", out}, from...)
		return filepath.Join(out, update.SumsFile), key.index(t, args)
	}
	testingIdx, err := mk("testing", []string{"-new"}, "20261004.1")
	if err != nil {
		t.Fatal(err)
	}
	stableIdx, err := mk("stable", []string{"-new"}, "20261003.1")
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{testingIdx: "testing", stableIdx: "stable"} {
		if _, got, err := readSignedIndex(path, keys, channelKind); err != nil || got != want {
			t.Errorf("%s's index, read once its signature checks, names %q (%v)", want, got, err)
		}
	}
	unbound := filepath.Join(dir, "unbound")
	writeFile(t, unbound, []byte(releaseSums("20261002.1")))
	for _, c := range []struct {
		channel, current string
		taken            bool
	}{
		{"stable", testingIdx, false}, {"testing", stableIdx, false}, {"stable", stableIdx, true},
		{"testing", testingIdx, true}, {"testing", unbound, true}, {"stable", unbound, false},
	} {
		sums, err := mk(c.channel, []string{"-current", c.current}, "20261005.1")
		_, serr := os.Stat(sums)
		if taken := err == nil && serr == nil; taken != c.taken {
			t.Errorf("%s's index made from %s: taken %v (%v), want %v", c.channel, c.current, taken, err, c.taken)
		}
	}
	for what, sums := range map[string]string{
		"two channels":                       update.EmptySum + "  CONSTRUCT-CHANNEL-testing\n" + update.EmptySum + "  CONSTRUCT-CHANNEL-stable\n",
		"no such channel":                    update.EmptySum + "  CONSTRUCT-CHANNEL-nightly\n",
		"a marker's digest that is a file's": strings.Repeat("a", 64) + "  CONSTRUCT-CHANNEL-testing\n",
	} {
		if _, _, err := parseIndex([]byte(releaseSums("20261004.1")+sums), channelKind); err == nil {
			t.Errorf("an index naming %s: taken", what)
		}
	}
	if _, _, err := parseIndex([]byte(stickSums("20261004.1")+update.EmptySum+"  CONSTRUCT-CHANNEL-testing\n"), dlKind); err == nil {
		t.Error("dl's index naming a channel: taken")
	}
}

// channel-index takes a version, where its index goes, the key that signs it (none to -check),
// and one change: a release added or a version withdrawn.
func TestChannelIndexNeedsAVersionAPlaceAKeyAndOneChange(t *testing.T) {
	for name, args := range map[string][]string{
		"no -version":                {"-o", "out", "-key", "k", "-add", "a"},
		"no -o":                      {"-version", "20261004.1", "-key", "k", "-add", "a"},
		"no -key and no -check":      {"-version", "20261004.1", "-o", "out", "-add", "a"},
		"-add and -withdraw":         {"-version", "20261004.1", "-o", "out", "-key", "k", "-add", "a", "-withdraw"},
		"neither -add nor -withdraw": {"-version", "20261004.1", "-o", "out", "-key", "k"},
	} {
		if _, err := indexArgs(append(args, "-channel", "testing", "-new")); err == nil {
			t.Errorf("%s passed", name)
		}
	}
	if _, err := indexArgs([]string{"-channel", "testing", "-version", "20261004.1", "-o", "out", "-check", "-add", "a", "-new"}); err != nil {
		t.Errorf("-check without -key: %v", err)
	}
}

// dirFetch reads an index channel-index wrote, as a machine fetches one from the CDN.
func dirFetch(dir string) update.Fetch {
	return func(_ context.Context, name string) (io.ReadCloser, int64, error) {
		f, err := os.Open(filepath.Join(dir, name))
		return f, -1, err
	}
}

// What channel-index writes for a channel, a machine following it takes (update.CheckChannel) for
// update.IndexLife and not after, and a machine following another refuses; -refresh signs it
// again as it is, current for as long again, and refuses to make a channel's first or dl's.
func TestAnIndexIsTakenByItsChannelsMachinesWhileCurrent(t *testing.T) {
	dir, key := t.TempDir(), newTestRelease(t)
	pubring, err := os.ReadFile(key.pubring)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := update.ParseKeyring(pubring)
	if err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join(dir, "rel")
	writeFile(t, rel, []byte(releaseSums("20261004.1")))
	out := filepath.Join(dir, "stable")
	if err := key.index(t, []string{"-channel", "stable", "-new", "-add", rel, "-version", "20261004.1", "-o", out}); err != nil {
		t.Fatal(err)
	}
	ctx, now := context.Background(), time.Now()
	check := func(channel string, at time.Time) error {
		return update.CheckChannel(ctx, dirFetch(out), keys, channel, at)
	}
	if err := check("stable", now); err != nil {
		t.Errorf("stable's index, just signed: %v", err)
	}
	if err := check("stable", now.Add(update.IndexLife-24*time.Hour)); err != nil {
		t.Errorf("stable's index, a day before its life ends: %v", err)
	}
	if err := check("stable", now.Add(update.IndexLife)); !errors.Is(err, update.ErrStale) {
		t.Errorf("stable's index, once its life ended: %v", err)
	}
	if err := check("testing", now); !errors.Is(err, update.ErrOtherChannel) {
		t.Errorf("stable's index, to a machine following testing: %v", err)
	}
	before, _ := os.ReadFile(filepath.Join(out, update.SumsFile))
	current := filepath.Join(dir, "current")
	writeFile(t, current, before)
	if err := key.index(t, []string{"-channel", "stable", "-current", current, "-refresh", "-o", out}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(out, update.SumsFile))
	was, _, _ := parseIndex(before, channelKind)
	is, _, err := parseIndex(after, channelKind)
	if err != nil || !slices.Equal(is.versions(), was.versions()) || !slices.Equal(slices.Sorted(slices.Values(is["20261004.1"])), slices.Sorted(slices.Values(was["20261004.1"]))) {
		t.Errorf("refreshed, the index lists %v (%v), and listed %v", is.versions(), err, was.versions())
	}
	if err := check("stable", now); err != nil {
		t.Errorf("stable's index, refreshed: %v", err)
	}
	for name, args := range map[string][]string{
		"a channel's first": {"-channel", "stable", "-new", "-refresh"},
		"dl's":              {"-kind", "dl", "-current", current, "-refresh"},
		"with -version":     {"-channel", "stable", "-current", current, "-refresh", "-version", "20261004.1"},
		"with -add":         {"-channel", "stable", "-current", current, "-refresh", "-add", rel, "-version", "20261004.1"},
	} {
		if _, err := indexArgs(append(args, "-o", out, "-key", key.key)); err == nil {
			t.Errorf("-refresh for %s: taken", name)
		}
	}
}

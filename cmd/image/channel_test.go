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

// stickSums is a stick's SHA256SUMS, or several's.
func stickSums(versions ...string) string {
	var b strings.Builder
	for _, v := range versions {
		b.WriteString(strings.Repeat("b", 64) + "  " + stickName(v) + "\n")
	}
	return b.String()
}

// The tags say what an index lists: the three newest releases given to its channel, as systemd-
// sysupdate orders versions, and none withdrawn; dl's, the first channel's.
func TestTheRecordSaysWhatAnIndexLists(t *testing.T) {
	r := record{
		offered:   map[string][]string{"testing": {"20261004.10", "20261004.9", "20261005.1", "20261003.1", "20261006.1"}, "stable": {"20261004.9"}},
		withdrawn: map[string]bool{"20261005.1": true},
	}
	for where, want := range map[string]string{"testing": "20261006.1 20261004.10 20261004.9", sticks: "20261006.1 20261004.10 20261004.9", "stable": "20261004.9"} {
		if got := strings.Join(r.lists(where), " "); got != want {
			t.Errorf("%s lists %s, want %s", where, got, want)
		}
	}
	r.withdrawn["20261004.9"] = true
	if got := r.lists("stable"); len(got) != 0 {
		t.Errorf("stable, its one release withdrawn, lists %s", got)
	}
}

// The release key signs an index only over lines it signed when their release was built, of the
// version the tags name, and that are a release as a machine takes one: a SHA256SUMS that anyone
// else could have put at the release is refused, and no index is signed.
func TestAnIndexIsMadeOnlyOfSignedReleases(t *testing.T) {
	const v = "20261004.1"
	rel, other := newTestRelease(t), newTestRelease(t)
	a := strings.Repeat("a", 64)
	root, verity, uki := a+"  construct_"+v+"_11111111-2222-3333-4444-555555555555.root.raw.xz\n",
		a+"  construct_"+v+"_66666666-7777-8888-9999-000000000000.verity.raw.xz\n", a+"  construct_"+v+".efi\n"
	for name, c := range map[string]struct {
		where, sums, added string
		signer, key        testRelease
		want               string // the lines, "" when refused
	}{
		"a release":                    {"testing", releaseSums(v), "", rel, rel, uki + root + verity},
		"a stick":                      {sticks, stickSums(v), "", rel, rel, stickSums(v)},
		"a stick among others":         {sticks, stickSums("20261005.1", v), "", rel, rel, stickSums(v)},
		"another key's":                {"testing", releaseSums(v), "", other, rel, ""},
		"a line added after":           {"testing", releaseSums(v), a + "  evil\n", rel, rel, ""},
		"another release's":            {"testing", releaseSums("20261003.1"), "", rel, rel, ""},
		"another release's stick":      {sticks, stickSums("20261003.1"), "", rel, rel, ""},
		"no kernel image":              {"testing", root + verity, "", rel, rel, ""},
		"no SHA-256":                   {"testing", strings.ToUpper(root) + verity + uki, "", rel, rel, ""},
		"signed with another key next": {"testing", releaseSums(v), "", rel, testRelease{other.key, rel.pubring}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			from := filepath.Join(dir, "from")
			writeFile(t, from, []byte(c.sums))
			c.signer.sign(t, from)
			writeFile(t, from, []byte(c.sums+c.added))
			to := filepath.Join(dir, "index")
			err := writeIndex(to, c.where, []string{v}, func(string) string { return from }, c.key.key, c.key.pubring)
			if _, serr := os.Stat(filepath.Join(to, update.SignatureFile)); (err == nil) != (c.want != "") || (serr == nil) != (c.want != "") {
				t.Fatalf("made: %v, its signature: %v", err, serr)
			}
			if got, _ := os.ReadFile(filepath.Join(to, update.SumsFile)); c.want != "" {
				if lines, markers, _ := strings.Cut(string(got), update.EmptySum); lines != c.want || (markers == "") != (c.where == sticks) {
					t.Errorf("made\n%s\nwant\n%s", got, c.want)
				}
			}
		})
	}
	// No signature at all, and no SHA256SUMS.
	from := filepath.Join(t.TempDir(), "from")
	for range 2 {
		if err := writeIndex(t.TempDir(), "testing", []string{v}, func(string) string { return from }, rel.key, rel.pubring); err == nil {
			t.Error("an index of a release with no signature")
		}
		writeFile(t, from, []byte(releaseSums(v)))
	}
}

// dirFetch reads an index writeIndex made, as a machine fetches one from the CDN.
func dirFetch(dir string) update.Fetch {
	return func(_ context.Context, name string) (io.ReadCloser, int64, error) {
		f, err := os.Open(filepath.Join(dir, name))
		return f, -1, err
	}
}

// What writeIndex makes for a channel, a machine following it takes (update.CheckChannel) for
// update.IndexLife and not after, and a machine following another refuses.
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
	key.sign(t, rel)
	must(t, writeIndex(out, "stable", []string{"20261004.1"}, func(string) string { return rel }, key.key, key.pubring))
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
}

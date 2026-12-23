package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/sign"
	"github.com/Construct-Linux/os/internal/update"
)

// indexCDN is the update CDN as a machine reads it: each channel's index at /<channel>/, signed
// with the release key the root it serves carries.
type indexCDN struct {
	srv  *httptest.Server
	key  *sign.Key
	root string
	mu   sync.Mutex
	at   map[string][2][]byte
}

// newIndexCDN is a CDN and a root with the transfers cmd/image lays, reading it, and its release
// key's public half.
func newIndexCDN(t *testing.T) *indexCDN {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := sign.NewKey(priv, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c := &indexCDN{key: k, root: t.TempDir(), at: map[string][2][]byte{}}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		dir, file := filepath.Split(r.URL.Path)
		files, ok := c.at[strings.Trim(dir, "/")]
		switch {
		case ok && file == update.SumsFile:
			_, _ = w.Write(files[0])
		case ok && file == update.SignatureFile:
			_, _ = w.Write(files[1])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(c.srv.Close)
	pubring, err := k.Export("test")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(c.root, update.KeyringPath), pubring)
	for dir, ch := range map[string]string{"sysupdate.d": "testing", "sysupdate.testing.d": "testing", "sysupdate.stable.d": "stable"} {
		for _, n := range []string{"10-root-verity.transfer", "20-root.transfer", "90-uki.transfer"} {
			writeFile(t, filepath.Join(c.root, "usr/lib", dir, n), []byte("[Source]\nType=url-file\nPath="+c.srv.URL+"/"+ch+"\nMatchPattern=x\n\n[Target]\nType=partition\nPath=auto\n"))
		}
	}
	return c
}

// serve puts at the channel's place an index the release key signed: a release's lines and the
// markers given, as sha256sum lists an empty file.
func (c *indexCDN) serve(t *testing.T, at string, markers ...string) {
	t.Helper()
	h := strings.Repeat("a", 64)
	sums := fmt.Sprintf("%s  construct_20261004.1_11111111-2222-3333-4444-555555555555.root.raw.xz\n"+
		"%s  construct_20261004.1_66666666-7777-8888-9999-000000000000.verity.raw.xz\n%s  construct_20261004.1.efi\n", h, h, h)
	for _, m := range markers {
		sums += "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  " + m + "\n"
	}
	sig, err := c.key.DetachSign(bytes.NewReader([]byte(sums)), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at[at] = [2][]byte{[]byte(sums), sig}
}

// follow makes the machine follow ch, and answers whether the check before an update takes the
// index at its place.
func (c *indexCDN) follow(t *testing.T, ch string) error {
	t.Helper()
	if err := channelCmd([]string{ch}, io.Discard, c.root); err != nil {
		t.Fatal(err)
	}
	return channelCmd([]string{"--check"}, io.Discard, c.root)
}

// bestBefore is systemd-sysupdate's freshness marker for the day d days from today.
func bestBefore(d int) string {
	return "BEST-BEFORE-" + time.Now().UTC().AddDate(0, 0, d).Format("2006-01-02")
}

// Every channel's index is signed with the one release key: whoever may write the bucket can copy
// testing's to stable's place, where it verifies, and offer machines that follow stable releases
// no person promoted. A machine takes only an index that names the channel it follows.
func TestAMachineRefusesAnotherChannelsIndex(t *testing.T) {
	c := newIndexCDN(t)
	c.serve(t, "stable", "CONSTRUCT-CHANNEL-stable", bestBefore(30))
	if err := c.follow(t, "stable"); err != nil {
		t.Fatalf("stable's own index, current: refused: %v", err)
	}
	c.serve(t, "stable", "CONSTRUCT-CHANNEL-testing", bestBefore(30))
	if err := c.follow(t, "stable"); !errors.Is(err, update.ErrOtherChannel) {
		t.Errorf("following stable, testing's index at stable's place: %v", err)
	}
	if got := defaultComponent(t, c.root); len(got) != 0 {
		t.Errorf("refused, the default component still reads %v", got)
	}
	c.serve(t, "stable", bestBefore(30))
	if err := c.follow(t, "stable"); !errors.Is(err, update.ErrOtherChannel) {
		t.Errorf("following stable, an index naming no channel: %v", err)
	}
}

// A signed index stays signed: whoever may write the bucket can put back an old one and keep
// machines from a release that fixes what they run. A machine takes only an index whose
// best-before day has not come, and none without one.
func TestAMachineRefusesAnIndexPastItsDay(t *testing.T) {
	c := newIndexCDN(t)
	c.serve(t, "testing", "CONSTRUCT-CHANNEL-testing", bestBefore(1))
	if err := c.follow(t, "testing"); err != nil {
		t.Fatalf("testing's own index, current: refused: %v", err)
	}
	c.serve(t, "testing", "CONSTRUCT-CHANNEL-testing", bestBefore(0))
	if err := c.follow(t, "testing"); !errors.Is(err, update.ErrStale) {
		t.Errorf("an index whose day is today: %v", err)
	}
	c.serve(t, "testing", "CONSTRUCT-CHANNEL-testing", bestBefore(-3))
	if err := c.follow(t, "testing"); !errors.Is(err, update.ErrStale) {
		t.Errorf("an index past its day: %v", err)
	}
	if got := defaultComponent(t, c.root); len(got) != 0 {
		t.Errorf("refused, the default component still reads %v", got)
	}
	c.serve(t, "testing", "CONSTRUCT-CHANNEL-testing")
	if err := c.follow(t, "testing"); !errors.Is(err, update.ErrStale) {
		t.Errorf("an index with no day: %v", err)
	}
}

// The check reads every index systemd-sysupdate will read for the default component: a person's
// source in /etc outranks the channel's link and is checked as well, a transfer masked to
// /dev/null or of a local source reads no index, and a link is followed inside the root.
func TestTheCheckReadsTheIndexesSysupdateReads(t *testing.T) {
	c := newIndexCDN(t)
	c.serve(t, "testing", "CONSTRUCT-CHANNEL-testing", bestBefore(30))
	if err := c.follow(t, "testing"); err != nil {
		t.Fatalf("testing's own index: %v", err)
	}
	transfer := func(path, typ, url string) {
		writeFile(t, filepath.Join(c.root, path), []byte("[Source]\nType="+typ+"\nPath="+url+"\n\n[Target]\nType=partition\nPath=auto\n"))
	}
	transfer("etc/sysupdate.d/90-uki.transfer", "url-file", c.srv.URL+"/mirror")
	if err := channelCmd([]string{"--check"}, io.Discard, c.root); err == nil {
		t.Error("a person's source with no index: taken")
	}
	c.serve(t, "mirror", "CONSTRUCT-CHANNEL-stable", bestBefore(30))
	if err := channelCmd([]string{"--check"}, io.Discard, c.root); !errors.Is(err, update.ErrOtherChannel) {
		t.Errorf("a person's source, with stable's index, on testing: %v", err)
	}
	c.serve(t, "mirror", "CONSTRUCT-CHANNEL-testing", bestBefore(30))
	if err := channelCmd([]string{"--check"}, io.Discard, c.root); err != nil {
		t.Errorf("a person's source, with testing's index: %v", err)
	}
	transfer("usr/lib/sysupdate.testing.d/30-masked.transfer", "url-file", c.srv.URL+"/nowhere")
	transfer("etc/sysupdate.d/40-local.transfer", "regular-file", c.srv.URL+"/nowhere")
	if err := os.Symlink("/dev/null", filepath.Join(c.root, "etc/sysupdate.d/30-masked.transfer")); err != nil {
		t.Fatal(err)
	}
	if err := channelCmd([]string{"--link"}, io.Discard, c.root); err != nil {
		t.Fatal(err)
	}
	if err := channelCmd([]string{"--check"}, io.Discard, c.root); err != nil {
		t.Errorf("with a masked transfer and a local source: %v", err)
	}
}

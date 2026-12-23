package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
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

// newIndexCDN is a CDN serving each channel's own index, current, and a root with the transfers
// cmd/image lays, reading it, and its release key's public half.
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
		c.serve(t, ch, "CONSTRUCT-CHANNEL-"+ch, bestBefore(30))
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

// gone takes the index at the channel's place away.
func (c *indexCDN) gone(at string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.at, at)
}

// follow makes the machine follow ch, and answers whether the check before an update takes the
// index at its place.
func (c *indexCDN) follow(t *testing.T, ch string) error {
	t.Helper()
	return channelCmd([]string{ch}, io.Discard, c.root)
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
	if err := c.follow(t, "stable"); err != nil {
		t.Fatalf("stable's own index, current: refused: %v", err)
	}
	c.serve(t, "stable", "CONSTRUCT-CHANNEL-testing", bestBefore(30))
	if err := c.follow(t, "stable"); !errors.Is(err, update.ErrOtherChannel) {
		t.Errorf("following stable, testing's index at stable's place: %v", err)
	}
	if got := component(t, c.root, "sysupdate.d"); len(got) != 0 {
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
	if got := component(t, c.root, "sysupdate.d"); len(got) != 0 {
		t.Errorf("refused, the default component still reads %v", got)
	}
	c.serve(t, "testing", "CONSTRUCT-CHANNEL-testing")
	if err := c.follow(t, "testing"); !errors.Is(err, update.ErrStale) {
		t.Errorf("an index with no day: %v", err)
	}
}

// The check reads every index systemd-sysupdate will read for the default component: a person's
// source in /etc outranks the channel's link and is checked as well, a transfer masked to
// /dev/null or of a local source reads no index, and a link, absolute or relative, is followed
// inside the root.
func TestTheCheckReadsTheIndexesSysupdateReads(t *testing.T) {
	c := newIndexCDN(t)
	link := func() error { return channelCmd([]string{"--link"}, io.Discard, c.root) }
	if err := link(); err != nil {
		t.Fatalf("testing's own index: %v", err)
	}
	transfer := func(path, typ, url string) {
		writeFile(t, filepath.Join(c.root, path), []byte("[Source]\nType="+typ+"\nPath="+url+"\n\n[Target]\nType=partition\nPath=auto\n"))
	}
	transfer("etc/sysupdate.d/90-uki.transfer", "url-file", c.srv.URL+"/mirror")
	if err := link(); err == nil {
		t.Error("a person's source with no index: taken")
	}
	c.serve(t, "mirror", "CONSTRUCT-CHANNEL-stable", bestBefore(30))
	if err := link(); !errors.Is(err, update.ErrOtherChannel) {
		t.Errorf("a person's source, with stable's index, on testing: %v", err)
	}
	c.serve(t, "mirror", "CONSTRUCT-CHANNEL-testing", bestBefore(30))
	if err := link(); err != nil {
		t.Errorf("a person's source, with testing's index: %v", err)
	}
	transfer("usr/lib/sysupdate.testing.d/30-masked.transfer", "url-file", c.srv.URL+"/nowhere")
	transfer("etc/sysupdate.d/40-local.transfer", "regular-file", c.srv.URL+"/nowhere")
	for _, dir := range []string{"etc/sysupdate.d", "etc/sysupdate.testing.d"} {
		if err := os.MkdirAll(filepath.Join(c.root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/dev/null", filepath.Join(c.root, dir, "30-masked.transfer")); err != nil {
			t.Fatal(err)
		}
	}
	if err := link(); err != nil {
		t.Errorf("with a masked transfer and a local source: %v", err)
	}
	for name, target := range map[string]string{
		"20-root.transfer":        "/usr/lib/sysupdate.stable.d/20-root.transfer",
		"10-root-verity.transfer": "../../usr/lib/sysupdate.stable.d/10-root-verity.transfer",
	} {
		p := filepath.Join(c.root, "etc/sysupdate.d", name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		if err := link(); !errors.Is(err, update.ErrOtherChannel) {
			t.Errorf("a person's link to %s, stable's: %v", target, err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}

// What systemd runs of each updater before its systemd-sysupdate reads a component - the daily
// construct-update.service, and systemd-sysupdated, GNOME Software's, which offers the default
// component and each channel's own - leaves no component reading an index it did not take as its
// channel's and current, after a start that took them all: one refused, out of reach, or not read
// for an error of the machine's own leaves its component, or every one, reading nothing, and an
// updater stops only while the default component would read nothing. A component whose index is
// taken reads it, the default the followed channel's, also while another's is refused.
func TestTheUpdatersReadOnlyACheckedIndex(t *testing.T) {
	units := []string{
		"../../image/rootfs/usr/lib/systemd/system/construct-update.service",
		"../../image/rootfs/usr/lib/systemd/system/systemd-sysupdated.service.d/10-construct.conf",
	}
	none := map[string]string{"sysupdate.d": "", "sysupdate.testing.d": "", "sysupdate.stable.d": ""}
	for name, s := range map[string]struct {
		change func(t *testing.T, c *indexCDN)
		// reads is each component's transfers' source, "testing" or "stable" at the CDN, or none.
		reads map[string]string
	}{
		"every index current": {func(*testing.T, *indexCDN) {}, map[string]string{"sysupdate.d": "testing", "sysupdate.testing.d": "testing", "sysupdate.stable.d": "stable"}},
		"testing's past its day": {func(t *testing.T, c *indexCDN) { c.serve(t, "testing", "CONSTRUCT-CHANNEL-testing", bestBefore(-1)) },
			map[string]string{"sysupdate.d": "", "sysupdate.testing.d": "", "sysupdate.stable.d": "stable"}},
		"testing's out of reach": {func(_ *testing.T, c *indexCDN) { c.gone("testing") },
			map[string]string{"sysupdate.d": "", "sysupdate.testing.d": "", "sysupdate.stable.d": "stable"}},
		"stable's another channel's": {func(t *testing.T, c *indexCDN) { c.serve(t, "stable", "CONSTRUCT-CHANNEL-testing", bestBefore(30)) },
			map[string]string{"sysupdate.d": "testing", "sysupdate.testing.d": "testing", "sysupdate.stable.d": ""}},
		"stable with no index yet": {func(_ *testing.T, c *indexCDN) { c.gone("stable") },
			map[string]string{"sysupdate.d": "testing", "sysupdate.testing.d": "testing", "sysupdate.stable.d": ""}},
		"the keyring unreadable": {func(t *testing.T, c *indexCDN) {
			if err := os.Remove(filepath.Join(c.root, update.KeyringPath)); err != nil {
				t.Fatal(err)
			}
		}, none},
		"a transfer unreadable": {func(t *testing.T, c *indexCDN) {
			if err := os.MkdirAll(filepath.Join(c.root, "etc/sysupdate.d/20-root.transfer"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, none},
		"a channel file construct did not write": {func(t *testing.T, c *indexCDN) {
			writeFile(t, filepath.Join(c.root, channelFile), []byte("SYSUPDATE_COMPONENT=\"--component=stable\"\n"))
		}, none},
		"/run that cannot be written": {func(t *testing.T, c *indexCDN) {
			if err := os.RemoveAll(filepath.Join(c.root, "run")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(c.root, "run"), nil)
		}, nil},
	} {
		for _, unit := range units {
			t.Run(name+"/"+filepath.Base(unit), func(t *testing.T) {
				c := newIndexCDN(t)
				if !startUnit(t, c.root, unit) {
					t.Fatal("with every index current, it did not start")
				}
				s.change(t, c)
				started := startUnit(t, c.root, unit)
				got := map[string]string{}
				for dir := range none {
					got[dir] = ""
					for _, url := range component(t, c.root, dir) {
						got[dir] = strings.TrimPrefix(url, c.srv.URL+"/")
					}
				}
				if started && !maps.Equal(got, s.reads) || !started && s.reads["sysupdate.d"] != "" {
					t.Errorf("started %v, and systemd-sysupdate reads %v, want %v", started, got, s.reads)
				}
			})
		}
	}
}

// startUnit runs what systemd runs of unit before its systemd-sysupdate reads a component: each
// construct channel line in order, on root, stopping at one that fails unless the line takes its
// failure (-), and answers whether the unit got to systemd-sysupdate.
func startUnit(t *testing.T, root, unit string) bool {
	t.Helper()
	b, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	section := ""
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "[") {
			section = line
		}
		key, cmd, _ := strings.Cut(line, "=")
		if section != "[Service]" || key != "ExecStartPre" && key != "ExecStart" {
			continue
		}
		args := strings.Fields(strings.TrimLeft(cmd, "-@:+!|"))
		if filepath.Base(args[0]) != "construct" {
			return true
		}
		if args[1] != "channel" {
			t.Fatalf("%s runs %s, of which this test cannot say what systemd-sysupdate reads", unit, cmd)
		}
		if err := channelCmd(args[2:], io.Discard, root); err != nil && !strings.HasPrefix(cmd, "-") {
			return false
		}
	}
	return true
}

// systemd-sysupdate reads a transfer's drop-ins after it - <name>.transfer.d/*.conf in each of the
// component's directories, the first of a file name read and one masked to /dev/null left out -
// and spaces around a line's = as none: the check reads the source those leave, which a drop-in
// or a spaced Path= turns to another channel's index. A drop-in it cannot read keeps every
// component masked.
func TestTheCheckReadsATransfersDropInsAndSpacedLines(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string // a file at each path, "->target" a link
		want  error             // the check's refusal; nil for the index taken
	}{
		"a spaced Path=": {map[string]string{"etc/sysupdate.d/90-uki.transfer": "[Source]\nType = url-file\nPath = MIRROR\n"}, update.ErrOtherChannel},
		"a drop-in of the image's": {map[string]string{
			"usr/lib/sysupdate.d/20-root.transfer.d/50-mirror.conf": "[Source]\nPath=MIRROR\n"}, update.ErrOtherChannel},
		"a drop-in of a person's": {map[string]string{
			"etc/sysupdate.d/20-root.transfer.d/50-mirror.conf": "[Source]\nPath=MIRROR\n"}, update.ErrOtherChannel},
		"a drop-in masked": {map[string]string{
			"usr/lib/sysupdate.d/20-root.transfer.d/50-mirror.conf": "[Source]\nPath=MIRROR\n",
			"etc/sysupdate.d/20-root.transfer.d/50-mirror.conf":     "->/dev/null"}, nil},
		"a drop-in read after it": {map[string]string{
			"usr/lib/sysupdate.d/20-root.transfer.d/50-mirror.conf": "[Source]\nPath=MIRROR\n",
			"usr/lib/sysupdate.d/20-root.transfer.d/60-back.conf":   "[Source]\nPath=TESTING\n"}, nil},
		"a drop-in in another section": {map[string]string{
			"usr/lib/sysupdate.d/20-root.transfer.d/50-mirror.conf": "[Target]\nPath=MIRROR\n"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			idx := newIndexCDN(t)
			idx.serve(t, "mirror", "CONSTRUCT-CHANNEL-stable", bestBefore(30))
			for path, body := range c.files {
				body = strings.NewReplacer("MIRROR", idx.srv.URL+"/mirror", "TESTING", idx.srv.URL+"/testing").Replace(body)
				if target, ok := strings.CutPrefix(body, "->"); ok {
					if err := os.MkdirAll(filepath.Dir(filepath.Join(idx.root, path)), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, filepath.Join(idx.root, path)); err != nil {
						t.Fatal(err)
					}
					continue
				}
				writeFile(t, filepath.Join(idx.root, path), []byte(body))
			}
			if err := channelCmd([]string{"--link"}, io.Discard, idx.root); !errors.Is(err, c.want) {
				t.Errorf("--link: %v, want %v", err, c.want)
			}
		})
	}
	for name, lay := range map[string]func(root string) error{
		"a drop-in that is no file": func(root string) error {
			return os.MkdirAll(filepath.Join(root, "etc/sysupdate.d/20-root.transfer.d/50-unreadable.conf"), 0o755)
		},
		"a line continued": func(root string) error {
			return os.WriteFile(filepath.Join(root, "usr/lib/sysupdate.testing.d/20-root.transfer"), []byte("[Source]\nType=url-file\nPath=https://a\\\n/b\n"), 0o644)
		},
	} {
		idx := newIndexCDN(t)
		if err := lay(idx.root); err != nil {
			t.Fatal(err)
		}
		if err := channelCmd([]string{"--link"}, io.Discard, idx.root); err == nil {
			t.Errorf("with %s: taken", name)
		}
		for _, dir := range []string{"sysupdate.d", "sysupdate.testing.d", "sysupdate.stable.d"} {
			if got := component(t, idx.root, dir); len(got) != 0 {
				t.Errorf("with %s, %s reads %v", name, dir, got)
			}
		}
	}
}

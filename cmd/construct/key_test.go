package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/securitykey"
)

// fakePrograms puts first on PATH a shell script for each name, its body the script's, and
// answers their directory, where a script finds its state as "$d".
func fakePrograms(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nd=$(dirname \"$0\")\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// cancelAt cancels once what is written to it says say: an interrupt that lands as a command tells
// the person what comes next.
type cancelAt struct {
	say    string
	cancel context.CancelFunc
}

func (c cancelAt) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(c.say)) {
		c.cancel()
	}
	return len(p), nil
}

// cancelOnceWritten cancels once file is there: what a fake program writes where the interrupt is
// to land.
func cancelOnceWritten(ctx context.Context, cancel context.CancelFunc, file string) {
	for ctx.Err() == nil {
		if _, err := os.Stat(file); err == nil {
			cancel()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const (
	unenrolled = `{"keyslots":{"0":{"type":"luks2"}},"tokens":{}}`
	enrolled   = `{"keyslots":{"0":{"type":"luks2"},"3":{"type":"luks2"}},"tokens":{"0":{"type":"systemd-fido2","keyslots":["3"]}}}`
	// slot3NoToken is slot 3 written and its token not yet.
	slot3NoToken = `{"keyslots":{"0":{"type":"luks2"},"3":{"type":"luks2"}},"tokens":{}}`
)

// writeSlot3 is what the fake systemd-cryptenroll does to enroll a key: it writes slot 3, with a
// security key's token.
const writeSlot3 = `echo '` + enrolled + `' > "$d/header"`

// keyAddOnAFakeDisk puts on PATH what construct key add runs, over a LUKS2 header held in a file:
// cryptsetup says /var is opened from /dev/fake-var and dumps the header; systemd-cryptenroll,
// given the person's password, runs enroll - given the key's PIN too - or wipes slot 3;
// fido2-token says the key has its PIN. It answers the root key add is to run under, and the
// header's file.
func keyAddOnAFakeDisk(t *testing.T, enroll string) (root, header string) {
	t.Helper()
	dir := fakePrograms(t, map[string]string{
		"cryptsetup": `case "$1" in
status) printf '/dev/mapper/var is active and is in use.\n  type:    LUKS2\n  device:  /dev/fake-var\n' ;;
luksDump) cat "$d/header" ;;
*) exit 1 ;;
esac`,
		"systemd-cryptenroll": `[ "$PASSWORD" = "correct horse" ] || { echo "not the password" >&2; exit 1; }
case "$1" in
--wipe-slot=3) echo '` + unenrolled + `' > "$d/header" ;;
--fido2-device=*)
	[ "$(cat "$CREDENTIALS_DIRECTORY/cryptenroll.fido2-pin")" = 482913 ] || { echo "not the PIN" >&2; exit 1; }
	` + enroll + ` ;;
*) exit 1 ;;
esac`,
		"fido2-token": `[ "$1" = -I ] && echo 'options: rk, up, clientPin'`,
	})
	header = filepath.Join(dir, "header")
	if err := os.WriteFile(header, []byte(unenrolled+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root = t.TempDir()
	for _, d := range []string{"dev/mapper", "etc", "run"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "dev/mapper/var"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return root, header
}

// An interrupt - Ctrl-C, SIGTERM, a dropped session: main's NotifyContext - once construct key
// add has written the key's slot in /var's header takes the slot back: a slot nothing records opens
// the disk with a key construct key list does not show and construct key remove cannot reach.
func TestAnInterruptedKeyAddLeavesNoSlot(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// What the Settings app sends once /var is encrypted: the password's line, then the PIN's.
	add := func(ctx context.Context, root string, stdout io.Writer) error {
		return keyAdd(ctx, []string{"--name", "YubiKey", "--device", "/dev/hidraw-fake", "--user", me.Username, "--pin-file", "-"},
			strings.NewReader("correct horse\n482913\n"), stdout, root)
	}
	leftNoSlot := func(t *testing.T, err error, root, header string) {
		t.Helper()
		if err == nil {
			t.Fatal("an interrupted key add added its key")
		}
		b, rerr := os.ReadFile(header)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if strings.TrimSpace(string(b)) != unenrolled {
			t.Errorf("slot 3 stays in the header (key add: %v)", err)
		}
		if keys, rerr := securitykey.Read(filepath.Join(root, "etc")); rerr != nil || len(keys) != 0 {
			t.Errorf("recorded %+v %v", keys, rerr)
		}
	}
	t.Run("at the second touch", func(t *testing.T) {
		root, header := keyAddOnAFakeDisk(t, writeSlot3)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := add(ctx, root, cancelAt{"touch the key again", cancel})
		leftNoSlot(t, err, root, header)
	})
	t.Run("as systemd-cryptenroll writes the slot", func(t *testing.T) {
		root, header := keyAddOnAFakeDisk(t, writeSlot3+`; touch "$d/written"; exec sleep 60`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go cancelOnceWritten(ctx, cancel, filepath.Join(filepath.Dir(header), "written"))
		err := add(ctx, root, io.Discard)
		leftNoSlot(t, err, root, header)
	})
	// systemd-cryptenroll writes the slot, then the token that names it: ended between the two, it
	// leaves a slot no token names.
	t.Run("before systemd-cryptenroll writes the slot's token", func(t *testing.T) {
		root, header := keyAddOnAFakeDisk(t, `echo '`+slot3NoToken+`' > "$d/header"; touch "$d/written"; exec sleep 60`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go cancelOnceWritten(ctx, cancel, filepath.Join(filepath.Dir(header), "written"))
		err := add(ctx, root, io.Discard)
		leftNoSlot(t, err, root, header)
	})
}

// A PIN a FIDO2 key refuses - fewer than 4 bytes or more than 63 (CTAP 2.1) - is refused before
// the person is asked to touch the key, as install refuses it.
func TestKeyAddRefusesAPINTheKeyWould(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	root, header := keyAddOnAFakeDisk(t, writeSlot3)
	var out bytes.Buffer
	err = keyAdd(t.Context(), []string{"--name", "YubiKey", "--device", "/dev/hidraw-fake", "--user", me.Username, "--pin-file", "-"},
		strings.NewReader("correct horse\n123\n"), &out, root)
	if err == nil || !strings.Contains(err.Error(), "4 to 63") {
		t.Errorf("a 3-byte PIN: %v", err)
	}
	if strings.Contains(out.String(), "touch") {
		t.Errorf("asked to touch the key for a PIN it refuses: %q", out.String())
	}
	if b, _ := os.ReadFile(header); strings.TrimSpace(string(b)) != unenrolled {
		t.Errorf("the header is %s", b)
	}
}

// construct key devices --json lists the FIDO2 keys plugged in as fido2-token -L does, each by
// its node and its name - what the installer offers to enroll - one without a name by its node.
func TestKeyDevicesListsTheKeysPluggedIn(t *testing.T) {
	fakePrograms(t, map[string]string{
		"fido2-token": `[ "$1" = -L ] || exit 1
echo '/dev/hidraw4: vendor=0x1050, product=0x0407 (Yubico YubiKey OTP+FIDO+CCID)'
echo 'a line that is no key'
echo '/dev/hidraw7: vendor=0x20a0, product=0x42b1'`,
	})
	var out bytes.Buffer
	if err := keyCmd(t.Context(), []string{"devices", "--json"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	var got []struct{ Device, Name string }
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	want := []struct{ Device, Name string }{{"/dev/hidraw4", "Yubico YubiKey OTP+FIDO+CCID"}, {"/dev/hidraw7", "/dev/hidraw7"}}
	if !slices.Equal(got, want) {
		t.Errorf("the keys are %+v, want %+v", got, want)
	}
}

// fakeCredential puts on PATH a fido2-cred that makes a credential on a touched key and says of it
// what a key says: an id, and its public key.
func fakeCredential(t *testing.T) {
	t.Helper()
	creds := fakePrograms(t, map[string]string{"fido2-cred": `case "$1" in -M) : > "$5" ;; -V) cp "$d/verified" "$5" ;; *) exit 1 ;; esac`})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	verified := base64.StdEncoding.EncodeToString([]byte("credential")) + "\n" + string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	if err := os.WriteFile(filepath.Join(creds, "verified"), []byte(verified), 0o644); err != nil {
		t.Fatal(err)
	}
}

// systemd-cryptenroll wrote the key's slot, and the header, read to learn which slot that is,
// cannot be read at once: the slot opens the disk with the key, so key add reads the header again
// and records the key, and leaves no slot that construct key list does not show and construct key
// remove cannot reach.
func TestAKeyAddWhoseHeaderIsBusyAtFirstRecordsItsSlot(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	root, header := keyAddOnAFakeDisk(t, writeSlot3)
	fakeCredential(t)
	dir := filepath.Dir(header)
	// luksDump fails once, the first time after the read before systemd-cryptenroll.
	fakePrograms(t, map[string]string{"cryptsetup": `case "$1" in
status) printf '  device:  /dev/fake-var\n' ;;
luksDump) if [ -e "` + dir + `/dumped" ] && [ ! -e "` + dir + `/failed" ]; then : > "` + dir + `/failed"; echo "Device is busy" >&2; exit 1; fi
	: > "` + dir + `/dumped"; cat "` + header + `" ;;
*) exit 1 ;;
esac`})
	err = keyAdd(t.Context(), []string{"--name", "YubiKey", "--device", "/dev/hidraw-fake", "--user", me.Username, "--pin-file", "-"},
		strings.NewReader("correct horse\n482913\n"), io.Discard, root)
	if err != nil {
		t.Fatalf("key add: %v", err)
	}
	keys, err := securitykey.Read(filepath.Join(root, "etc"))
	if err != nil || len(keys) != 1 || keys[0].Name != "YubiKey" || keys[0].Slot != 3 {
		t.Errorf("recorded %+v %v, want YubiKey in slot 3", keys, err)
	}
	if b, _ := os.ReadFile(header); strings.TrimSpace(string(b)) != enrolled {
		t.Errorf("the header is %s", b)
	}
}

// Two construct key adds at once take turns. One waits for a touch that never comes while the
// other's key is plugged in and touched: if the second wrote its slot meanwhile, that slot was the
// one new slot in the header when the first gave up, and the first took it back - the second's key
// recorded as opening the disk, its slot gone. Taking turns, the second's slot is written once the
// first is done, and stays.
func TestConcurrentKeyAddsTakeTurns(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// One key waits for a touch, and is not touched, once the test has seen it wait.
	root, header := keyAddOnAFakeDisk(t, `case "$1" in *untouched)
	touch "$d/waiting"; until [ -e "$d/go" ]; do sleep 0.01; done
	echo "fido2: FIDO_ERR_ACTION_TIMEOUT" >&2; exit 1 ;;
esac
	`+writeSlot3)
	dir := filepath.Dir(header)
	fakeCredential(t)
	add := func(name, device string) <-chan error {
		done := make(chan error, 1)
		go func() {
			done <- keyAdd(t.Context(), []string{"--name", name, "--device", device, "--user", me.Username, "--pin-file", "-"},
				strings.NewReader("correct horse\n482913\n"), io.Discard, root)
		}()
		return done
	}
	untouched := add("Backup", "/dev/hidraw-untouched")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "waiting")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first key add never asked for its touch")
		}
	}
	touched := add("YubiKey", "/dev/hidraw-touched")
	// Without turns the second is done long before this; taking turns, it waits for the first.
	var touchedErr error
	touchedDone := false
	select {
	case touchedErr = <-touched:
		touchedDone = true
	case <-time.After(time.Second):
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-untouched; !errors.Is(err, securitykey.ErrNotTouched) {
		t.Errorf("the key never touched: %v, want not touched", err)
	}
	if !touchedDone {
		touchedErr = <-touched
	}
	if touchedErr != nil {
		t.Fatalf("the key touched: %v", touchedErr)
	}
	if b, _ := os.ReadFile(header); strings.TrimSpace(string(b)) != enrolled {
		t.Errorf("the touched key's slot was taken back: the header is %s", b)
	}
	keys, err := securitykey.Read(filepath.Join(root, "etc"))
	if err != nil || len(keys) != 1 || keys[0].Name != "YubiKey" || keys[0].Slot != 3 {
		t.Errorf("recorded %+v %v, want YubiKey in slot 3", keys, err)
	}
}

// The Settings app runs construct key list --json as its person, whom device-mapper refuses
// (cryptsetup status needs root): whether /var is encrypted - whether adding a key asks for the
// password - is said all the same, from whether /dev/mapper/var is there.
func TestKeyListTellsItsPersonWhetherVarIsEncrypted(t *testing.T) {
	fakePrograms(t, map[string]string{
		"cryptsetup": "echo 'Cannot initialize device-mapper, running as non-root user.' >&2; exit 1",
	})
	for _, encrypted := range []bool{true, false} {
		root := t.TempDir()
		if encrypted {
			mapper := filepath.Join(root, "dev", "mapper")
			if err := os.MkdirAll(mapper, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(mapper, "var"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		if err := keyList([]string{"--json"}, &out, root); err != nil {
			t.Fatalf("encrypted %v: %v", encrypted, err)
		}
		var got struct {
			Encrypted bool `json:"encrypted"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Encrypted != encrypted {
			t.Errorf("encrypted %v: %s %v", encrypted, out.String(), err)
		}
	}
}

// Off until turned on; on and off again; removed does nothing while it is off.
func TestLockOnRemoval(t *testing.T) {
	etc := t.TempDir()
	say := func() string {
		var b strings.Builder
		if err := keyLockOnRemoval(nil, &b, etc); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(b.String())
	}
	if say() != "off" {
		t.Error("on before it was asked for")
	}
	if err := keyRemoved(t.Context(), etc); err != nil {
		t.Errorf("removed while off: %v", err)
	}
	if err := keyLockOnRemoval([]string{"on"}, io.Discard, etc); err != nil || say() != "on" {
		t.Errorf("on: %v %s", err, say())
	}
	if err := keyLockOnRemoval([]string{"off"}, io.Discard, etc); err != nil || say() != "off" {
		t.Errorf("off: %v %s", err, say())
	}
	if err := keyLockOnRemoval([]string{"maybe"}, io.Discard, etc); err == nil {
		t.Error("maybe passed")
	}
}

package securitykey

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The keyslots a systemd-fido2 token opens, and not the TPM's or the recovery key's.
func TestSlots(t *testing.T) {
	h := Header{Tokens: map[string]Token{
		"0": {Type: "systemd-tpm2", Keyslots: []string{"1"}},
		"1": {Type: "systemd-recovery", Keyslots: []string{"2"}},
		"2": {Type: "systemd-fido2", Keyslots: []string{"4"}},
		"3": {Type: "systemd-fido2", Keyslots: []string{"3"}},
	}}
	slots, err := h.fido2Slots()
	if err != nil || len(slots) != 2 || slots[0] != 3 || slots[1] != 4 {
		t.Errorf("%v %v", slots, err)
	}
	if s, err := newSlot([]int{3}, []int{3, 4}); err != nil || s != 4 {
		t.Errorf("new slot %d %v", s, err)
	}
	if _, err := newSlot([]int{3}, []int{3}); err == nil {
		t.Error("no new slot passed")
	}
}

// A security key's token naming a keyslot that is no number is an error, not a slot passed over:
// the slot a key is removed by must be the one it opens.
func TestATokenOfNoKeyslotNumberIsRefused(t *testing.T) {
	h := Header{Tokens: map[string]Token{"0": {Type: "systemd-fido2", Keyslots: []string{"one"}}}}
	if slots, err := h.fido2Slots(); err == nil {
		t.Errorf("slots %v", slots)
	}
}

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

// fakeCryptsetup puts first on PATH a cryptsetup whose luksDump --dump-json-metadata prints
// header, and which fails asked anything else.
func fakeCryptsetup(t *testing.T, header string) {
	t.Helper()
	dir := fakePrograms(t, map[string]string{"cryptsetup": `[ "$1" = luksDump ] && [ "$2" = --dump-json-metadata ] || exit 1
exec cat "$d/header.json"`})
	if err := os.WriteFile(filepath.Join(dir, "header.json"), []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A header holds kinds only: what luksDump says of salts, digests and the TPM's sealed blob is not
// read, so nothing made from a Header can carry it.
func TestHeaderHoldsNoSecret(t *testing.T) {
	fakeCryptsetup(t, `{"keyslots":{"0":{"type":"luks2","kdf":{"salt":"c2FsdA=="}}},
		"tokens":{"0":{"type":"systemd-tpm2","keyslots":["0"],"tpm2-blob":"YmxvYg=="}},
		"digests":{"0":{"digest":"ZGlnZXN0"}}}`)
	h, err := ReadHeader(t.Context(), "/dev/var")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"c2FsdA==", "YmxvYg==", "ZGlnZXN0"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the header kept %s: %s", secret, b)
		}
	}
	if h.Keyslots["0"].Type != "luks2" || h.Tokens["0"].Type != "systemd-tpm2" {
		t.Errorf("header = %+v", h)
	}
}

// What cryptsetup prints that is not JSON is an error, not an empty header with no slots.
func TestAHeaderThatIsNotJSONIsRefused(t *testing.T) {
	fakeCryptsetup(t, "Device /dev/var is not a valid LUKS device.\n")
	if h, err := ReadHeader(t.Context(), "/dev/var"); err == nil {
		t.Errorf("header = %+v", h)
	}
}

// /var is encrypted when systemd-cryptsetup opened it as mapper/var; a /dev that cannot say so is
// an error, not an unencrypted /var.
func TestEncrypted(t *testing.T) {
	dev := t.TempDir()
	if enc, err := Encrypted(dev); enc || err != nil {
		t.Errorf("no mapper/var: %v %v", enc, err)
	}
	if err := os.Mkdir(filepath.Join(dev, "mapper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dev, "mapper", "var"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if enc, err := Encrypted(dev); !enc || err != nil {
		t.Errorf("mapper/var: %v %v", enc, err)
	}
	notADir := filepath.Join(t.TempDir(), "dev")
	if err := os.WriteFile(notADir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if enc, err := Encrypted(notADir); enc || err == nil {
		t.Errorf("a /dev that is a file: %v %v", enc, err)
	}
}

// encryptedDev is a /dev whose /var systemd-cryptsetup opened.
func encryptedDev(t *testing.T) string {
	t.Helper()
	dev := t.TempDir()
	if err := os.Mkdir(filepath.Join(dev, "mapper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dev, "mapper", "var"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return dev
}

// The partition /var is opened from is the device cryptsetup status names; an unencrypted /var has
// none, and cryptsetup is not asked.
func TestVarPartition(t *testing.T) {
	fakePrograms(t, map[string]string{"cryptsetup": `[ "$1 $2" = "status var" ] || exit 1
printf '/dev/mapper/var is active and is in use.\n  type:    LUKS2\n  device:  /dev/nvme0n1p5\n'`})
	if p, err := VarPartition(t.Context(), t.TempDir()); p != "" || err != nil {
		t.Errorf("unencrypted: %q %v", p, err)
	}
	if p, err := VarPartition(t.Context(), encryptedDev(t)); p != "/dev/nvme0n1p5" || err != nil {
		t.Errorf("encrypted: %q %v", p, err)
	}
	fakePrograms(t, map[string]string{"cryptsetup": `printf '  type:    LUKS2\n'`})
	if p, err := VarPartition(t.Context(), encryptedDev(t)); err == nil {
		t.Errorf("a status that names no device: %q", p)
	}
	fakePrograms(t, map[string]string{"cryptsetup": `echo "Device var not found" >&2; exit 4`})
	if p, err := VarPartition(t.Context(), encryptedDev(t)); err == nil || !strings.Contains(err.Error(), "Device var not found") {
		t.Errorf("cryptsetup failing: %q %v", p, err)
	}
}

const (
	unenrolled = `{"keyslots":{"0":{"type":"luks2"}},"tokens":{}}`
	enrolled   = `{"keyslots":{"0":{"type":"luks2"},"3":{"type":"luks2"}},"tokens":{"0":{"type":"systemd-fido2","keyslots":["3"]}}}`
	// writeSlot3 is what systemd-cryptenroll does to enroll a key: it writes slot 3, with a
	// security key's token.
	writeSlot3 = `echo '` + enrolled + `' > "$d/header"`
	// writeSlotBack is what systemd-cryptenroll --wipe-slot=3 does to a header enrolled in slot 3.
	writeSlotBack = `echo '` + unenrolled + `' > "$d/header"`
)

// aDisk puts on PATH what Enroll runs, over a LUKS2 header in a file that starts as header:
// cryptsetup dumps it; systemd-cryptenroll, given the password "correct horse", runs enroll -
// given the PIN 482913 too - or wipes slot 3 with wipe; fido2-token says the key has its PIN. Each
// systemd-cryptenroll's first argument is recorded in "cryptenroll". It answers the directory.
func aDisk(t *testing.T, header, enroll, wipe string) string {
	t.Helper()
	dir := fakePrograms(t, map[string]string{
		"cryptsetup": `[ "$1" = luksDump ] || exit 1
cat "$d/header"`,
		"systemd-cryptenroll": `echo "$1" >> "$d/cryptenroll"
[ "$PASSWORD" = "correct horse" ] || { echo "not the password" >&2; exit 1; }
case "$1" in
--wipe-slot=3) ` + wipe + ` ;;
--fido2-device=/dev/hidraw-fake)
	[ "$(cat "$CREDENTIALS_DIRECTORY/cryptenroll.fido2-pin")" = 482913 ] || { echo "not the PIN" >&2; exit 1; }
	` + enroll + ` ;;
*) exit 1 ;;
esac`,
		"fido2-token": `[ "$1 $2" = "-I /dev/hidraw-fake" ] && echo 'options: rk, up, clientPin'`,
	})
	if err := os.WriteFile(filepath.Join(dir, "header"), []byte(header+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// enroll runs Enroll for the key at /dev/hidraw-fake, failing the test if it is not done in a few
// seconds: Enroll reads the header for up to a minute, and that is a minute it should not take.
func enroll(t *testing.T, run string) (int, error) {
	t.Helper()
	type result struct {
		slot int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		slot, err := Enroll(t.Context(), run, "/dev/fake-var", "correct horse", "/dev/hidraw-fake", "482913")
		done <- result{slot, err}
	}()
	select {
	case r := <-done:
		return r.slot, r.err
	case <-time.After(3 * time.Second):
		t.Fatal("Enroll still runs after 3 seconds")
		return 0, nil
	}
}

// asked is the first argument of each systemd-cryptenroll run on the disk at dir, and its header.
func asked(t *testing.T, dir string) (cryptenroll []string, header string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "cryptenroll"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	h, err := os.ReadFile(filepath.Join(dir, "header"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b)), strings.TrimSpace(string(h))
}

// An enrolled key's slot is the one new slot in the header, unlocked by the password with the
// key's PIN, which is left nowhere under run.
func TestEnrollAnswersTheNewSlot(t *testing.T) {
	disk := aDisk(t, unenrolled, writeSlot3, "exit 1")
	run := t.TempDir()
	if slot, err := enroll(t, run); slot != 3 || err != nil {
		t.Fatalf("enrolled in %d: %v", slot, err)
	}
	if c, h := asked(t, disk); len(c) != 1 || h != enrolled {
		t.Errorf("systemd-cryptenroll was asked %q; the header is %s", c, h)
	}
	if left, err := os.ReadDir(run); err != nil || len(left) != 0 {
		t.Errorf("left under run: %v %v", left, err)
	}
}

// What fails before systemd-cryptenroll runs writes nothing: the key's own information, or the
// header that is to say which slot is new.
func TestEnrollThatCannotStartWritesNothing(t *testing.T) {
	for name, scripts := range map[string]map[string]string{
		"fido2-token -I fails": {"fido2-token": `echo "fido2-token: fido_dev_open: FIDO_ERR_RX" >&2; exit 1`},
		"luksDump fails":       {"cryptsetup": `echo "Device /dev/fake-var is busy" >&2; exit 1`},
	} {
		disk := aDisk(t, unenrolled, writeSlot3, "exit 1")
		fakePrograms(t, scripts)
		if slot, err := enroll(t, t.TempDir()); err == nil {
			t.Errorf("%s: enrolled in %d", name, slot)
		}
		if c, h := asked(t, disk); len(c) != 0 || h != unenrolled {
			t.Errorf("%s: systemd-cryptenroll was asked %q; the header is %s", name, c, h)
		}
	}
}

// A systemd-cryptenroll that fails takes back the slot it wrote, and only that: none when it wrote
// none - a touch that never came is ErrNotTouched - and none when the header has more than one new
// slot, since which is its own it cannot say. A slot it cannot take back, it says stays.
func TestAFailedEnrollTakesBackItsSlot(t *testing.T) {
	twoNew := `{"keyslots":{},"tokens":{"0":{"type":"systemd-fido2","keyslots":["0"]},"1":{"type":"systemd-fido2","keyslots":["3","4"]}}}`
	keyInSlot0 := `{"keyslots":{},"tokens":{"0":{"type":"systemd-fido2","keyslots":["0"]}}}`
	for _, c := range []struct {
		name, before, enroll, wipe string
		wiped                      bool
		header, says               string
	}{
		{"its slot written", unenrolled, writeSlot3 + `; echo "interrupted" >&2; exit 1`, writeSlotBack, true, unenrolled, "interrupted"},
		{"no slot written", unenrolled, `echo "Failed to generate FIDO2 credential: FIDO_ERR_ACTION_TIMEOUT" >&2; exit 1`, writeSlotBack, false, unenrolled, "FIDO_ERR_ACTION_TIMEOUT"},
		{"two new slots", keyInSlot0, `echo '` + twoNew + `' > "$d/header"; exit 1`, writeSlotBack, false, twoNew, "exit status 1"},
		{"its slot kept", unenrolled, writeSlot3 + `; exit 1`, `echo "the header is locked" >&2; exit 1`, true, enrolled, "its slot 3, which stays in the disk's header: systemd-cryptenroll --wipe-slot=3 /dev/fake-var: exit status 1: the header is locked"},
	} {
		disk := aDisk(t, c.before, c.enroll, c.wipe)
		slot, err := enroll(t, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: enrolled in %d: %v, want it to say %q", c.name, slot, err, c.says)
		}
		if notTouched := errors.Is(err, ErrNotTouched); notTouched != (c.name == "no slot written") {
			t.Errorf("%s: not touched is %v", c.name, notTouched)
		}
		runs := 1
		if c.wiped {
			runs = 2
		}
		called, h := asked(t, disk)
		if slices.Contains(called, "--wipe-slot=3") != c.wiped || len(called) != runs || h != c.header {
			t.Errorf("%s: systemd-cryptenroll was asked %q; the header is %s", c.name, called, h)
		}
	}
}

// A header that cannot be read once systemd-cryptenroll wrote the slot is read again, a few times
// a second, until it says which slot is new: one neither answered nor taken back would open the
// disk with a key nothing lists.
func TestEnrollReadsABusyHeaderAgain(t *testing.T) {
	disk := aDisk(t, unenrolled, writeSlot3+`; : > "$d/enrolled"`, "exit 1")
	fakePrograms(t, map[string]string{"cryptsetup": `[ "$1" = luksDump ] || exit 1
if [ -e "` + disk + `/enrolled" ]; then
	echo x >> "` + disk + `/busy"
	[ "$(wc -l < "` + disk + `/busy")" -gt 2 ] || { echo "Device is busy" >&2; exit 1; }
fi
cat "` + disk + `/header"`})
	start := time.Now()
	slot, err := enroll(t, t.TempDir())
	if slot != 3 || err != nil {
		t.Errorf("enrolled in %d: %v", slot, err)
	}
	// Twice busy, the header is read again after a pause each time, not as fast as cryptsetup runs.
	if took := time.Since(start); took < 400*time.Millisecond {
		t.Errorf("read the busy header three times in %v", took)
	}
}

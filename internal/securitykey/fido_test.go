package securitykey

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fido2-cred -V's id and PEM key become pam_u2f's line: the id, x||y, es256, +presence.
func TestCredentialLine(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	id := base64.StdEncoding.EncodeToString([]byte("credential-id"))
	out := id + "\n" + string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	line, err := credentialLine([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(line, ",")
	if len(parts) != 4 || parts[0] != id || parts[2] != "es256" || parts[3] != "+presence" {
		t.Fatalf("%q", line)
	}
	raw, err := base64.StdEncoding.DecodeString(parts[1])
	point, _ := key.PublicKey.Bytes()
	if err != nil || len(raw) != 64 || string(raw) != string(point[1:]) {
		t.Errorf("public key %x, want %x", raw, point[1:])
	}
	if _, err := credentialLine([]byte(id + "\n")); err == nil {
		t.Error("no public key passed")
	}
}

// What is no es256 credential never becomes a line of pam_u2f's mappings, which sudo, polkit and
// the lock screen take a touch by: no id, an id that is not base64, a key that is not ECDSA, or
// one on a curve other than P-256.
func TestWhatIsNoES256CredentialIsRefused(t *testing.T) {
	publicPEM := func(pub any) string {
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	}
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := base64.StdEncoding.EncodeToString([]byte("credential-id"))
	for name, out := range map[string]string{
		"no id":            "\n" + publicPEM(&p256.PublicKey),
		"no line at all":   id,
		"an id not base64": "credential id!\n" + publicPEM(&p256.PublicKey),
		"a key of junk":    id + "\n" + string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("der")})),
		"an Ed25519 key":   id + "\n" + publicPEM(edPub),
		"a P-384 key":      id + "\n" + publicPEM(&p384.PublicKey),
	} {
		if line, err := credentialLine([]byte(out)); err == nil {
			t.Errorf("%s became %q", name, line)
		}
	}
}

// A new key says noclientPin among its options; one with a PIN says clientPin.
func TestNoClientPIN(t *testing.T) {
	fresh := "proto: 0x02\nmajor: 0x05\noptions: rk, up, noplat, noclientPin, credentialMgmtPreview\n"
	set := "options: rk, up, noplat, clientPin, credentialMgmtPreview\n"
	if !noClientPIN(fresh) || noClientPIN(set) || noClientPIN("aaguid: 00\n") {
		t.Error(noClientPIN(fresh), noClientPIN(set))
	}
}

// libfido2's two answers for a touch that never came are ErrNotTouched; a wrong PIN is not.
func TestNotTouched(t *testing.T) {
	for msg, want := range map[string]bool{
		"systemd-cryptenroll: exit status 1: Failed to generate FIDO2 credential: FIDO_ERR_OPERATION_DENIED": true,
		"fido2-cred: exit status 1: fido2-cred: fido_dev_make_cred: FIDO_ERR_ACTION_TIMEOUT":                 true,
		"fido2-cred: exit status 1: fido2-cred: fido_dev_make_cred: FIDO_ERR_PIN_INVALID":                    false,
	} {
		if got := errors.Is(notTouched(errors.New(msg)), ErrNotTouched); got != want {
			t.Errorf("%q: not touched = %v, want %v", msg, got, want)
		}
	}
	if notTouched(nil) != nil {
		t.Error("notTouched(nil) is an error")
	}
}

// Devices are the lines of fido2-token -L that name a node under /dev, each by the name in its
// last parentheses, or by its node when it gives none.
func TestDevices(t *testing.T) {
	fakePrograms(t, map[string]string{"fido2-token": `[ "$1" = -L ] || exit 1
echo '/dev/hidraw4: vendor=0x1050, product=0x0407 (Yubico YubiKey OTP+FIDO+CCID)'
echo 'a line that is no key'
echo 'fido2-token: a warning (of no key)'
echo '/dev/hidraw5: (SoloKey)'
echo '/dev/hidraw7: vendor=0x20a0, product=0x42b1'`})
	got, err := Devices(t.Context())
	want := []Device{{"/dev/hidraw4", "Yubico YubiKey OTP+FIDO+CCID"}, {"/dev/hidraw5", "SoloKey"}, {"/dev/hidraw7", "/dev/hidraw7"}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("devices %+v %v, want %+v", got, err, want)
	}
	fakePrograms(t, map[string]string{"fido2-token": `echo "fido2-token: no hidraw" >&2; exit 1`})
	if got, err := Devices(t.Context()); err == nil {
		t.Errorf("fido2-token failing listed %+v", got)
	}
}

// A PIN is 4 to 63 bytes.
func TestValidPIN(t *testing.T) {
	for pin, valid := range map[string]bool{"": false, "123": false, "1234": true, strings.Repeat("9", 63): true, strings.Repeat("9", 64): false} {
		if err := ValidPIN(pin); (err == nil) != valid {
			t.Errorf("a %d-byte PIN: %v", len(pin), err)
		}
	}
}

// fakeCred puts on PATH a fido2-cred that makes a credential on the key at /dev/hidraw-fake for
// pam_u2f's origin and the user ada, asking for the PIN 482913 first, and verifies it as a key
// does: its id, then its public key. made and verified, when not empty, are scripts run in place
// of making and verifying.
func fakeCred(t *testing.T, made, verified string) (id string) {
	t.Helper()
	if made == "" {
		made = `[ "$6" = /dev/hidraw-fake ] && [ "$(sed -n 2,3p "$3")" = "$(printf '%s\n%s' "pam://construct" ada)" ] || exit 1
printf 'Enter PIN for %s: ' "$6"; read -r pin; [ "$pin" = 482913 ] || { echo FIDO_ERR_PIN_INVALID; exit 1; }
: > "$5"`
	}
	if verified == "" {
		verified = `[ -e "$3" ] && cp "$d/verified" "$5"`
	}
	dir := fakePrograms(t, map[string]string{"fido2-cred": `case "$1" in
-M) ` + made + ` ;;
-V) ` + verified + ` ;;
*) exit 1 ;;
esac`})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	id = base64.StdEncoding.EncodeToString([]byte("credential"))
	if err := os.WriteFile(filepath.Join(dir, "verified"), []byte(id+"\n"+string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))), 0o644); err != nil {
		t.Fatal(err)
	}
	return id
}

// A credential is made on the key at the device given, for pam_u2f's origin and the user, with its
// PIN typed when the key asks, and is pam_u2f's line of what the key verified; nothing is left
// under run.
func TestCredential(t *testing.T) {
	id := fakeCred(t, "", "")
	run := t.TempDir()
	line, err := Credential(t.Context(), run, "/dev/hidraw-fake", "ada", "482913")
	if err != nil || !strings.HasPrefix(line, id+",") || !strings.HasSuffix(line, ",es256,+presence") {
		t.Errorf("credential %q %v", line, err)
	}
	if left, err := os.ReadDir(run); err != nil || len(left) != 0 {
		t.Errorf("left under run: %v %v", left, err)
	}
}

// A key not touched in time is ErrNotTouched; a credential the key does not verify, or verifies
// into nothing, is an error, as is a run that is not there.
func TestACredentialNotMadeIsAnError(t *testing.T) {
	fakeCred(t, `echo "fido2-cred: fido_dev_make_cred: FIDO_ERR_ACTION_TIMEOUT"; exit 1`, "")
	if line, err := Credential(t.Context(), t.TempDir(), "/dev/hidraw-fake", "ada", "482913"); !errors.Is(err, ErrNotTouched) {
		t.Errorf("not touched: %q %v", line, err)
	}
	for name, verified := range map[string]string{"not verified": `echo "fido2-cred: invalid signature" >&2; exit 1`, "verified into nothing": `exit 0`} {
		fakeCred(t, "", verified)
		if line, err := Credential(t.Context(), t.TempDir(), "/dev/hidraw-fake", "ada", "482913"); err == nil || errors.Is(err, ErrNotTouched) {
			t.Errorf("%s: %q %v", name, line, err)
		}
	}
	fakeCred(t, "", "")
	if line, err := Credential(t.Context(), filepath.Join(t.TempDir(), "nowhere"), "/dev/hidraw-fake", "ada", "482913"); err == nil {
		t.Errorf("no run: %q", line)
	}
}

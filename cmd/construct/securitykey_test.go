package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/securitykey"
)

func pinFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pins")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A key and its backup, each with its own PIN, in the order they were named.
func TestSecurityKeysPairWithTheirPINs(t *testing.T) {
	keys, err := securityKeysFrom([]string{"/dev/hidraw4", "/dev/hidraw5"}, pinFile(t, "482913\r\nbackup-pin\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []securityKey{{"/dev/hidraw4", "482913"}, {"/dev/hidraw5", "backup-pin"}}
	if len(keys) != 2 || keys[0] != want[0] || keys[1] != want[1] {
		t.Errorf("%+v", keys)
	}
}

func TestSecurityKeysRefuse(t *testing.T) {
	for name, c := range map[string]struct {
		devices []string
		pins    string
		want    string
	}{
		"a PIN short of a key's four": {[]string{"/dev/hidraw4"}, "123\n", "4 to 63"},
		"fewer PINs than keys":        {[]string{"/dev/hidraw4", "/dev/hidraw5"}, "482913\n", "2 security keys and 1 PINs"},
		"a key without its PIN file":  {[]string{"/dev/hidraw4"}, "", "--key-pin-file"},
	} {
		t.Run(name, func(t *testing.T) {
			file := ""
			if c.pins != "" {
				file = pinFile(t, c.pins)
			}
			_, err := securityKeysFrom(c.devices, file, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
	if keys, err := securityKeysFrom(nil, "", nil); err != nil || keys != nil {
		t.Errorf("no key: %v, %v", keys, err)
	}
}

// Through pkexec the installer has one pipe: the password's line, then each key's PIN.
func TestSecurityKeysPINsAfterThePassword(t *testing.T) {
	in := bufio.NewReader(strings.NewReader("correct horse\n482913\nbackup-pin\n"))
	who, err := personFrom(in, io.Discard, "ada", "", "-")
	if err != nil || who.password != "correct horse" {
		t.Fatalf("%q %v", who.password, err)
	}
	keys, err := securityKeysFrom([]string{"/dev/hidraw4", "/dev/hidraw5"}, "-", in)
	if err != nil || len(keys) != 2 || keys[0].pin != "482913" || keys[1].pin != "backup-pin" {
		t.Errorf("%+v %v", keys, err)
	}
}

// At a terminal, with the PINs on standard input (--key-pin-file -) and no --hostname, install
// reads each key's PIN, a line, and asks the computer's name from the line after them: the PINs
// are not read to the end of the input.
func TestPINsOnStandardInputLeaveTheHostnameToBeAsked(t *testing.T) {
	in := bufio.NewReader(strings.NewReader("482913\nmy-laptop\n"))
	keys, err := securityKeysFrom([]string{"/dev/hidraw4"}, "-", in)
	if err != nil || len(keys) != 1 || keys[0].pin != "482913" {
		t.Fatalf("%+v %v", keys, err)
	}
	if name, err := askHostname(in, io.Discard); err != nil || name != "my-laptop" {
		t.Errorf("the computer's name is %q, %v", name, err)
	}
	// Input that ends before every key has its PIN is refused, as a file of too few PINs is.
	if _, err := securityKeysFrom([]string{"/dev/hidraw4", "/dev/hidraw5"}, "-", bufio.NewReader(strings.NewReader("482913\n"))); err == nil {
		t.Error("two keys took one PIN")
	}
}

// A missed touch is asked for again, up to touchTries times; any other failure, or a touch, ends
// the asking.
func TestUntilTouched(t *testing.T) {
	missed := fmt.Errorf("enroll: %w", securitykey.ErrNotTouched)
	other := errors.New("cryptsetup: no such device")
	for _, c := range []struct {
		name    string
		answers []error
		tries   int
		want    error
	}{
		{"touched", []error{nil}, 1, nil},
		{"touched on the second try", []error{missed, nil}, 2, nil},
		{"never touched", []error{missed, missed, missed, nil}, touchTries, securitykey.ErrNotTouched},
		{"another failure", []error{other, nil}, 1, other},
	} {
		tries := 0
		err := untilTouched(func(try int) error {
			tries++
			if try != tries {
				t.Errorf("%s: try %d, want %d", c.name, try, tries)
			}
			return c.answers[try-1]
		})
		if tries != c.tries || !errors.Is(err, c.want) || (c.want == nil) != (err == nil) {
			t.Errorf("%s: %d tries, err %v; want %d, %v", c.name, tries, err, c.tries, c.want)
		}
		// The installer shows the error as it is: a person's words, not the last tool's.
		if c.want == securitykey.ErrNotTouched && strings.Contains(err.Error(), "enroll") {
			t.Errorf("%s: %q carries the tool's words", c.name, err)
		}
	}
}

// An install enrolls the key and then its backup with the new disk, each in a slot of its own and
// with a credential that signs its owner in, named for the person to tell apart; the log the
// installer shows says which key is to be touched, of how many, and a failure says which key failed.
func TestAnInstallEnrollsEachSecurityKey(t *testing.T) {
	if !asRoot(t) {
		return
	}
	over(t, "/run")
	const (
		none = `{"keyslots":{"0":{"type":"luks2"}},"tokens":{}}`
		one  = `{"keyslots":{"0":{"type":"luks2"},"1":{"type":"luks2"}},"tokens":{"0":{"type":"systemd-fido2","keyslots":["1"]}}}`
		two  = `{"keyslots":{"0":{"type":"luks2"},"1":{"type":"luks2"},"2":{"type":"luks2"}},"tokens":{"0":{"type":"systemd-fido2","keyslots":["1"]},"1":{"type":"systemd-fido2","keyslots":["2"]}}}`
	)
	fakeCredential(t)
	made, err := exec.LookPath("fido2-cred")
	if err != nil {
		t.Fatal(err)
	}
	dir := fakePrograms(t, map[string]string{
		"fido2-token": `[ "$1" = -I ] && echo 'options: rk, up, clientPin'`,
		"cryptsetup":  `[ "$1" = luksDump ] && cat "$d/header"`,
		"systemd-cryptenroll": `case "$1" in
--fido2-device=/dev/hidraw-broken) echo "FIDO_ERR_PIN_INVALID" >&2; exit 1 ;;
--fido2-device=*) if grep -q '"1"' "$d/header"; then echo '` + two + `' > "$d/header"; else echo '` + one + `' > "$d/header"; fi ;;
*) exit 1 ;;
esac`,
		"fido2-cred": `if [ "$1" = -M ] && [ "$6" = /dev/hidraw-nocred ]; then echo "FIDO_ERR_UNSUPPORTED_OPTION" >&2; exit 1; fi; exec ` + made + ` "$@"`,
	})
	enroll := func(devices ...string) (string, []securitykey.Key, error) {
		writeFile(t, filepath.Join(dir, "header"), []byte(none+"\n"))
		var keys []securityKey
		for _, d := range devices {
			keys = append(keys, securityKey{device: d, pin: "482913"})
		}
		var log strings.Builder
		done, err := enrollSecurityKeys(t.Context(), slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{ReplaceAttr: dropTime})), "/dev/fake-var", "correct horse", "ada", keys)
		return log.String(), done, err
	}
	log, done, err := enroll("/dev/hidraw4", "/dev/hidraw5")
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 2 || done[0].Name != "Security key" || done[0].Slot != 1 || done[1].Name != "Backup key 1" || done[1].Slot != 2 ||
		done[0].User != "ada" || done[1].U2F == "" {
		t.Errorf("enrolled %+v", done)
	}
	for _, want := range []string{
		`"msg":"touch the security key","step":"key","key":1,"of":2,"device":"/dev/hidraw4","try":1`,
		`"msg":"touch the security key again","step":"key","key":1,"of":2,"device":"/dev/hidraw4","try":1`,
		`"msg":"touch the security key","step":"key","key":2,"of":2,"device":"/dev/hidraw5","try":1`,
		`"msg":"touch the security key again","step":"key","key":2,"of":2,"device":"/dev/hidraw5","try":1`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("no %s in\n%s", want, log)
		}
	}
	for _, device := range []string{"/dev/hidraw-broken", "/dev/hidraw-nocred"} {
		if _, done, err := enroll("/dev/hidraw4", device); err == nil || !strings.HasPrefix(err.Error(), "security key 2 ("+device+"): ") || done != nil {
			t.Errorf("%s: %+v %v", device, done, err)
		}
	}
}

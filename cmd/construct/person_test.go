package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/account"
	"github.com/Construct-Linux/os/internal/update"
)

func TestAskPersonRetriesUntilItHasOne(t *testing.T) {
	in := bufio.NewReader(strings.NewReader("Ada Lovelace\nRoot\n\nsecret\nsecreT\nsecret\nsecret\n"))
	p, err := askPerson(in, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if p.user.Name != "ada" || p.user.RealName != "Ada Lovelace" || p.password != "secret" {
		t.Fatalf("person: %+v", p)
	}
	if p.user.SudoNoPassword {
		t.Fatal("an installed person sudoes without a password")
	}
}

func TestPersonFromFlags(t *testing.T) {
	pw := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pw, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := personFrom(nil, io.Discard, "grace", "", pw)
	if err != nil || p.user.Name != "grace" || p.user.RealName != "grace" || p.password != "hunter2" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := personFrom(nil, io.Discard, "grace", "", ""); err == nil {
		t.Fatal("--user without --password-file was taken")
	}
	if _, err := personFrom(nil, io.Discard, "root", "", pw); err == nil {
		t.Fatal("root was taken as a login")
	}
}

func TestSuggestLogin(t *testing.T) {
	for in, want := range map[string]string{"Ada Lovelace": "ada", "  Grace  Hopper": "grace", "Ñandú": "and", "123": "user", "": "user"} {
		if got := suggestLogin(in); got != want {
			t.Errorf("suggestLogin(%q) = %q, want %q", in, got, want)
		}
	}
}

// construct install --check says, as JSON and writing nothing, what install refuses of the
// person and the computer's name - which the graphical installer's form shows - the login it
// suggests for a full name, and the computer's name it would set.
func TestInstallCheckSaysWhatInstallRefuses(t *testing.T) {
	check := func(args ...string) (got struct {
		Login, Hostname string
		Refused         map[string]string
	}) {
		t.Helper()
		var out bytes.Buffer
		if err := installCmd(t.Context(), append([]string{"--check"}, args...), strings.NewReader(""), &out); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("%v: %s", err, out.String())
		}
		return got
	}
	got := check("--real-name", "2pac Shakur", "--user", "pac", "--hostname", " Ada-X9 ")
	if got.Login != "pac" || got.Hostname != "ada-x9" || len(got.Refused) != 0 {
		t.Errorf("a person install takes: %+v", got)
	}
	got = check("--real-name", "Ada: Lovelace", "--user", "root", "--hostname", "ada lovelace")
	for _, field := range []string{"real_name", "user", "hostname"} {
		if got.Refused[field] == "" {
			t.Errorf("%s is not refused: %+v", field, got)
		}
	}
	// Nothing typed: no login to suggest, and the name the computer has until one is given.
	if got := check("--user", "ada"); got.Login != "" || got.Hostname != update.DefaultHostname || len(got.Refused) != 0 {
		t.Errorf("nothing typed: %+v", got)
	}
}

// The installer is in the live user's applications and autostart, theirs.
func TestOfferInstaller(t *testing.T) {
	home := t.TempDir()
	entry := filepath.Join(t.TempDir(), "io.github.construct_linux.Installer.desktop")
	if err := os.WriteFile(entry, []byte("[Desktop Entry]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := offerInstaller(home, entry, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".local/share/applications", ".config/autostart"} {
		if b, err := os.ReadFile(filepath.Join(home, dir, "io.github.construct_linux.Installer.desktop")); err != nil || string(b) != "[Desktop Entry]\n" {
			t.Errorf("%s: %q %v", dir, b, err)
		}
	}
}

// A secret from a pipe is read as typed, spaces included, the same by install - which sets the
// password and the PINs - as by key add and key remove, which must give them back.
func TestSecretsFromAPipeKeepTheirSpaces(t *testing.T) {
	p, err := personFrom(bufio.NewReader(strings.NewReader(" pass word \n")), io.Discard, "ada", "", "-")
	if err != nil || p.password != " pass word " {
		t.Fatalf("install: %q %v", p.password, err)
	}
	pin, err := keyPIN("-", bufio.NewReader(strings.NewReader(" 1234 \r\n")))
	if err != nil || pin != " 1234 " {
		t.Fatalf("key add's PIN: %q %v", pin, err)
	}
	pw, err := readSecret(bufio.NewReader(strings.NewReader(" pass word ")))
	if err != nil || pw != " pass word " {
		t.Fatalf("a last line without its end: %q %v", pw, err)
	}
}

// A machine installed on a USB disk is no live stick: its /var is LUKS, opened as /dev/mapper/var,
// as on any installed machine. After a factory reset left nobody in passwd, GNOME's Initial Setup
// makes its person; construct live writes no live user there, who sudoes without a password and
// is logged in at boot.
func TestAMachineInstalledOnUSBGetsNoLiveUser(t *testing.T) {
	sys := t.TempDir()
	// sda, a USB SSD: the root is dm-0 over two of its partitions, /var dm-1 over a third.
	disk := "devices/pci0000:00/0000:00:14.0/usb2/2-1/2-1:1.0/host0/target0:0:0/0:0:0:0/block/sda"
	writeFile(t, filepath.Join(sys, disk, "size"), []byte("1000215216\n"))
	writeFile(t, filepath.Join(sys, disk, "removable"), []byte("0\n"))
	link(t, "../"+disk, filepath.Join(sys, "block/sda"))
	for _, p := range []string{"sda2", "sda3", "sda6"} {
		writeFile(t, filepath.Join(sys, disk, p, "partition"), []byte(strings.TrimPrefix(p, "sda")+"\n"))
		link(t, "../../"+disk+"/"+p, filepath.Join(sys, "class/block", p))
	}
	writeFile(t, filepath.Join(sys, "block/dm-0/dm/name"), []byte("root\n"))
	writeFile(t, filepath.Join(sys, "block/dm-1/dm/name"), []byte("var\n"))
	writeFile(t, filepath.Join(sys, "block/dm-1/dm/uuid"), []byte("CRYPT-LUKS2-0123456789abcdef-var\n"))
	writeFile(t, filepath.Join(sys, "class/block/dm-0/slaves/sda2"), nil)
	writeFile(t, filepath.Join(sys, "class/block/dm-0/slaves/sda3"), nil)
	writeFile(t, filepath.Join(sys, "class/block/dm-1/slaves/sda6"), nil)

	// The account files of an /etc a factory reset made anew: the image's users and groups alone.
	etc, varDir := t.TempDir(), t.TempDir()
	for db, body := range map[string]string{
		"passwd":  "root:x:0:0:root:/root:/bin/bash\n",
		"shadow":  "root:!*:20000::::::\n",
		"group":   "root:x:0:\nwheel:x:10:\ndocker:x:125:\nlpadmin:x:994:\n",
		"gshadow": "root:!*::\nwheel:!*::\ndocker:!*::\nlpadmin:!*::\n",
	} {
		writeFile(t, filepath.Join(etc, db), []byte(body))
	}
	if err := liveCmd(sys, etc, varDir); err != nil {
		t.Fatalf("construct live: %v", err)
	}
	if person, err := account.HasPerson(etc); err != nil || person {
		t.Errorf("an installed machine was given the live user: %v %v", person, err)
	}
	for _, p := range []string{filepath.Join(etc, "gdm/custom.conf"), filepath.Join(varDir, "home", account.Live.Name)} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("construct live wrote %s on an installed machine", p)
		}
	}
}

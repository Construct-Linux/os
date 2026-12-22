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
	"github.com/Construct-Linux/os/internal/testns"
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

	etc, varDir := factoryFreshEtc(t), t.TempDir()
	if err := liveCmd(sys, etc, varDir, filepath.Join(t.TempDir(), "installer.desktop")); err != nil {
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

// A stick, or the test disk, that has its person already - one added by hand to a development
// root - keeps them alone: construct live writes no live user beside them.
func TestARootWithItsPersonGetsNoLiveUser(t *testing.T) {
	sys := t.TempDir()
	writeFile(t, filepath.Join(sys, "block/dm-0/dm/name"), []byte("root\n"))
	etc, varDir := factoryFreshEtc(t), t.TempDir()
	passwd := "root:x:0:0:root:/root:/bin/bash\nada:x:1000:1000:Ada:/var/home/ada:/bin/bash\n"
	writeFile(t, filepath.Join(etc, "passwd"), []byte(passwd))
	if err := liveCmd(sys, etc, varDir, filepath.Join(t.TempDir(), "installer.desktop")); err != nil {
		t.Fatalf("construct live: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(etc, "passwd")); string(b) != passwd {
		t.Errorf("passwd is now\n%s", b)
	}
	if entries, _ := os.ReadDir(varDir); len(entries) != 0 {
		t.Errorf("construct live wrote %v in /var", entries)
	}
}

// factoryFreshEtc is an /etc with the account files a factory reset makes anew, or a stick boots
// with: the image's users and groups alone.
func factoryFreshEtc(t *testing.T) string {
	t.Helper()
	etc := t.TempDir()
	for db, body := range map[string]string{
		"passwd":  "root:x:0:0:root:/root:/bin/bash\n",
		"shadow":  "root:!*:20000::::::\n",
		"group":   "root:x:0:\nwheel:x:10:\ndocker:x:125:\nlpadmin:x:994:\nconstruct-live:x:993:\n",
		"gshadow": "root:!*::\nwheel:!*::\ndocker:!*::\nlpadmin:!*::\nconstruct-live:!*::\n",
	} {
		writeFile(t, filepath.Join(etc, db), []byte(body))
	}
	return etc
}

// A stick nobody is installed from boots into the live user, logged in at boot, without a password
// to sudo, in a home of its own with GNOME's first-login setup done and the installer offered; the
// ext4 test disk, a root not verified, gets the same live user but no installer. It runs as the
// live user's uid, which its files are made: a runner's own uid is no other.
func TestAStickGetsTheLiveUser(t *testing.T) {
	for name, stick := range map[string]bool{"a stick": true, "the test disk": false} {
		t.Run(name, func(t *testing.T) {
			if !testns.As(t, account.Live.UID, account.Live.UID) {
				return
			}
			sys := t.TempDir()
			if stick {
				writeFile(t, filepath.Join(sys, "block/dm-0/dm/name"), []byte("root\n"))
			}
			etc, varDir := factoryFreshEtc(t), t.TempDir()
			entry := filepath.Join(t.TempDir(), "io.github.construct_linux.Installer.desktop")
			writeFile(t, entry, []byte("[Desktop Entry]\n"))
			if err := liveCmd(sys, etc, varDir, entry); err != nil {
				t.Fatalf("construct live: %v", err)
			}
			read := func(path string) string {
				b, _ := os.ReadFile(path)
				return string(b)
			}
			if person, err := account.HasPerson(etc); err != nil || !person {
				t.Errorf("no person in passwd: %v %v\n%s", person, err, read(filepath.Join(etc, "passwd")))
			}
			if !strings.Contains(read(filepath.Join(etc, "passwd")), "\nlive:x:1000:1000:Live session:/var/home/live:") {
				t.Errorf("passwd has no live user:\n%s", read(filepath.Join(etc, "passwd")))
			}
			if !strings.Contains(read(filepath.Join(etc, "gdm/custom.conf")), "\nAutomaticLogin=live\n") {
				t.Errorf("GDM does not log the live user in:\n%s", read(filepath.Join(etc, "gdm/custom.conf")))
			}
			if !strings.Contains(read(filepath.Join(etc, "sudoers.d/50-live")), "NOPASSWD") {
				t.Errorf("the live user is asked a password to sudo: %q", read(filepath.Join(etc, "sudoers.d/50-live")))
			}
			home := filepath.Join(varDir, "home", account.Live.Name)
			if info, err := os.Stat(home); err != nil || info.Mode().Perm() != 0o700 {
				t.Errorf("the live user's home: %v %v", info, err)
			}
			if read(filepath.Join(home, ".config/gnome-initial-setup-done")) != "yes" {
				t.Error("GNOME's first-login setup is not done")
			}
			for _, dir := range []string{".local/share/applications", ".config/autostart"} {
				_, err := os.Stat(filepath.Join(home, dir, filepath.Base(entry)))
				if offered := err == nil; offered != stick {
					t.Errorf("%s: the installer offered = %v, want %v", dir, offered, stick)
				}
			}
		})
	}
}

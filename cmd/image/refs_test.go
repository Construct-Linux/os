package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tree lays files (name -> content; content "->target" makes a symlink) under a new root.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if target, ok := strings.CutPrefix(body, "->"); ok {
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A root whose configuration names only what it has passes.
func TestRefsOfAWholeRoot(t *testing.T) {
	root := tree(t, map[string]string{
		"etc/passwd":                        "root:x:0:0::/root:/bin/sh\nbluetooth:x:9:9::/:/bin/false\n",
		"etc/group":                         "root:x:0:\nwheel:x:10:\n",
		"usr/bin/bluetoothd":                "",
		"etc/shells":                        "/bin/sh\n/bin/bash\n",
		"bin/sh":                            "",
		"bin/bash":                          "",
		"usr/lib/systemd/system/bt.service": "[Service]\nExecStart=-/usr/bin/bluetoothd -n\nUser=bluetooth\n[Install]\nAlias=dbus-org.bluez.service\n",
		"etc/systemd/system/dbus-org.bluez.service":            "->/usr/lib/systemd/system/bt.service",
		"etc/systemd/system/bluetooth.target.wants/bt.service": "->/usr/lib/systemd/system/bt.service",
		"etc/systemd/system/masked.service":                    "->/dev/null",
		"usr/share/dbus-1/system-services/org.bluez.service":   "[D-BUS Service]\nName=org.bluez\nExec=/bin/false\nUser=root\nSystemdService=dbus-org.bluez.service\n",
		"etc/pam.d/base-auth":                                  "auth required pam_unix.so\n",
		"etc/pam.d/login":                                      "auth include base-auth\n-auth optional pam_gnome_keyring.so\n",
		"usr/lib/security/pam_unix.so":                         "",
		"usr/lib/tmpfiles.d/x.conf":                            "d /var/lib/x 0755 root wheel -\nd /run/y 0700 %u - -\n",
		// systemd's, replaced by name with a departure tmpfilesDepartures names.
		"usr/lib/tmpfiles.d/tmp.conf":   "q /tmp 1777 root root 10d\nq /var/tmp 1777 root root 30d\n",
		"etc/tmpfiles.d/tmp.conf":       "# kept three days\nq /tmp 1777 root root 3d\nq /var/tmp 1777 root root 30d\n",
		"usr/lib/udev/rules.d/50.rules": `KERNEL=="tpm[0-9]*", MODE="0660", GROUP="wheel"` + "\n",
		// The presets enable a unit, an alias and a template the root has; after the catch-all, a
		// line no unit answers takes no effect, as systemd's own 90-systemd.preset's lines do here.
		"usr/lib/systemd/system/getty@.service": "[Service]\nExecStart=-/bin/sh\n",
		// A unit turned off need not be in the root; a file that is no .preset is not read.
		"usr/lib/systemd/system-preset/10-construct.preset": "enable bt.service\nenable dbus-org.bluez.service\nenable getty@.service\ndisable gone.service\ndisable *\nenable after-the-catch-all.service\n",
		"usr/lib/systemd/system-preset/90-systemd.preset":   "enable systemd-homed.service\n",
		"usr/lib/systemd/system-preset/00-README":           "enable sshd.service\n",
		"usr/lib/systemd/user/pipewire.socket":              "[Socket]\n",
		"usr/lib/systemd/user-preset/10-construct.preset":   "# the session's\nenable pipewire.socket\ndisable *\n",
		// The default locale, compiled as glibc names its directory, with its modifier; glibc's own,
		// built in; and LANGUAGE, which names no locale but the catalogs' order.
		"etc/locale.conf":                         "LANG=en_US.UTF-8\nLC_TIME=C.UTF-8\nLC_MONETARY=de_DE.UTF-8@euro\nLC_COLLATE=C\nLANGUAGE=en_US:en\n",
		"usr/lib/locale/en_US.utf8/LC_CTYPE":      "",
		"usr/lib/locale/C.utf8/LC_CTYPE":          "",
		"usr/lib/locale/de_DE.utf8@euro/LC_CTYPE": "",
	})
	elfObject(t, root, "usr/bin/bluetoothctl", true, "", "libc.so.6")
	elfObject(t, root, "usr/lib/libc.so.6", false, "")
	if got := refs(root); len(got) != 0 {
		t.Fatalf("a whole root has problems: %q", got)
	}
}

// Each kind of broken reference the image has shipped is caught.
func TestRefsFindWhatIsMissing(t *testing.T) {
	root := tree(t, map[string]string{
		"etc/passwd": "root:x:0:0::/root:/bin/sh\n",
		"etc/group":  "root:x:0:\n",
		// Wolfi's base layout's /etc/shells: BusyBox's alone.
		"etc/shells": "/bin/sh\n/bin/ash\n",
		"bin/sh":     "",
		// bluez without its unit: the enable link points at nothing.
		"etc/systemd/system/bluetooth.target.wants/bluetooth.service": "->/usr/lib/systemd/system/bluetooth.service",
		// an enabled unit whose program and user are not there.
		"usr/lib/systemd/system/geo.service":                     "[Service]\nExecStart=/usr/libexec/geoclue\nUser=geoclue\n",
		"etc/systemd/system/multi-user.target.wants/geo.service": "->/usr/lib/systemd/system/geo.service",
		// a bus service whose systemd unit does not exist.
		"usr/share/dbus-1/system-services/org.freedesktop.timesync1.service": "[D-BUS Service]\nExec=/bin/false\nSystemdService=dbus-org.freedesktop.timesync1.service\n",
		// Fedora's PAM dialect, and a required module that is not installed.
		"etc/pam.d/polkit-1": "auth include system-auth\nsession required pam_keyinit.so\n",
		// CUPS's administrators, a group Wolfi's cups does not declare.
		"etc/cups/cups-files.conf": "SystemGroup lpadmin\n",
		// a udev rule for a group nobody declares.
		"usr/lib/udev/rules.d/60-tpm.rules": `KERNEL=="tpmrm[0-9]*", OWNER="tss", GROUP="tss"` + "\n",
		// an override that drops what systemd's file still makes.
		"usr/lib/tmpfiles.d/tmp.conf": "q /tmp 1777 root root 10d\nq /var/tmp 1777 root root 30d\n",
		"etc/tmpfiles.d/tmp.conf":     "q /tmp 1777 root root 3d\n",
		// presets that enable a unit no package ships any more: systemctl preset-all passes over
		// the line, and the service stays off.
		"usr/lib/systemd/system-preset/10-construct.preset": "enable tailscaled.service\ndisable *\n",
		"usr/lib/systemd/user-preset/10-construct.preset":   "enable wireplumber.service\ndisable *\n",
		// a package's preset read before 10-construct.preset: its first match decides, and sshd
		// runs though the image's file says nothing does that it does not list.
		"usr/lib/systemd/system/sshd.service":             "[Service]\nExecStart=/bin/sh\n",
		"usr/lib/systemd/system-preset/00-package.preset": "enable sshd.service\n",
		// keyd reads every file in etc/keyd, and each binds what a keyboard it matches does: one
		// beside default.conf binds a Super chord the table does not list.
		"usr/share/construct/keys.json": `{"everywhere": [{"key": "c", "sends": "<Control>Insert"}]}`,
		"etc/keyd/default.conf":         "[ids]\n*\n[meta]\nc = C-insert\n",
		"etc/keyd/other.conf":           "[ids]\n*\n[meta]\nc = C-insert\nq = C-q\n",
		// a default locale whose glibc-locale-* the root does not install: glibc falls back to C,
		// and the desktop speaks English whatever its catalogs.
		"etc/locale.conf":                    "LANG=fr_FR.UTF-8\n",
		"usr/lib/locale/en_US.utf8/LC_CTYPE": "",
	})
	// a program whose package did not declare the library it links: the loader refuses to start it.
	elfObject(t, root, "usr/bin/geoclue-agent", true, "", "libgeoclue-2.so.0")
	got := strings.Join(refs(root), "\n")
	for _, want := range []string{
		"bluetooth.service links to /usr/lib/systemd/system/bluetooth.service",
		"geo.service: ExecStart=/usr/libexec/geoclue: no such program",
		"geo.service: User=geoclue is declared nowhere",
		"SystemdService=dbus-org.freedesktop.timesync1.service: no unit is or declares it",
		"polkit-1: includes system-auth",
		"polkit-1: needs pam_keyinit.so",
		"60-tpm.rules: owner tss",
		"60-tpm.rules: group tss",
		"etc/shells does not name /bin/bash",
		"cups-files.conf: SystemGroup lpadmin is declared nowhere",
		"/bin/bash, a user's shell, is not in the root",
		"etc/tmpfiles.d/tmp.conf no longer matches the package's usr/lib/tmpfiles.d/tmp.conf",
		"usr/bin/geoclue-agent: libgeoclue-2.so.0",
		"usr/lib/systemd/system-preset/10-construct.preset: enables tailscaled.service, which is not in the root",
		"usr/lib/systemd/user-preset/10-construct.preset: enables wireplumber.service, which is not in the root",
		"usr/lib/systemd/system-preset/00-package.preset: enable sshd.service, read before 10-construct.preset",
		"etc/keyd/other.conf: [meta] q sends",
		"etc/locale.conf: LANG=fr_FR.UTF-8 is no locale the root has",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("not found: %q\nin:\n%s", want, got)
		}
	}
}

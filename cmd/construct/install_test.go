package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/gpt"
	"github.com/Construct-Linux/os/internal/update"
)

// stickMachine lays, over the root's own /sys, /proc, /dev, /etc, /usr/share and /run (asRoot),
// a machine booted from a stick - sdb, on USB, whose root is dm-0 over sdb2 and whose release is
// sdb3, construct-update - with an NVMe disk to install on, holding a table of its own, and a
// SATA disk of 4096-byte sectors, which install refuses. What install runs is on PATH: mount and
// umount, which note what they were asked, bootctl, which names an ESP, and systemd-creds, which
// passes what it is given through. It answers the NVMe disk's file and the fakes' directory.
func stickMachine(t *testing.T) (disk, fakes string) {
	t.Helper()
	release, err := os.ReadFile("../../keys/release.pgp")
	if err != nil {
		t.Fatal(err)
	}
	sys, proc, dev := over(t, "/sys"), over(t, "/proc"), over(t, "/dev", "null")
	etc, share := over(t, "/etc"), over(t, "/usr/share")
	over(t, "/run")

	nvme := "devices/pci0000:00/0000:00:1d.0/nvme/nvme0/nvme0n1"
	sda := "devices/pci0000:00/0000:00:17.0/ata1/host0/target0:0:0/0:0:0:0/block/sda"
	sdb := "devices/pci0000:00/0000:00:14.0/usb2/2-1/2-1:1.0/host1/target1:0:0/1:0:0:0/block/sdb"
	for path, files := range map[string]map[string]string{
		nvme: {"size": "2000409264", "removable": "0", "queue/logical_block_size": "512", "device/model": "Samsung SSD 990 PRO 1TB", "dev": "259:0"},
		sda:  {"size": "3907029168", "removable": "0", "queue/logical_block_size": "4096", "device/model": "WDC WD20EFRX", "dev": "8:0"},
		sdb:  {"size": "60437492", "removable": "1", "queue/logical_block_size": "512", "device/model": "Extreme", "dev": "8:16"},
	} {
		for name, body := range files {
			writeFile(t, filepath.Join(sys, path, name), []byte(body+"\n"))
		}
		link(t, "../"+path, filepath.Join(sys, "block", filepath.Base(path)))
	}
	for n := 1; n <= 3; n++ {
		p := "sdb" + string(rune('0'+n))
		writeFile(t, filepath.Join(sys, sdb, p, "partition"), []byte(string(rune('0'+n))+"\n"))
		link(t, "../../"+sdb+"/"+p, filepath.Join(sys, "class/block", p))
	}
	writeFile(t, filepath.Join(sys, "block/dm-0/dm/name"), []byte("root\n"))
	writeFile(t, filepath.Join(sys, "class/block/dm-0/slaves/sdb2"), nil)
	writeFile(t, filepath.Join(sys, "class/dmi/id/product_uuid"), []byte("4c4c4544-0042-3510-8052-b4c04f4e3332\n"))
	writeFile(t, filepath.Join(proc, "self/mountinfo"), nil)

	table := func(path string, names ...string) {
		const size = 16 << 20
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		var parts []gpt.Partition
		for i, name := range names {
			first := int64(2048 + i*4096)
			parts = append(parts, gpt.Partition{Type: gpt.TypeESP, UUID: "0fc63daf-8483-4772-8e79-3d69d8477de" + string(rune('0'+i)),
				First: first, Last: first + 4095, Name: name})
		}
		if err := gpt.Write(f, size, gpt.Table{Disk: "6f0fbd2c-7bd4-4e2e-9a3c-55d0e8c3e3b1", Partitions: parts}); err != nil {
			t.Fatal(err)
		}
	}
	disk = filepath.Join(dev, "nvme0n1")
	table(disk, "EFI system partition", "Windows")
	table(filepath.Join(dev, "sdb"), "esp", "root-x86-64", update.StickPartition)

	writeFile(t, filepath.Join(etc, "machine-id"), []byte("0123456789abcdef0123456789abcdef\n"))
	writeFile(t, filepath.Join(etc, "plymouth/plymouthd.conf"), []byte("[Daemon]\nTheme=construct\n"))
	writeFile(t, filepath.Join(share, update.KeyringPath[len("usr/share/"):]), release)
	for db, body := range map[string]string{"passwd": "root:x:0:0:root:/root:/bin/bash\n", "group": "root:x:0:\nwheel:x:10:\n"} {
		writeFile(t, filepath.Join(share, "factory/etc", db), []byte(body))
	}
	esp := t.TempDir()
	fakes = fakePrograms(t, map[string]string{
		"mount":         `echo "$@" >> "$d/mounted"`,
		"umount":        `:`,
		"bootctl":       `[ "$1" = --print-esp-path ] && echo ` + esp,
		"systemd-creds": `[ "$1" = encrypt ] && cat`,
	})
	return disk, fakes
}

// construct install asks everything before it writes anything, then installs the release of the
// stick it runs from, mounted read-only: on a machine whose stick carries no release yet, it gets
// that far and says so. Asked, it shows the disk and what it holds, and goes on once its name is
// typed back; told --yes, it asks nothing, the computer's name included.
func TestInstallGoesAsFarAsTheSticksRelease(t *testing.T) {
	if !asRoot(t) {
		return
	}
	disk, fakes := stickMachine(t)
	before, err := os.ReadFile(disk)
	if err != nil {
		t.Fatal(err)
	}
	password := filepath.Join(t.TempDir(), "password")
	writeFile(t, password, []byte("correct horse\n"))
	flags := []string{"--user", "ada", "--real-name", "Ada Lovelace", "--password-file", password, "--locale", "en_US.UTF-8", "--keyboard", "us", "--hostname", "ada-x9"}
	for _, c := range []struct {
		name  string
		args  []string
		typed string
		shown []string
	}{
		{"told --yes", append([]string{"--yes"}, flags...), "", nil},
		{"asked", flags, "nvme0n1\n", []string{"/dev/nvme0n1", "Samsung SSD 990 PRO 1TB", "which holds now:", `"Windows"`, "Type nvme0n1 to go on"}},
	} {
		var out bytes.Buffer
		err := installCmd(t.Context(), c.args, strings.NewReader(c.typed), &out)
		if err == nil || !strings.Contains(err.Error(), "SHA256SUMS") {
			t.Errorf("%s: install ended %v, not at the stick's release\n%s", c.name, err, out.String())
		}
		for _, want := range c.shown {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: no %q in\n%s", c.name, want, out.String())
			}
		}
		if c.shown == nil && out.Len() != 0 {
			t.Errorf("%s: asked\n%s", c.name, out.String())
		}
	}
	if after, err := os.ReadFile(disk); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the disk was written: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(fakes, "mounted")); strings.Count(string(b), "-t vfat -o ro,nodev,nosuid,noexec /dev/sdb3 /run/construct/vfat-") != 2 {
		t.Errorf("the stick's release was mounted as\n%s", b)
	}
}

// construct disks lists the disks install could take - never the stick it runs from - each with
// why install refuses it, the one it takes by itself marked in the JSON the installer reads.
func TestDisksListsWhatInstallTakes(t *testing.T) {
	if !asRoot(t) {
		return
	}
	stickMachine(t)
	var out bytes.Buffer
	if err := disksCmd(nil, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "/dev/nvme0n1") || strings.Contains(lines[0], " - ") ||
		!strings.HasPrefix(lines[1], "/dev/sda") || !strings.HasSuffix(lines[1], "  - its sectors are 4096 bytes, and its table is written in 512-byte ones") {
		t.Errorf("construct disks says\n%s", out.String())
	}
	out.Reset()
	if err := disksCmd([]string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Path    string
		Refused string
		Default bool
	}
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil || len(rows) != 2 ||
		rows[0].Path != "/dev/nvme0n1" || !rows[0].Default || rows[0].Refused != "" || rows[1].Path != "/dev/sda" || rows[1].Default || rows[1].Refused == "" {
		t.Errorf("construct disks --json says %s %v", out.String(), err)
	}
	if err := disksCmd([]string{"--all"}, &out); err == nil {
		t.Error("a flag disks has not got")
	}
}

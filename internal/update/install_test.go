package update

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/gpt"
)

// installSize is the disk a test installs on: the least the layout takes, and a gibibyte more.
const installSize = (firstSector+espSectors+2*(rootSectors+veritySectors))*gpt.Sector + minVar + 1<<30

// installer is an install's machine: a sparse disk, the ESP's directory, the firmware's variables
// and the programs it ran.
type installer struct {
	disk *os.File
	esp  string
	vars Vars
	ran  []string
}

func newInstaller(t *testing.T, size int64) *installer {
	t.Helper()
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "disk"))
	must(t, err)
	t.Cleanup(func() { _ = f.Close() })
	must(t, f.Truncate(size))
	vars := Vars(filepath.Join(dir, "efivars"))
	must(t, os.MkdirAll(string(vars), 0o755))
	return &installer{disk: f, esp: filepath.Join(dir, "esp"), vars: vars}
}

func (in *installer) options(t *testing.T, source string, size int64) InstallOptions {
	t.Helper()
	stick := t.TempDir()
	write(t, filepath.Join(stick, "EFI/systemd/systemd-bootx64.efi"), "systemd-boot")
	write(t, filepath.Join(stick, "loader/keys/auto/db.auth"), "db")
	n := 0
	return InstallOptions{
		Keys: trusted(t), Source: source,
		Disk:      BlockDisk{Name: "nvme0n1", Size: size},
		Device:    in.disk,
		Reread:    func() error { return nil },
		Partition: func(n int) (string, error) { return fmt.Sprintf("/dev/nvme0n1p%d", n), nil },
		Run: func(_ context.Context, name string, args ...string) error {
			in.ran = append(in.ran, name+" "+strings.Join(args, " "))
			return nil
		},
		MountESP: func(context.Context, string) (string, func() error, error) {
			must(t, os.MkdirAll(in.esp, 0o755))
			return in.esp, func() error { return nil }, nil
		},
		MakeVar: func(_ context.Context, partition string) error {
			in.ran = append(in.ran, "make /var on "+partition)
			return nil
		},
		BootFrom: stick, Vars: in.vars,
		VarUUID: testVarUUID,
		UUID:    func() string { n++; return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) },
		Log:     slog.New(slog.DiscardHandler),
	}
}

// An install lays the disk out as systemd-sysupdate's transfers read it - an ESP, slot A holding the release under the
// UUIDs and label its files name, slot B empty, /var - writes the release's root and hash tree into
// slot A, makes the ESP and /var, gives the ESP systemd-boot and the kernel image blessed, and makes
// the firmware boot the disk first.
func TestAnInstallLaysOutTheDiskAsAnUpdateReadsIt(t *testing.T) {
	in := newInstaller(t, installSize)
	dir, body := release(t, "20261001.134321", newRoot, newVerity, signer(), 0xb)
	o := in.options(t, dir, installSize)
	o.Credentials = map[string][]byte{"construct.harness": []byte("sealed")}
	if err := Install(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	// The layout of the same release with the same GUIDs, numbered: what the disk must hold now.
	r, _, err := readSource(t.Context(), dir, o.Keys)
	must(t, err)
	laid, err := layout(r, installSize, testVarUUID, in.options(t, dir, installSize).UUID)
	must(t, err)
	read, err := gpt.Read(in.disk)
	must(t, err)
	if !reflect.DeepEqual(read, laid.table) {
		t.Errorf("the disk's table is %+v, not the layout's %+v", read, laid.table)
	}
	label := ImageID + "_20261001.134321"
	var got []string
	for _, p := range read.Partitions {
		got = append(got, p.Type+" "+p.Name)
	}
	want := []string{gpt.TypeESP + " " + espName, typeRoot + " " + label, typeRootVerity + " " + label,
		typeRoot + " " + Empty, typeRootVerity + " " + Empty, typeVar + " " + varName}
	if !slices.Equal(got, want) {
		t.Errorf("the partitions are %v", got)
	}
	if read.Partitions[5].UUID != testVarUUID {
		t.Errorf("/var's UUID is %s, not its machine's", read.Partitions[5].UUID)
	}
	if read.Partitions[1].UUID != newRoot || read.Partitions[2].UUID != newVerity {
		t.Errorf("slot A's UUIDs are %s and %s", read.Partitions[1].UUID, read.Partitions[2].UUID)
	}
	slotA := make([]byte, len(body))
	_, err = in.disk.ReadAt(slotA, read.Partitions[1].Offset())
	must(t, err)
	if !bytes.Equal(slotA, body) {
		t.Error("slot A does not hold the release's root")
	}
	if !slices.Equal(in.ran, []string{"mkfs.vfat -F 32 -n ESP /dev/nvme0n1p1", "make /var on /dev/nvme0n1p6"}) {
		t.Errorf("ran %v", in.ran)
	}
	for _, f := range []string{"EFI/BOOT/BOOTX64.EFI", "EFI/systemd/systemd-bootx64.efi", "loader/loader.conf", "loader/keys/auto/db.auth", linuxDir + "/" + label + ".efi"} {
		if _, err := os.Stat(filepath.Join(in.esp, f)); err != nil {
			t.Errorf("the ESP lacks %s", f)
		}
	}
	if cred, err := os.ReadFile(filepath.Join(in.esp, "loader/credentials/construct.harness.cred")); err != nil || string(cred) != "sealed" {
		t.Errorf("the ESP's credential is %q, %v", cred, err)
	}
	if images, _ := os.ReadDir(filepath.Join(in.esp, linuxDir)); len(images) != 1 || images[0].Name() != label+".efi" {
		t.Errorf("the ESP's kernel images are %v, not %s.efi alone, blessed", images, label)
	}
	order, err := in.vars.Read("BootOrder", Global)
	if err != nil || len(order) != 2 || binary.LittleEndian.Uint16(order) != 0 {
		t.Errorf("BootOrder is %v, %v", order, err)
	}
}

// Every record an install writes names its step, which the graphical installer shows by: the
// partition table, slot A, the ESP, /var, the firmware's boot entry, in that order. The bar it
// shows follows slot A's root, whose bytes are the install's time; its hash tree, a hundredth of
// it, is not told.
func TestAnInstallNamesItsSteps(t *testing.T) {
	in := newInstaller(t, installSize)
	dir, _ := release(t, "20261001.134321", newRoot, newVerity, signer(), 0xb)
	o := in.options(t, dir, installSize)
	var records bytes.Buffer
	o.Log = slog.New(slog.NewJSONHandler(&records, nil))
	var told []string
	o.Progress = func(file string, done, total int64) { told = append(told, fmt.Sprintf("%s %d/%d", file, done, total)) }
	must(t, Install(t.Context(), o))
	var steps []string
	for _, line := range strings.Split(strings.TrimSpace(records.String()), "\n") {
		var rec struct{ Msg, Step string }
		must(t, json.Unmarshal([]byte(line), &rec))
		if rec.Step == "" {
			t.Errorf("%q names no step", rec.Msg)
		}
		if len(steps) == 0 || steps[len(steps)-1] != rec.Step {
			steps = append(steps, rec.Step)
		}
	}
	if want := []string{"table", "slot-a", "esp", "var", "boot-entry"}; !slices.Equal(steps, want) {
		t.Errorf("the steps are %q, want %q", steps, want)
	}
	root, _, _ := Names("20261001.134321", newRoot, newVerity)
	last := told[len(told)-1]
	for _, p := range told {
		if !strings.HasPrefix(p, root+" ") {
			t.Fatalf("told how far %s is", p)
		}
	}
	if done, total, _ := strings.Cut(strings.TrimPrefix(last, root+" "), "/"); done != total {
		t.Errorf("the root's last is %s", last)
	}
}

// An ESP that cannot hold the kernel image at its name, or that does not unmount - its writes may
// not be on the disk - fails the install before the firmware is told to boot it.
func TestAnESPLaidIncompletelyIsNotBooted(t *testing.T) {
	dir, _ := release(t, "20261001.134321", newRoot, newVerity, signer(), 0xb)
	for name, tc := range map[string]struct {
		taken     bool
		unmounted error
	}{
		"the kernel image's name taken": {taken: true},
		"the ESP not unmounting":        {unmounted: errors.New("target is busy")},
	} {
		t.Run(name, func(t *testing.T) {
			in := newInstaller(t, installSize)
			o := in.options(t, dir, installSize)
			o.MountESP = func(context.Context, string) (string, func() error, error) {
				if tc.taken {
					write(t, filepath.Join(in.esp, linuxDir, Label("20261001.134321")+".efi", "a file"), "")
				}
				must(t, os.MkdirAll(in.esp, 0o755))
				return in.esp, func() error { return tc.unmounted }, nil
			}
			if err := Install(t.Context(), o); err == nil {
				t.Error("the install went on")
			}
			if order, err := in.vars.Read("BootOrder", Global); err == nil {
				t.Errorf("the firmware was told to boot %v", order)
			}
		})
	}
}

// A disk too small for two slots and a /var worth having is refused before anything is written.
func TestASmallDiskIsRefused(t *testing.T) {
	const small = 20 << 30
	in := newInstaller(t, small)
	dir, _ := release(t, "20261001.134321", newRoot, newVerity, signer(), 0xb)
	if err := Install(t.Context(), in.options(t, dir, small)); err == nil || !strings.Contains(err.Error(), "needs") {
		t.Fatalf("err = %v", err)
	}
	head := make([]byte, 1<<20)
	_, err := in.disk.ReadAt(head, 0)
	must(t, err)
	if !bytes.Equal(head, make([]byte, len(head))) || len(in.ran) != 0 {
		t.Error("a disk too small was written")
	}
}

// The least disk an install takes leaves /var its least, and a sector less is refused with the
// size of that least disk: what a person needs to buy.
func TestTheLeastDiskLeavesVarItsLeast(t *testing.T) {
	whole, err := layout(Release{}, installSize, testVarUUID, RandomUUID)
	must(t, err)
	least := installSize - whole.varPart.Size() + minVar
	if lay, err := layout(Release{}, least, testVarUUID, RandomUUID); err != nil || lay.varPart.Size() != minVar {
		t.Fatalf("a disk of %d bytes leaves /var %d bytes: %v", least, lay.varPart.Size(), err)
	}
	if _, err := layout(Release{}, least-gpt.Sector, testVarUUID, RandomUUID); err == nil || !strings.Contains(err.Error(), "needs "+HumanSize(least)+" at least") {
		t.Errorf("a disk a sector smaller than %s: %v", HumanSize(least), err)
	}
}

// A release signed by another key installs nothing: the disk is as it was.
func TestAnInstallOfAnotherKeysReleaseWritesNothing(t *testing.T) {
	in := newInstaller(t, installSize)
	dir, _ := release(t, "20261001.134321", newRoot, newVerity, otherKey(), 0xb)
	if err := Install(t.Context(), in.options(t, dir, installSize)); err == nil {
		t.Fatal("another key's release was installed")
	}
	head := make([]byte, 1<<20)
	_, err := in.disk.ReadAt(head, 0)
	must(t, err)
	if !bytes.Equal(head, make([]byte, len(head))) || len(in.ran) != 0 {
		t.Error("the disk was written")
	}
}

// A root whose published bytes are not what SHA256SUMS says - changed after it was signed - is a
// slot A left Empty: nothing boots it, and no kernel image is laid.
func TestAnInstallOfAChangedRootLeavesSlotAEmpty(t *testing.T) {
	in := newInstaller(t, installSize)
	dir, _ := release(t, "20261001.134321", newRoot, newVerity, signer(), 0xb)
	roots, _ := filepath.Glob(filepath.Join(dir, "*.root.raw.xz"))
	f, err := os.OpenFile(roots[0], os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteAt([]byte{0xff}, 100)
	must(t, err)
	must(t, f.Close())
	if err := Install(t.Context(), in.options(t, dir, installSize)); err == nil {
		t.Fatal("a changed root was installed")
	}
	read, err := gpt.Read(in.disk)
	must(t, err)
	if read.Partitions[1].Name != Empty || read.Partitions[2].Name != Empty {
		t.Errorf("slot A is labelled %q and %q", read.Partitions[1].Name, read.Partitions[2].Name)
	}
	if _, err := os.Stat(filepath.Join(in.esp, linuxDir)); err == nil {
		t.Error("a kernel image was laid")
	}
}

// sysfs is a /sys with what the kernel shows of a machine's block devices: files by path - a path
// ending in / is an empty directory - and links by path to where they point.
func sysfs(t *testing.T, files map[string]string, links map[string]string) string {
	t.Helper()
	sys := t.TempDir()
	for p, body := range files {
		full := filepath.Join(sys, p)
		if strings.HasSuffix(p, "/") {
			must(t, os.MkdirAll(full, 0o755))
			continue
		}
		write(t, full, body)
	}
	for p, target := range links {
		link(t, target, filepath.Join(sys, p))
	}
	return sys
}

// The disks listed are the machine's disks with their size, model and serial - never the medium, a
// CD drive, a loop device, device-mapper's, or a drive with nothing in it - and the one picked by
// itself is the first that is neither removable nor on USB: the machine's own.
func TestTheDiskPickedIsTheMachinesOwn(t *testing.T) {
	sys := sysfs(t, map[string]string{
		"devices/pci0000:00/0000:00:14.0/usb2/2-1/block/sda/size":                     "61440000\n",
		"devices/pci0000:00/0000:00:14.0/usb2/2-1/block/sda/removable":                "1\n",
		"devices/pci0000:00/0000:00:1d.0/nvme/nvme0/nvme0n1/size":                     "2000409264\n",
		"devices/pci0000:00/0000:00:1d.0/nvme/nvme0/nvme0n1/removable":                "0\n",
		"devices/pci0000:00/0000:00:1d.0/nvme/nvme0/nvme0n1/device/model":             "Samsung SSD 990 PRO 1TB  \n",
		"devices/pci0000:00/0000:00:1d.0/nvme/nvme0/nvme0n1/queue/logical_block_size": "512\n",
		"devices/pci0000:00/0000:00:14.0/usb2/2-1/block/sda/queue/logical_block_size": "512\n",
		"devices/virtual/block/sdb/size":                                              "61440000\n",
		"devices/virtual/block/sr0/size":                                              "1064960\n",
		"devices/virtual/block/loop0/size":                                            "100\n",
		"devices/virtual/block/dm-0/size":                                             "100\n",
		"devices/virtual/block/sdc/size":                                              "0\n",
	}, map[string]string{
		"block/sda":     "../devices/pci0000:00/0000:00:14.0/usb2/2-1/block/sda",
		"block/nvme0n1": "../devices/pci0000:00/0000:00:1d.0/nvme/nvme0/nvme0n1",
		"block/sdb":     "../devices/virtual/block/sdb",
		"block/sr0":     "../devices/virtual/block/sr0",
		"block/loop0":   "../devices/virtual/block/loop0",
		"block/dm-0":    "../devices/virtual/block/dm-0",
		"block/sdc":     "../devices/virtual/block/sdc",
	})
	disks, err := Disks(sys, procfs(t, "", ""), "sdb")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range disks {
		names = append(names, d.Name)
	}
	if !slices.Equal(names, []string{"nvme0n1", "sda"}) {
		t.Fatalf("the disks are %v", names)
	}
	if !disks[1].USB || !disks[1].Removable || disks[0].USB || disks[0].Model != "Samsung SSD 990 PRO 1TB" {
		t.Errorf("the disks are %+v", disks)
	}
	d, err := Default(disks)
	if err != nil || d.Name != "nvme0n1" {
		t.Errorf("picked %+v, %v", d, err)
	}
	// A USB disk that says it is not removable is an SSD in an enclosure; a removable one not on
	// USB, a card in the machine's reader.
	plugged := append(slices.Clone(disks[1:]), BlockDisk{Name: "sdd", Size: 1 << 40, USB: true}, BlockDisk{Name: "sde", Size: 1 << 40, Removable: true})
	if d, err := Default(plugged); err == nil || !strings.Contains(err.Error(), "--disk") {
		t.Errorf("with only disks plugged in, picked %+v, %v", d, err)
	}
}

// A disk is shown with its size as a person reads it - in binary units, to a tenth - and with its
// model, its serial and its being on USB when the kernel says them.
func TestADiskIsShownAsAPersonReadsIt(t *testing.T) {
	for d, want := range map[BlockDisk]string{
		{Name: "nvme0n1", Size: 2000409264 * 512, Model: "Samsung SSD 990 PRO 1TB", Serial: "S6Z1NJ0W", USB: true}: "/dev/nvme0n1 953.9 GiB  Samsung SSD 990 PRO 1TB  (S6Z1NJ0W)  [USB]",
		{Name: "sda", Size: 1 << 30}: "/dev/sda       1.0 GiB",
	} {
		if got := d.String(); got != want {
			t.Errorf("%s is shown %q, want %q", d.Name, got, want)
		}
	}
	for n, want := range map[int64]string{
		0: "0.0 B", 1023: "1023.0 B", 1024: "1.0 KiB", 1536: "1.5 KiB", 1 << 60: "1024.0 PiB",
	} {
		if got := HumanSize(n); got != want {
			t.Errorf("%d bytes are %q, want %q", n, got, want)
		}
	}
}

// procfs is a /proc with the mount table and the swaps the kernel shows.
func procfs(t *testing.T, mountinfo, swaps string) string {
	t.Helper()
	proc := t.TempDir()
	write(t, filepath.Join(proc, "self", "mountinfo"), "22 1 253:0 / / ro,relatime - erofs /dev/mapper/root ro\n"+mountinfo)
	write(t, filepath.Join(proc, "swaps"), "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"+swaps)
	return proc
}

// A disk something holds - a partition of it mounted, by its number or, as btrfs mounts are, by
// its source alone, swap, or open under another device (a LUKS or LVM mapping) - is listed with
// what holds it, and no install takes it: the install would write over a file system that can
// still write back, and the kernel refuses to read the new table minutes in, once slot A is
// written. A mount table's line cut off before its source names no mount.
func TestADiskInUseIsRefused(t *testing.T) {
	files, links := map[string]string{}, map[string]string{}
	for _, d := range []struct{ name, dev, part, partDev string }{
		{"nvme0n1", "259:0", "nvme0n1p2", "259:2"}, {"sda", "8:0", "sda1", "8:1"},
		{"sdb", "8:16", "sdb2", "8:18"}, {"sdc", "8:32", "sdc1", "8:33"}, {"sdd", "8:48", "sdd1", "8:49"},
	} {
		dir := "devices/pci0000:00/" + d.name
		files[dir+"/size"] = "2000409264\n"
		files[dir+"/removable"] = "0\n"
		files[dir+"/dev"] = d.dev + "\n"
		files[dir+"/queue/logical_block_size"] = "512\n"
		files[dir+"/"+d.part+"/partition"] = d.part[len(d.part)-1:] + "\n"
		files[dir+"/"+d.part+"/dev"] = d.partDev + "\n"
		links["block/"+d.name] = "../" + dir
	}
	files["devices/pci0000:00/nvme0n1/nvme0n1p2/holders/dm-3/"] = ""
	files["block/dm-3/dm/name"] = "luks-7f3a\n"
	sys := sysfs(t, files, links)
	proc := procfs(t, "36 25 8:1 / /run/media/live/My\\040Data rw,nosuid shared:1 - vfat /dev/sda1 rw\n"+
		"37 25 0:45 /@home /home rw,relatime - btrfs /dev/sdd1 rw,ssd\n"+
		"38 25 8:33 / /mnt rw - vfat\n",
		"/dev/sdb2                               partition\t8388604\t\t0\t\t-2\n")
	disks, err := Disks(sys, proc, "")
	must(t, err)
	refused := map[string]string{}
	for _, d := range disks {
		refused[d.Name] = d.Refused
	}
	for name, want := range map[string]string{"sda": "sda1 is mounted at /run/media/live/My Data", "nvme0n1": "luks-7f3a", "sdb": "sdb2 is swap", "sdd": "sdd1 is mounted at /home"} {
		if !strings.Contains(refused[name], want) {
			t.Errorf("%s is refused for %q, want %q", name, refused[name], want)
		}
	}
	if refused["sdc"] != "" {
		t.Errorf("sdc, which nothing holds, is refused: %s", refused["sdc"])
	}
	if d, err := Default(disks); err != nil || d.Name != "sdc" {
		t.Errorf("picked %+v, %v", d, err)
	}
	dev := t.TempDir()
	write(t, filepath.Join(dev, "sda"), "")
	if _, err := Resolve(filepath.Join(dev, "sda"), dev, disks); err == nil || !strings.Contains(err.Error(), "mounted") {
		t.Errorf("an install on sda, whose sda1 is mounted, is not refused: %v", err)
	}
}

// A disk an install cannot lay its table on is listed with why, and never picked: one smaller than
// the table, or of 4096-byte sectors (the table is written in 512-byte ones). An eMMC's boot areas
// and its replay-protected one, which the kernel lists as disks beside it, are no disks at all,
// and an eMMC comes after an NVMe: soldered on beside one, it is the smaller and slower.
func TestADiskTheInstallCannotTakeIsNeverPicked(t *testing.T) {
	files, links := map[string]string{}, map[string]string{}
	for _, d := range []struct {
		name          string
		sectors, size int64
	}{
		{"mmcblk0", 512, 64 << 30}, {"mmcblk0boot0", 512, 4 << 20}, {"mmcblk0boot1", 512, 4 << 20}, {"mmcblk0rpmb", 512, 4 << 20},
		{"nvme0n1", 4096, 1 << 40}, {"nvme1n1", 512, 1 << 40}, {"sda", 512, 1 << 30},
	} {
		dir := "devices/pci0000:00/" + d.name
		files[dir+"/size"] = fmt.Sprintf("%d\n", d.size/512)
		files[dir+"/removable"] = "0\n"
		files[dir+"/queue/logical_block_size"] = fmt.Sprintf("%d\n", d.sectors)
		links["block/"+d.name] = "../" + dir
	}
	disks, err := Disks(sysfs(t, files, links), procfs(t, "", ""), "")
	must(t, err)
	var names []string
	refused := map[string]string{}
	for _, d := range disks {
		names = append(names, d.Name)
		refused[d.Name] = d.Refused
	}
	if !slices.Equal(names, []string{"mmcblk0", "nvme0n1", "nvme1n1", "sda"}) {
		t.Errorf("the disks are %v", names)
	}
	for name, want := range map[string]string{"nvme0n1": "4096", "sda": "needs"} {
		if !strings.Contains(refused[name], want) {
			t.Errorf("%s is refused for %q, want %q", name, refused[name], want)
		}
	}
	if refused["mmcblk0"] != "" || refused["nvme1n1"] != "" {
		t.Errorf("a disk an install takes is refused: %v", refused)
	}
	if d, err := Default(disks); err != nil || d.Name != "nvme1n1" {
		t.Errorf("picked %+v, %v", d, err)
	}
	// With none an install takes, the error says why each is refused.
	takes := func(d BlockDisk) bool { return d.Refused == "" }
	if _, err := Default(slices.DeleteFunc(slices.Clone(disks), takes)); err == nil ||
		!strings.Contains(err.Error(), "/dev/nvme0n1: "+refused["nvme0n1"]) || !strings.Contains(err.Error(), "/dev/sda: "+refused["sda"]) {
		t.Errorf("with no disk an install takes: %v", err)
	}
	alone := slices.DeleteFunc(slices.Clone(disks), func(d BlockDisk) bool { return d.Name == "nvme1n1" })
	if d, err := Default(alone); err != nil || d.Name != "mmcblk0" {
		t.Errorf("with no NVMe an install takes, picked %+v, %v", d, err)
	}
}

// The medium is the disk under the running root's device-mapper device: a live stick's root is two
// of its partitions.
func TestTheMediumIsTheDiskUnderTheRoot(t *testing.T) {
	sys := sysfs(t, map[string]string{
		"block/dm-0/dm/name":             "root\n",
		"devices/usb/sda/sda2/partition": "2\n",
		"devices/usb/sda/sda3/partition": "3\n",
		"class/block/dm-0/slaves/sda2/":  "",
		"class/block/dm-0/slaves/sda3/":  "",
	}, map[string]string{
		"class/block/sda2": "../../devices/usb/sda/sda2",
		"class/block/sda3": "../../devices/usb/sda/sda3",
	})
	if d, err := MediumDisk(sys); err != nil || d != "sda" {
		t.Errorf("the medium is %q, %v", d, err)
	}
}

// An installed machine is the one whose /var is opened from LUKS, and a stick is not one, whatever
// disk either runs from: a stick's /var is a plain partition, and a development root has neither.
func TestInstalledIsAnOpenedVar(t *testing.T) {
	stick := map[string]string{"block/dm-0/dm/name": "root\n"}
	installed := map[string]string{"block/dm-0/dm/name": "root\n", "block/dm-1/dm/name": "var\n"}
	for name, tc := range map[string]struct {
		files map[string]string
		want  bool
	}{
		"a stick":              {stick, false},
		"an installed machine": {installed, true},
		"a development root":   {map[string]string{"block/sda/size": "100\n"}, false},
	} {
		if got := Installed(sysfs(t, tc.files, nil)); got != tc.want {
			t.Errorf("%s: installed %v", name, got)
		}
	}
}

// testVarUUID is /var's UUID for the machine id of TestVarUUIDIsSystemds.
const testVarUUID = "cc7a4ffd-7252-425e-8a6a-2142f38a9264"

// The kernel image is downloaded beside its name and renamed only once its digest and what it
// names are the release's: one that is not leaves nothing on the ESP for systemd-boot to boot.
func TestAKernelImageThatIsNotTheReleasesIsNotLeftOnTheESP(t *testing.T) {
	const version = "20261013.1"
	from := t.TempDir()
	write(t, filepath.Join(from, "EFI/systemd/systemd-bootx64.efi"), "systemd-boot")
	write(t, filepath.Join(from, "loader/keys/auto/db.auth"), "db")
	cmdline := "roothash=" + strings.ReplaceAll(newRoot+newVerity, "-", "")
	image := func(v string) []byte {
		return peImage(t, map[string]string{".osrel": "IMAGE_VERSION=" + v + "\n", ".cmdline": cmdline})
	}
	good, other := image(version), image("20261013.2")
	for name, tc := range map[string]struct {
		body   []byte
		digest string
	}{
		"its own":          {good, sumOf(good)},
		"not its digest's": {good[1:], sumOf(good)},
		"another version":  {other, sumOf(other)},
	} {
		t.Run(name, func(t *testing.T) {
			r := Release{Version: version, Root: Artifact{UUID: newRoot}, Verity: Artifact{UUID: newVerity},
				UKI: Artifact{Name: ImageID + "_" + version + ".efi", SHA256: tc.digest}}
			fetch := func(context.Context, string) (io.ReadCloser, int64, error) {
				return io.NopCloser(bytes.NewReader(tc.body)), int64(len(tc.body)), nil
			}
			dir := t.TempDir()
			err := layESP(t.Context(), dir, from, r, fetch)
			left, rerr := os.ReadDir(filepath.Join(dir, linuxDir))
			must(t, rerr)
			var names []string
			for _, e := range left {
				names = append(names, e.Name())
			}
			if name == "its own" {
				if err != nil || !slices.Equal(names, []string{r.UKI.Name}) {
					t.Errorf("%v; %s holds %q", err, linuxDir, names)
				}
				return
			}
			if err == nil || len(names) != 0 {
				t.Errorf("%v; %s holds %q", err, linuxDir, names)
			}
		})
	}
}

// A stick without systemd-boot, or without the Secure Boot variables an installed disk enrolls
// from, installs no ESP: the disk would boot nothing, or boot with Secure Boot left to whatever
// keys the firmware holds.
func TestAStickWithoutSystemdBootOrItsKeysLaysNoESP(t *testing.T) {
	noKeys, noBoot := t.TempDir(), t.TempDir()
	write(t, filepath.Join(noKeys, "EFI/systemd/systemd-bootx64.efi"), "systemd-boot")
	write(t, filepath.Join(noBoot, "loader/keys/auto/db.auth"), "db")
	fetch := func(context.Context, string) (io.ReadCloser, int64, error) {
		t.Error("the kernel image was fetched")
		return nil, 0, os.ErrNotExist
	}
	for name, from := range map[string]string{"no Secure Boot variables": noKeys, "no systemd-boot": noBoot} {
		dir := t.TempDir()
		if err := layESP(t.Context(), dir, from, Release{Version: "1"}, fetch); err == nil {
			t.Errorf("%s: an ESP was laid", name)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s: the ESP holds %v", name, left)
		}
	}
}

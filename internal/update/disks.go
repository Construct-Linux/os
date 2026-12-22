package update

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Construct-Linux/os/internal/gpt"
)

// BlockDisk is one of the machine's disks, as the kernel describes it under /sys/block.
type BlockDisk struct {
	// Name is the kernel's: nvme0n1, sda.
	Name  string
	Size  int64
	Model string
	// Serial is what the disk says it is, which /dev/disk/by-id names it by too.
	Serial string
	// Removable and USB say a disk is a stick or a card - what the installer never picks by itself.
	Removable, USB bool
	// Refused is why construct install refuses the disk, "" when it takes it: the installer lists
	// the disk with it rather than offer one the install then refuses.
	Refused string
}

// Path is where d is under /dev.
func (d BlockDisk) Path() string { return "/dev/" + d.Name }

// String is d as the installer shows it to a person.
func (d BlockDisk) String() string {
	s := fmt.Sprintf("%-12s %9s", d.Path(), HumanSize(d.Size))
	if d.Model != "" {
		s += "  " + d.Model
	}
	if d.Serial != "" {
		s += "  (" + d.Serial + ")"
	}
	if d.USB {
		s += "  [USB]"
	}
	return s
}

// notDisks are the kernel's block devices that are no disk a machine could be installed on: loop
// devices, RAM disks, device-mapper's, CD drives, zram, network block devices, MD arrays.
var notDisks = []string{"loop", "ram", "dm-", "sr", "zram", "nbd", "md"}

// emmcAreas are an eMMC's boot areas and its replay-protected one, which the kernel lists as
// disks beside the eMMC itself.
var emmcAreas = regexp.MustCompile(`^mmcblk[0-9]+(boot[0-9]+|rpmb)$`)

// Disks are the disks under sys (/sys) the desktop could be installed on, by name, but for the one
// it runs from, medium. proc is /proc.
func Disks(sys, proc, medium string) ([]BlockDisk, error) {
	entries, err := os.ReadDir(filepath.Join(sys, "block"))
	if err != nil {
		return nil, err
	}
	mountinfo, err := os.ReadFile(filepath.Join(proc, "self", "mountinfo"))
	if err != nil {
		return nil, err
	}
	// A kernel without swap has no list of it.
	swaps, err := os.ReadFile(filepath.Join(proc, "swaps"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var disks []BlockDisk
	for _, e := range entries {
		name := e.Name()
		if name == medium || emmcAreas.MatchString(name) || slices.ContainsFunc(notDisks, func(p string) bool { return strings.HasPrefix(name, p) }) {
			continue
		}
		d, err := readDisk(sys, name)
		if err != nil {
			return nil, err
		}
		// An empty card reader, a drive with no medium in it.
		if d.Size == 0 {
			continue
		}
		if d.Refused, err = refused(sys, d, string(mountinfo), string(swaps)); err != nil {
			return nil, err
		}
		disks = append(disks, d)
	}
	return disks, nil
}

// refused is why an install refuses d, a disk under sys, or "": its table is written in 512-byte
// sectors, layout's table must fit it, and nothing may hold it (inUse).
func refused(sys string, d BlockDisk, mountinfo, swaps string) (string, error) {
	sectors, err := readTrimmed(filepath.Join(sys, "block", d.Name, "queue", "logical_block_size"))
	if err != nil {
		return "", err
	}
	if sectors != strconv.Itoa(gpt.Sector) {
		return fmt.Sprintf("its sectors are %s bytes, and its table is written in %d-byte ones", sectors, gpt.Sector), nil
	}
	// Before any release is read: what layout lays out is the same for every release.
	if _, err := layout(Release{}, d.Size, "", func() string { return "" }); err != nil {
		return err.Error(), nil
	}
	return inUse(sys, d.Name, mountinfo, swaps)
}

// inUse says what holds the disk called name under sys, or a partition of it, by what the kernel
// shows - another device over it (a LUKS or LVM mapping, a RAID), a file system mounted from it in
// mountinfo, swap in swaps - or "" when nothing does. An install would write over a file system
// that can still write back, and the kernel refuses to read the new table while a partition is
// open. What the kernel does not show here, construct install's exclusive open finds.
func inUse(sys, name, mountinfo, swaps string) (string, error) {
	devs := []string{name}
	parts, err := filepath.Glob(filepath.Join(sys, "block", name, name+"*", "partition"))
	if err != nil {
		return "", err
	}
	for _, p := range parts {
		devs = append(devs, filepath.Base(filepath.Dir(p)))
	}
	for _, dev := range devs {
		dir := filepath.Join(sys, "block", name)
		if dev != name {
			dir = filepath.Join(dir, dev)
		}
		holders, err := os.ReadDir(filepath.Join(dir, "holders"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if len(holders) > 0 {
			holder := holders[0].Name()
			if mapped, err := readTrimmed(filepath.Join(sys, "block", holder, "dm", "name")); err == nil {
				holder = mapped
			}
			return fmt.Sprintf("%s is in use by %s", dev, holder), nil
		}
		// major:minor, which every block device has.
		number, _ := readTrimmed(filepath.Join(dir, "dev"))
		for _, line := range strings.Split(mountinfo, "\n") {
			// Six fields - the device number third, the mount point fifth - and optional ones, and
			// after "-" its type and source: btrfs gives every mount a number of its own, and only
			// its source names the device.
			f := strings.Fields(line)
			sep := slices.Index(f, "-")
			if sep < 6 || sep+2 >= len(f) {
				continue
			}
			if f[2] == number || f[sep+2] == "/dev/"+dev {
				return fmt.Sprintf("%s is mounted at %s", dev, mountPoint.Replace(f[4])), nil
			}
		}
		for _, line := range strings.Split(swaps, "\n") {
			if f := strings.Fields(line); len(f) > 0 && f[0] == "/dev/"+dev {
				return dev + " is swap", nil
			}
		}
	}
	return "", nil
}

// mountPoint undoes mountinfo's escapes of the characters that would split its fields.
var mountPoint = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// readDisk is the disk called name under sys.
func readDisk(sys, name string) (BlockDisk, error) {
	dir := filepath.Join(sys, "block", name)
	sectors, err := readTrimmed(filepath.Join(dir, "size"))
	if err != nil {
		return BlockDisk{}, err
	}
	// The kernel counts a disk's size in 512-byte sectors, whatever its own sector is.
	n, err := strconv.ParseInt(sectors, 10, 64)
	if err != nil {
		return BlockDisk{}, fmt.Errorf("install: %s's size: %w", name, err)
	}
	d := BlockDisk{Name: name, Size: n * 512}
	d.Model, _ = readTrimmed(filepath.Join(dir, "device", "model"))
	d.Serial, _ = readTrimmed(filepath.Join(dir, "device", "serial"))
	removable, _ := readTrimmed(filepath.Join(dir, "removable"))
	d.Removable = removable == "1"
	// A USB disk's device is under a USB controller's: its resolved path names usb.
	if link, err := filepath.EvalSymlinks(dir); err == nil {
		d.USB = strings.Contains(link, "/usb")
	}
	return d, nil
}

// VerifiedRoot says whether the running root is a release's, under dm-verity - a stick's or an
// installed disk's - rather than a development root such as the ext4 test disk.
func VerifiedRoot(sys string) bool {
	_, err := dmNamed(sys, "root")
	return err == nil
}

// Installed says whether the running system is an installed machine's: its /var is LUKS, opened
// as the device-mapper device var (/dev/mapper/var), which a stick's and a development root's
// never is, whatever disk it is on. The units only an installed machine runs check the same
// (ConditionPathExists=/dev/mapper/var).
func Installed(sys string) bool {
	_, err := dmNamed(sys, "var")
	return err == nil
}

// Default is the disk the installer picks when it is not told: the first of disks that is neither
// removable nor on USB - the machine's own, never a stick plugged into it - and that an install
// takes. An eMMC comes after the others: soldered on beside an NVMe or SATA disk, it is the
// smaller and slower.
func Default(disks []BlockDisk) (BlockDisk, error) {
	var refused []string
	for _, emmc := range []bool{false, true} {
		for _, d := range disks {
			if d.Removable || d.USB || strings.HasPrefix(d.Name, "mmcblk") != emmc {
				continue
			}
			if d.Refused == "" {
				return d, nil
			}
			refused = append(refused, d.Path()+": "+d.Refused)
		}
	}
	if len(refused) > 0 {
		return BlockDisk{}, fmt.Errorf("install: no disk of the machine's own can be installed on: %s", strings.Join(refused, "; "))
	}
	return BlockDisk{}, errors.New("install: the machine has no disk of its own to install on (only removable or USB ones): name one with --disk")
}

// Resolve is the disk p names - /dev/nvme0n1, or a link to it under /dev/disk - among disks, whose
// devices are in dev (/dev). A partition, a disk the installer did not list, or one an install
// refuses, is refused.
func Resolve(p, dev string, disks []BlockDisk) (BlockDisk, error) {
	target, err := filepath.EvalSymlinks(p)
	if err != nil {
		return BlockDisk{}, fmt.Errorf("install: %s: %w", p, err)
	}
	for _, d := range disks {
		if filepath.Join(dev, d.Name) != target {
			continue
		}
		if d.Refused != "" {
			return BlockDisk{}, fmt.Errorf("install: %s: %s", d.Path(), d.Refused)
		}
		return d, nil
	}
	return BlockDisk{}, fmt.Errorf("install: %s is %s, which is none of the disks it could be installed on", p, target)
}

// MediumDisk is the disk the running root is read from: the device-mapper device called root, and
// what is under it - its slaves, their slaves - down to disks. A live stick's root is two of its
// partitions. The installer never lists it.
func MediumDisk(sys string) (string, error) {
	root, err := dmNamed(sys, "root")
	if err != nil {
		return "", err
	}
	disks := map[string]bool{}
	var walk func(dev string, depth int) error
	walk = func(dev string, depth int) error {
		if depth > 8 { // mutate-exempt: any bound past a real stack of devices is one
			return fmt.Errorf("install: %s is under too many devices to be a medium's", dev)
		}
		slaves, err := os.ReadDir(filepath.Join(sys, "class", "block", dev, "slaves"))
		switch {
		case err == nil && len(slaves) > 0:
			for _, s := range slaves {
				if err := walk(s.Name(), depth+1); err != nil {
					return err
				}
			}
			return nil
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		}
		disk, err := wholeDisk(sys, dev)
		disks[disk] = true
		return err
	}
	if err := walk(root, 0); err != nil {
		return "", err
	}
	if len(disks) != 1 {
		return "", fmt.Errorf("install: the root is on %d disks, not a medium's one", len(disks))
	}
	return slices.Collect(maps.Keys(disks))[0], nil
}

// dmNamed is the kernel's name, dm-N, of the device-mapper device called name.
func dmNamed(sys, name string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(sys, "block", "dm-*", "dm", "name"))
	if err != nil {
		return "", err
	}
	for _, m := range matches {
		if got, err := readTrimmed(m); err == nil && got == name {
			return filepath.Base(filepath.Dir(filepath.Dir(m))), nil
		}
	}
	return "", fmt.Errorf("install: no device-mapper device called %s: this is not a Construct's running system", name)
}

// wholeDisk is the disk dev is: itself, or the disk it is a partition of - the directory above its
// own under /sys/class/block's link.
func wholeDisk(sys, dev string) (string, error) {
	if _, err := os.Stat(filepath.Join(sys, "class", "block", dev, "partition")); errors.Is(err, fs.ErrNotExist) {
		return dev, nil
	}
	link, err := filepath.EvalSymlinks(filepath.Join(sys, "class", "block", dev))
	if err != nil {
		return "", err
	}
	return filepath.Base(filepath.Dir(link)), nil
}

// PartitionDevice is the device of partition number n of disk, by the kernel's name for it.
func PartitionDevice(sys, disk string, n int) (string, error) {
	matches, err := filepath.Glob(filepath.Join(sys, "block", disk, disk+"*", "partition"))
	if err != nil {
		return "", err
	}
	for _, m := range matches {
		if got, err := readTrimmed(m); err == nil && got == strconv.Itoa(n) {
			return "/dev/" + filepath.Base(filepath.Dir(m)), nil
		}
	}
	return "", fmt.Errorf("install: %s has no partition %d", disk, n)
}

func readTrimmed(p string) (string, error) {
	raw, err := os.ReadFile(p)
	return strings.TrimSpace(string(raw)), err
}

// HumanSize is n bytes as a person reads a disk's or a partition's size, wherever construct shows
// one: its lists, its refusals and the graphical installer, which shows what construct disks says.
func HumanSize(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	f, i := float64(n), 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

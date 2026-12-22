package bench

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Construct-Linux/os/internal/fsx"
	"github.com/Construct-Linux/os/internal/program"
)

// What runs on the machine itself: the workloads, and a profile put in place with the zram swap
// systemd's units own. The rest of the package decides and parses; this is the part that acts.

// quiet runs a program whose output is not the person's: the workloads write their numbers to
// files, and a failure's last line is in its error.
var quiet = program.With{Stdout: io.Discard, Stderr: io.Discard}

// Result is what one run of the workloads measured.
type Result struct {
	WakeupP99 float64 `json:"wakeup_p99_us"` // a woken thread's wait for a CPU, every CPU busy
	ReadP99   float64 `json:"read_p99_us"`   // a small read's, beside a large write
	VMOps     float64 `json:"vm_ops"`        // work done with more memory asked for than there is
	OOMKills  float64 `json:"oom_kills"`     // and what the kernel killed for it
}

// Run runs the three workloads on the machine under root, under the settings in place - every CPU
// busy, a large write beside small reads, more memory asked for than there is - and answers their
// numbers. dir is where the I/O workload writes, on the disk being measured.
func Run(ctx context.Context, root, dir string, seconds int) (Result, error) {
	var m Result
	// Every CPU busy, then how long a woken thread waits for one.
	load := exec.CommandContext(ctx, "stress-ng", "--cpu", "0", "--timeout", strconv.Itoa(seconds+5)+"s", "--quiet")
	if err := load.Start(); err != nil {
		return Result{}, fmt.Errorf("stress-ng: %w", err)
	}
	out := filepath.Join(dir, "schbench.json")
	threads := strconv.Itoa(max(1, runtime.NumCPU()/2))
	err := quiet.Run(ctx, "schbench", "-m", "2", "-t", threads, "-r", strconv.Itoa(seconds), "-j", out)
	_ = load.Wait()
	if err != nil {
		return Result{}, err
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return Result{}, err
	}
	if m.WakeupP99, err = schbenchWakeupP99(b); err != nil {
		return Result{}, err
	}

	// A large buffered write, and small direct reads beside it: what writeback limits and the I/O
	// scheduler decide is how long those reads wait.
	unix.Sync()
	var fio bytes.Buffer
	if err := (program.With{Stdout: &fio, Stderr: io.Discard}).Run(ctx, "fio", "--output-format=json", "--directory="+dir, "--runtime="+strconv.Itoa(seconds),
		"--time_based", "--name=writer", "--rw=write", "--bs=1M", "--size=2G",
		"--name=reader", "--rw=randread", "--bs=4k", "--direct=1", "--size=256M"); err != nil {
		return Result{}, err
	}
	if m.ReadP99, err = fioReadP99(fio.Bytes(), "reader"); err != nil {
		return Result{}, err
	}

	// More memory asked for than there is: work done, and what the kernel killed for it.
	total, err := memTotalBytes(root)
	if err != nil {
		return Result{}, err
	}
	oomBefore, _ := vmstat(root, "oom_kill")
	yaml := filepath.Join(dir, "stress.yaml")
	// In a scope of its own that outlives a kill: systemd stops a unit the kernel's OOM killer
	// reached, and stress-ng's in the caller's took the terminal, or the SSH session, with it.
	if err := quiet.Run(ctx, "systemd-run", "--scope", "--quiet", "-p", "OOMPolicy=continue", "--",
		"stress-ng", "--vm", "2", "--vm-bytes", strconv.FormatUint(total*6/10, 10), "--vm-keep",
		"--timeout", strconv.Itoa(seconds)+"s", "--metrics-brief", "--yaml", yaml, "--quiet"); err != nil {
		return Result{}, err
	}
	oomAfter, _ := vmstat(root, "oom_kill")
	m.OOMKills = float64(oomAfter - oomBefore)
	b, err = os.ReadFile(yaml)
	if err != nil {
		return Result{}, err
	}
	if m.VMOps, err = stressVMRate(b); err != nil {
		return Result{}, err
	}
	return m, nil
}

// Use puts the machine under root under p: its settings, zram swap on or off with it, then the
// page cache emptied so each run starts from the same place.
func Use(ctx context.Context, root string, p Profile) error {
	if err := apply(root, p); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(root, "dev/zram0")); err == nil && p.Zram != ZramOn(root) {
		// zram-generator's units own the device: stopping its setup turns the swap off and resets
		// the device, which a second setup needs; starting the swap sets it up again.
		args := []string{"stop", "systemd-zram-setup@zram0.service"}
		if p.Zram {
			args = []string{"start", "dev-zram0.swap"}
		}
		// The reset a stop asks for finishes after systemctl returns: until the device says it holds
		// nothing, the setup a start runs finds it busy. So the stop waits for that, and a start
		// that still fails is tried again before it counts.
		var err error
		for range 5 {
			if err = quiet.Run(ctx, "systemctl", args...); err == nil {
				break
			}
			time.Sleep(time.Second)
		}
		if err != nil {
			var log bytes.Buffer
			_ = (program.With{Stdout: &log, Stderr: io.Discard}).Run(ctx, "journalctl", "-q", "-n", "5", "-o", "cat", "-u", "systemd-zram-setup@zram0.service")
			return fmt.Errorf("%w; systemd-zram-setup: %s", err, strings.TrimSpace(log.String()))
		}
		if !p.Zram {
			if err := zramEmpty(root); err != nil {
				return err
			}
		}
	}
	unix.Sync()
	return os.WriteFile(filepath.Join(root, "proc/sys/vm/drop_caches"), []byte("3"), 0o644)
}

// zramEmpty waits for the stop's reset to empty the device, and resets it itself if the reset did
// not take - something held the device open the moment it was asked, and it stays set up: the next
// setup then fails on its comp_algorithm (busy), and systemd retries it into start-limit-hit, a
// failed unit and the journal's errors (test:usb, 2026-10-04).
func zramEmpty(root string) error {
	disksize, reset := filepath.Join(root, "sys/block/zram0/disksize"), filepath.Join(root, "sys/block/zram0/reset")
	for range 10 {
		for range 10 {
			if fsx.ReadValue(disksize) == "0" {
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		_ = os.WriteFile(reset, []byte("1"), 0o200)
	}
	return fmt.Errorf("zram0 kept its %s bytes after it was stopped and reset", fsx.ReadValue(disksize))
}

// ZramOn says whether swap is zram's now on the machine under root.
func ZramOn(root string) bool {
	b, _ := os.ReadFile(filepath.Join(root, "proc/swaps"))
	return strings.Contains(string(b), "/dev/zram0")
}

// Disks are the machine's disks whose I/O scheduler the profiles set: not loops, zram,
// device-mapper or optical drives.
func Disks() ([]string, error) {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil, err
	}
	var disks []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "loop") || strings.HasPrefix(n, "zram") || strings.HasPrefix(n, "dm-") || strings.HasPrefix(n, "sr") {
			continue
		}
		if _, err := os.Stat(filepath.Join("/sys/block", n, "queue/scheduler")); err == nil {
			disks = append(disks, n)
		}
	}
	return disks, nil
}

func memTotalBytes(root string) (uint64, error) {
	b, err := os.ReadFile(filepath.Join(root, "proc/meminfo"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" { //nomutant:conditionals-boundary the kernel writes MemTotal with its unit, three fields; it writes no line of two
			kb, err := strconv.ParseUint(f[1], 10, 64)
			return kb * 1024, err
		}
	}
	return 0, errors.New("/proc/meminfo has no MemTotal")
}

func vmstat(root, key string) (uint64, error) {
	b, err := os.ReadFile(filepath.Join(root, "proc/vmstat"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && k == key {
			return strconv.ParseUint(v, 10, 64)
		}
	}
	return 0, fmt.Errorf("/proc/vmstat has no %s", key)
}

package bench

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeMachine is a machine under a root of files, whose programs are scripts that log each
// command line to $BENCH_LOG: stress-ng, schbench, fio and systemd-run report what the real ones
// would, and systemctl succeeds on call $SYSTEMCTL_FAILS+1 alone.
func fakeMachine(t *testing.T, files map[string]string) (root string, calls func() []string) {
	t.Helper()
	root, bin := t.TempDir(), t.TempDir()
	write := func(p, body string, mode os.FileMode) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	for rel, body := range files {
		write(filepath.Join(root, rel), body, 0o644)
	}
	const logLine = "#!/bin/sh\nprintf '%s\\n' \"${0##*/} $*\" >> \"$BENCH_LOG\"\n"
	for name, body := range map[string]string{
		"stress-ng": `while [ $# -gt 0 ]; do
	if [ "$1" = --yaml ]; then
		printf 'metrics:\n    - stressor: vm\n      bogo-ops-per-second-real-time: 20.25\n' > "$2"
		printf 'pgfault 1\noom_kill 5\n' > "$BENCH_ROOT/proc/vmstat"
	fi
	shift
done`,
		"schbench": `while [ $# -gt 0 ]; do
	[ "$1" = -j ] && printf '{"int": {"wakeup_latency_pct99.0": 1834}}' > "$2"
	shift
done`,
		"fio":         `printf '{"jobs": [{"jobname": "reader", "read": {"clat_ns": {"percentile": {"99.000000": 2457600}}}}]}'`,
		"systemd-run": `while [ "$1" != -- ]; do shift; done; shift; exec "$@"`,
		"systemctl": `n=$(grep -c '^systemctl ' "$BENCH_LOG")
[ "$n" -eq "$((${SYSTEMCTL_FAILS:-0} + 1))" ] || { echo busy >&2; exit 1; }
exit 0`,
		"journalctl": `echo "zram0: busy"`,
	} {
		write(filepath.Join(bin, name), logLine+body+"\n", 0o755)
	}
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BENCH_LOG", log)
	t.Setenv("BENCH_ROOT", root)
	return root, func() []string {
		b, _ := os.ReadFile(log)
		return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })
	}
}

// The workloads' numbers are read from what each writes, the OOM kills are those of the run
// alone, the CPU load outlasts the measurement, schbench takes half the CPUs, and stress-ng asks
// for 60% of the memory in a scope of its own.
func TestRun(t *testing.T) {
	root, calls := fakeMachine(t, map[string]string{
		"proc/meminfo": "MemFree:         8000000 kB\nMemTotal:       16000000 kB\n",
		"proc/vmstat":  "pgfault 1\noom_kill 3\n",
	})
	dir := t.TempDir()
	got, err := Run(t.Context(), root, dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Result{WakeupP99: 1834, ReadP99: 2457.6, VMOps: 20.25, OOMKills: 2}); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
	ran := calls()
	for _, want := range []string{
		"stress-ng --cpu 0 --timeout 8s --quiet",
		"schbench -m 2 -t " + strconv.Itoa(max(1, runtime.NumCPU()/2)) + " -r 3 -j " + filepath.Join(dir, "schbench.json"),
		"systemd-run --scope --quiet -p OOMPolicy=continue -- stress-ng --vm 2 --vm-bytes 9830400000 --vm-keep --timeout 3s --metrics-brief --yaml " + filepath.Join(dir, "stress.yaml") + " --quiet",
	} {
		if !slices.Contains(ran, want) {
			t.Errorf("not run: %s\nran: %q", want, ran)
		}
	}
}

// Use writes a profile's settings and empties the page cache; it turns zram's swap off or on only
// when the profile's is not the machine's, waiting after a stop for the device to empty, and tries
// a start that fails again.
func TestUse(t *testing.T) {
	const swappiness, disksize = "proc/sys/vm/swappiness", "sys/block/zram0/disksize"
	on := "Filename\tType\tSize\tUsed\tPriority\n/dev/zram0\tpartition\t8388604\t0\t100\n"
	for _, c := range []struct {
		name  string
		zram  bool
		files map[string]string
		fails string
		want  []string
	}{
		{"off", false, map[string]string{"dev/zram0": "", "proc/swaps": on, disksize: "8589934592"}, "", []string{"systemctl stop systemd-zram-setup@zram0.service"}},
		{"on", true, map[string]string{"dev/zram0": "", "proc/swaps": "", disksize: "0"}, "", []string{"systemctl start dev-zram0.swap"}},
		{"as it is", true, map[string]string{"dev/zram0": "", "proc/swaps": on}, "", nil},
		{"without a device", true, map[string]string{"proc/swaps": ""}, "", nil},
		{"on at the second try", true, map[string]string{"dev/zram0": "", "proc/swaps": "", disksize: "0"}, "1", []string{"systemctl start dev-zram0.swap", "systemctl start dev-zram0.swap"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.files[swappiness], c.files["proc/sys/vm/drop_caches"] = "60", ""
			root, calls := fakeMachine(t, c.files)
			t.Setenv("SYSTEMCTL_FAILS", c.fails)
			// The stop's reset empties the device half a second after systemctl returns, which is
			// well within the second Use gives it before it resets the device itself.
			emptied := make(chan error, 1)
			go func() {
				if c.zram {
					emptied <- nil
					return
				}
				time.Sleep(500 * time.Millisecond)
				emptied <- os.WriteFile(filepath.Join(root, disksize), []byte("0\n"), 0o644)
			}()
			err := Use(t.Context(), root, Profile{Zram: c.zram, Settings: []Setting{{swappiness, "150"}}})
			size, _ := os.ReadFile(filepath.Join(root, disksize))
			if eerr := <-emptied; eerr != nil {
				t.Fatal(eerr)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := calls(); !slices.Equal(got, c.want) {
				t.Errorf("ran %q, want %q", got, c.want)
			}
			for rel, want := range map[string]string{swappiness: "150", "proc/sys/vm/drop_caches": "3"} {
				if b, _ := os.ReadFile(filepath.Join(root, rel)); strings.TrimSpace(string(b)) != want {
					t.Errorf("%s: %q, want %q", rel, b, want)
				}
			}
			if want := c.files[disksize]; c.zram && string(size) != want || !c.zram && strings.TrimSpace(string(size)) != "0" {
				t.Errorf("returned with the device at %q bytes", size)
			}
			if _, err := os.Stat(filepath.Join(root, "sys/block/zram0/reset")); err == nil {
				t.Error("reset a device that emptied by itself")
			}
		})
	}
}

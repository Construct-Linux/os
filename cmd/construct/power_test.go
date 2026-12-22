package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/power"
)

// A suspend in a sentence: a night in hours, the share of it in the low-power state and the
// battery's cost; a short sleep in seconds, not rounded to nothing; and without a battery, nothing
// of one.
func TestSleepSummary(t *testing.T) {
	for _, c := range []struct {
		sleep power.Sleep
		want  string
	}{
		{power.Sleep{Slept: 8 * time.Hour, HWSleep: 6 * time.Hour, UsedWh: 2.4, FullWh: 60},
			"Slept 8h0m0s, the hardware in its low-power state 75% of it; used 2.40 Wh, 0.50% of the battery an hour."},
		{power.Sleep{Slept: 21 * time.Second}, "Slept 21s, the hardware in its low-power state 0% of it."},
		{power.Sleep{Slept: time.Minute, HWSleep: 30 * time.Second}, "Slept 1m0s, the hardware in its low-power state 50% of it."},
	} {
		if got := sleepSummary(c.sleep); got != c.want {
			t.Errorf("%+v:\ngot  %q\nwant %q", c.sleep, got, c.want)
		}
	}
}

// No battery is mains power; a RAPL counter that is there and not read asks for sudo, and one the
// machine does not have is said to be missing, not root's.
func TestDescribePowerWithoutBattery(t *testing.T) {
	now := time.Now()
	got := describePower(power.Snapshot{Time: now}, power.Snapshot{Time: now.Add(time.Second)})
	if !strings.HasPrefix(got, "No battery") || !strings.Contains(got, "sudo construct power") {
		t.Errorf("%q", got)
	}
	got = describePower(power.Snapshot{Time: now, Package: power.RAPLAbsent}, power.Snapshot{Time: now.Add(time.Second), Package: power.RAPLAbsent})
	if !strings.Contains(got, "no RAPL counter") || strings.Contains(got, "sudo") {
		t.Errorf("%q", got)
	}
}

// The suspends listed are this boot's, as the Construct app's Power page says: a persistent
// journal holds every boot's, and the list would grow without end. The journal here answers as
// journalctl does, every boot's entries unless asked for this one's.
func TestPowerSuspendListsThisBootsSuspends(t *testing.T) {
	fakePrograms(t, map[string]string{"journalctl": `for a; do [ "$a" = -b ] && boot=1; done
[ -n "$boot" ] || echo '{"__REALTIME_TIMESTAMP":"1765000000000000","MESSAGE":"Slept 8h, in an earlier boot."}'
echo '{"__REALTIME_TIMESTAMP":"1766300000000000","MESSAGE":"Slept 1h, in this boot."}'`})
	var out strings.Builder
	if err := powerCmd(t.Context(), []string{"suspend"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "in this boot") || strings.Contains(out.String(), "earlier boot") {
		t.Errorf("construct power suspend says\n%s", out.String())
	}
}

// journalctl is run as construct runs every program: a refusal says why in its own words, and a
// command interrupted (Ctrl-C, SIGTERM) stops it rather than waiting for it.
func TestPowerSuspendRunsJournalctlAsEveryProgram(t *testing.T) {
	fakePrograms(t, map[string]string{"journalctl": `echo "Failed to open the journal: Permission denied" >&2; exit 1`})
	if err := powerCmd(t.Context(), []string{"suspend"}, io.Discard); err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("a journalctl that refused: %v", err)
	}
	fakePrograms(t, map[string]string{"journalctl": `exec sleep 5`})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := powerCmd(ctx, []string{"suspend"}, io.Discard); err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("interrupted after 100ms, it ended after %s: %v", time.Since(start).Round(time.Millisecond), err)
	}
}

// A boot without a suspend says so, and one whose entry is longer than a scanner's own line (the
// journal's JSON of an entry with many fields) lists it all the same, the others with it.
func TestPowerSuspendListsEveryEntryOrSaysThereIsNone(t *testing.T) {
	fakePrograms(t, map[string]string{"journalctl": ":"})
	var out strings.Builder
	if err := powerCmd(t.Context(), []string{"suspend"}, &out); err != nil || out.String() != "No suspend this boot yet.\n" {
		t.Errorf("a boot without a suspend: %q %v", out.String(), err)
	}
	long := strings.Repeat("x", 100*1024)
	fakePrograms(t, map[string]string{"journalctl": `echo '{"__REALTIME_TIMESTAMP":"1766300000000000","MESSAGE":"Slept 1h.","CONSTRUCT_NOTE":"` + long + `"}'
echo '{"__REALTIME_TIMESTAMP":"1766303600000000","MESSAGE":"Slept 2h."}'`})
	out.Reset()
	if err := powerCmd(t.Context(), []string{"suspend"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "Slept 1h.") || !strings.Contains(got, "Slept 2h.") || strings.Contains(got, "No suspend") {
		t.Errorf("construct power suspend says\n%s", got)
	}
}

// construct power measures over the seconds it is given, and says what it measured; interrupted,
// it stops and says why.
func TestPowerMeasuresOverItsSeconds(t *testing.T) {
	var out strings.Builder
	start := time.Now()
	if err := powerCmd(t.Context(), []string{"--seconds", "1"}, &out); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < time.Second {
		t.Errorf("measured over %s, asked for 1s", took)
	}
	if !strings.Contains(out.String(), "CPU package") {
		t.Errorf("construct power says %q", out.String())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out.Reset()
	if err := powerCmd(ctx, nil, &out); !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Errorf("interrupted: %v, said %q", err, out.String())
	}
}

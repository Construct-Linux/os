package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/power"
)

// A night asleep reads as hours, the share of it in the low-power state, and the battery's cost.
func TestSleepSummary(t *testing.T) {
	s := power.Sleep{Slept: 8 * time.Hour, HWSleep: 6 * time.Hour, UsedWh: 2.4, FullWh: 60}
	got := sleepSummary(s)
	want := "Slept 8h0m0s, the hardware in its low-power state 75% of it; used 2.40 Wh, 0.50% of the battery an hour."
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	// A machine without a battery says nothing about one.
	if got := sleepSummary(power.Sleep{Slept: time.Minute}); strings.Contains(got, "battery") {
		t.Errorf("no battery, yet: %q", got)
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

// A short sleep is told in seconds, not rounded to nothing.
func TestShortSleep(t *testing.T) {
	if got := sleepSummary(power.Sleep{Slept: 21 * time.Second}); !strings.HasPrefix(got, "Slept 21s,") {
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

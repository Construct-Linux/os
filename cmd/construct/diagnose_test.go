package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/diagnose"
	"github.com/Construct-Linux/os/internal/power"
	"github.com/Construct-Linux/os/internal/securitykey"
)

// Slots and tokens in order, each token with the slots it opens.
func TestLUKSSummary(t *testing.T) {
	h := securitykey.Header{
		Keyslots: map[string]securitykey.Keyslot{"1": {Type: "luks2"}, "0": {Type: "luks2"}},
		Tokens: map[string]securitykey.Token{"0": {Type: "systemd-tpm2", Keyslots: []string{"1"}},
			"1": {Type: "systemd-fido2", Keyslots: []string{"2"}}},
	}
	b := luksSummary("/dev/nvme0n1p6", h)
	want := "/dev/nvme0n1p6\nkeyslot 0: luks2\nkeyslot 1: luks2\ntoken 0: systemd-tpm2, keyslots 1\ntoken 1: systemd-fido2, keyslots 2\n"
	if string(b) != want {
		t.Errorf("luksSummary =\n%s\nwant\n%s", b, want)
	}
}

// Health and cycles are said only where the kernel gave them.
func TestBatteryLine(t *testing.T) {
	for b, want := range map[power.Battery]string{
		{Name: "BAT0", Status: "Discharging", Capacity: 81, Health: 90, Cycles: 212}: "BAT0: Discharging, 81%, health 90% of its design, 212 cycles",
		{Name: "BAT1", Status: "Full", Capacity: 100}:                                "BAT1: Full, 100%",
	} {
		if got := batteryLine(b); got != want {
			t.Errorf("batteryLine(%+v) = %q, want %q", b, got, want)
		}
	}
}

// The archive holds the fingerprints of the person who ran sudo, when one did, and the machine's
// draw when it is to be measured, over its own time and alone; a draw not measured, interrupted,
// says so.
func TestDiagnoseProbesWhatItIsAskedTo(t *testing.T) {
	files := func(ps []diagnose.Probe) []string {
		var names []string
		for _, p := range ps {
			names = append(names, p.File)
		}
		return names
	}
	plain := files(diagnoseProbes("", 0))
	if slices.Contains(plain, "auth/fingerprints.txt") || slices.Contains(plain, "power/draw.txt") || !slices.Contains(plain, "auth/luks.txt") {
		t.Errorf("nobody's, nothing measured: %v", plain)
	}
	ps := diagnoseProbes("ada", time.Minute)
	if got := files(ps); len(got) != len(plain)+2 || !slices.Contains(got, "auth/fingerprints.txt") {
		t.Errorf("ada's, measured: %v", got)
	}
	draw := ps[len(ps)-1]
	if draw.File != "power/draw.txt" || !draw.Alone {
		t.Fatalf("the last probe is %+v", draw)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if b, err := draw.Run(ctx); !errors.Is(err, context.Canceled) || b != nil {
		t.Errorf("an interrupted measure: %q %v", b, err)
	}
}

// The archive's LUKS file says /var is not encrypted where it is not, and otherwise its header's
// slots and tokens by kind; a header cryptsetup cannot read is the file's error.
func TestLUKSKinds(t *testing.T) {
	if !asRoot(t) {
		return
	}
	dev := over(t, "/dev", "null")
	fakes := fakePrograms(t, map[string]string{"cryptsetup": `case "$1" in
status) echo '  device:  /dev/nvme0n1p6' ;;
luksDump) cat "$d/header" ;;
esac`})
	if b, err := luksKinds(t.Context()); err != nil || string(b) != "/var is not encrypted\n" {
		t.Errorf("not encrypted: %q %v", b, err)
	}
	writeFile(t, filepath.Join(dev, "mapper/var"), nil)
	writeFile(t, filepath.Join(fakes, "header"), []byte(`{"keyslots":{"0":{"type":"luks2"}},"tokens":{"0":{"type":"systemd-tpm2","keyslots":["0"]}}}`))
	if b, err := luksKinds(t.Context()); err != nil || string(b) != "/dev/nvme0n1p6\nkeyslot 0: luks2\ntoken 0: systemd-tpm2, keyslots 0\n" {
		t.Errorf("encrypted: %q %v", b, err)
	}
	if err := os.Remove(filepath.Join(fakes, "header")); err != nil {
		t.Fatal(err)
	}
	if b, err := luksKinds(t.Context()); err == nil {
		t.Errorf("a header not read: %q", b)
	}
	fakePrograms(t, map[string]string{"cryptsetup": `echo "Device var not found" >&2; exit 4`})
	if b, err := luksKinds(t.Context()); err == nil || !strings.Contains(err.Error(), "Device var not found") {
		t.Errorf("a mapping cryptsetup does not know: %q %v", b, err)
	}
}

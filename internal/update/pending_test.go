package update

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPendingIsTheNewestVersionSystemdBootWillStillTry(t *testing.T) {
	booted := "20261001.120000"
	for _, c := range []struct {
		name  string
		names []string
		want  string
	}{
		{"nothing newer", []string{ImageID + "_20261001.120000.efi", ImageID + "_20260930.120000.efi"}, ""},
		{"written, not booted yet", []string{ImageID + "_20261001.120000.efi", ImageID + "_20261002.090000+3-0.efi"}, "20261002.090000"},
		{"tried once already", []string{ImageID + "_20261002.090000+2-1.efi"}, "20261002.090000"},
		{"tries ran out: fallen back from", []string{ImageID + "_20261002.090000+0-3.efi"}, ""},
		{"the newest of two", []string{ImageID + "_20261002.090000+3.efi", ImageID + "_20261003.090000+3-0.efi"}, "20261003.090000"},
		{"blessed but not booted", []string{ImageID + "_20261002.090000.efi"}, "20261002.090000"},
		{"another OS's image", []string{"fedora_44.efi", ImageID + "_x.efi.bak"}, ""},
	} {
		if got := Pending(c.names, booted); got != c.want {
			t.Errorf("%s: Pending = %q, want %q", c.name, got, c.want)
		}
	}
}

// The version a machine runs is its os-release's IMAGE_VERSION, its quotes, as os-release(5) lets
// it have, aside; an os-release without one, or none, says no version.
func TestTheBootedVersionIsTheOSReleasesImageVersion(t *testing.T) {
	dir := t.TempDir()
	for body, want := range map[string]string{
		"ID=construct\nIMAGE_VERSION=20261001.1\n": "20261001.1",
		"IMAGE_VERSION=\"20261001.1\"\n":           "20261001.1",
		"IMAGE_VERSION=''\n":                       "",
	} {
		p := filepath.Join(dir, "os-release")
		must(t, os.WriteFile(p, []byte(body), 0o644))
		if got, err := BootedVersion(p); err != nil || got != want {
			t.Errorf("%q: the booted version is %q, %v, want %q", body, got, err, want)
		}
	}
	none := filepath.Join(dir, "without")
	must(t, os.WriteFile(none, []byte("ID=construct\n"), 0o644))
	for _, p := range []string{none, filepath.Join(dir, "missing")} {
		if got, err := BootedVersion(p); err == nil {
			t.Errorf("%s: the booted version is %q", p, got)
		}
	}
}

package update

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A boot that reached boot-complete.target is left alone; one that did not, of a kernel image
// systemd-boot counts, is rebooted, for systemd-boot to try it again or fall back; one that did not
// of a blessed image has nothing to fall back to, which is said.
func TestABootThatIsNotGoodIsRebootedWhileCounted(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	vars := Vars(t.TempDir())
	s := &fakeSystem{active: map[string]bool{bootComplete: true}}
	if err := BootCheck(t.Context(), s, vars, log); err != nil || s.reboots != 0 {
		t.Errorf("a good boot: %v, %d reboots", err, s.reboots)
	}
	s.active[bootComplete] = false
	if err := BootCheck(t.Context(), s, vars, log); !errors.Is(err, errNothingToFallBackTo) || s.reboots != 0 {
		t.Errorf("a blessed image's bad boot: %v, %d reboots", err, s.reboots)
	}
	path := `\EFI\Linux\` + ImageID + `_1.1+2-1.efi`
	must(t, vars.Write("LoaderBootCountPath", loader, efiString(path)))
	if err := BootCheck(t.Context(), s, vars, log); err != nil || s.reboots != 1 {
		t.Errorf("a counted image's bad boot: %v, %d reboots", err, s.reboots)
	}
}

// A kernel image is held to naming the slot it is written for, and to being the version it is
// released as; what is not a PE image, or has no command line, is not one.
func TestAKernelImageNamesItsSlot(t *testing.T) {
	dir := t.TempDir()
	const root, verity = "0123abcd-0000-1111-2222-333344445555", "89abcdef-6666-7777-8888-9999aaaabbbb"
	good := "roothash=" + strings.ReplaceAll(root+verity, "-", "") + " rootfstype=erofs ro"
	for name, tc := range map[string]struct {
		image []byte
		fails string
	}{
		"its own": {image: peImage(t, map[string]string{".osrel": "IMAGE_VERSION=1.1\n", ".cmdline": good})},
		// os-release(5) lets a value be quoted; the version is the same, and is read as the
		// running system's is (BootedVersion).
		"its own, quoted": {image: peImage(t, map[string]string{".osrel": "ID=construct\nIMAGE_VERSION=\"1.1\"\n", ".cmdline": good})},
		"another version": {image: peImage(t, map[string]string{".osrel": "IMAGE_VERSION=1.10\n", ".cmdline": good}),
			fails: "os-release"},
		"another version, quoted": {image: peImage(t, map[string]string{".osrel": "IMAGE_VERSION='1.10'\n", ".cmdline": good}),
			fails: "os-release"},
		"a version in another field": {image: peImage(t, map[string]string{".osrel": "VERSION_ID=1.1\nX_IMAGE_VERSION=1.1\n", ".cmdline": good}),
			fails: "os-release"},
		"another slot": {image: peImage(t, map[string]string{".osrel": "IMAGE_VERSION=1.1\n", ".cmdline": strings.ReplaceAll(good, strings.ReplaceAll(verity, "-", ""), "3f3c0a487b275b3b73c2385422d45830")}),
			fails: verity},
		"no command line": {image: peImage(t, map[string]string{".osrel": "IMAGE_VERSION=1.1\n"}), fails: ".cmdline"},
		"no os-release":   {image: peImage(t, map[string]string{".cmdline": good}), fails: ".osrel"},
		"not PE":          {image: []byte("MZ nothing"), fails: "not a PE image"},
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		must(t, os.WriteFile(p, tc.image, 0o644))
		err := checkImage(p, "1.1", root, verity)
		if (err == nil) != (tc.fails == "") || (err != nil && !strings.Contains(err.Error(), tc.fails)) {
			t.Errorf("%s: %v, want an error saying %q", name, err, tc.fails)
		}
	}
}

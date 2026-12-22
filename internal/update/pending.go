package update

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// ukiOnESP is a kernel image's name on the ESP as systemd-sysupdate and systemd-boot write it:
// <ImageID>_<version>.efi when blessed, or with +<tries left>[-<tries done>] while it is counted.
var ukiOnESP = regexp.MustCompile(`^` + ImageID + `_` + versionPattern + `(?:\+([0-9]+)(?:-([0-9]+))?)?\.efi$`)

// Pending is the version systemd-boot starts at the next boot instead of booted, from the names
// of the kernel images on the ESP (EFI/Linux): the newest one newer than booted that it will still
// try - blessed, or counted with tries left. A version whose tries ran out is the one
// it fell back from, and is not waiting for anything. It answers "" when nothing is.
func Pending(names []string, booted string) string {
	pending := ""
	for _, name := range names {
		m := ukiOnESP.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		if m[2] != "" {
			if left, _ := strconv.Atoi(m[2]); left == 0 {
				continue
			}
		}
		if Compare(m[1], booted) > 0 && (pending == "" || Compare(m[1], pending) > 0) {
			pending = m[1]
		}
	}
	return pending
}

// BootedVersion is the IMAGE_VERSION in the os-release at path: the version the machine runs.
func BootedVersion(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if v, ok := imageVersion(string(b)); ok {
		return v, nil
	}
	return "", fmt.Errorf("%s names no IMAGE_VERSION", path)
}

// imageVersion is the IMAGE_VERSION an os-release's text names, and whether it names one: the
// running system's, and a kernel image's before it is written. Its value may be quoted, as
// os-release(5) allows.
func imageVersion(osRelease string) (string, bool) {
	for _, line := range strings.Split(osRelease, "\n") {
		if v, ok := strings.CutPrefix(line, "IMAGE_VERSION="); ok {
			if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
				v = v[1 : len(v)-1]
			}
			return v, true
		}
	}
	return "", false
}

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/gpt"
	"github.com/Construct-Linux/os/internal/update"
)

// forgeStick is a release's stick for forge: a disk whose partition named part starts at sector
// 40, and mdir, mdel and mcopy on PATH that edit, in place of its FAT, the files under fat/ in
// the directory it answers, each logging its call there; a program named by a file fail-<name>
// there fails.
func forgeStick(t *testing.T, part string, names ...string) (stick, mtools string) {
	t.Helper()
	dir := t.TempDir()
	stick = filepath.Join(dir, "v2.raw")
	f, err := os.Create(stick)
	must(t, err)
	defer f.Close()
	const size = 1 << 20
	must(t, f.Truncate(size))
	must(t, gpt.Write(f, size, gpt.Table{Disk: "f0e0d0c0-b0a0-4090-8070-605040302010", Partitions: []gpt.Partition{
		{Type: gpt.TypeESP, UUID: "01020304-0506-4708-890a-0b0c0d0e0f10", First: 40, Last: 2000, Name: part},
	}}))
	mtools = t.TempDir()
	script := `#!/bin/sh
echo "${0##*/} $*" >> "$FAKE_MTOOLS/log"
[ -e "$FAKE_MTOOLS/fail-${0##*/}" ] && { echo "${0##*/}: refused" >&2; exit 1; }
case ${0##*/} in
mdir) cat "$FAKE_MTOOLS/list" ;;
mcopy) case $4 in ::/*) cp "$FAKE_MTOOLS/fat/${4#::/}" "$5" ;; *) cp "$4" "$FAKE_MTOOLS/fat/${5#::/}.forged" ;; esac ;;
esac
`
	bin := t.TempDir()
	for _, name := range []string{"mdir", "mdel", "mcopy"} {
		writeFile(t, filepath.Join(bin, name), []byte(script))
		must(t, os.Chmod(filepath.Join(bin, name), 0o755))
	}
	var list []string
	for _, n := range names {
		list = append(list, "::/"+n)
		writeFile(t, filepath.Join(mtools, "fat", n), bytes.Repeat([]byte{'a'}, 64))
	}
	writeFile(t, filepath.Join(mtools, "list"), []byte(strings.Join(list, "\n")+"\n"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_MTOOLS", mtools)
	return stick, mtools
}

// forge makes each forged stick a copy of the release's, edited in its construct-update
// partition's FAT where the partition starts, the kernel image found by its .efi or .EFI.
func TestForgeEditsACopyOfTheStick(t *testing.T) {
	stick, mtools := forgeStick(t, update.StickPartition, "SHA256SUMS", "SHA256SUMS.gpg", "CONSTRUCT_20261004.1.EFI")
	if err := forge([]string{"-stick", stick}); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(stick)
	must(t, err)
	for _, f := range forgeries {
		b, err := os.ReadFile(strings.TrimSuffix(stick, ".raw") + "-" + f.name + ".raw")
		if err != nil || !bytes.Equal(b, src) {
			t.Errorf("%s: not a copy of the stick: %v", f.name, err)
		}
	}
	log, err := os.ReadFile(filepath.Join(mtools, "log"))
	must(t, err)
	at := func(name string) string {
		return fmt.Sprintf("%s-%s.raw@@%d", strings.TrimSuffix(stick, ".raw"), name, 40*gpt.Sector)
	}
	for _, want := range []string{
		fmt.Sprintf("mdir -b -i %s@@%d ::/", stick, 40*gpt.Sector),
		"mdel -i " + at("unsigned") + " ::/SHA256SUMS.gpg",
		"mcopy -o -i " + at("uki") + " ::/CONSTRUCT_20261004.1.EFI ",
	} {
		if !strings.Contains(string(log), want) {
			t.Errorf("mtools never ran %q:\n%s", want, log)
		}
	}
	for _, n := range []string{"SHA256SUMS", "SHA256SUMS.gpg", "CONSTRUCT_20261004.1.EFI"} {
		if b, err := os.ReadFile(filepath.Join(mtools, "fat", n+".forged")); err != nil || bytes.Equal(b, bytes.Repeat([]byte{'a'}, 64)) {
			t.Errorf("%s was not written back changed: %v", n, err)
		}
	}
}

// A stick forge cannot read, or cannot forge, is an error that says why.
func TestForgeRefusesWhatItCannotForge(t *testing.T) {
	for _, c := range []struct {
		name, part, fail, says string
		files                  []string
	}{
		{"no partition", "root", "", `no partition "construct-update"`, []string{"CONSTRUCT.EFI"}},
		{"no listing", update.StickPartition, "mdir", "mdir: refused", []string{"CONSTRUCT.EFI"}},
		{"no kernel image", update.StickPartition, "", "has no kernel image", []string{"SHA256SUMS"}},
		{"no edit", update.StickPartition, "mdel", "unsigned: ", []string{"CONSTRUCT.EFI"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stick, mtools := forgeStick(t, c.part, c.files...)
			if c.fail != "" {
				writeFile(t, filepath.Join(mtools, "fail-"+c.fail), nil)
			}
			if err := forge([]string{"-stick", stick}); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%v, want %q", err, c.says)
			}
		})
	}
}

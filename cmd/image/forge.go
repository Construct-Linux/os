package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Construct-Linux/os/internal/gpt"
	"github.com/Construct-Linux/os/internal/harness"
	"github.com/Construct-Linux/os/internal/update"
)

// forge makes, from a release's stick, the sticks an update must refuse: its signature gone, its
// signature changed, its SHA256SUMS changed after it was signed, and its kernel image changed while
// SHA256SUMS still names the original. It edits the construct-update partition's FAT with mtools, in
// build/tools: no stick is built again.
func forge(args []string) error {
	fl := flag.NewFlagSet("forge", flag.ExitOnError)
	src := fl.String("stick", filepath.Join(harness.LifecycleDir, "v2.raw"), "the release's stick")
	_ = fl.Parse(args)

	offset, err := partitionOffset(*src, update.StickPartition)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(filepath.Dir(*src), "forge-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	names, err := mtools("mdir", "-b", "-i", fmt.Sprintf("%s@@%d", *src, offset), "::/")
	if err != nil {
		return err
	}
	efi := ""
	for _, n := range strings.Fields(names) {
		if strings.HasSuffix(n, ".efi") || strings.HasSuffix(n, ".EFI") {
			efi = strings.TrimPrefix(n, "::/")
		}
	}
	if efi == "" {
		return fmt.Errorf("%s's construct-update has no kernel image: %s", *src, names)
	}
	for _, f := range forgeries {
		dst := strings.TrimSuffix(*src, ".raw") + "-" + f.name + ".raw"
		if err := run("cp", "--sparse=always", *src, dst); err != nil {
			return err
		}
		if err := f.edit(fmt.Sprintf("%s@@%d", dst, offset), efi, work); err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		fmt.Println(dst)
	}
	return nil
}

// forgeries are the sticks forge makes and the lifecycle's refuseForged plugs in. edit forges the
// construct-update partition's FAT, img as mtools names it, whose kernel image is efi. refusal is
// what systemd-pull says when it refuses that stick, in the systemd the image ships (v263:
// src/import/pull-raw.c, pull-common.c, pull-job.c): a stick refused in other words was refused for
// something else, and leaves the check its forgery is there to try untried.
var forgeries = []struct {
	name, refusal string
	edit          func(img, efi, work string) error
}{
	// Neither SHA256SUMS.gpg nor the .asc systemd-pull tries after it is there.
	{"unsigned", "Failed to retrieve signature file", func(img, _, _ string) error {
		_, err := mtools("mdel", "-i", img, "::/SHA256SUMS.gpg")
		return err
	}},
	// gpg refuses a signature changed and SHA256SUMS changed after it was signed alike.
	{"badsig", "Signature verification failed", func(img, _, work string) error { return flipIn(img, "SHA256SUMS.gpg", work, 20) }},
	{"sums", "Signature verification failed", func(img, _, work string) error { return flipIn(img, "SHA256SUMS", work, 3) }},
	// SHA256SUMS, still signed, names the kernel image as it was.
	{"uki", "does not match expected checksum", func(img, efi, work string) error { return flipIn(img, efi, work, 1<<20) }},
}

// flipIn changes one byte, at, of the file name in the FAT image img.
func flipIn(img, name, work string, at int64) error {
	local := filepath.Join(work, filepath.Base(name))
	if _, err := mtools("mcopy", "-o", "-i", img, "::/"+name, local); err != nil {
		return err
	}
	b, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	if int64(len(b)) <= at {
		at = int64(len(b)) / 2
	}
	b[at] ^= 0x01
	if err := os.WriteFile(local, b, 0o644); err != nil {
		return err
	}
	_, err = mtools("mcopy", "-o", "-i", img, local, "::/"+name)
	return err
}

func mtools(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "MTOOLS_SKIP_CHECK=1")
	return output(cmd)
}

// partitionOffset is the byte offset of the partition named name in the disk image img.
func partitionOffset(img, name string) (int64, error) {
	f, err := os.Open(img)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	t, err := gpt.Read(f)
	if err != nil {
		return 0, err
	}
	p, err := t.Named(name)
	if err != nil {
		return 0, err
	}
	return p.Offset(), nil
}

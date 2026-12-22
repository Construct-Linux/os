package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// initrdBuild lays where the test runs what buildInitrd packs - task initrd's tar, with
// something for each of initrdTrim's globs and initrdDrop's packages, the initrd's own rootfs and
// the splash - and puts on PATH a systemd-sysusers that writes the users, and a cpio and a zstd
// that pass the names they are given through: the initrd it packs is the list of its names.
func initrdBuild(t *testing.T, extra func(tree string)) {
	t.Helper()
	src := t.TempDir()
	files := map[string]string{"usr/lib/systemd/systemd": "systemd", "etc/os-release": "ID=wolfi\n", "usr/lib/os-release": "ID=wolfi\n"}
	for _, g := range initrdTrim {
		files[strings.ReplaceAll(g, "*", "x")] = "trimmed"
	}
	var db strings.Builder
	for _, p := range initrdDrop {
		db.WriteString("P:" + p + "\nV:1-r0\nF:usr/lib\nR:drop-" + p + "\n\n")
		files["usr/lib/drop-"+p] = "dropped"
	}
	files[apkDB] = db.String()
	for p, b := range files {
		writeFile(t, filepath.Join(src, p), []byte(b))
	}
	if extra != nil {
		extra(src)
	}
	must(t, os.MkdirAll(out, 0o755))
	if b, err := exec.Command("tar", "-cf", initrdTar, "-C", src, ".").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, b)
	}
	writeFile(t, "image/initrd/rootfs/usr/lib/systemd/system/var.mount", []byte("[Mount]\n"))
	writeFile(t, filepath.Join(themeDir, "usr/share/plymouth/themes/construct/construct.script"), []byte("splash"))
	bin := t.TempDir()
	for name, script := range map[string]string{
		"systemd-sysusers": "root=${1#--root=}\necho tss:x:59:59::/:/sbin/nologin > \"$root/etc/passwd\"\n",
		"cpio":             "cat\n",
		"zstd":             "cat\n",
	} {
		writeFile(t, filepath.Join(bin, name), []byte("#!/bin/sh\n"+script))
		must(t, os.Chmod(filepath.Join(bin, name), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The initrd holds task initrd's tree less what initrdTrim and initrdDrop take out, the initrd's
// own units and the splash, the users systemd-sysusers wrote, the os-release it was given as
// its initrd-release, and systemd as its init.
func TestBuildInitrdPacksTheTrimmedTree(t *testing.T) {
	t.Chdir(t.TempDir())
	initrdBuild(t, nil)
	const release = "NAME=Construct\nVARIANT_ID=initrd\n"
	dst := filepath.Join(out, "initrd.cpio.zst")
	said, err := usbStdout(t, func() error { return buildInitrd(release, dst) })
	if err != nil {
		t.Fatal(err)
	}
	// Its size is said: the initrd is in every boot's budget.
	if !strings.HasPrefix(said, "initrd: 0 MB") {
		t.Errorf("buildInitrd said %q, not the initrd's size", said)
	}
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, n := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		names[n] = true
	}
	for _, want := range []string{"./init", "./etc/initrd-release", "./etc/os-release", "./etc/passwd", "./usr/lib/systemd/systemd",
		"./usr/lib/systemd/system/var.mount", "./usr/share/plymouth/themes/construct/construct.script"} {
		if !names[want] {
			t.Errorf("the initrd lacks %s", want)
		}
	}
	for _, gone := range []string{"./usr/share/doc", "./usr/lib/security", "./usr/lib/drop-curl", "./usr/lib/drop-quota-tools", "./usr/lib/os-release"} {
		if names[gone] {
			t.Errorf("the initrd holds %s", gone)
		}
	}
	stage := filepath.Join(out, "initrd")
	if b, err := os.ReadFile(filepath.Join(stage, "etc/os-release")); err != nil || string(b) != release {
		t.Errorf("etc/os-release: %q, %v; want %q", b, err, release)
	}
	if target, err := os.Readlink(filepath.Join(stage, "init")); err != nil || target != "usr/lib/systemd/systemd" {
		t.Errorf("init links to %q, %v", target, err)
	}
}

// An initrd whose programs link a library it does not hold is not packed.
func TestBuildInitrdRefusesWhatLinksALibraryItLacks(t *testing.T) {
	t.Chdir(t.TempDir())
	initrdBuild(t, func(tree string) { elfObject(t, tree, "usr/bin/tool", true, "", "libmissing.so.1") })
	dst := filepath.Join(out, "initrd.cpio.zst")
	if err := buildInitrd("NAME=Construct\n", dst); !refusedFor(err, "libmissing.so.1") {
		t.Errorf("buildInitrd: %v", err)
	}
	if _, err := os.Stat(dst); err == nil {
		t.Error("the initrd was packed")
	}
}

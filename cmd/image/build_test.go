package main

import (
	"archive/tar"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/Construct-Linux/os/internal/update"
)

// The transfers systemd-sysupdate runs match the files a release is written with: what the build
// names (update.Names) is what an update looks for, the root and tree by version and partition
// UUID, the kernel image by version.
func TestTransfersMatchTheReleaseNames(t *testing.T) {
	const version = "20261002.090000"
	const rootUUID, verityUUID = "0123abcd-0000-4000-8000-000000000001", "0123abcd-0000-4000-8000-000000000002"
	rootFile, verityFile, uki := update.Names(version, rootUUID, verityUUID)
	pattern := regexp.MustCompile(`(?m)^\[Source\][^\[]*MatchPattern=(\S+)`)
	want := map[string]string{
		"20-root.transfer":        rootFile,
		"10-root-verity.transfer": verityFile,
		"90-uki.transfer":         uki,
	}
	got := transfers("https://example.org/r")
	if len(got) != len(want) {
		t.Fatalf("%d transfers, want %d", len(got), len(want))
	}
	for name, file := range want {
		m := pattern.FindStringSubmatch(got[name])
		if m == nil {
			t.Fatalf("%s has no source MatchPattern", name)
		}
		uuid := rootUUID
		if strings.Contains(name, "verity") {
			uuid = verityUUID
		}
		if p := strings.NewReplacer("@v", version, "@u", uuid).Replace(m[1]); p != file {
			t.Errorf("%s looks for %s; the release has %s", name, p, file)
		}
	}
}

// Every source is url-file: only those have systemd-sysupdate check SHA256SUMS.gpg and each
// file's digest; a regular-file source is written unchecked. And the kernel image stays
// writable, or systemd-boot cannot count its tries.
func TestTransfersAreChecked(t *testing.T) {
	for _, url := range []string{"https://example.org/r", "file:///run/construct/update"} {
		for name, body := range transfers(url) {
			src := body[strings.Index(body, "[Source]"):strings.Index(body, "[Target]")]
			if !strings.Contains(src, "Type=url-file\n") || !strings.Contains(src, "Path="+url+"\n") {
				t.Errorf("%s from %s: source is not url-file from it:\n%s", name, url, src)
			}
		}
		if uki := transfers(url)["90-uki.transfer"]; !strings.Contains(uki, "Mode=0644\n") || !strings.Contains(uki, "TriesLeft=3\n") {
			t.Errorf("the kernel image transfer is not 0644 with three tries:\n%s", uki)
		}
	}
}

// A machine follows testing, where every release goes (release:publish), until a person picks
// another channel: the default component's transfers read testing's index. Every channel is also a
// component of its own, testing included: a machine's /etc/construct/channel names one, and must
// mean the same channel in every release the machine boots, those from before testing was the
// default among them.
func TestTransfersFollowTesting(t *testing.T) {
	defer func(d string) { transfersDir = d }(transfersDir)
	transfersDir = t.TempDir()
	const updates = "https://updates.example.org"
	if err := writeTransfers(updates); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"sysupdate.d":         updates + "/testing",
		"sysupdate.testing.d": updates + "/testing",
		"sysupdate.stable.d":  updates + "/stable",
	}
	dirs, _ := filepath.Glob(filepath.Join(transfersDir, "usr/lib/sysupdate*.d"))
	if len(dirs) != len(want) {
		t.Errorf("components %v, want %d", dirs, len(want))
	}
	path := regexp.MustCompile(`(?m)^\[Source\][^\[]*Path=(\S+)`)
	for dir, url := range want {
		files, _ := filepath.Glob(filepath.Join(transfersDir, "usr/lib", dir, "*.transfer"))
		if len(files) != 3 {
			t.Errorf("%s: %d transfers, want 3", dir, len(files))
		}
		for _, f := range files {
			b, _ := os.ReadFile(f)
			got := ""
			if m := path.FindSubmatch(b); m != nil {
				got = string(m[1])
			}
			if got != url {
				t.Errorf("%s/%s reads %q, want %s", dir, filepath.Base(f), got, url)
			}
		}
	}
}

// A later layer's file replaces an earlier one's; a directory keeps the first layer's header and
// comes before its files; a symlink stays a symlink.
func TestMergeLaysLaterLayersOver(t *testing.T) {
	a := tree(t, map[string]string{"etc/os-release": "base", "etc/keep": "a", "usr/bin/sh": "->busybox"})
	b := tree(t, map[string]string{"etc/os-release": "overlay", "etc/new": "b"})
	dst := filepath.Join(t.TempDir(), "root.tar")
	if err := merge([]layer{dirLayer{dir: a}, dirLayer{dir: b}}, dst); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	seen := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, dup := seen[h.Name]; dup {
			t.Errorf("%s is in the tar twice", h.Name)
		}
		if dir := filepathDir(h.Name); dir != "." && seen[dir+"/"] != "dir" {
			t.Errorf("%s comes before its directory", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			seen[h.Name] = "dir"
		case tar.TypeSymlink:
			seen[h.Name] = "->" + h.Linkname
		default:
			b, _ := io.ReadAll(tr)
			seen[h.Name] = string(b)
		}
	}
	for name, want := range map[string]string{"etc/os-release": "overlay", "etc/keep": "a", "etc/new": "b", "usr/bin/sh": "->busybox"} {
		if seen[name] != want {
			t.Errorf("%s = %q, want %q", name, seen[name], want)
		}
	}
}

func filepathDir(name string) string { return filepath.Dir(strings.TrimSuffix(name, "/")) }

// A root built with the release key carries its keyring where construct install and
// systemd-sysupdate read it, and nothing else task usb keeps beside it: the PCR key's public half
// and the Secure Boot variables, a test stick's dbx among them, are the ESP's and the kernel
// image's.
func TestTheRootCarriesTheReleaseKeyringAlone(t *testing.T) {
	t.Chdir(t.TempDir())
	emptyTar := func(p string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := tar.NewWriter(f).Close(); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	emptyTar(filepath.Join(out, "rootfs.tar"))
	emptyTar(filepath.Join(out, "firmware", "firmware.tar"))
	for _, d := range []string{filepath.Join(out, "modules"), "image/rootfs", themeDir, cliDir, transfersDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// What task usb leaves in keyDir.
	writeFile(t, filepath.Join(keyDir, "release.pgp"), []byte("the keyring"))
	writeFile(t, filepath.Join(keyDir, "pcr-public.pem"), []byte("pcr"))
	for _, v := range []string{"PK", "KEK", "db", "dbx"} {
		writeFile(t, filepath.Join(keyDir, "secureboot", v+".auth"), []byte(v))
	}
	dst := filepath.Join(t.TempDir(), "root.tar")
	if err := merge(rootLayers(false), dst); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got := map[string]string{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			got[h.Name] = string(b)
		}
	}
	want := map[string]string{update.KeyringPath: "the keyring", "usr/lib/systemd/import-pubring.pgp": "the keyring"}
	if !maps.Equal(got, want) {
		t.Errorf("the root's files from %s: %q, want %q", keyDir, got, want)
	}
}

// The build fails unless root has no password: on a read-only root nothing could remove one.
func TestRootLocked(t *testing.T) {
	for shadow, ok := range map[string]bool{
		"root:*::0:::::\nlive:!::0:::::\n":             true,
		"root:!::0:::::\n":                             false,
		"root:$y$j9T$abc$def::0:::::\n":                false,
		"bin:*::0:::::\n":                              false,
		"live:*::0:::::\nroot::::0:::::\nother:*:::\n": false,
	} {
		root := tree(t, map[string]string{"etc/shadow": shadow})
		if err := rootLocked(root); (err == nil) != ok {
			t.Errorf("shadow %q: rootLocked = %v, want ok %v", shadow, err, ok)
		}
	}
}

// The kernel's command line names the root by its hash alone, and options given for one build
// come last, with no stray space when there are none. Only a test build has a serial console, and
// tty0 stays /dev/console. The boot without the splash is the same boot, as text: Plymouth off in
// the initrd and after, each unit's status shown.
func TestCmdline(t *testing.T) {
	v := verity{rootHash: strings.Repeat("ab", 32)}
	plain := v.cmdline(false, true, "")
	if !strings.HasPrefix(plain, "roothash="+v.rootHash+" ") || strings.HasSuffix(plain, " ") {
		t.Errorf("cmdline = %q", plain)
	}
	if got := v.cmdline(false, true, "plymouth.debug"); got != plain+" plymouth.debug" {
		t.Errorf("cmdline with an option = %q", got)
	}
	if strings.Contains(plain, "ttyS0") {
		t.Errorf("a release's cmdline has a serial console: %q", plain)
	}
	if got := v.cmdline(true, true, ""); !strings.Contains(got, "console=ttyS0,115200n8 console=tty0 ") {
		t.Errorf("a test build's cmdline = %q, want ttyS0 then tty0", got)
	}
	text := v.cmdline(false, false, "")
	// PID 1 never asks the console its size, with Plymouth on it or a serial line behind it.
	for _, c := range []string{plain, v.cmdline(true, true, ""), text} {
		if !strings.Contains(c, " systemd.tty.term.console=dumb ") {
			t.Errorf("cmdline lets PID 1 query the console: %q", c)
		}
	}
	for _, want := range []string{"plymouth.enable=0", "rd.plymouth=0", "systemd.show_status=1", "roothash=" + v.rootHash, "firmware_class.path="} {
		if !strings.Contains(text, want) {
			t.Errorf("the boot without the splash lacks %s: %q", want, text)
		}
	}
	for _, gone := range []string{"quiet", " splash", "plymouth.use-simpledrm"} {
		if strings.Contains(text, gone) {
			t.Errorf("the boot without the splash has %s: %q", gone, text)
		}
	}
}

// A package's translations are missing when its -lang package exists and is not installed; a
// -lang package of something not installed, or one already installed, is not.
func TestMissingLangs(t *testing.T) {
	installed := map[string]bool{"gnome-shell": true, "gtk-4": true, "gtk-4-lang": true, "bash": true}
	available := map[string]bool{"gnome-shell-lang": true, "gtk-4-lang": true, "nautilus-lang": true}
	got := missingLangs(installed, available)
	if len(got) != 1 || got[0] != "gnome-shell-lang" {
		t.Errorf("missingLangs = %q, want [gnome-shell-lang]", got)
	}
}

// The names come from an apk database or index's P: lines alone.
func TestPackageNames(t *testing.T) {
	names := map[string]bool{}
	db := "C:Q1abc=\nP:glib\nV:2.90.0-r0\nD:so:libc.so.6\n\nP:glib-lang\nV:2.90.0-r0\n"
	if err := packageNames(strings.NewReader(db), names); err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 || !names["glib"] || !names["glib-lang"] {
		t.Errorf("names = %v", names)
	}
}

// A dropped package's files go, by the apk database's F:/R: lines; another package's stay.
func TestDropPackages(t *testing.T) {
	root := tree(t, map[string]string{
		"usr/lib/apk/db/installed": "P:curl\nV:8-r0\nF:usr/bin\nR:curl\n\nP:bash\nV:5-r0\nF:usr/bin\nR:bash\n",
		"usr/bin/curl":             "x",
		"usr/bin/bash":             "y",
	})
	if err := dropPackages(root, []string{"curl"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "usr/bin/curl")); !os.IsNotExist(err) {
		t.Errorf("curl is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "usr/bin/bash")); err != nil {
		t.Errorf("bash went too: %v", err)
	}
}

// Files with the same contents and mode become one inode; a file that differs stays its own.
func TestLinkDuplicates(t *testing.T) {
	root := tree(t, map[string]string{"a/lib.so": "same", "b/lib.so": "same", "c/other.so": "different"})
	if err := linkDuplicates(root); err != nil {
		t.Fatal(err)
	}
	ino := func(p string) uint64 {
		fi, err := os.Stat(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Sys().(*syscall.Stat_t).Ino
	}
	if ino("a/lib.so") != ino("b/lib.so") {
		t.Error("identical files were not linked")
	}
	if ino("c/other.so") == ino("a/lib.so") {
		t.Error("a different file was linked")
	}
}

// A pipeline fails when any of its programs does, not only its last; what it writes is the last's.
func TestPipeline(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "out")
	if err := pipeline("", dst, []byte("b\na\n"), []string{"sort"}, []string{"tr", "a-z", "A-Z"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "A\nB\n" {
		t.Errorf("%q", b)
	}
	if err := pipeline("", dst, nil, []string{"false"}, []string{"cat"}); err == nil {
		t.Error("a failed first program passed: only the last one's exit was counted")
	}
}

// The names are find's, in byte order: top itself, then what is under it, "./" before them for ".".
func TestTreeNames(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"kernel/x86/microcode/GenuineIntel.bin", "kernel/x86/microcode/AuthenticAMD.bin"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := treeNames(dir, "kernel")
	want := "kernel\nkernel/x86\nkernel/x86/microcode\nkernel/x86/microcode/AuthenticAMD.bin\nkernel/x86/microcode/GenuineIntel.bin\n"
	if err != nil || string(got) != want {
		t.Errorf("%q %v", got, err)
	}
	if got, _ := treeNames(dir, "."); !strings.HasPrefix(string(got), ".\n./kernel\n") {
		t.Errorf("%q", got)
	}
}

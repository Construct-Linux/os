package main

import (
	"archive/tar"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/Construct-Linux/os/internal/update"
)

// unitFile is a file in systemd's unit syntax (systemd.syntax(7)) as systemd reads it: each
// section's assignments of each key, in order. A single-valued setting is its last assignment, so
// a later line overrides an earlier one whatever the earlier says. What this reader does not take
// (a continued line, a line that is no section, comment or assignment) is an error rather than a
// guess: a check of the file must not read it otherwise than systemd does.
type unitFile map[string]map[string][]string

func readUnitFile(t *testing.T, path string) unitFile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, section := unitFile{}, ""
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		switch k, v, ok := strings.Cut(line, "="); {
		case line == "" || line[0] == '#' || line[0] == ';':
		case strings.HasSuffix(line, "\\"):
			t.Fatalf("%s:%d continues on the next line, which this reader does not take", path, i+1)
		case line[0] == '[' && line[len(line)-1] == ']':
			section = line[1 : len(line)-1]
			if f[section] == nil {
				f[section] = map[string][]string{}
			}
		case ok && section != "":
			k = strings.TrimSpace(k)
			f[section][k] = append(f[section][k], strings.TrimSpace(v))
		default:
			t.Fatalf("%s:%d: %q is no section, comment or assignment", path, i+1, line)
		}
	}
	return f
}

// setting is the value of a single-valued setting: its last assignment, "" without one.
func (f unitFile) setting(section, key string) string {
	if vs := f[section][key]; len(vs) > 0 {
		return vs[len(vs)-1]
	}
	return ""
}

// writtenTransfers are the files writeTransfers lays into the root from updates, each read as
// systemd-sysupdate reads it, by its path under the root.
func writtenTransfers(t *testing.T, updates string) map[string]unitFile {
	t.Helper()
	defer func(d string) { transfersDir = d }(transfersDir)
	transfersDir = t.TempDir()
	if err := writeTransfers(updates); err != nil {
		t.Fatal(err)
	}
	files := map[string]unitFile{}
	err := filepath.WalkDir(transfersDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(transfersDir, p)
		files[rel] = readUnitFile(t, p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// The transfers systemd-sysupdate runs match the files a release is written with: what the build
// names (update.Names) is what an update looks for, the root and tree by version and partition
// UUID, the kernel image by version.
func TestTransfersMatchTheReleaseNames(t *testing.T) {
	const version = "20261002.090000"
	const rootUUID, verityUUID = "0123abcd-0000-4000-8000-000000000001", "0123abcd-0000-4000-8000-000000000002"
	rootFile, verityFile, uki := update.Names(version, rootUUID, verityUUID)
	want := map[string]string{
		"20-root.transfer":        rootFile,
		"10-root-verity.transfer": verityFile,
		"90-uki.transfer":         uki,
	}
	got := writtenTransfers(t, "https://example.org/r")
	for path, f := range got {
		file, ok := want[filepath.Base(path)]
		if !ok {
			t.Errorf("%s: a transfer of no release file", path)
			continue
		}
		patterns := f["Source"]["MatchPattern"]
		if len(patterns) != 1 {
			t.Errorf("%s: source patterns %q, want one", path, patterns)
			continue
		}
		uuid := rootUUID
		if strings.Contains(path, "verity") {
			uuid = verityUUID
		}
		if p := strings.NewReplacer("@v", version, "@u", uuid).Replace(patterns[0]); p != file {
			t.Errorf("%s looks for %s; the release has %s", path, p, file)
		}
	}
}

// Every source an update reads is checked: each transfer writeTransfers lays into the root, every
// component's and the stick's, is a url-file source with Verify on, as systemd-sysupdate reads it.
// Only url-file has systemd-pull check SHA256SUMS.gpg against the root's key and each file against
// SHA256SUMS; a regular-file source is written unchecked, and Verify=no checks no signature.
// Verify defaults to yes (sysupdate.d(5)). And the kernel image stays writable with three tries,
// or systemd-boot cannot count them.
func TestTransfersAreChecked(t *testing.T) {
	got := writtenTransfers(t, "https://updates.example.org")
	if len(got) == 0 {
		t.Fatal("no transfers")
	}
	for path, f := range got {
		if typ := f.setting("Source", "Type"); typ != "url-file" {
			t.Errorf("%s: the source is %q, not url-file", path, typ)
		}
		if v := f.setting("Transfer", "Verify"); v != "" && !slices.Contains([]string{"1", "yes", "y", "true", "t", "on"}, v) {
			t.Errorf("%s: Verify=%s", path, v)
		}
		if filepath.Base(path) == "90-uki.transfer" && (f.setting("Target", "Mode") != "0644" || f.setting("Target", "TriesLeft") != "3") {
			t.Errorf("%s: the kernel image is not written 0644 with three tries: %v", path, f["Target"])
		}
	}
}

// A machine follows testing, where every release goes (release:publish), until a person picks
// another channel: the default component's transfers read testing's index. Every channel is also a
// component of its own, testing included: a machine's /etc/construct/channel names one, and must
// mean the same channel in every release the machine boots, those from before testing was the
// default among them. A stick's read the stick's construct-update partition.
func TestTransfersFollowTesting(t *testing.T) {
	const updates = "https://updates.example.org"
	want := map[string]string{
		"usr/lib/sysupdate.d":               updates + "/testing",
		"usr/lib/sysupdate.testing.d":       updates + "/testing",
		"usr/lib/sysupdate.stable.d":        updates + "/stable",
		"usr/lib/construct/sysupdate-stick": "file:///run/construct/update",
	}
	per := map[string]int{}
	for path, f := range writtenTransfers(t, updates) {
		dir := filepath.Dir(path)
		url, ok := want[dir]
		if !ok {
			t.Errorf("%s: in no component and not the stick's", path)
			continue
		}
		per[dir]++
		if got := f.setting("Source", "Path"); got != url {
			t.Errorf("%s reads %q, want %s", path, got, url)
		}
	}
	for dir := range want {
		if per[dir] != 3 {
			t.Errorf("%s: %d transfers, want 3", dir, per[dir])
		}
	}
}

// The daily update follows the channel GNOME Software's does: construct-update.service's
// systemd-sysupdate reads the default component, systemd-sysupdated's host target, which construct
// channel --link makes the followed channel's before the first of them runs, as it does before
// systemd-sysupdated starts, and construct channel --check holds the channel's index to its place
// and its day. A channel the unit picked itself - from an EnvironmentFile, which
// systemd reads otherwise than construct channel does - could be another one.
func TestTheDailyUpdateFollowsTheHostTargetsChannel(t *testing.T) {
	const unit = "../../image/rootfs/usr/lib/systemd/system/construct-update.service"
	f := readUnitFile(t, unit)
	if env := f["Service"]["EnvironmentFile"]; len(env) > 0 {
		t.Errorf("%s reads %q", unit, env)
	}
	linked, checked := false, false
	for _, key := range []string{"ExecStartPre", "ExecStart"} {
		for _, line := range f["Service"][key] {
			cmd := strings.Fields(strings.TrimLeft(line, "-@:+!|"))
			switch filepath.Base(cmd[0]) {
			case "construct":
				linked = linked || slices.Equal(cmd[1:], []string{"channel", "--link"})
				checked = checked || linked && slices.Equal(cmd[1:], []string{"channel", "--check"})
			case "systemd-sysupdate":
				if !linked || !checked {
					t.Errorf("%s=%s runs before construct channel --link and --check", key, line)
				}
				for _, arg := range cmd[1:] {
					if strings.Contains(arg, "$") || slices.ContainsFunc([]string{"-C", "--component", "--definitions", "--root", "--image"}, func(o string) bool {
						return arg == o || strings.HasPrefix(arg, o+"=")
					}) {
						t.Errorf("%s=%s: %s picks transfers other than the default component's", key, line, arg)
					}
				}
			default:
				t.Errorf("%s=%s: a program of which this test cannot say which channel it follows", key, line)
			}
		}
	}
}

// Every transfer is a url-file source over https, and CONSTRUCT_UPDATE_URL, the one thing a build
// is given of them, is refused when it is not one https URL: plain http, or a newline, after which
// systemd-sysupdate reads the rest as settings of the source's own (a Type=regular-file, which it
// takes unchecked, among them).
func TestTransfersRefuseAnUpdateURLThatIsNotOneHTTPSURL(t *testing.T) {
	defer func(d string) { transfersDir = d }(transfersDir)
	transfersDir = t.TempDir()
	for name, url := range map[string]string{
		"plain http":    "http://updates.example.org",
		"a newline":     "https://updates.example.org\nType=regular-file\nPath=/var/tmp\n#",
		"a return":      "https://updates.example.org\rType=regular-file",
		"a space":       "https://updates.example.org/a b",
		"a query":       "https://updates.example.org/?channel=",
		"a fragment":    "https://updates.example.org/#",
		"a user":        "https://u:p@updates.example.org",
		"no host":       "https:///updates",
		"another URL's": "https://updates.example.org https://mirror.example.org",
	} {
		if err := writeTransfers(url); err == nil {
			t.Errorf("%s: writeTransfers took %q", name, url)
		}
	}
}

// The transfers are this build's alone: a component or a transfer an earlier build wrote and this
// one does not - a channel since dropped, a stick's definitions since moved - is not laid into the
// root, where construct channel would offer it and systemd-sysupdate run it.
func TestTransfersAreThisBuilds(t *testing.T) {
	defer func(d string) { transfersDir = d }(transfersDir)
	transfersDir = t.TempDir()
	stale := []string{"usr/lib/sysupdate.beta.d/20-root.transfer", "usr/lib/sysupdate.stick.d/20-root.transfer", "usr/lib/sysupdate.d/30-old.transfer"}
	for _, f := range stale {
		p := filepath.Join(transfersDir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("[Source]\nType=regular-file\nPath=/\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeTransfers(noUpdates); err != nil {
		t.Fatal(err)
	}
	for _, f := range stale {
		if _, err := os.Lstat(filepath.Join(transfersDir, f)); err == nil {
			t.Errorf("%s, which this build does not write, is laid into the root", f)
		}
	}
}

// The root's transfers are writeTransfers' alone, which the tests above hold to url-file sources:
// no other layer the repository lays into a root - image/rootfs, the test disk's, the broken
// release's - has a file where systemd-sysupdate reads a component's transfers (sysupdate.d(5): in
// /etc, /run, /usr/local/lib and /usr/lib) or construct-update@ the stick's. One there is read as
// it is, a regular-file source written unchecked.
func TestOnlyWriteTransfersLaysTransfers(t *testing.T) {
	dirs := map[string]bool{}
	for p := range writtenTransfers(t, noUpdates) {
		dirs[filepath.Dir(p)] = true
	}
	component := regexp.MustCompile(`^(etc|run|usr/local/lib|usr/lib)/sysupdate(\.[^/]+)?\.d$`)
	for _, layer := range []string{"image/rootfs", "image/test/rootfs", "image/test/broken"} {
		top := filepath.Join("../..", layer)
		err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(top, p)
			if at := filepath.Dir(rel); dirs[at] || component.MatchString(at) {
				t.Errorf("%s lays %s, a transfer writeTransfers did not write", layer, rel)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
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
// systemd-sysupdate read it, in place of the one Wolfi's systemd ships (Fedora's, Ubuntu's and
// openSUSE's keys), and nothing else task usb keeps beside it: the PCR key's public half and the
// Secure Boot variables, a test stick's dbx among them, are the ESP's and the kernel image's. A
// root built without one - the ext4 test disk, never offered an update - carries no keyring at
// all, and so trusts no distribution's key either.
func TestTheRootCarriesTheReleaseKeyringAlone(t *testing.T) {
	for _, withKey := range []bool{true, false} {
		t.Chdir(t.TempDir())
		rootTar := func(p string, files map[string]string) {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			f, err := os.Create(p)
			if err != nil {
				t.Fatal(err)
			}
			tw := tar.NewWriter(f)
			for name, body := range files {
				if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write([]byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			f.Close()
		}
		rootTar(filepath.Join(out, "rootfs.tar"), map[string]string{"usr/lib/systemd/import-pubring.pgp": "wolfi's keyring"})
		rootTar(filepath.Join(out, "firmware", "firmware.tar"), nil)
		for _, d := range []string{filepath.Join(out, "modules"), "image/rootfs", themeDir, cliDir, transfersDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		want := map[string]string{}
		if withKey {
			// What task usb leaves in keyDir.
			writeFile(t, filepath.Join(keyDir, "release.pgp"), []byte("the keyring"))
			writeFile(t, filepath.Join(keyDir, "pcr-public.pem"), []byte("pcr"))
			for _, v := range []string{"PK", "KEK", "db", "dbx"} {
				writeFile(t, filepath.Join(keyDir, "secureboot", v+".auth"), []byte(v))
			}
			want = map[string]string{update.KeyringPath: "the keyring", "usr/lib/systemd/import-pubring.pgp": "the keyring"}
		}
		dst := filepath.Join(t.TempDir(), "root.tar")
		if err := merge(rootLayers(false), dst); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(dst)
		if err != nil {
			t.Fatal(err)
		}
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
		f.Close()
		if !maps.Equal(got, want) {
			t.Errorf("with the release key %v, the root's files: %q, want %q", withKey, got, want)
		}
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

// A trim that matches nothing in the initrd, or a package to drop that it does not install, is
// a stale entry: it fails the build, as setuid.go's lists do, instead of piling up.
func TestStaleInitrdEntriesFail(t *testing.T) {
	stage := tree(t, map[string]string{
		"usr/lib/apk/db/installed": "P:curl\nV:8-r0\nF:usr/bin\nR:curl\n",
		"usr/bin/curl":             "x",
		"usr/share/doc/a":          "a",
	})
	if err := removeGlobs(stage, []string{"usr/share/doc", "usr/share/man"}); err == nil || !strings.Contains(err.Error(), "usr/share/man") {
		t.Errorf("a trim that matches nothing: %v", err)
	}
	if err := dropPackages(stage, []string{"curl", "libssl3"}); err == nil || !strings.Contains(err.Error(), "libssl3") {
		t.Errorf("a package the initrd does not install: %v", err)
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

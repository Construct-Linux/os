package main

import (
	"bytes"
	"cmp"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/sign"
	"github.com/Construct-Linux/os/internal/testns"
	"github.com/Construct-Linux/os/internal/update"
)

// A pipeline whose later program cannot start fails, and only once the programs it started have
// ended: none is left writing after it returns.
func TestPipelineWaitsWhenAProgramCannotStart(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ended")
	err := pipeline(dir, filepath.Join(dir, "out"), nil,
		[]string{"sh", "-c", "sleep 0.2; touch " + marker},
		[]string{filepath.Join(dir, "no-such-program")})
	if err == nil || !strings.Contains(err.Error(), "no-such-program") {
		t.Errorf("pipeline = %v, want no-such-program's error", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("pipeline returned before the program it started ended: %v", err)
	}
}

// A command that fails says why on stderr, and its error carries it: an exit status alone does
// not. What it printed on stdout is the answer, and stderr stays out of it.
func TestOutputSaysWhy(t *testing.T) {
	got, err := output(exec.Command("sh", "-c", "echo answer; echo noise >&2"))
	if err != nil || got != "answer" {
		t.Errorf("output = %q, %v; want answer", got, err)
	}
	if _, err := output(exec.Command("sh", "-c", "echo no such remote >&2; exit 128")); err == nil || !strings.Contains(err.Error(), "no such remote") {
		t.Errorf("a failure's error = %v, want what it said", err)
	}
}

// /home, /opt, /srv, /mnt and /root link into /var, as image/rootfs's construct.conf says: bake
// lays its L lines over the empty directories the packages made, and each link's directory is one
// a tmpfiles.d line of the image makes at every boot. A directory a package put files in is
// refused, as the link would hide them.
func TestTheRootLinksIntoVar(t *testing.T) {
	if _, err := exec.LookPath("systemd-tmpfiles"); err != nil {
		t.Skip("no systemd-tmpfiles here")
	}
	conf, err := os.ReadFile("../../image/rootfs/usr/lib/tmpfiles.d/" + varTmpfiles)
	if err != nil {
		t.Fatal(err)
	}
	root := tree(t, map[string]string{"usr/lib/tmpfiles.d/" + varTmpfiles: string(conf)})
	for _, d := range []string{"home", "root", "mnt", "srv"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := varLinks(root); err != nil {
		t.Fatal(err)
	}
	made, err := tmpfilesPaths("../../image/rootfs/usr/lib/tmpfiles.d")
	if err != nil {
		t.Fatal(err)
	}
	etc, err := tmpfilesPaths("../../image/rootfs/etc/tmpfiles.d")
	if err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"home": "var/home", "opt": "var/opt", "srv": "var/srv", "mnt": "var/mnt", "root": "var/roothome",
	} {
		if got, err := os.Readlink(filepath.Join(root, link)); err != nil || got != target {
			t.Errorf("/%s links to %q (%v), want %s", link, got, err, target)
		}
		if !made["/"+target] && !etc["/"+target] {
			t.Errorf("no tmpfiles.d line of the image makes /%s, which /%s links to", target, link)
		}
	}

	full := tree(t, map[string]string{"usr/lib/tmpfiles.d/" + varTmpfiles: string(conf), "opt/vendor/tool": "x"})
	if err := varLinks(full); err == nil || !strings.Contains(err.Error(), "/opt holds what the packages put there") {
		t.Errorf("a package's /opt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(full, "opt/vendor/tool")); err != nil {
		t.Errorf("the package's file in /opt: %v", err)
	}
}

// usb refuses before it builds anything what would make a build its signing steps should not
// take: the lifecycle's broken layer, a GDM that fails, outside a test build (-test), which a
// release's key never signs; and a release (-version) that checks for updates nowhere, with
// CONSTRUCT_UPDATE_URL unset, which its machines would never update from.
func TestUSBRefusesABuildNoReleaseIs(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		why  string
	}{
		"broken, not a test build":   {[]string{"-broken"}, "with -test"},
		"a release updating nowhere": {[]string{"-version", "20261004.1"}, "CONSTRUCT_UPDATE_URL"},
		"a version no release has":   {[]string{"-version", "2026-10-04"}, "usb: -version: "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("CONSTRUCT_UPDATE_URL", "")
			if err := usb(c.args); !refusedFor(err, c.why) {
				t.Errorf("not refused for %s: %v", c.why, err)
			}
			if got := filesUnder(t, "."); len(got) > 0 {
				t.Errorf("wrote %q", got)
			}
		})
	}
}

// usbStdout is what run printed on standard output, and its error.
func usbStdout(t *testing.T, run func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stdout
	os.Stdout = w
	said := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		said <- b
	}()
	err = run()
	os.Stdout = was
	must(t, w.Close())
	b := <-said
	must(t, r.Close())
	return string(b), err
}

// usb leaves for the host what it baked: each EFI program of the root, for sign-efi to sign, and
// the build's record, which every signing step holds a build to - its version, whether it carries
// the test layer, is a release's, and the options -append put on its command line. A root that
// was not baked leaves nothing.
func TestUSBLeavesTheEFIProgramsAndTheBuildForTheHost(t *testing.T) {
	defer func(f func(string, string, []layer, string, string) (string, error)) { bakeRoot = f }(bakeRoot)
	type baked struct{ version, updates string }
	var asked baked
	bakeRoot = func(_, root string, _ []layer, version, updates string) (string, error) {
		asked = baked{version, updates}
		for _, p := range efiPrograms {
			writeFile(t, filepath.Join(root, p), []byte("the root's "+p))
		}
		return cmp.Or(version, "20261004.150701"), nil
	}
	stage := filepath.Join(out, "usb")
	for name, c := range map[string]struct {
		args  []string
		url   string
		baked baked
		want  built
	}{
		"a test build": {[]string{"-test", "-append", "plymouth.debug", "-append", "rd.systemd.debug_shell"}, "",
			baked{"", noUpdates}, built{Version: "20261004.150701", Test: true, Append: "plymouth.debug rd.systemd.debug_shell"}},
		"a release": {[]string{"-version", "20261004.1"}, "https://updates.example",
			baked{"20261004.1", "https://updates.example"}, built{Version: "20261004.1", Release: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("CONSTRUCT_UPDATE_URL", c.url)
			said, err := usbStdout(t, func() error { return usb(c.args) })
			if err != nil {
				t.Fatal(err)
			}
			if asked != c.baked {
				t.Errorf("baked %+v, want %+v", asked, c.baked)
			}
			for _, p := range efiPrograms {
				if b, err := os.ReadFile(filepath.Join(stage, unsignedEFI, p)); err != nil || string(b) != "the root's "+p {
					t.Errorf("%s left for the host: %q, %v", p, b, err)
				}
			}
			if b, err := readBuilt(stage); err != nil || b != c.want {
				t.Errorf("the build's record: %+v, %v; want %+v", b, err, c.want)
			}
			if !strings.Contains(said, c.want.Version+" baked") {
				t.Errorf("usb said %q, not what it baked", said)
			}
		})
	}
	t.Chdir(t.TempDir())
	bakeRoot = func(string, string, []layer, string, string) (string, error) { return "", errors.New("no root") }
	if err := usb(nil); !refusedFor(err, "no root") {
		t.Errorf("a root not baked: %v", err)
	}
	if got := filesUnder(t, "."); len(got) > 0 {
		t.Errorf("wrote %q", got)
	}
}

// bake lays construct.conf's L lines over the empty directories the packages made, a line of two
// fields among them, and takes nothing out for its other lines: what a d line names stays.
func TestVarLinksTakesOutWhatTheLinksReplaceAlone(t *testing.T) {
	root := tree(t, map[string]string{
		"usr/lib/tmpfiles.d/" + varTmpfiles: "L /srv\nd /var/lib/gdm 0711 gdm gdm -\n",
		"var/lib/gdm/state":                 "kept",
	})
	must(t, os.Mkdir(filepath.Join(root, "srv"), 0o755))
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "systemd-tmpfiles"), []byte("#!/bin/sh\n"))
	must(t, os.Chmod(filepath.Join(bin, "systemd-tmpfiles"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := varLinks(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "srv")); !os.IsNotExist(err) {
		t.Errorf("/srv, which a link replaces, is still there: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "var/lib/gdm/state")); err != nil || string(b) != "kept" {
		t.Errorf("/var/lib/gdm/state: %q, %v", b, err)
	}
}

// sign-efi signs each EFI program usb left in the stage under db's certificate, beside it, for
// usb-seal to put in the root; one usb did not leave is an error.
func TestSignEFISignsWhatUSBLeft(t *testing.T) {
	db := newRSA(t)
	cert, err := sign.SecureBootCertificate("Construct db", db)
	if err != nil {
		t.Fatal(err)
	}
	inOutput(t, built{Version: "20261004.150701", Test: true})
	stage := filepath.Join(out, "usb")
	certFile := filepath.Join(t.TempDir(), dbCert)
	writeFile(t, certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	args := []string{"-key", keyFile(t, db), "-cert", certFile}
	if err := signEFI(args); !refusedFor(err, "(image usb)") {
		t.Errorf("no EFI program left: %v", err)
	}
	for _, p := range efiPrograms {
		writeFile(t, filepath.Join(stage, unsignedEFI, p), helloEFI(t))
	}
	if err := signEFI(args); err != nil {
		t.Fatal(err)
	}
	for _, p := range efiPrograms {
		raw, err := os.ReadFile(filepath.Join(stage, unsignedEFI, p+".signed"))
		if err != nil {
			t.Fatal(err)
		}
		if err := sign.VerifyEFI(raw, cert); err != nil {
			t.Errorf("%s is not signed under db's certificate: %v", p, err)
		}
	}
}

// usb-seal takes the PCR key's public half and the Secure Boot key set together, and seals
// nothing with one of them alone.
func TestUSBSealNeedsThePCRKeyAndTheKeySet(t *testing.T) {
	inOutput(t, built{Version: "20261004.1", Release: true})
	was := filesUnder(t, out)
	for _, args := range [][]string{{"-pcr-public", "pcr-public.pem"}, {"-secureboot", "secureboot"}} {
		if err := usbSeal(args); !refusedFor(err, "-pcr-public and -secureboot are required") {
			t.Errorf("%q: %v", args, err)
		}
	}
	if got := filesUnder(t, out); !slices.Equal(got, was) {
		t.Errorf("wrote %q", got)
	}
}

// sealTools puts on PATH, before what is there, an mkfs.erofs that writes an image of
// FAKE_EROFS_SIZE bytes (8192 unset), a veritysetup that answers rootHash unless
// FAKE_VERITY_SAYS_NONE is set, and a ukify that writes each --output and gives a policy's
// digests on stdout when asked for them. Each logs its arguments, one line a run, to the file it
// answers.
func sealTools(t *testing.T, rootHash string) (calls string) {
	t.Helper()
	bin := t.TempDir()
	calls = filepath.Join(bin, "calls")
	for name, script := range map[string]string{
		"mkfs.erofs": `head -c "${FAKE_EROFS_SIZE:-8192}" /dev/zero > "$4"`,
		"veritysetup": `[ -n "${FAKE_VERITY_SAYS_NONE:-}" ] && { echo "VERITY header information for $3"; exit 0; }
printf 'VERITY header information for %s\nRoot hash:      ` + rootHash + `\n' "$3"`,
		"ukify": `case " $* " in *" --policy-digest "*) echo '{"sha256":[{"pcrs":[11],"pkfp":"ab","pol":"01"}]}' ;; esac
while [ $# -gt 0 ]; do [ "$1" = --output ] && echo "$2" > "$2"; shift; done`,
	} {
		writeFile(t, filepath.Join(bin, name), []byte("#!/bin/sh\necho "+name+" \"$@\" >> "+calls+"\n"+script+"\n"))
		must(t, os.Chmod(filepath.Join(bin, name), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// The root is sealed as an EROFS image whose every file has the release's time, and a dm-verity
// tree of a block a 4 KiB block of it, salted with its own digest; the root hash is the one
// veritysetup gave, and names the slot's partitions. An image that is not whole blocks, or a
// veritysetup that gives no root hash, seals nothing.
func TestVerifiedRootSealsTheRootByItsHash(t *testing.T) {
	dir := t.TempDir()
	img, treeFile := filepath.Join(dir, "root.img"), filepath.Join(dir, "root.verity")
	calls := sealTools(t, testRootHash)
	v, err := verifiedRoot(t.TempDir(), img, treeFile, "20261004.1")
	if err != nil {
		t.Fatal(err)
	}
	if want := verityOf(testRootHash, img, treeFile); v != want {
		t.Errorf("verifiedRoot = %+v, want %+v", v, want)
	}
	salt, err := update.FileSum(img)
	must(t, err)
	b, err := os.ReadFile(calls)
	must(t, err)
	for _, want := range []string{"-T1791072001 ", "--data-blocks=2 ", "--data-block-size=4096 ", "--salt=" + salt + "\n"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("sealed without %q:\n%s", want, b)
		}
	}
	if _, err := os.Stat(treeFile); err != nil {
		t.Errorf("no tree: %v", err)
	}
	for env, why := range map[string]string{"FAKE_EROFS_SIZE": "not whole 4096-byte blocks", "FAKE_VERITY_SAYS_NONE": "no root hash"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "5000")
			if _, err := verifiedRoot(t.TempDir(), img, treeFile, "20261004.1"); !refusedFor(err, why) {
				t.Errorf("not refused for %s: %v", why, err)
			}
		})
	}
}

// usb-seal puts the signed EFI programs in the root, seals it, and lays the ESP - systemd-boot,
// signed, where firmware boots it, and the key set's variables to enroll - and the kernel image
// whose command line names the sealed root by its hash, with its PCR policy's digests and the PCR
// key's public half for the host to sign; the build's record takes the root hash.
func TestUSBSealSealsTheRootAndLaysTheESP(t *testing.T) {
	path := os.Getenv("PATH")
	pk, kek, db := keyFile(t, newRSA(t)), keyFile(t, newRSA(t)), keyFile(t, newRSA(t))
	set := keySetDir(t, pk, kek, db, nil)
	stageBaked(t, set, db)
	t.Setenv("PATH", path)
	initrdBuild(t, nil)
	calls := sealTools(t, testRootHash)
	stage := filepath.Join(out, "usb")
	root := filepath.Join(stage, "root")
	writeFile(t, filepath.Join(root, "usr/lib/os-release"), []byte("NAME=Construct\n"))
	writeFile(t, filepath.Join(out, "kernel", "release"), []byte("7.2.10\n"))
	ucode := t.TempDir()
	writeFile(t, filepath.Join(ucode, "intel-ucode", "06-8c-01"), []byte("intel"))
	writeFile(t, filepath.Join(ucode, "amd-ucode", "microcode_amd_fam19h.bin"), []byte("amd"))
	must(t, os.MkdirAll(filepath.Join(out, "firmware"), 0o755))
	if b, err := exec.Command("tar", "-cf", filepath.Join(out, "firmware", "firmware.tar"), "-C", ucode, "./intel-ucode", "./amd-ucode").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, b)
	}
	// microcode's tar takes GNU's --wildcards, which a host's BusyBox tar does not: the firmware
	// here holds the microcode alone, all of which it extracts.
	tar, err := exec.LookPath("tar")
	must(t, err)
	writeFile(t, filepath.Join(filepath.Dir(calls), "tar"), []byte("#!/bin/sh\ncase \" $* \" in *\" --wildcards \"*) exec "+tar+" -xf \"$2\" -C \"$4\" ;; esac\nexec "+tar+" \"$@\"\n"))
	must(t, os.Chmod(filepath.Join(filepath.Dir(calls), "tar"), 0o755))
	pcrPub := publicPEM(t, newRSA(t))
	writeFile(t, "pcr-public.pem", pcrPub)
	said, err := usbStdout(t, func() error { return usbSeal([]string{"-pcr-public", "pcr-public.pem", "-secureboot", set}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said, "root hash "+testRootHash+": sign its PCR policy") {
		t.Errorf("usb-seal said %q, not the root hash it sealed", said)
	}
	if b, err := readBuilt(stage); err != nil || b.RootHash != testRootHash {
		t.Errorf("the build's record: %+v, %v; want root hash %s", b, err, testRootHash)
	}
	files := dirContents(t, set)
	signedBoot, err := os.ReadFile(filepath.Join(stage, unsignedEFI, efiPrograms[0]+".signed"))
	must(t, err)
	for p, want := range map[string][]byte{
		filepath.Join(root, efiPrograms[0]+".signed"):               signedBoot,
		filepath.Join(stage, "esp/EFI/BOOT/BOOTX64.EFI"):            signedBoot,
		filepath.Join(stage, "esp/EFI/systemd/systemd-bootx64.efi"): signedBoot,
		filepath.Join(stage, pcrPublic):                             pcrPub,
		filepath.Join(stage, dbCert):                                files[dbCert],
		filepath.Join(stage, pcrDigests):                            []byte(`{"sha256":[{"pcrs":[11],"pkfp":"ab","pol":"01"}]}` + "\n"),
	} {
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %v, not what it should hold", p, err)
		}
	}
	for _, name := range sign.SecureBootVariables() {
		if got, err := os.ReadFile(filepath.Join(stage, "esp/loader/keys/auto", name)); err != nil || !bytes.Equal(got, files[name]) {
			t.Errorf("%s to enroll: %v, not the key set's", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(stage, unsignedUKI)); err != nil {
		t.Errorf("no kernel image: %v", err)
	}
	b, err := os.ReadFile(calls)
	must(t, err)
	if !strings.Contains(string(b), "roothash="+testRootHash+" ") {
		t.Errorf("no kernel image names the root by its hash:\n%s", b)
	}
}

// bake writes into the root what a boot would write into a writable one, with the image's own
// programs (here, scripts that log what they were asked): the links into /var, the triggers'
// caches in the image, the users, the factory files and the hardware database, the units the
// presets enable; the rights the image does not need taken away; the account files an install
// starts from; and os-release, fstab and the mount points a read-only root cannot make.
func TestBakeWritesWhatABootWouldWrite(t *testing.T) {
	if !testns.As(t, 0, 0) {
		return
	}
	root := privilegedRoot(t)
	accounts := map[string]string{"passwd": "root:x:0:0::/root:/bin/sh\n", "group": "root:x:0:\n", "shadow": "root:*:20000::::::\n", "gshadow": "root:::\n"}
	for f, b := range accounts {
		writeFile(t, filepath.Join(root, "etc", f), []byte(b))
	}
	writeFile(t, filepath.Join(root, "etc/os-release"), []byte("ID=wolfi\n"))
	writeFile(t, filepath.Join(root, "usr/lib/tmpfiles.d", varTmpfiles), []byte("L /srv - - - - var/srv\n"))
	writeFile(t, filepath.Join(root, "usr/share/fonts/adwaita/AdwaitaSans.ttf"), []byte("font"))
	must(t, os.MkdirAll(filepath.Join(root, "var/lib/gdm"), 0o711))
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	for _, name := range []string{"mount", "umount", "chroot", "systemd-tmpfiles", "systemd-sysusers", "systemd-hwdb", "systemctl"} {
		writeFile(t, filepath.Join(bin, name), []byte("#!/bin/sh\necho "+name+" \"$@\" >> "+calls+"\n"))
		must(t, os.Chmod(filepath.Join(bin, name), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := bake(root, "20261004.1"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	must(t, err)
	ran := string(b)
	at := 0
	for _, want := range []string{
		"systemd-tmpfiles --root=" + root + " --create --exclude-prefix=/var " + varTmpfiles,
		"chroot " + root + " /bin/sh -c glib-compile-schemas", "chroot " + root + " /bin/sh -c mandb",
		"systemd-sysusers --root=" + root, "systemd-tmpfiles --root=" + root + " --create --boot",
		"systemd-hwdb update --root=" + root, "systemctl --root=" + root + " preset-all",
		"systemctl --root=" + root + " --global preset-all", "systemctl --root=" + root + " set-default graphical.target",
		"chroot " + root + " /bin/sh -c chgrp lp",
	} {
		i := strings.Index(ran[at:], want)
		if i < 0 {
			t.Fatalf("bake did not run %q after what came before it:\n%s", want, ran)
		}
		at += i + len(want)
	}
	for path := range unprivileged {
		if m := mode(t, root, path); m&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
			t.Errorf("%s is still %v", path, m)
		}
	}
	for f, want := range accounts {
		if got, err := os.ReadFile(filepath.Join(root, "usr/share/factory/etc", f)); err != nil || string(got) != want {
			t.Errorf("the factory's %s: %q, %v", f, got, err)
		}
	}
	if target, err := os.Readlink(filepath.Join(root, "etc/os-release")); err != nil || target != "../usr/lib/os-release" {
		t.Errorf("etc/os-release links to %q, %v", target, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "usr/lib/os-release")); err != nil || !strings.Contains(string(b), "\nVERSION_ID=20261004.1\n") {
		t.Errorf("os-release: %q, %v", b, err)
	}
	for f, want := range map[string]string{"etc/machine-id": "", "etc/.updated": ""} {
		if b, err := os.ReadFile(filepath.Join(root, f)); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", f, b, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "usr/lib/tmpfiles.d/00-var-skeleton.conf")); err != nil || !strings.Contains(string(b), "d /var/lib/gdm 0711 0 0 -\n") {
		t.Errorf("the /var skeleton: %q, %v", b, err)
	}
	built, err := builtAt("20261004.1")
	must(t, err)
	if fi, err := os.Stat(filepath.Join(root, "usr/share/fonts/adwaita")); err != nil || !fi.ModTime().Equal(built) {
		t.Errorf("the fonts' directory's time: %v, want the release's %v", err, built)
	}
	for _, d := range []string{"var", "boot", "efi"} {
		if fi, err := os.Stat(filepath.Join(root, d)); err != nil || !fi.IsDir() {
			t.Errorf("/%s: %v", d, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(root, "tmp")); err != nil {
		t.Error(err)
	} else if m := fi.Mode(); m&(os.ModeSticky|0o777) != os.ModeSticky|0o777 {
		t.Errorf("/tmp is %v, want sticky and 0777", m)
	}
}

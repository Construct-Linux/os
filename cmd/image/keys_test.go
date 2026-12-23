package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/foxboron/go-uefi/authenticode"

	"github.com/Construct-Linux/os/internal/sign"
	"github.com/Construct-Linux/os/internal/update"
)

// A test build is signed with files alone: a release's key (KMS) is refused for it, and taken for
// a release.
func TestBuildToSign(t *testing.T) {
	for _, c := range []struct {
		b      built
		ref    string
		refuse bool
	}{
		{built{Version: "20261004.1", Test: true}, "kms:alias/construct-release", true},
		{built{Version: "20261004.1", Test: true}, ".cache/test-keys/pcr.pem", false},
		{built{Version: "20261004.1", Release: true}, "kms:alias/construct-pcr", false},
		{built{Version: "20261004.150701"}, "kms:alias/construct-release", true},
	} {
		inOutput(t, c.b)
		trustingRoot(t)
		if _, err := buildToSign(c.ref, ""); (err != nil) != c.refuse {
			t.Errorf("%+v with %s: %v", c.b, c.ref, err)
		}
	}
}

// trustingRoot lays the baked root's keyrings as task usb does, keys/release.pgp's.
func trustingRoot(t *testing.T) {
	t.Helper()
	writeFile(t, releasePubring, []byte("the release key"))
	for _, at := range rootKeyrings {
		writeFile(t, filepath.Join(out, "usb", "root", at), []byte("the release key"))
	}
}

// inOutput runs the test in a directory of its own, whose _output/usb holds what image usb built,
// b: the commands read and write _output relative to where they run.
func inOutput(t *testing.T, b built) {
	t.Helper()
	t.Chdir(t.TempDir())
	// A release's key a command fails to refuse reaches no KMS: there are no credentials to ask
	// with.
	for _, v := range []string{"AWS_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"} {
		t.Setenv(v, "")
	}
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(out, "usb", builtFile), raw)
}

func writeFile(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// filesUnder are the files under dir, every one: what a refused command must not have added to.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			got = append(got, p)
		}
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return got
}

// keyFile writes key as a PKCS #8 PEM file, as task keygen does, and answers its path.
func keyFile(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, p, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return p
}

// refusedFor is whether err is a refusal that says why: a command that failed later, for another
// reason, did not refuse.
func refusedFor(err error, why string) bool {
	return err != nil && strings.Contains(err.Error(), why)
}

func newEd25519(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newRSA(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// sign-efi, sign-pcr, usb-sign and sign-release refuse a release's key (KMS) for a test build, for
// a build without a release's version, or for one whose signed command line carries -append's
// options, before they open the key: nothing is asked of KMS and nothing is written. The release
// usb-sign wrote for the build is there, and the stick usb-xz compressed of it, so that is all
// they refuse it for.
func TestATestBuildIsNotSignedWithAReleasesKey(t *testing.T) {
	const kms = "kms:alias/construct-db"
	for name, b := range map[string]built{
		"a test build":   {Version: "20261004.1", Release: true, Test: true, RootHash: testRootHash},
		"a build's time": {Version: "20261004.150701", RootHash: testRootHash},
		// An unauthenticated root shell in the initrd, which a TPM-sealed /var would open under.
		"a build with -append": {Version: "20261004.1", Release: true, Append: "rd.systemd.debug_shell", RootHash: testRootHash},
	} {
		for cmd, run := range map[string]func() error{
			"sign-efi": func() error { return signEFI([]string{"-key", kms, "-cert", "db.crt"}) },
			"sign-pcr": func() error { return signPCR([]string{"-key", kms}) },
			"usb-sign": func() error { return usbSign([]string{"-key", kms}) },
			"sign-release": func() error {
				return signRelease([]string{"-key", kms, "-pubring", "release.pgp", "-dir", releaseDir(b.Version)})
			},
			"sign-release, the stick": func() error {
				return signRelease([]string{"-key", kms, "-pubring", "release.pgp", "-dir", filepath.Join(out, "stick")})
			},
		} {
			t.Run(name+"/"+cmd, func(t *testing.T) {
				stageRelease(t, b)
				stageStick(t)
				was := filesUnder(t, out)
				if err := run(); !refusedFor(err, "signed with a release's key") {
					t.Errorf("not refused: %v", err)
				}
				if got := filesUnder(t, out); !slices.Equal(got, was) {
					t.Errorf("wrote %q", got)
				}
			})
		}
	}
}

// A release's key (KMS) signs only a build whose root trusts the release key alone: both places
// the root carries its keyring - update.KeyringPath, which construct reads, and
// import-pubring.pgp, which systemd-sysupdate checks an update's signature with - hold
// keys/release.pgp, as heldKeys pins it. A root baked with another keyring, outside task usb, is a
// release that takes a stranger's updates once a release's key signed it. sign-efi, sign-pcr,
// usb-sign and sign-release refuse it before KMS is asked, and write nothing.
func TestAReleasesKeySignsOnlyARootThatTrustsItsKey(t *testing.T) {
	const kms = "kms:alias/construct-release"
	trusted, stranger := []byte("the release key"), []byte("a stranger's key")
	for name, c := range map[string]struct {
		keyring, imported []byte
		refused           bool
	}{
		"another keyring":            {stranger, stranger, true},
		"another import-pubring.pgp": {trusted, stranger, true},
		"another release.pgp":        {stranger, trusted, true},
		"no keyring":                 {nil, nil, true},
		"the release key's":          {trusted, trusted, false},
	} {
		for cmd, run := range map[string]func() error{
			"sign-efi": func() error { return signEFI([]string{"-key", kms, "-cert", "db.crt"}) },
			"sign-pcr": func() error { return signPCR([]string{"-key", kms}) },
			"usb-sign": func() error { return usbSign([]string{"-key", kms}) },
			"sign-release": func() error {
				return signRelease([]string{"-key", kms, "-pubring", "keys/release.pgp", "-dir", releaseDir("20261004.1")})
			},
			"sign-release, the stick": func() error {
				return signRelease([]string{"-key", kms, "-pubring", "keys/release.pgp", "-dir", filepath.Join(out, "stick")})
			},
		} {
			t.Run(name+"/"+cmd, func(t *testing.T) {
				stageRelease(t, built{Version: "20261004.1", Release: true, RootHash: testRootHash})
				stageStick(t)
				writeFile(t, "keys/release.pgp", trusted)
				// What sign-pcr holds the kernel image's PCR key to, as it is.
				writeFile(t, "keys/pcr-public.pem", []byte("the PCR key"))
				writeFile(t, filepath.Join(out, "usb", pcrPublic), []byte("the PCR key"))
				root := filepath.Join(out, "usb", "root")
				for at, ring := range map[string][]byte{update.KeyringPath: c.keyring, "usr/lib/systemd/import-pubring.pgp": c.imported} {
					if ring != nil {
						writeFile(t, filepath.Join(root, at), ring)
					}
				}
				was := filesUnder(t, out)
				if err := run(); refusedFor(err, "signed with a release's key") != c.refused {
					t.Errorf("refused %v: %v", c.refused, err)
				}
				if got := filesUnder(t, out); !slices.Equal(got, was) {
					t.Errorf("wrote %q", got)
				}
			})
		}
	}
}

// sign-release holds a release to the build it is of, wherever its directory is: a release's key
// (KMS) signs its SHA256SUMS only as the release usb-sign wrote for the build image usb staged
// last, and that no test build. A KMS key refused writes no signature.
func TestAReleasesKeySignsOnlyTheReleaseLastBuilt(t *testing.T) {
	const kms = "kms:alias/construct-release"
	for name, tc := range map[string]struct {
		b                 built
		dir, version, why string
	}{
		"a test build":            {built{Version: "20261004.1", Release: true, Test: true}, "release/20261004.1", "20261004.1", "signed with a release's key"},
		"another than last built": {built{Version: "20261004.2", Release: true}, "release/20261004.1", "20261004.1", "is not the release"},
		"a build's time":          {built{Version: "20261004.150701"}, "release/20261004.150701", "20261004.150701", "signed with a release's key"},
		// image usb -version again, baked only: the release beside the stage is an earlier build's,
		// a test build's of the same version.
		"an earlier build's": {built{Version: "20261004.1", Release: true}, "release/20261004.1", "20261004.1", "is not the release"},
		// test:lifecycle copies each test release out of _output/release.
		"a test build's, copied out": {built{Version: "20261004.1", Release: true, Test: true}, "lifecycle/v1.release", "20261004.1", "signed with a release's key"},
	} {
		t.Run(name, func(t *testing.T) {
			inOutput(t, tc.b)
			dir := filepath.Join(out, tc.dir)
			writeReleaseDir(t, dir, tc.version, testRootHash)
			if err := signRelease([]string{"-key", kms, "-pubring", "release.pgp", "-dir", dir}); !refusedFor(err, tc.why) {
				t.Errorf("not refused: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "SHA256SUMS.gpg")); err == nil {
				t.Error("SHA256SUMS.gpg written")
			}
		})
	}
	// What a release's key goes on to sign: the release usb-sign wrote, wherever it is, and the
	// stick usb-xz made. A file key signs any release. Each goes on to the signature, which needs
	// release.pgp.
	written := stageRelease(t, built{Version: "20261004.1", Release: true, RootHash: testRootHash})
	copied := filepath.Join(out, "copy")
	if err := os.CopyFS(copied, os.DirFS(written)); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(out, "lifecycle", "v1.release")
	writeReleaseDir(t, other, "20261004.1", otherRootHash)
	stick := stageStick(t)
	for name, args := range map[string][]string{
		"the release usb-sign wrote": {"-key", kms},
		"a copy of it":               {"-key", kms, "-dir", copied},
		"the stick usb-xz made":      {"-key", kms, "-dir", stick},
		"another's, with a file key": {"-key", "release.pem", "-dir", other},
	} {
		if err := signRelease(append(args, "-pubring", "release.pgp")); !refusedFor(err, "release.pgp") {
			t.Errorf("%s: not let by to be signed: %v", name, err)
		}
	}
	// Another build's release, and a stick usb-xz did not compress of the build, are refused all
	// the same.
	forged := filepath.Join(out, "forged")
	writeFile(t, filepath.Join(forged, update.SumsFile), []byte(strings.Repeat("0", 64)+"  construct_20261004.1.raw.xz\n"))
	for name, c := range map[string]struct {
		args []string
		why  string
	}{
		"another build's": {[]string{"-key", kms, "-dir", other}, "is not the release"},
		"another stick":   {[]string{"-key", kms, "-dir", forged}, "nor its stick"},
	} {
		if err := signRelease(append(c.args, "-pubring", "release.pgp")); !refusedFor(err, c.why) {
			t.Errorf("%s: not refused: %v", name, err)
		}
	}
}

// A release's key (KMS) signs no test build's SHA256SUMS by any flag of sign-release: alone in a
// directory it is a channel's index of one version, which machines following it would take. The
// image command refuses it, or the flag, before it reaches the key, and writes no signature.
func TestAReleasesKeySignsNoTestBuildsSumsAsAnIndex(t *testing.T) {
	for name, b := range map[string]built{
		"a test build":         {Version: "20261004.1", Release: true, Test: true, RootHash: testRootHash},
		"a build with -append": {Version: "20261004.1", Release: true, Append: "rd.systemd.debug_shell", RootHash: testRootHash},
	} {
		t.Run(name, func(t *testing.T) {
			rel := stageRelease(t, b)
			co, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			sums, err := os.ReadFile(filepath.Join(rel, update.SumsFile))
			if err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(out, "channel", "testing")
			writeFile(t, filepath.Join(index, update.SumsFile), sums)
			// release.pgp is not there: a step let by stops at reading it, before the key.
			said, err := runImage(t, co, "sign-release", "-key", "kms:alias/construct-release", "-pubring", "release.pgp", "-index", "-dir", index)
			if err == nil || strings.Contains(said, "open release.pgp") {
				t.Errorf("its SHA256SUMS, as an index, reached the release key: %s", said)
			}
			if _, err := os.Stat(filepath.Join(index, update.SignatureFile)); err == nil {
				t.Error("signed")
			}
		})
	}
}

// usb-disk lays the stick from the release usb-sign wrote for the build the stage holds, and no
// other: the stick boots the stage's root under the partition UUIDs its release names, so the
// release an earlier build left is refused before anything is laid.
func TestUSBDiskLaysTheStagedBuildsReleaseAlone(t *testing.T) {
	for name, version := range map[string]string{
		"an earlier version's":            "20261004.1",
		"an earlier build of its version": "20261004.2",
	} {
		t.Run(name, func(t *testing.T) {
			inOutput(t, built{Version: "20261004.2", Release: true, RootHash: testRootHash})
			// Nothing can be laid: systemd-repart is not there to run.
			t.Setenv("PATH", t.TempDir())
			dir := releaseDir(version)
			writeReleaseDir(t, dir, version, otherRootHash)
			writeFile(t, filepath.Join(dir, update.SignatureFile), []byte("signature"))
			if err := usbDisk(nil); !refusedFor(err, "is not the release") {
				t.Errorf("not refused: %v", err)
			}
		})
	}
	// Its own goes on to be laid, under the partition UUIDs of the stage's root hash.
	dir := stageRelease(t, built{Version: "20261004.2", Release: true, RootHash: testRootHash})
	t.Setenv("PATH", t.TempDir())
	writeFile(t, filepath.Join(dir, update.SignatureFile), []byte("signature"))
	if err := usbDisk(nil); !refusedFor(err, "systemd-repart") {
		t.Errorf("not laid: %v", err)
	}
	root, _ := update.SlotUUIDs(testRootHash)
	if def, err := os.ReadFile(filepath.Join(out, "usb", "repart.d", "20-root.conf")); err != nil || !strings.Contains(string(def), "UUID="+root+"\n") {
		t.Errorf("the root's partition: %q, %v; want UUID=%s", def, err, root)
	}
	// The release's partition holds its files, a tenth more for FAT's clusters, and 64 MiB.
	var size int64
	for _, f := range filesUnder(t, dir) {
		fi, err := os.Stat(f)
		must(t, err)
		size += fi.Size()
	}
	want := fmt.Sprintf("SizeMinBytes=%d\n", size+size/10+64<<20)
	if def, err := os.ReadFile(filepath.Join(out, "usb", "repart.d", "30-update.conf")); err != nil || !strings.Contains(string(def), want) {
		t.Errorf("the release's partition: %q, %v; want %s", def, err, want)
	}
}

// usb-seal lays on the stick only a key set machines enroll - its variables signed as the
// firmware checks them, under the certificates beside them - and only EFI programs signed under
// its db certificate: a db.auth an earlier db key left, or systemd-boot signed under another db
// certificate, enrolls a db that refuses the stick's own boot loader. Either is refused before the
// root is sealed, with nothing written; the set the programs are signed under goes on to be sealed.
func TestUSBSealShipsTheKeySetItsProgramsAreSignedUnder(t *testing.T) {
	pk, kek := keyFile(t, newRSA(t)), keyFile(t, newRSA(t))
	db, otherDB := keyFile(t, newRSA(t)), keyFile(t, newRSA(t))
	shipped := keySetDir(t, pk, kek, db, nil)
	// The same PK and KEK, and a db key made again: what a person's SIGNING_HOME holds after it.
	other := keySetDir(t, pk, kek, otherDB, map[string]string{"PK.crt": shipped, "KEK.crt": shipped})
	stale := filepath.Join(t.TempDir(), "secureboot")
	if err := os.CopyFS(stale, os.DirFS(shipped)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(stale, "db.auth"), dirContents(t, other)["db.auth"])
	for name, tc := range map[string]struct {
		set, signedBy, dbKey, why string
	}{
		"a db.auth of another db key":                  {stale, shipped, db, "is not a key set machines enroll"},
		"programs signed under another db certificate": {shipped, other, otherDB, "is not signed under the db certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			stageBaked(t, tc.signedBy, tc.dbKey)
			was := filesUnder(t, out)
			if err := usbSeal([]string{"-pcr-public", "pcr-public.pem", "-secureboot", tc.set}); !refusedFor(err, tc.why) {
				t.Errorf("not refused: %v", err)
			}
			if got := filesUnder(t, out); !slices.Equal(got, was) {
				t.Errorf("wrote %q", got)
			}
		})
	}
	stageBaked(t, shipped, db)
	if err := usbSeal([]string{"-pcr-public", "pcr-public.pem", "-secureboot", shipped}); !refusedFor(err, "mkfs.erofs") {
		t.Errorf("not sealed: %v", err)
	}
}

// usb-seal seals a stage once: a stage sealed already, its root hash recorded, is refused before
// anything is written. The kernel image's command line and the release name the root by that
// hash, and a root sealed again under it is another root.
func TestASealedStageIsNotSealedAgain(t *testing.T) {
	inOutput(t, built{Version: "20261004.1", Release: true, RootHash: testRootHash})
	was := filesUnder(t, out)
	if err := usbSeal([]string{"-pcr-public", "pcr-public.pem", "-secureboot", "secureboot"}); !refusedFor(err, "sealed already") {
		t.Errorf("not refused: %v", err)
	}
	if got := filesUnder(t, out); !slices.Equal(got, was) {
		t.Errorf("wrote %q", got)
	}
}

// usb-sign records the release it writes, and usb-disk lays that release once it is signed, and
// not before: a stick carries a release machines install and update from, which they take only
// signed, and the signing steps hold a release to the one recorded (buildToSign).
func TestUSBDiskLaysTheReleaseUSBSignWroteOnceSigned(t *testing.T) {
	xz, err := exec.LookPath("xz")
	if err != nil {
		t.Skip("no xz")
	}
	db := newRSA(t)
	cert, err := sign.SecureBootCertificate("Construct db", db)
	if err != nil {
		t.Fatal(err)
	}
	inOutput(t, built{Version: "20261004.1", Release: true, RootHash: testRootHash})
	stage := filepath.Join(out, "usb")
	writeFile(t, filepath.Join(stage, dbCert), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	writeFile(t, filepath.Join(stage, joinedUKI), helloEFI(t))
	writeFile(t, filepath.Join(stage, "root.img"), []byte("the root"))
	writeFile(t, filepath.Join(stage, "root.verity"), []byte("its tree"))
	must(t, os.MkdirAll(filepath.Join(stage, "esp", "EFI", "Linux"), 0o755))
	// xz alone: the stick is not laid, systemd-repart is not there to run.
	bin := t.TempDir()
	must(t, os.Symlink(xz, filepath.Join(bin, "xz")))
	t.Setenv("PATH", bin)
	said, err := usbStdout(t, func() error { return usbSign([]string{"-key", keyFile(t, db)}) })
	if err != nil {
		t.Fatal(err)
	}
	// What the person signs next is the release it names.
	if !strings.Contains(said, releaseDir("20261004.1")+": ") {
		t.Errorf("usb-sign said %q, not the release it wrote", said)
	}
	if err := usbDisk(nil); !refusedFor(err, "is not signed") {
		t.Errorf("an unsigned release: %v", err)
	}
	writeFile(t, filepath.Join(releaseDir("20261004.1"), update.SignatureFile), []byte("signature"))
	if err := usbDisk(nil); !refusedFor(err, "systemd-repart") {
		t.Errorf("the release usb-sign wrote, signed, not laid: %v", err)
	}
}

// usb-sign signs the kernel image under the db certificate of the key set usb-seal laid on the
// stick, which the stick's systemd-boot is signed under: a db key that is not that certificate's
// is refused before anything is signed, and the certificate's own signs.
func TestUSBSignSignsUnderTheShippedDBCertificate(t *testing.T) {
	db := newRSA(t)
	cert, err := sign.SecureBootCertificate("Construct db", db)
	if err != nil {
		t.Fatal(err)
	}
	inOutput(t, built{Version: "20261004.1", Release: true, RootHash: testRootHash})
	// As usb-seal leaves the stage: the set's db certificate, the kernel image with its PCR
	// policy's signature joined, and the ESP.
	stage := filepath.Join(out, "usb")
	writeFile(t, filepath.Join(stage, dbCert), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	writeFile(t, filepath.Join(stage, joinedUKI), helloEFI(t))
	if err := os.MkdirAll(filepath.Join(stage, "esp", "EFI", "Linux"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The release is not written: xz is not there to run.
	t.Setenv("PATH", t.TempDir())
	uki := filepath.Join(stage, "esp", "EFI", "Linux", "construct_20261004.1.efi")
	if err := usbSign([]string{"-key", keyFile(t, newRSA(t))}); !refusedFor(err, "not its certificate's") {
		t.Errorf("another db key: %v", err)
	}
	if _, err := os.Stat(uki); err == nil {
		t.Error("the kernel image signed with another db key")
	}
	if err := usbSign([]string{"-key", keyFile(t, db)}); !refusedFor(err, "xz") {
		t.Errorf("not signed: %v", err)
	}
	raw, err := os.ReadFile(uki)
	if err != nil {
		t.Fatal(err)
	}
	pe, err := authenticode.Parse(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := pe.Verify(cert); !ok || err != nil {
		t.Errorf("the kernel image is not signed under the stick's db certificate: %v", err)
	}
}

// keySetDir is the public half of a key set made by secureboot-keys from the key files pk, kek
// and db, each certificate in from taken from that directory instead of made.
func keySetDir(t *testing.T, pk, kek, db string, from map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "secureboot")
	for name, src := range from {
		writeFile(t, filepath.Join(dir, name), dirContents(t, src)[name])
	}
	if err := secureBootKeys([]string{"-dir", dir, "-pk", pk, "-kek", kek, "-db", db}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// stageBaked runs the test in a directory of its own whose _output/usb holds a release's build as
// sign-efi leaves it: the root baked with its EFI programs, each signed beside it by the db key
// dbKey under the certificate in set. Nothing can be sealed: mkfs.erofs is not there to run.
func stageBaked(t *testing.T, set, dbKey string) {
	t.Helper()
	inOutput(t, built{Version: "20261004.1", Release: true})
	t.Setenv("PATH", t.TempDir())
	key, cert, err := dbSigner(dbKey, filepath.Join(set, dbCert))
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(out, "usb")
	for _, p := range efiPrograms {
		raw := helloEFI(t)
		writeFile(t, filepath.Join(stage, "root", p), raw)
		signed, err := sign.EFI(raw, key, cert)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(stage, unsignedEFI, p+".signed"), signed)
	}
}

// helloEFI is an EFI program, internal/sign's: what firmware runs, to sign.
func helloEFI(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(helloEFIFile)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// helloEFIFile is found before a test leaves the package's directory (inOutput).
var helloEFIFile, _ = filepath.Abs("../../internal/sign/testdata/HelloWorld.efi")

// Root hashes of two builds: the halves of each are its partitions' UUIDs, which differ.
var (
	testRootHash  = strings.Repeat("ab", 16) + strings.Repeat("cd", 16)
	otherRootHash = strings.Repeat("12", 16) + strings.Repeat("34", 16)
)

// stageRelease runs the test in a directory of its own whose _output holds b as usb-sign leaves
// it: its release written, and recorded in built.json. It answers the release's directory.
func stageRelease(t *testing.T, b built) string {
	t.Helper()
	inOutput(t, b)
	dir := releaseDir(b.Version)
	sum := sha256.Sum256(writeReleaseDir(t, dir, b.Version, b.RootHash))
	b.Sums = hex.EncodeToString(sum[:])
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(out, "usb", builtFile), raw)
	return dir
}

// stageStick lays the stick usb-disk lays in the stage and compresses it as usb-xz does,
// recorded in built.json, and answers the stick's directory.
func stageStick(t *testing.T) string {
	t.Helper()
	writeFile(t, filepath.Join(out, "usb", "disk.raw"), []byte("the stick's disk"))
	if err := usbXZ(nil); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(out, "stick")
}

// writeReleaseDir lays a release of version and root hash rh in dir as usb-sign does, its files
// stand-ins, and answers its SHA256SUMS.
func writeReleaseDir(t *testing.T, dir, version, rh string) []byte {
	t.Helper()
	root, verity := update.SlotUUIDs(rh)
	rootFile, verityFile, uki := update.Names(version, root, verity)
	for _, f := range []string{rootFile, verityFile, uki} {
		writeFile(t, filepath.Join(dir, f), []byte(f))
	}
	if err := update.WriteSums(dir); err != nil {
		t.Fatal(err)
	}
	sums, err := os.ReadFile(filepath.Join(dir, update.SumsFile))
	if err != nil {
		t.Fatal(err)
	}
	return sums
}

// A release's PCR key (KMS) signs a kernel image's policy only when the image carries the public
// half the repository pins, keys/pcr-public.pem: under another - an alias pointed at another key,
// a hand-run usb-seal's -pcr-public - it is a policy no installed machine's TPM opens /var for. It
// is refused before KMS is asked, and nothing is written.
func TestAReleasesPCRKeySignsOnlyUnderThePinnedHalf(t *testing.T) {
	pinned := publicPEM(t, newRSA(t))
	for name, c := range map[string]struct {
		carried []byte
		refused bool
	}{
		"another key's half": {publicPEM(t, newRSA(t)), true},
		"the pinned half":    {pinned, false},
	} {
		t.Run(name, func(t *testing.T) {
			inOutput(t, built{Version: "20261004.1", Release: true, RootHash: testRootHash})
			trustingRoot(t)
			writeFile(t, filepath.Join("keys", "pcr-public.pem"), pinned)
			writeFile(t, filepath.Join(out, "usb", pcrPublic), c.carried)
			was := filesUnder(t, out)
			err := signPCR([]string{"-key", "kms:alias/construct-pcr"})
			if refusedFor(err, "keys/pcr-public.pem") != c.refused {
				t.Errorf("refused %v: %v", c.refused, err)
			}
			if got := filesUnder(t, out); !slices.Equal(got, was) {
				t.Errorf("wrote %q", got)
			}
		})
	}
}

// publicPEM is key's public half as a PEM file holds it, the PCR key's as systemd reads it.
func publicPEM(t *testing.T, key *rsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// sign-pcr takes the PCR key as RSA alone: an Ed25519 key is refused before anything is signed.
func TestSignPCRTakesAnRSAKeyOnly(t *testing.T) {
	inOutput(t, built{Version: "20261004.1", Release: true})
	if err := signPCR([]string{"-key", keyFile(t, newEd25519(t))}); !refusedFor(err, "RSA") {
		t.Errorf("an Ed25519 PCR key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "usb", pcrSignature)); err == nil {
		t.Error("a PCR signature written")
	}
}

// secureboot-keys makes each key's certificate once, of RSA keys, and signs the variables each
// time under them: a second run keeps the certificates byte for byte, and the set it signs is the
// set the certificates' holders enroll. An Ed25519 key is refused before anything is written, and
// so is a certificate that is not its key's: a new certificate would be a set no machine holds.
func TestSecureBootKeysKeepTheCertificatesAndSignTheVariablesAgain(t *testing.T) {
	rsaRef, edRef := keyFile(t, newRSA(t)), keyFile(t, newEd25519(t))
	dir := filepath.Join(t.TempDir(), "keys")
	if err := secureBootKeys([]string{"-dir", dir, "-pk", rsaRef, "-kek", rsaRef, "-db", edRef}); !refusedFor(err, "RSA") {
		t.Errorf("an Ed25519 db key: %v", err)
	}
	if got := filesUnder(t, dir); len(got) != 0 {
		t.Errorf("wrote %q", got)
	}
	pkRef, kekRef, dbRef := keyFile(t, newRSA(t)), keyFile(t, newRSA(t)), keyFile(t, newRSA(t))
	run := func() {
		t.Helper()
		if err := secureBootKeys([]string{"-dir", dir, "-pk", pkRef, "-kek", kekRef, "-db", dbRef}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	first := dirContents(t, dir)
	run()
	second := dirContents(t, dir)
	for _, c := range secureBootCerts {
		if !bytes.Equal(first[c], second[c]) {
			t.Errorf("%s made again", c)
		}
	}
	if _, err := keySetIn(dir); err != nil {
		t.Error(err)
	}
	other, err := sign.SecureBootCertificate("Construct db", newRSA(t))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, dbCert), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Raw}))
	if err := secureBootKeys([]string{"-dir", dir, "-pk", pkRef, "-kek", kekRef, "-db", dbRef}); !refusedFor(err, "not its certificate's") {
		t.Errorf("another key's certificate as db's: %v", err)
	}
	for name, b := range dirContents(t, dir) {
		if name != dbCert && !bytes.Equal(b, second[name]) {
			t.Errorf("%s written for a refused set", name)
		}
	}
}

// dirContents are the files directly under dir, by name.
func dirContents(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	got := map[string][]byte{}
	for _, p := range filesUnder(t, dir) {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		got[filepath.Base(p)] = b
	}
	return got
}

// The committed key set, keys/secureboot, is the one machines hold: its certificates (and
// release.pgp, and the PCR key's public half, which installed machines' TPMs hold /var's key to)
// never change from what heldKeys pins - a certificate made again for the same key is a stranger
// to every machine that enrolled the first, as release 20261014.1 was - and its
// variables hold what internal/sign puts in them, signed under those certificates, so a machine
// that enrolled the set enrolls them again when they change (task keys:kms --force).
func TestTheCommittedKeySetIsTheOneMachinesHold(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "keys", "secureboot")
	if _, err := keySetIn(dir); err != nil {
		t.Errorf("%s: %v (task keys:kms --force signs the variables again under the certificates)", dir, err)
	}
	changed, err := changedKeys(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range changed {
		t.Errorf("%s is not the file machines hold: what they hold signs for them alone", p)
	}
}

// heldKeys are the files of the key set that machines hold, by their SHA-256 (sha256sum): pinned
// here, not compared with a ref, so the check holds on every ref, main's pushes among them, whose
// checkout has origin/main at the commit pushed. A digest changes here only with the key it is
// of, which no machine trusts until it is given the new one.
var heldKeys = map[string]string{
	"keys/release.pgp":        "eac3d9e169db1a3af1f119419cecedbb6492cfdb511ae0d2b3b96694f31fe0ac",
	"keys/pcr-public.pem":     "f7e55c418477dd36f94b280dd2d7f144fedccee174c7113500968567d4193ef1",
	"keys/secureboot/PK.crt":  "a2c30af1ad6a3e68bd4849d617cde01cbe1f4b5a7bab5427af2e06d858c87879",
	"keys/secureboot/KEK.crt": "a779fec50cb4b57c15890cc546915e4ef7b7e09146b16e195533712d5e585c7e",
	"keys/secureboot/db.crt":  "6f2e618456fc31ecaa3f125cecebdcb90237100f6faf636da5cdafa597123ff1",
}

// changedKeys are the files of root's key set that machines hold - release.pgp, the PCR key's
// public half and each certificate the image ships (secureBootCerts) - that are not as heldKeys
// pins them, sorted: a certificate with no pin is one.
func changedKeys(root string) ([]string, error) {
	held := []string{"keys/release.pgp", "keys/pcr-public.pem"}
	for _, c := range secureBootCerts {
		held = append(held, "keys/secureboot/"+c)
	}
	var changed []string
	for _, p := range held {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != heldKeys[p] {
			changed = append(changed, p)
		}
	}
	slices.Sort(changed)
	return changed, nil
}

// A certificate machines hold, made again in a commit pushed to main, fails the key set's check:
// on a push, check.yml's checkout has origin/main at the commit pushed, and the release builder
// builds main's commits.
func TestACertificateMadeAgainFailsOnAPushToMain(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string][]byte{}
	for _, p := range filesUnder(t, filepath.Join(root, "keys")) {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			t.Fatal(err)
		}
		keys[rel] = b
	}
	again, err := sign.SecureBootCertificate("Construct PK", newRSA(t))
	if err != nil {
		t.Fatal(err)
	}
	clone, _ := pushedRepo(t, keys, map[string][]byte{
		"keys/secureboot/PK.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: again.Raw}),
	})
	if got, err := changedKeys(clone); err != nil || !slices.Equal(got, []string{"keys/secureboot/PK.crt"}) {
		t.Errorf("changed = %q, %v; want keys/secureboot/PK.crt", got, err)
	}
}

// pushedRepo is a clone as check.yml checks out a push to main: origin/main at HEAD, a commit that
// writes after over before. It answers the clone, and the commit before the push.
func pushedRepo(t *testing.T, before, after map[string][]byte) (clone, base string) {
	t.Helper()
	pushed := gitRepo(t, before)
	commitFiles(t, pushed, after, "a commit")
	clone = filepath.Join(t.TempDir(), "clone")
	gitIn(t, pushed, "clone", "-q", pushed, clone)
	return clone, gitIn(t, clone, "rev-parse", "HEAD~1")
}

// release-key makes release.pgp once, of an Ed25519 key: an RSA key is refused, and a release.pgp
// already there - the key machines trust - is never replaced.
func TestTheReleaseKeyIsMadeOnceOfAnEd25519Key(t *testing.T) {
	to := filepath.Join(t.TempDir(), "release.pgp")
	if err := releaseKey([]string{"-key", keyFile(t, newRSA(t)), "-o", to}); !refusedFor(err, "Ed25519") {
		t.Errorf("an RSA release key: %v", err)
	}
	if _, err := os.Stat(to); err == nil {
		t.Error("release.pgp written for an RSA key")
	}
	writeFile(t, to, []byte("the trusted key"))
	if err := releaseKey([]string{"-key", keyFile(t, newEd25519(t)), "-o", to}); !refusedFor(err, "exists") {
		t.Errorf("a second release.pgp: %v", err)
	}
	if b, _ := os.ReadFile(to); string(b) != "the trusted key" {
		t.Errorf("release.pgp is now %q", b)
	}
}

// task keygen:pcr makes the PCR key once: every machine installed from a person's builds has
// /var sealed in its TPM to policies that key signed, and under another key the next update opens
// it only with the recovery key. --force refuses to replace a pcr.pem that is there, and says
// what does; REPLACE_PCR_KEY=true makes another. Beside it is its public half, pcr-public.pem,
// which task usb gives the kernel image and sign-pcr holds the key to; made of a pcr.pem that is
// there alone, and again with the key that replaces it.
func TestKeygenPCRKeepsThePCRKey(t *testing.T) {
	for _, p := range []string{"task", "openssl"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " is not installed")
		}
	}
	home := filepath.Join(t.TempDir(), "keys")
	key := filepath.Join(home, "pcr.pem")
	keygen := func(args ...string) (string, error) {
		c := exec.Command("task", append([]string{"keygen:pcr", "SIGNING_HOME=" + home}, args...)...)
		c.Dir = filepath.Join("..", "..")
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := keygen(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	first, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	halfOf := func(what string) {
		t.Helper()
		if !publicHalfOf(t, filepath.Join(home, "pcr-public.pem"), key) {
			t.Errorf("pcr-public.pem is not pcr.pem's public half, %s", what)
		}
	}
	halfOf("made with it")
	if err := os.Remove(filepath.Join(home, "pcr-public.pem")); err != nil {
		t.Fatal(err)
	}
	if out, err := keygen(); err != nil {
		t.Fatalf("a PCR key without its public half: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(key); !bytes.Equal(b, first) {
		t.Error("the public half made again replaced the PCR key")
	}
	halfOf("made again of it")
	if out, err := keygen("--force"); err == nil || !strings.Contains(out, "REPLACE_PCR_KEY=true") {
		t.Errorf("--force over a PCR key: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(key); !bytes.Equal(b, first) {
		t.Error("--force replaced the PCR key")
	}
	if out, err := keygen("--force", "REPLACE_PCR_KEY=true"); err != nil {
		t.Fatalf("REPLACE_PCR_KEY=true: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(key); bytes.Equal(b, first) {
		t.Error("REPLACE_PCR_KEY=true kept the PCR key")
	}
	halfOf("once replaced")
}

// publicHalfOf is whether the PEM public key in pub is the one of the PEM private key in key.
func publicHalfOf(t *testing.T, pub, key string) bool {
	t.Helper()
	raw, err := os.ReadFile(pub)
	if err != nil {
		t.Log(err)
		return false
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "PUBLIC KEY" {
		return false
	}
	half, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return false
	}
	raw, err = os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	block, _ = pem.Decode(raw)
	if block == nil {
		t.Fatalf("%s: no PEM", key)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return k.(*rsa.PrivateKey).PublicKey.Equal(half)
}

// task keygen is done only when both halves of the packages' key are there: melange.rsa, which
// every build signs with, and melange.rsa.pub, which apk knows its signatures by. With either
// alone, it runs.
func TestKeygenIsDoneOnlyWithBothHalvesOfTheKey(t *testing.T) {
	if _, err := exec.LookPath("task"); err != nil {
		t.Skip("task is not installed")
	}
	taskfile, err := os.ReadFile(filepath.Join("..", "..", "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		files []string
		done  bool
	}{
		"the public half alone": {[]string{"melange.rsa.pub"}, false},
		"the key alone":         {[]string{"melange.rsa"}, false},
		"both":                  {[]string{"melange.rsa", "melange.rsa.pub"}, true},
	} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "Taskfile.yml"), taskfile)
		for _, f := range c.files {
			writeFile(t, filepath.Join(dir, f), []byte("a key"))
		}
		status := exec.Command("task", "--status", "keygen")
		status.Dir = dir
		out, err := status.CombinedOutput()
		if done := err == nil; done != c.done {
			t.Errorf("%s: done = %v, want %v\n%s", name, done, c.done, out)
		}
	}
}

// taskSteps are the commands task runs for args (a task, and its variables), in order and with
// the tasks it calls among them, as task --dry --force prints them: what the Taskfile does, read by
// task itself. It reads a copy of Taskfile.yml, so no checkout's .env names a key, in env (nil:
// the test's). Without colour: task colours its lines when CI is set, as GitHub's runners set it,
// and a coloured line does not start "task: [".
func taskSteps(t *testing.T, env []string, args ...string) []string {
	t.Helper()
	if _, err := exec.LookPath("task"); err != nil {
		t.Skip("task is not installed")
	}
	taskfile, err := os.ReadFile(filepath.Join("..", "..", "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Taskfile.yml"), taskfile)
	cmd := exec.Command("task", append([]string{"--color=false", "--dry", "--force"}, args...)...)
	cmd.Dir, cmd.Env = dir, env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("task --dry %s: %v\n%s", strings.Join(args, " "), err, stderr.Bytes())
	}
	var steps []string
	for _, line := range strings.Split(strings.TrimSpace(stderr.String()), "\n") {
		if _, step, ok := strings.Cut(line, "] "); ok && strings.HasPrefix(line, "task: [") {
			steps = append(steps, step)
		} else if len(steps) > 0 {
			steps[len(steps)-1] += "\n" + line
		}
	}
	return steps
}

// Every task step that signs with a release's KMS key takes the key its role names - the one the
// builder's CONSTRUCT_KMS_* says, or that key's alias when it says none - and no step names a key
// of its own: task usb, the public keys of keys:kms, and the release's publishing, promotion and
// withdrawal (image release).
func TestEveryKMSStepSignsWithTheKeyItsRoleNames(t *testing.T) {
	// Each step's key by role, by the command and the flag that take it.
	roles := map[string]string{
		"release-key -key": "RELEASE", "sign-release -key": "RELEASE", "release -key": "RELEASE",
		"public-key -key": "PCR", "sign-pcr -key": "PCR",
		"sign-efi -key": "SECUREBOOT_DB", "usb-sign -key": "SECUREBOOT_DB", "secureboot-keys -db": "SECUREBOOT_DB",
		"secureboot-keys -pk": "SECUREBOOT_PK", "secureboot-keys -kek": "SECUREBOOT_KEK",
	}
	aliases := map[string]string{
		"RELEASE": "alias/construct-release", "PCR": "alias/construct-pcr",
		"SECUREBOOT_PK": "alias/construct-secureboot-pk", "SECUREBOOT_KEK": "alias/construct-secureboot-kek",
		"SECUREBOOT_DB": "alias/construct-secureboot-db",
	}
	steps := regexp.MustCompile(`go run \./cmd/image (\S+) (.*)`)
	keys := regexp.MustCompile(`-(\w+) kms:(\S*)`)
	for name, named := range map[string]bool{"the builder's": true, "the aliases": false} {
		t.Run(name, func(t *testing.T) {
			var env []string
			for _, e := range os.Environ() {
				if !strings.HasPrefix(e, "CONSTRUCT_KMS_") {
					env = append(env, e)
				}
			}
			want := maps.Clone(aliases)
			if named {
				for role := range want {
					want[role] = "alias/builder-" + strings.ToLower(strings.ReplaceAll(role, "_", "-"))
					env = append(env, "CONSTRUCT_KMS_"+role+"="+want[role])
				}
			}
			seen := map[string]bool{}
			for _, args := range [][]string{
				{"keys:kms"},
				{"usb", "KMS=true"},
				{"release:publish", "VERSION=20261004.1", "CONSTRUCT_DIST_BUCKET=dist"},
				{"release:promote", "VERSION=20261004.1", "CONSTRUCT_DIST_BUCKET=dist"},
				{"release:withdraw", "VERSION=20261004.1", "CHANNEL=testing", "CONSTRUCT_DIST_BUCKET=dist"},
			} {
				out := strings.Join(taskSteps(t, env, args...), "\n")
				for _, step := range steps.FindAllStringSubmatch(out, -1) {
					for _, k := range keys.FindAllStringSubmatch(step[2], -1) {
						role, ok := roles[step[1]+" -"+k[1]]
						if !ok {
							t.Errorf("%s: %s -%s signs with a key no role names", args[0], step[1], k[1])
							continue
						}
						seen[role] = true
						if k[2] != want[role] {
							t.Errorf("%s: %s -%s signs with kms:%s, not %s's kms:%s", args[0], step[1], k[1], k[2], role, want[role])
						}
					}
				}
			}
			for role := range want {
				if !seen[role] {
					t.Errorf("no step signs with %s's key", role)
				}
			}
		})
	}
}

// check-key fails the build for a release keyring with a key that is not Ed25519.
func TestCheckKeyRefusesAKeyringThatIsNotEd25519(t *testing.T) {
	for algo, want := range map[packet.PublicKeyAlgorithm]bool{packet.PubKeyAlgoEdDSA: true, packet.PubKeyAlgoRSA: false} {
		e, err := openpgp.NewEntity("check-key", "", "check-key@construct", &packet.Config{Algorithm: algo, RSABits: 2048})
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err := e.Serialize(&b); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "release.pgp")
		writeFile(t, p, b.Bytes())
		if err := checkKey([]string{p}); (err == nil) != want {
			t.Errorf("a keyring of %v: %v", algo, err)
		}
	}
}

// sign-release checks its signature as a machine would before writing it, against release.pgp as
// a machine reads it: a release.pgp that also holds a key other than Ed25519 is refused though the
// release key is in it, and no signature is written.
func TestSignReleaseRefusesAPubringMachinesWouldRefuse(t *testing.T) {
	key := newEd25519(t)
	k, err := sign.NewKey(key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pubring, err := k.Export("Construct release")
	if err != nil {
		t.Fatal(err)
	}
	other, err := openpgp.NewEntity("rsa", "", "rsa@construct", &packet.Config{Algorithm: packet.PubKeyAlgoRSA, RSABits: 2048})
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := other.Serialize(&b); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pubringFile, sums := filepath.Join(dir, "release.pgp"), filepath.Join(dir, "SHA256SUMS")
	writeFile(t, pubringFile, append(pubring, b.Bytes()...))
	writeFile(t, sums, []byte("sums\n"))
	err = signRelease([]string{"-key", keyFile(t, key), "-pubring", pubringFile, "-dir", dir})
	if !refusedFor(err, "not Ed25519") {
		t.Errorf("a pubring with an RSA key: %v", err)
	}
	if _, err := os.Stat(sums + ".gpg"); err == nil {
		t.Error("SHA256SUMS.gpg written")
	}
}

// sign-release names the flag it lacks: a key with no keyring to check its signature against,
// or a keyring with no key, is a person's mistake, not a file that could not be read.
func TestSignReleaseNeedsTheKeyAndItsPubring(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "SHA256SUMS"), []byte("sums\n"))
	key := keyFile(t, newEd25519(t))
	for _, args := range [][]string{{"-key", key}, {"-pubring", filepath.Join(dir, "release.pgp")}} {
		if err := signRelease(append(args, "-dir", dir)); !refusedFor(err, "-key and -pubring are required") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

// packages-list writes the baked root's packages where -o says, and refuses without -o.
func TestPackagesListWritesTheBakedRootsPackages(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := packagesList(nil); !refusedFor(err, "-o is required") {
		t.Errorf("no -o: %v", err)
	}
	writeFile(t, filepath.Join(out, "usb", "root", apkDB), []byte("P:mesa\nV:26.2.1-r0\n\nP:gdm\nV:51.0-r3\n"))
	if err := packagesList([]string{"-o", "packages.txt"}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile("packages.txt"); err != nil || string(got) != "gdm 51.0-r3\nmesa 26.2.1-r0\n" {
		t.Errorf("packages.txt = %q, %v", got, err)
	}
}

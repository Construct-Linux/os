// Command image makes Construct's disks and boots them: apko's root filesystem, the kernel's signed
// modules, the firmware and image/rootfs merged into one tree - a later layer's file replacing an
// earlier one's - and baked; then QEMU boots it, a virtio GPU behind VNC and QMP to take
// screenshots with.
//
//	image disk  [-test]                         the baked root as an ext4 test disk, booted with the kernel given directly
//	image boot  [-usb] [-shots n]               boot it behind VNC; with -shots, a screenshot a second into _output/boot, then stop
//	image test  [-only a,b]                     boot the -test disk and drive the session (cmd/image/test.go)
//	image usb   [-test] [-append opt] [-version v]  the stick's baked root, in build/tools as root
//	image sign-efi -key ref -cert db.crt        on the host: the root's EFI programs signed for Secure Boot (cmd/image/usb.go)
//	image usb-seal -pcr-public pem -secureboot dir  the signed programs in the root, the root sealed and the kernel image, in build/tools
//	image sign-pcr -key ref                     on the host: sign the kernel image's PCR 11 policy (cmd/image/pcrsig.go)
//	image usb-join                              the kernel image with its signed policy, in build/tools
//	image usb-sign -key ref                     on the host: the kernel image signed under the stick's db certificate, and the release (cmd/image/usb.go)
//	image sign-release -key ref -pubring pgp [-dir d]  on the host: the release's SHA256SUMS.gpg, or its stick's (cmd/image/keys.go)
//	image secureboot-keys -dir dir -pk -kek -db  PK's, KEK's and db's certificates, once, and their variables, signed again
//	image release-key -key ref -o release.pgp   the release key's OpenPGP public key, once
//	image public-key -key ref -o pem            a key's public half
//	image packages-list -o packages.txt         the baked root's packages, a release asset
//	image release-version                       the next vYYYYMMDD.N, from the remote's tags (cmd/image/calver.go)
//	image release-log [-id i-...] [-file f]     follow a builder's log in the logs bucket (cmd/image/releaselog.go)
//	image release-notes -version v -packages f  a release's notes (cmd/image/notes.go)
//	image channel-index -channel c|-kind dl -key ref -version v -add|-withdraw | -resign  a channel's index with a release added or withdrawn, or signed again (cmd/image/channel.go)
//	image release publish|promote|withdraw -version v -bucket b -key ref | resign  a release published, promoted or withdrawn in the dist bucket and on GitHub, or every channel's index signed again (cmd/image/publish.go)
//	image packages missing|prune                the recipes packages/ lacks, a wave a line; builds no recipe makes out (cmd/image/packages.go)
//	image packages sources                      every recipe's git-checkout branch and tag on its remote (cmd/image/sources.go)
//	image lock write [-all] | index             the locks from apko's resolution, or Wolfi's lines bumped to its index (cmd/image/lock.go)
//	image cache pull|push                       the release builder's packages/, kernel, firmware and QEMU in S3 (cmd/image/cache.go)
//	image usb-disk                              the stick's disk from the signed release (cmd/image/usb.go)
//	image usb-xz                                the stick compressed for dl.<domain>, and its SHA256SUMS, for sign-release
//	image lifecycle -keys dir                   install, update and roll back in QEMU (cmd/image/lifecycle.go)
//	image lifecycle-release v1|v2|v3            the stick and the release usb last made, kept for the lifecycle
//	image run   [-usb] [-wait 30s] [-poweroff] -- <script>   boot, run script as root over vsock, stop (or power off)
//	image play  [-fresh] [-stick=false]          the stick in a window on the host, with a disk to install on
//	image dev-up | dev-down                                 the test stick booted and left running for theme-dev and type-dev, and stopped (cmd/image/dev.go)
//	image theme-dev -orchis dir -needles dir    the local Orchis checkout built into dev-up's machine, and the shell's views taken
//	image type-dev                              the type specimen and its rendering matrix, in dev-up's machine (cmd/image/typespec.go)
//	image needles-propose -needles dir          a pull request in the needles repository with the views the last run drew differently
//	image scan-report                           _output/scan/report.md from Grype's report, by severity (cmd/image/scanreport.go)
//	image forge                                 the forged sticks the lifecycle must refuse
//	image check-key <keyring>                   the release keyring holds Ed25519 signing keys only
//	image sums FILE...                          the digests, series and epoch a moved version brings with it, in a recipe or build/*.env
//	image check-lock rootfs.tar|initrd.tar      the root installs what its lock pins, and the recipes' packages, not Wolfi's
//	image check-splits                          every package in the root comes with its translations, every command with its manual
//	image growth                                no area grew since the base unless a commit's Grows: trailer says why (cmd/image/growth.go)
//	image mutate [package dir...]               the tests kill every mutant of the functions changed since the base (cmd/image/mutate.go)
//
// A key is a reference (internal/sign): a PEM file, or kms:<key> for one in AWS KMS.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Construct-Linux/os/internal/update"
)

const out = "_output"

func main() {
	os.Exit(command(os.Args[1:], os.Stderr))
}

// command runs the command args names and answers its exit status, saying on stderr what went
// wrong.
func command(args []string, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "usage: image <command> [flags]; the commands are listed in the package's doc (go doc ./cmd/image)")
		return 2
	}
	var err error
	switch args[0] {
	case "disk":
		err = disk(args[1:])
	case "boot":
		err = boot(args[1:])
	case "test":
		err = test(args[1:])
	case "usb":
		err = usb(args[1:])
	case "sign-efi":
		err = signEFI(args[1:])
	case "usb-seal":
		err = usbSeal(args[1:])
	case "sign-pcr":
		err = signPCR(args[1:])
	case "usb-join":
		err = usbJoin(args[1:])
	case "usb-sign":
		err = usbSign(args[1:])
	case "secureboot-keys":
		err = secureBootKeys(args[1:])
	case "usb-disk":
		err = usbDisk(args[1:])
	case "usb-xz":
		err = usbXZ(args[1:])
	case "lifecycle":
		err = lifecycle(args[1:])
	case "lifecycle-release":
		err = lifecycleRelease(args[1:])
	case "dev-up":
		err = devUp(args[1:])
	case "dev-down":
		err = devDown(args[1:])
	case "theme-dev":
		err = themeDev(args[1:])
	case "type-dev":
		err = typeDev(args[1:])
	case "needles-propose":
		err = needlesPropose(args[1:])
	case "scan-report":
		err = scanReport(args[1:])
	case "run":
		err = runIn(args[1:])
	case "forge":
		err = forge(args[1:])
	case "check-key":
		err = checkKey(args[1:])
	case "release-key":
		err = releaseKey(args[1:])
	case "sign-release":
		err = signRelease(args[1:])
	case "public-key":
		err = publicKey(args[1:])
	case "packages-list":
		err = packagesList(args[1:])
	case "release-version":
		err = releaseVersion(args[1:])
	case "release-log":
		err = releaseLog(args[1:])
	case "release-notes":
		err = releaseNotes(args[1:])
	case "channel-index":
		err = channelIndex(args[1:])
	case "release":
		err = releaseCmd(args[1:])
	case "packages":
		err = packagesCmd(args[1:])
	case "cache":
		err = cacheCmd(args[1:])
	case "play":
		err = play(args[1:])
	case "check-splits":
		err = checkSplits(filepath.Join(out, "rootfs.tar"))
	case "lock":
		err = lockCmd(args[1:])
	case "sums":
		err = sumsCmd(args[1:])
	case "check-lock":
		if len(args) != 2 {
			err = errors.New("check-lock rootfs.tar|initrd.tar")
		} else {
			err = checkLock(args[1])
		}
	case "growth":
		err = checkGrowth(".", os.Stdout)
	case "mutate":
		err = mutate(args[1:])
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		fmt.Fprintln(stderr, "image:", err)
		return 1
	}
	return 0
}

// checkKey refuses a release keyring with a signing key that is not Ed25519: the machine checks
// releases with gpg (systemd-sysupdate), which would take any key in it.
func checkKey(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("check-key <keyring>")
	}
	raw, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	_, err = update.ParseKeyring(raw)
	return err
}

package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/Construct-Linux/os/internal/update"
)

// transfersDir holds the systemd-sysupdate transfers writeTransfers makes, laid into the root.
var transfersDir = filepath.Join(out, "sysupdate")

// noUpdates is where a build that is not a release checks for updates: nowhere (.invalid), since
// only a release is ever offered to machines.
const noUpdates = "https://updates.construct.invalid"

// writeTransfers makes a set of transfers per channel, and the stick's, which differ in their
// source alone: each channel's are its own component (sysupdate.<channel>.d, which construct
// channel switches to), and the default channel's (update.DefaultChannel) also the default
// sysupdate component, since a machine's /etc/construct/channel, kept across updates, must name a
// component in every release the machine boots; the stick's read a stick's construct-update
// partition mounted at /run/construct/update - definitions construct-update@ names, not a
// component, which systemd-sysupdated would check while no stick is there. All are url-file sources: only those
// make systemd-sysupdate (through systemd-pull) check SHA256SUMS.gpg against import-pubring.pgp
// and each file against SHA256SUMS as it copies it - a regular-file source is taken unchecked.
// updates is where machines check for updates: the update CDN (infra updates.tf), each channel's
// index at <updates>/<channel>/, or noUpdates: one https URL and nothing else, refused otherwise -
// http is fetched in the clear, and after a newline systemd-sysupdate reads settings of the
// source's own, a Type=regular-file among them. The directory is made whole each time: the root
// lays all of it in, and what an earlier build wrote would ship with this one.
func writeTransfers(updates string) error {
	if u, err := url.Parse(updates); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.String() != updates {
		return fmt.Errorf("updates at %q (CONSTRUCT_UPDATE_URL): not one https URL with no user, query or fragment", updates)
	}
	if err := os.RemoveAll(transfersDir); err != nil {
		return err
	}
	sets := map[string]string{"usr/lib/construct/sysupdate-stick": "file:///run/construct/update"}
	for _, ch := range update.Channels {
		sets["usr/lib/sysupdate."+ch+".d"] = updates + "/" + ch
	}
	sets["usr/lib/sysupdate.d"] = updates + "/" + update.DefaultChannel
	for dir, url := range sets {
		full := filepath.Join(transfersDir, dir)
		if err := os.MkdirAll(full, 0o755); err != nil {
			return err
		}
		for name, body := range transfers(url) {
			if err := os.WriteFile(filepath.Join(full, name), []byte(body), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// transfers are a release's three files from url: the root's tree and the root, into the
// partitions of the slot the machine did not boot - labelled construct_<version>, with the
// UUIDs their names carry (@u), which the kernel image's command line names - and the kernel image
// last, onto the ESP with three tries: systemd-boot starts it at the next boot and falls back to
// the version that wrote it if it never reaches boot-complete.target (construct boot-check).
// The kernel image is written 0644: a mode without write is FAT's read-only attribute, and
// systemd-boot counts a try by renaming the file - it cannot rename a read-only one, and then
// counts nothing and never falls back.
func transfers(url string) map[string]string {
	header := "# Written by cmd/image (transfers.go): a release from " + url + ".\n"
	// The release's names, in systemd-sysupdate's patterns: @v its version, @u a partition's UUID.
	rootFile, verityFile, uki := update.Names("@v", "@u", "@u")
	label := update.Label("@v")
	partition := func(file, typ string) string {
		return header + fmt.Sprintf(`[Transfer]
ProtectVersion=%%A

[Source]
Type=url-file
Path=%s
MatchPattern=%s

[Target]
Type=partition
Path=auto
MatchPattern=%s
MatchPartitionType=%s
ReadOnly=yes
`, url, file, label, typ)
	}
	return map[string]string{
		"10-root-verity.transfer": partition(verityFile, "root-verity"),
		"20-root.transfer":        partition(rootFile, "root"),
		"90-uki.transfer": header + fmt.Sprintf(`[Transfer]
ProtectVersion=%%A

[Source]
Type=url-file
Path=%s
MatchPattern=%s

[Target]
Type=regular-file
Path=/EFI/Linux
PathRelativeTo=esp
MatchPattern=%[3]s+@l-@d.efi %[3]s+@l.efi %[2]s
Mode=0644
TriesLeft=3
TriesDone=0
InstancesMax=2
`, url, uki, label),
	}
}

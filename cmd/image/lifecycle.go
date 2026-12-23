package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Construct-Linux/os/internal/account"
	"github.com/Construct-Linux/os/internal/harness"
	"github.com/Construct-Linux/os/internal/qemu"
	"github.com/Construct-Linux/os/internal/update"
)

// lifecycle is a machine's life with Construct, in QEMU: installed from a stick onto its NVMe
// disk, booted from it, updated by plugging in the stick of the next release, and rolled back by
// systemd-boot from a release whose desktop never comes up - with what the person kept in /var and
// changed in /etc there all along. The sticks are three test builds, oldest first: task
// test:lifecycle makes them.
func lifecycle(args []string) error {
	fl := flag.NewFlagSet("lifecycle", flag.ExitOnError)
	// Where v1.raw, v2.raw and v3.raw (broken) are, and the machine's disk and variables go.
	dir := harness.LifecycleDir
	keys := fl.String("keys", "", "the test keys the sticks were signed with (task keygen:test)")
	_ = fl.Parse(args)
	if *keys == "" {
		return errors.New("lifecycle: -keys is required")
	}

	// Held before the last run's files are cleared: another run's machine may have them open.
	d, err := qemu.LockDir(out)
	if err != nil {
		return err
	}
	defer d.Unlock()
	if err := clearRun(dir); err != nil {
		return err
	}
	versions := map[string]string{}
	for _, v := range lifeReleases {
		b, err := os.ReadFile(filepath.Join(dir, v+".version"))
		if err != nil {
			return err
		}
		versions[v] = strings.TrimSpace(string(b))
	}
	_, pub, err := testKey()
	if err != nil {
		return err
	}
	nvme, vars, tpm := filepath.Join(dir, "nvme.raw"), filepath.Join(dir, "OVMF_VARS.fd"), filepath.Join(dir, "tpm")
	if err := qemu.Blank(nvme); err != nil {
		return err
	}
	if err := qemu.FreshVars(vars); err != nil {
		return err
	}
	r := &report{dir: dir}
	// The machine has a TPM, and every boot after the first of its disk is handed the person's
	// password as the TPM's PIN, as if typed: systemd-cryptsetup asks for it through libcryptsetup's
	// token plugin, which reads cryptsetup.luks2-pin. No passphrase credential: a TPM that refuses
	// leaves the boot waiting, and the check fails.
	l := &lifeRun{dir: dir, versions: versions,
		m: qemu.Machine{Memory: vmMemory, PubKey: pub, Vars: vars, NVMe: nvme, TPM: tpm, Dir: d,
			Credentials: []string{"cryptsetup.luks2-pin=" + lifecyclePassword}}}
	l.first = l.m
	l.first.Credentials = nil

	if ok, err := r.install(l); err != nil {
		return err
	} else if !ok {
		return r.write(nil)
	}
	if ok, err := r.firstBoot(l); err != nil {
		return err
	} else if !ok {
		return r.write(nil)
	}
	if !r.securityKey(l.m, l.first, dir) {
		return r.write(nil)
	}
	if ok, err := r.refuseForged(l); err != nil {
		return err
	} else if !ok {
		return r.write(nil)
	}
	// The test release key the sticks were signed with signs the channels' indexes too.
	cdn, err := newUpdateCDN(dir, versions, filepath.Join(*keys, "release.pem"), filepath.Join(*keys, "release.pgp"))
	if err != nil {
		return err
	}
	defer cdn.srv.Close()
	if !r.urlUpdate(l, cdn) {
		return r.write(nil)
	}
	v, g, s3, err := r.rollback(l)
	if err != nil {
		return err
	}
	if v == nil {
		return r.write(nil)
	}
	r.factoryReset(l, g)
	// What the machine says of itself is read while it runs; its power-off is a check of its own.
	r.system(g)
	r.poweredOff("the reset machine powers off", v, g)
	err = r.write(nil)
	_ = os.Remove(s3)
	return err
}

// lifeReleases are the releases task test:lifecycle builds for a run, oldest first: each one's
// stick <v>.raw, its version <v>.version and its release <v>.release (lifecycleRelease).
var lifeReleases = []string{"v1", "v2", "v3"}

// lifecycleRelease keeps the stick task usb last made, and its release, as the lifecycle's release
// name: <name>.raw, <name>.version and <name>.release in the lifecycle's directory. The release is
// the one usb-sign wrote (currentRelease): two would be no build's, and none is guessed between.
func lifecycleRelease(args []string) error {
	if len(args) != 1 || !slices.Contains(lifeReleases, args[0]) {
		return fmt.Errorf("lifecycle-release: name one of %v", lifeReleases)
	}
	name, dir := args[0], harness.LifecycleDir
	version, err := currentRelease()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	rel := filepath.Join(dir, name+".release")
	if err := os.RemoveAll(rel); err != nil {
		return err
	}
	if err := run("cp", "--sparse=always", filepath.Join(out, "usb", "disk.raw"), filepath.Join(dir, name+".raw")); err != nil {
		return err
	}
	if err := run("cp", "-r", releaseDir(version), rel); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name+".version"), []byte(version+"\n"), 0o644)
}

// clearRun takes out of dir what an earlier run left - its report, screens and logs, the machine's
// disk, TPM and key, the sticks' copies - and keeps the releases and image forge's sticks: a run that
// stops before its report would otherwise leave the last one's, which reads as its own.
func clearRun(dir string) error {
	keep := map[string]bool{}
	for _, v := range lifeReleases {
		keep[v+".raw"], keep[v+".version"], keep[v+".release"] = true, true, true
	}
	for _, f := range forgeries {
		keep["v2-"+f.name+".raw"] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// The file the person keeps in /var and the one they change in /etc (firstBoot writes "kept" in
// each), which an update and a rollback keep and a factory reset takes away.
const (
	varMarker = "/var/home/" + lifecycleUser + "/marker"
	etcMarker = "/etc/construct-marker"
)

// kept checks, as name, that both markers are still there.
func (r *report) kept(g *guest, name string) {
	kept, _ := g.run(`cat `+varMarker+` `+etcMarker, "")
	r.add(name, strings.Count(kept, "kept") == 2, oneLine(kept))
}

// kernelImages lists the ESP's kernel images as systemd-boot finds them: construct_<version>.efi,
// with +<tries left>[-<tries done>] while its boots are counted.
func (g *guest) kernelImages() (string, error) {
	return g.run(`ls /boot/EFI/Linux/`, "")
}

// lifeRun is what a lifecycle's steps share: where its files are, the releases' versions, and the
// installed machine, m handed the person's password and first without it, as a person boots it.
type lifeRun struct {
	dir      string
	versions map[string]string
	m, first qemu.Machine
}

// stick is a 32 GB copy of a release's image, one per boot that plugs it in: removed once that
// boot is over, or the copies fill the host's disk.
func (l *lifeRun) stick(v string) (string, error) {
	s := filepath.Join(l.dir, v+".stick")
	return s, qemu.StickCopy(filepath.Join(l.dir, v+".raw"), s)
}

// boot boots the installed machine, its password handed over, with sticks plugged in.
func (l *lifeRun) boot(sticks ...string) (*qemu.VM, *guest, error) {
	m := l.m
	m.Sticks = sticks
	return bootGuest(m, 5*time.Minute)
}

// install is step 1: the live stick installs onto the NVMe disk. It reports whether the install
// ended, for the steps after it.
func (r *report) install(l *lifeRun) (bool, error) {
	s1, err := l.stick("v1")
	if err != nil {
		return false, err
	}
	v, g, err := l.boot(s1)
	if err != nil {
		return false, err
	}
	start := time.Now()
	// As a person installs: the graphical installer's command, from the live session it runs in
	// - pkexec, which the session's polkit rule lets through, construct install --json, the password
	// on standard input - read from the stick it runs from.
	outs, err := g.installAsTheInstaller()
	r.save("install.txt", outs)
	if err != nil {
		// The live session's screen when the install did not end: a password asked, a dialog.
		_ = v.PNG(filepath.Join(l.dir, "install.png"))
	}
	// Its records as the graphical installer reads them, by their steps.
	said, rerr := installRecords(outs)
	if err == nil {
		err = rerr
	}
	// How long an install takes is part of what it is: the person waits on it.
	if said == "" {
		said = lastLine(outs)
	}
	r.add("install", err == nil, fmt.Sprintf("%s in %s%s", oneLine(said), time.Since(start).Round(time.Second), errText(err)))
	r.add("a recovery key is shown", strings.Contains(said, `"recovery_key":"`) && !strings.Contains(said, `"recovery_key":""`), "")
	r.poweredOff("the live session powers off", v, g)
	_ = os.Remove(s1)
	return err == nil, nil
}

// firstBoot is step 2: the machine boots its disk. The boot waits for the person's password, typed
// at the prompt - the TPM's PIN - then v1, /var on the NVMe and encrypted, and what the person
// keeps. It reports whether the password opened the disk.
func (r *report) firstBoot(l *lifeRun) (bool, error) {
	dir, versions := l.dir, l.versions
	v, err := l.first.Start()
	if err != nil {
		return false, err
	}
	g := &guest{cid: v.CID}
	// The outro goes back into the loop once the password is in, so the grid is there before GDM:
	// eight screens half a second apart, since when it starts depends on the TPM's unlock.
	asked, err := typeSecret(v, g, dir, "password", lifecyclePassword, 8)
	r.add("the disk asks for the password", asked, "screen: password.png")
	r.add("the password opens the disk", err == nil, errText(err))
	if err != nil {
		_ = v.Stop()
		return false, nil
	}
	running := g.version()
	r.add("boot the disk", running == versions["v1"], "running "+running)
	r.plymouthPrompt(g, dir)
	r.secureBoot(g)
	r.efiPrograms(g)
	src, _ := g.run(`awk '$2=="/var"{print $1}' /proc/mounts; cryptsetup status var | grep -E 'type|device'`, "")
	r.add("/var on the disk, encrypted", strings.Contains(src, "/dev/mapper/var") && strings.Contains(src, "LUKS2") && strings.Contains(src, "nvme0n1p6"), oneLine(src))
	r.cryptFlags(g, "/var's mapping has crypttab's flags")
	slots, _ := g.run(`systemd-cryptenroll /dev/nvme0n1p6`, "")
	r.add("the TPM, the password and the recovery key open it", strings.Contains(slots, "tpm2") && strings.Contains(slots, "password") && strings.Contains(slots, "recovery"), oneLine(slots))
	lang, _ := g.run(`cat /etc/locale.conf /etc/vconsole.conf; ls /boot/loader/credentials/; journalctl -b -o cat -u construct-boot-language.service | tail -2`, "")
	r.add("the person's language and keyboard, at boot too", strings.Contains(lang, "LANG=es_ES.UTF-8") && strings.Contains(lang, "XKBLAYOUT=es") &&
		strings.Contains(lang, "construct.vconsole.cred") && strings.Contains(lang, "construct.plymouth.cred") &&
		strings.Contains(lang, "Finished") && !strings.Contains(lang, "Failed"), oneLine(lang))
	unlocked, why := tpmUnlocked(g)
	r.add("the TPM unlocked it", unlocked, why)
	_, err = g.run(`echo kept > `+varMarker+` && echo kept > `+etcMarker, "")
	r.add("keep a file in /var and one in /etc", err == nil, errText(err))
	r.person(g)
	ok, detail := g.waitUnit2Active("boot-complete.target", 5*time.Minute)
	r.add("v1 comes up", ok, detail)
	r.noSplash(v, g, dir, "construct_"+versions["v1"]+".efi")
	r.poweredOff("v1 powers off", v, g)
	return true, nil
}

// refuseForged is step 3: sticks that are not a release its key signed are refused, and change
// nothing. The first is plugged in at boot, as a stick left in the machine is; the others into the
// running machine, one after another, as a person plugs one in, and pulled out once refused. Each
// is image forge's own, not a copy: the machine boots none of them, keeps their partitions out of
// udisks and mounts their construct-update read-only. It reports whether the machine booted.
func (r *report) refuseForged(l *lifeRun) (bool, error) {
	stick := func(forgery string) string { return filepath.Join(l.dir, "v2-"+forgery+".raw") }
	v, g, err := l.boot(stick(forgeries[0].name))
	if err != nil {
		r.add("refuse a stick: "+forgeries[0].name, false, err.Error())
		return false, nil
	}
	for i, f := range forgeries {
		// The units that ended before this stick was plugged in are the sticks' before it.
		after, id := 0, "forged-"+f.name
		if i > 0 {
			ends, err := g.updateEnds()
			if err == nil {
				var abs string
				if abs, err = filepath.Abs(stick(f.name)); err == nil {
					err = v.PlugUSB(id, abs)
				}
			}
			if err != nil {
				r.add("refuse a stick: "+f.name, false, err.Error())
				continue
			}
			after = len(ends)
		}
		u := g.waitUpdate(15*time.Minute, after)
		esp, err := g.kernelImages()
		// Refused by systemd-pull for what the stick forges: a unit that never ran, failed before
		// it read the stick (its mount), or refused it for something else tried nothing of this.
		why := u.refusal(f.refusal)
		refused := why != "" && err == nil && !strings.Contains(esp, l.versions["v2"]) && g.version() == l.versions["v1"]
		detail := u.detail()
		if why != "" {
			detail = u.unit + ": " + why
		}
		r.add("refuse a stick: "+f.name, refused, detail+"; ESP: "+oneLine(esp)+errText(err))
		if i > 0 {
			_ = v.UnplugUSB(id)
		}
	}
	r.poweredOff("v1 powers off with the forged sticks in", v, g)
	return true, nil
}

// urlUpdate is step 4: v2 comes from its channel - the update CDN, played by an HTTP server on
// this host, which the channels' transfers are pointed at - by the daily timer's service. The
// machine follows testing from its install; told to follow stable, which lists v1 alone, it finds
// nothing newer, nor does GNOME Software's systemd-sysupdated; back on testing, the default, it
// takes v2, each file through a redirect as from the CDN to GitHub. It reports whether the machine
// booted and came back from the reboot into v2.
func (r *report) urlUpdate(l *lifeRun, cdn *updateCDN) bool {
	dir, versions := l.dir, l.versions
	url := cdn.url
	v, g, err := l.boot()
	if err != nil {
		r.add("boot for the URL update", false, err.Error())
		return false
	}
	// Each channel's transfers, as /etc's copies read from the test CDN: its address for the
	// build's, the channel still the path's last part. The default component is the followed
	// channel's, linked in /run (construct channel), which a copy in /etc would outrank.
	_, err = g.run(`for d in /usr/lib/sysupdate.*.d; do e=/etc/${d#/usr/lib/}; mkdir -p $e && for f in $d/*.transfer; do `+
		`sed "s|^Path=https://[^/]*/|Path=`+url+`/|" "$f" > $e/$(basename "$f") || exit 1; done; done`, "")
	r.add("point the channels at the test CDN", err == nil, url+errText(err))
	outs, err := g.run(`construct channel`, "")
	r.add("testing is the default", err == nil && strings.HasPrefix(outs, "testing (of"), oneLine(outs)+errText(err))
	_, err = g.run(`construct channel stable && systemctl start construct-update.service`, "")
	esp, lsErr := g.kernelImages()
	err = errors.Join(err, lsErr)
	r.add("stable has nothing newer", err == nil && !strings.Contains(esp, versions["v2"]), oneLine(esp)+errText(err))
	// GNOME Software updates through systemd-sysupdated's host target, the default component,
	// which its start makes the followed channel's again, as after a boot.
	outs, err = g.run(`rm -rf /run/sysupdate.d && systemctl restart systemd-sysupdated.service && /usr/lib/systemd/systemd-sysupdate --no-pager list`, "")
	r.add("GNOME Software's updates follow stable", err == nil && strings.Contains(outs, versions["v1"]) && !strings.Contains(outs, versions["v2"]), oneLine(outs)+errText(err))
	// Back on the default, the file is gone: what follows comes through the default component.
	outs, err = g.run(`construct channel testing && construct channel && ! test -e /etc/construct/channel`, "")
	r.add("follow testing", err == nil && strings.HasPrefix(outs, "following testing") && strings.Contains(outs, "\ntesting (of"), oneLine(outs)+errText(err))
	_, err = g.run(`systemctl start construct-update.service`, "")
	outs, _ = g.run(`journalctl -b --no-pager -o cat -u construct-update.service | tail -3`, "")
	r.add("v2 downloads from testing", err == nil, oneLine(outs)+errText(err))
	r.add("its files came through redirects", cdn.redirects.Load() >= 3, fmt.Sprintf("%d redirects", cdn.redirects.Load()))
	esp, _ = g.kernelImages()
	r.add("v2 is counted on the ESP", strings.Contains(esp, "construct_"+versions["v2"]+"+3"), oneLine(esp))
	// A user manager with no desktop, as a person's sudo or ssh starts: the notice is not its to show.
	_, _ = g.run(`systemctl start user@0.service`, "")
	mark, _ := g.run(`cat /run/construct/reboot-required`, "")
	r.add("the person is told to reboot", strings.TrimSpace(mark) == versions["v2"], "reboot-required: "+oneLine(mark))
	// Told once: the mark stays until the reboot, and a path unit whose service went inactive
	// fires again while it does - a new notice each time, until the trigger limit fails the path.
	// A notice that did not come again is no condition to wait for: ten seconds is longer than the
	// path takes to hit its limit (2 s). The user manager's lines are matched by USER_UNIT: --user-unit, run as root, also asks for
	// root's UID, and found none.
	told, _ := g.run(`sleep 10; `+asUser(lifecycleUser, account.FirstUID)+`systemctl --user is-failed construct-reboot-notice.path; `+
		`journalctl -b -o cat USER_UNIT=construct-reboot-notice.service | grep -c '^Starting '`, "")
	once := strings.Join(strings.Fields(told), " ") == "active 1"
	r.add("the reboot notice is shown once", once, "path, notices: "+oneLine(told))
	if !once {
		// The path unit's and the notice's own account, and what the path is watched through.
		why, _ := g.run(`ls -ld /run/construct /run/construct/reboot-required; `+
			asUser(lifecycleUser, account.FirstUID)+`systemctl --user status --no-pager construct-reboot-notice.path construct-reboot-notice.service; `+
			`journalctl -b --no-pager -o short-monotonic --user-unit construct-reboot-notice.path --user-unit construct-reboot-notice.service | tail -30`, "")
		r.save("reboot-notice.txt", why)
	}
	err = g.reboot()
	if err == nil {
		err = g.wait(5 * time.Minute)
	}
	if err != nil {
		// What the screen shows where the boot stopped: a prompt, an emergency shell.
		_ = v.PNG(filepath.Join(dir, "reboot-v2.png"))
		r.add("reboot into v2", false, err.Error()+"; screen: reboot-v2.png")
		_ = v.Stop()
		return false
	}
	running := g.version()
	r.add("reboot into v2", running == versions["v2"], "running "+running)
	r.kept(g, "kept across the update")
	// A map of /etc/ld.so.cache in systemd-shutdown pinned the /etc overlay and, under it, /var's
	// ext4, and the next boot replayed its journal (bake keeps the cache in /usr/lib).
	replayed, _ := g.run(`journalctl -b -k --no-pager | grep -c 'EXT4-fs (dm-[0-9]*): recovery complete'`, "")
	r.add("the reboot left /var clean", strings.TrimSpace(replayed) == "0", "journal replays at this boot: "+oneLine(replayed))
	ok, detail := g.waitUnit2Active("boot-complete.target", 5*time.Minute)
	r.add("v2 comes up", ok, detail)
	// systemd-bless-boot renames the kernel image once the target is reached.
	_, blessing := g.waitUnit2Active("systemd-bless-boot.service", time.Minute)
	esp, _ = g.kernelImages()
	r.add("v2 is blessed", strings.Contains(esp, "construct_"+versions["v2"]+".efi"), oneLine(esp)+"; "+blessing)
	r.poweredOff("v2 powers off", v, g)
	return true
}

// rollback is step 5: v3's desktop never comes up: three tries, then systemd-boot falls back to v2
// by itself. It leaves the machine running for the factory reset, with v3's stick still plugged
// in, and answers no machine when the boot with the stick failed.
func (r *report) rollback(l *lifeRun) (*qemu.VM, *guest, string, error) {
	versions := l.versions
	s3, err := l.stick("v3")
	if err != nil {
		return nil, nil, "", err
	}
	v, g, err := l.boot(s3)
	if err != nil {
		r.add("boot with v3's stick", false, err.Error())
		return nil, nil, "", nil
	}
	u := g.waitUpdate(15*time.Minute, 0)
	r.add("v3's stick updates", u.ok, u.detail())
	if !u.ended {
		// Whether the stick's partition was seen and its unit started, and where it stopped.
		why, _ := g.run(`lsblk -o NAME,PARTLABEL,SIZE; systemctl list-units --all --no-pager 'construct-update*'; `+
			`for d in $(lsblk -nro NAME,PARTLABEL | awk '$2 == "construct-update" {print $1}'); do udevadm info /dev/$d | grep -E 'SYSTEMD|PARTNAME|TAGS'; done; `+
			`journalctl -b --no-pager -o short-monotonic -u 'construct-update@*' | tail -40`, "")
		r.save("stick-update.txt", why)
	}
	// The machine already runs v2: only a reboot makes the v2 it then answers with a rollback.
	err = g.reboot()
	if err == nil {
		until(20*time.Minute, 10*time.Second, func() bool {
			return g.wait(30*time.Second) == nil && //nomutant:arithmetic-base until asks again 10 s on, and what rollback reports is read after the loop: this wait only lets it see a guest that came up a little sooner
				g.version() == versions["v2"] && g.uptimeOver(20*time.Second)
		})
	}
	running := g.version()
	r.add("v3 rolls back to v2", err == nil && running == versions["v2"], "running "+running+errText(err))
	esp, _ := g.kernelImages()
	r.add("v3 is marked bad", strings.Contains(esp, "construct_"+versions["v3"]+"+0-3"), oneLine(esp))
	r.kept(g, "kept across the rollback")
	return v, g, s3, nil
}

// factoryReset is step 7: a factory reset, as systemd asks for one: the machine reboots, its /var
// made anew in the initrd - the release kept, the person and what they kept gone - and GDM opens
// GNOME's Initial Setup for the machine's new person.
func (r *report) factoryReset(l *lifeRun, g *guest) {
	_, _ = g.run(`systemctl start --no-block factory-reset.target`, "")
	// It runs the release it ran before: only going down says it reset.
	err := errors.New("the guest still answered 3m0s after the factory reset was asked")
	if g.waitGone(3 * time.Minute) {
		err = g.wait(10 * time.Minute)
	}
	running := g.version()
	r.add("factory reset reboots", err == nil && running == l.versions["v2"], "running "+running+errText(err))
	// Whether the guest answered is the last command's status: cat fails on the marker it should not find.
	gone, err := g.run(`ls /var/home/; getent passwd `+lifecycleUser+`; cat `+etcMarker+` 2>&1; true`, "")
	r.add("factory reset forgets the person", err == nil && !strings.Contains(gone, lifecycleUser) && !strings.Contains(gone, "kept"), oneLine(gone)+errText(err))
	setup, sessions := g.waitSession("gnome-initial-setup", 2*time.Minute)
	r.add("initial setup for the new person", setup, "sessions: "+oneLine(sessions))
}

// lifecycleKeyPIN is the security key's PIN: another secret than the person's password, as a
// YubiKey's is.
const lifecycleKeyPIN = "482913"

// securityKey runs step 2b on the installed machine m (first is it without the password's
// credential, as a person boots it): a new key plugged in, added from the running system by
// construct key with the person's password and the PIN it gives the key - opening the disk and
// signing them in - then the boots with and without it. It reports whether the machine still boots for the steps after it. A QEMU without CanoKey
// has no key to plug in, and says so.
func (r *report) securityKey(m, first qemu.Machine, dir string) bool {
	if !qemu.HasCanoKey() {
		r.skip("a security key opens the disk", "this host's QEMU has no CanoKey (built without libcanokey-qemu)")
		return true
	}
	key := filepath.Join(dir, "canokey")
	_ = os.Remove(key)
	withKey := m
	withKey.SecurityKey = key
	v, g, err := bootGuest(withKey, 5*time.Minute)
	if err != nil {
		r.add("boot with a security key not yet enrolled", false, err.Error())
		return false
	}
	// A new key, no PIN yet, added as the app adds it: construct key, the password and then the PIN
	// on its standard input; construct gives the key the PIN before it enrolls it.
	enroll, err := g.run(`dev=$(fido2-token -L | grep -m1 -i canokey | cut -d: -f1) && `+
		`printf '%s\n%s\n' '`+lifecyclePassword+`' '`+lifecycleKeyPIN+`' | timeout 120 construct key add --device $dev --name YubiKey --user `+lifecycleUser+` --pin-file - 2>&1; `+
		`rc=$?; fido2-token -I $dev | grep options; systemd-cryptenroll /dev/nvme0n1p6; construct key list; exit $rc`, "")
	r.add("enroll a security key", err == nil && strings.Contains(enroll, "fido2") && strings.Contains(enroll, "YubiKey\t"+lifecycleUser+"\topens the disk") &&
		strings.Contains(enroll, " clientPin"),
		oneLine(enroll)+errText(err))
	// The key signs the person in where sudo asks: a wrong password, and the touch lets them in.
	sudo, err := g.run(`runuser -u `+lifecycleUser+` -- sh -c 'echo wrong | sudo -S -k true' 2>&1; echo rc=$?`, "")
	r.add("the key's touch is sudo's password", err == nil && strings.HasSuffix(strings.TrimSpace(sudo), "rc=0"), oneLine(sudo)+errText(err))
	// And where polkit asks, in the service its socket starts, which reaches the key's hidraw.
	pk := g.polkitAuth("wrong")
	r.add("the key's touch is polkit's password", pk.ok, pk.detail)
	// An SSH key that lives on the security key, made as the person makes one: OpenSSH's built-in
	// FIDO (recipes/openssh), which Wolfi's build had not.
	sk, err := g.run(`runuser -u `+lifecycleUser+` -- sh -c 'rm -f /tmp/id_sk*; timeout 60 ssh-keygen -q -t ed25519-sk -N "" -f /tmp/id_sk </dev/null 2>&1; echo rc=$?; head -c 40 /tmp/id_sk.pub'`, "")
	r.add("an SSH key on the security key", err == nil && strings.Contains(sk, "rc=0") && strings.Contains(sk, "sk-ssh-ed25519@openssh.com"), oneLine(sk)+errText(err))
	r.poweredOff("v1 powers off after the key's enrolment", v, g)

	keyBoot := first
	keyBoot.SecurityKey = key
	if v, err = keyBoot.Start(); err != nil {
		r.add("boot with the security key", false, err.Error())
		return false
	}
	g = &guest{cid: v.CID}
	// The key's PIN is no password: had the boot asked for the password, this would not open it.
	asked, err := typeSecret(v, g, dir, "key-pin", lifecycleKeyPIN, 0)
	r.add("the disk asks for the key's PIN", asked, "screen: key-pin.png")
	r.add("the key's PIN and a touch open the disk", err == nil, errText(err))
	if err != nil {
		_ = v.Stop()
		return false
	}
	used, _ := g.run(`journalctl -b -q -o cat -u systemd-cryptsetup@var.service -p err; echo end`, "")
	if strings.TrimSpace(used) != "end" {
		// The whole unit's words: which attempt, which token, and what opened /var in the end.
		used, _ = g.run(`journalctl -b -q -o short-monotonic -u systemd-cryptsetup@var.service`, "")
	}
	r.add("no error opening it with the key", strings.TrimSpace(used) == "end", oneLine(used))
	r.cryptFlags(g, "the key's mapping has crypttab's flags")
	// No password was typed, and the keyring is open all the same, once GDM logged the person in.
	g.waitSession(lifecycleUser, 2*time.Minute)
	keyring, _ := g.run(keyringRoundTrip(lifecycleUser, account.FirstUID), "")
	r.add("the login keyring is open after the key", strings.TrimSpace(keyring) == "kept", oneLine(keyring))
	r.poweredOff("v1 powers off after opening with the key", v, g)

	v, g, err = bootGuest(m, 5*time.Minute)
	if err != nil {
		r.add("the password opens it without the key", false, err.Error())
		return false
	}
	without, _ := g.run(`systemctl is-active systemd-cryptsetup@var.service; journalctl -b -q -o cat -u systemd-cryptsetup@var.service -p err; echo end`, "")
	r.add("the password opens it without the key", strings.TrimSpace(without) == "active\nend", oneLine(without))
	// Without the key pam_u2f steps aside: sudo takes the password, and says nothing of the key.
	sudo, _ = g.run(`runuser -u `+lifecycleUser+` -- sh -c "echo '`+lifecycleNewPassword+`' | sudo -S -k true" 2>&1; echo rc=$?; journalctl -b -q -o cat -p warning -t sudo; echo end`, "")
	r.add("sudo takes the password without the key", strings.HasSuffix(strings.TrimSpace(sudo), "rc=0\nend") && !strings.Contains(sudo, "pam_u2f"), oneLine(sudo))
	pk = g.polkitAuth(lifecycleNewPassword)
	r.add("polkit takes the password without the key", pk.ok, pk.detail)
	r.poweredOff("v1 powers off after opening with the password", v, g)
	return true
}

// poweredOff powers the machine off as a person does, and checks that it did: a shutdown that hung
// until its power was cut is the person's to see, and the next boot of the disk would replay what
// it left without a word.
func (r *report) poweredOff(check string, v *qemu.VM, g *guest) {
	err := powerOff(v, g)
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	r.add(check, err == nil, detail)
}

// polkitResult is how polkitAuth's authentication ended.
type polkitResult struct {
	ok     bool
	detail string
}

// polkitAuth has the person run pkexec as root, answering its password prompt with answer, and
// reports whether polkit let it through by the helper its socket starts: the helper is no longer
// setuid (cmd/image/setuid.go), so a pass through it is a pass through the socket, which counts
// the connection. pkexec, with no agent in the person's session, asks on its terminal, which
// script gives it; the answer comes once the prompt is up, since the prompt flushes what was typed
// before it.
func (g *guest) polkitAuth(answer string) polkitResult {
	out, err := g.run(`before=$(systemctl show -P NAccepted polkit-agent-helper.socket); `+
		`(sleep 10; printf '%s\n' '`+answer+`') | runuser -u `+lifecycleUser+` -- timeout 60 script -qec 'pkexec /usr/bin/id -u' /dev/null 2>&1; echo rc=$?; `+
		`echo accepted=$(( $(systemctl show -P NAccepted polkit-agent-helper.socket) - before )); stat -c %A /usr/lib/polkit-1/polkit-agent-helper-1`, "")
	// pkexec's id -u answers root's uid on the terminal, a line ending in a carriage return and
	// starting with the colour reset the text agent writes after its banner's newline.
	root := false
	for _, line := range strings.Split(out, "\n") {
		root = root || strings.TrimPrefix(strings.TrimSpace(line), "\x1b[0m") == "0"
	}
	ok := err == nil && root && strings.Contains(out, "rc=0") && strings.Contains(out, "accepted=1\n") &&
		strings.Contains(out, "-rwxr-xr-x")
	return polkitResult{ok: ok, detail: oneLine(out) + errText(err)}
}

// updateEnd is how the construct-update@ unit a plugged stick started ended: whether it did, and
// well, systemd's line for it, and what was logged in the unit until then - systemd-sysupdate's
// words, systemd-pull's and gpg's, and systemd's own of the unit.
type updateEnd struct {
	ended, ok bool
	unit, log string
}

func (u updateEnd) detail() string {
	if !u.ended {
		return "no construct-update@ unit ended"
	}
	// What its programs said last: systemd's own lines name the unit.
	var said []string
	for _, line := range strings.Split(u.log, "\n") {
		if line != "" && !strings.HasPrefix(line, "construct-update@") && !strings.HasPrefix(line, "Starting Update") {
			said = append(said, line)
		}
	}
	return u.unit + ": " + oneLine(strings.Join(said[max(0, len(said)-3):], " "))
}

// refusal is the line in which the unit refused its stick in words that contain why, or "" when it
// did not.
func (u updateEnd) refusal(why string) string {
	if !u.ended || u.ok {
		return ""
	}
	for _, line := range strings.Split(u.log, "\n") {
		if strings.Contains(line, why) {
			return line
		}
	}
	return ""
}

// waitUpdate waits for the construct-update@ unit a plugged stick started to end: the next to end
// at this boot after the first after, which other sticks' units were.
func (g *guest) waitUpdate(d time.Duration, after int) updateEnd {
	var end updateEnd
	until(d, 3*time.Second, func() bool {
		ends, err := g.updateEnds()
		if err != nil || len(ends) <= after {
			return false
		}
		end = ends[after]
		return true
	})
	return end
}

// updateEnds are the construct-update@ units that ended at this boot, in order. It reads the
// journal - a oneshot that already ended is unloaded, and no longer listed - and every line of the
// units': systemd-pull, which says why a stick is refused, logs as itself.
func (g *guest) updateEnds() ([]updateEnd, error) {
	journal, err := g.run(`journalctl -b --no-pager -o cat -u 'construct-update@*'`, "")
	return updateEnds(journal), err
}

// updateEnds are the construct-update@ units that ended in journal, their units' journal as
// journalctl -o cat prints it: each ends at systemd's line saying it finished or failed, and logged
// what came after the one before.
func updateEnds(journal string) []updateEnd {
	var ends []updateEnd
	var log []string
	for _, line := range strings.Split(journal, "\n") {
		ok := strings.HasPrefix(line, "Finished Update")
		if !ok && !strings.HasPrefix(line, "Failed to start Update") {
			log = append(log, line)
			continue
		}
		ends = append(ends, updateEnd{ended: true, ok: ok, unit: line, log: strings.Join(log, "\n")})
		log = nil
	}
	return ends
}

// updateCDN is the update CDN (infra updates.tf) on this host, where a guest reaches it at
// 10.0.2.2 (QEMU's user network): each channel's index, signed with the test release key, and each
// release file as a redirect to where it is - a path of this server, as the CDN's own
// releases/<version>/.
type updateCDN struct {
	srv       *http.Server
	url       string
	redirects atomic.Int32
}

// newUpdateCDN serves stable listing v1 and testing listing v1 and v2, from the releases in dir:
// each index made and signed as image release makes one, by channel-index from the releases'
// signed SHA256SUMS, but held to the test release key, pubring, rather than the repository's.
func newUpdateCDN(dir string, versions map[string]string, keyRef, pubring string) (*updateCDN, error) {
	root := filepath.Join(dir, "cdn")
	if err := os.RemoveAll(root); err != nil {
		return nil, err
	}
	for ch, vs := range map[string][]string{"stable": {"v1"}, "testing": {"v1", "v2"}} {
		at := filepath.Join(root, ch)
		for i, v := range vs {
			from := []string{"-current", filepath.Join(at, "SHA256SUMS")}
			if i == 0 {
				from = []string{"-new"}
			}
			c, err := indexArgs(append(from, "-channel", ch, "-key", keyRef, "-add", filepath.Join(dir, v+".release", "SHA256SUMS"), "-version", versions[v], "-o", at))
			if err == nil {
				err = writeIndex(c, pubring)
			}
			if err != nil {
				return nil, fmt.Errorf("%s's index: %w", ch, err)
			}
		}
	}
	// What is served is what the indexes list and nothing else, each file by the name a request
	// gives, to a path made here from the release's own list: a request's text never reaches the
	// disk.
	slots, files := map[string]string{}, map[string]string{}
	for _, v := range []string{"v1", "v2"} {
		b, err := os.ReadFile(filepath.Join(dir, v+".release", "SHA256SUMS"))
		if err != nil {
			return nil, err
		}
		sums, err := update.ParseSums(b)
		if err != nil {
			return nil, err
		}
		rel, err := update.Find(sums)
		if err != nil {
			return nil, err
		}
		for _, a := range []update.Artifact{rel.Root, rel.Verity, rel.UKI} {
			slots[a.Name] = v
			files[a.Name] = filepath.Join(dir, v+".release", a.Name)
		}
	}
	c := &updateCDN{}
	indexes := http.FileServer(http.Dir(root))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) == 2 && parts[0] != "assets" {
			if slot, ok := slots[parts[1]]; ok {
				c.redirects.Add(1)
				http.Redirect(w, r, "/assets/"+slot+"/"+parts[1], http.StatusFound)
				return
			}
		}
		if len(parts) == 3 && parts[0] == "assets" && slots[parts[2]] == parts[1] {
			http.ServeFile(w, r, files[parts[2]])
			return
		}
		indexes.ServeHTTP(w, r)
	})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	c.srv = &http.Server{Handler: handler}
	go func() { _ = c.srv.Serve(l) }()
	c.url = fmt.Sprintf("http://10.0.2.2:%d", l.Addr().(*net.TCPAddr).Port)
	return c, nil
}

// The person test:lifecycle installs for.
const (
	lifecycleUser     = "ada"
	lifecyclePassword = "correct horse battery staple"
	// lifecycleNewPassword is the one the person changes theirs to (person), before the security
	// key's step: the disk still opens with the first, which LUKS keeps, and sudo takes this one.
	lifecycleNewPassword = "quiet lantern harbor seven"
	// lifecycleHostname is the name the person gives the machine, which it has from its first boot.
	lifecycleHostname = "ada-x9"
)

// person checks who an installed machine is for: logged in once their password opened /var, no live
// user, and sudo asks for their password and takes it.
func (r *report) person(g *guest) {
	// The password opened /var at boot: GDM logs the person in, and there is no live user.
	in, sessions := g.waitSession(lifecycleUser, 2*time.Minute)
	r.add("logged in at boot", in && !slices.Contains(sessionUsers(sessions), "live"), "sessions: "+oneLine(sessions))
	name, _ := g.run(`hostnamectl hostname`, "")
	r.add("the computer's name", strings.TrimSpace(name) == lifecycleHostname, "hostname: "+oneLine(name))
	// Their login keyring has no password of its own (construct clearKeyring): open once GDM logs
	// them in, an app keeps and reads a secret with no prompt.
	keyring, _ := g.run(keyringRoundTrip(lifecycleUser, account.FirstUID), "")
	r.add("the login keyring is open", strings.TrimSpace(keyring) == "kept", oneLine(keyring))
	noPw, _ := g.run(`sudo -u `+lifecycleUser+` sudo -n true 2>&1; echo rc=$?`, "")
	// 1 is sudo refusing for want of the password; 126 and 127 are a sudo that could not run.
	r.add("sudo asks for the password", strings.HasSuffix("\n"+strings.TrimSpace(noPw), "\nrc=1"), oneLine(noPw))
	withPw, _ := g.run(`printf '%s\n' '`+lifecyclePassword+`' | sudo -u `+lifecycleUser+` sudo -S -p '' id -u 2>&1; echo rc=$?`, "")
	r.add("sudo takes the password", sudoRanID(withPw), oneLine(withPw))
	// The person changes their own password, where Settings and passwd change it (pam_unix,
	// /etc/shadow), and sudo then takes the new one.
	changed, err := g.run(`printf '%s\n%s\n%s\n' '`+lifecyclePassword+`' '`+lifecycleNewPassword+`' '`+lifecycleNewPassword+`' | runuser -u `+lifecycleUser+` -- passwd 2>&1; echo rc=$?`, "")
	r.add("the person changes their password", err == nil && strings.Contains(changed, "rc=0"), oneLine(changed))
	newPw, _ := g.run(`printf '%s\n' '`+lifecycleNewPassword+`' | sudo -u `+lifecycleUser+` sudo -k -S -p '' id -u 2>&1; echo rc=$?`, "")
	r.add("sudo takes the new password", sudoRanID(newPw), oneLine(newPw))
	root, _ := g.run(`getent shadow root | cut -d: -f2`, "")
	r.add("root has no password", strings.TrimSpace(root) == "*", "root: "+strings.TrimSpace(root))
}

// sudoRanID is whether sudo -S ran id -u: the output ends with uid 0 and a status of 0, after
// whatever came first - the lecture sudo gives a person the first time.
func sudoRanID(out string) bool {
	return strings.HasSuffix("\n"+strings.TrimSpace(out), "\n0\nrc=0")
}

// sessionsScript prints each login session's user, class and whether it is the seat's active one.
const sessionsScript = `for s in $(loginctl list-sessions --no-legend | awk '{print $1}'); do ` +
	`echo "session $s $(loginctl show-session $s -p Name -p Class -p Active --value | tr '\n' ' ')"; done; `

// sessionUsers are the users with a session in what sessionsScript printed.
func sessionUsers(sessions string) []string {
	var users []string
	for _, line := range strings.Split(sessions, "\n") {
		if f := strings.Fields(line); len(f) > 2 && f[0] == "session" {
			users = append(users, f[2])
		}
	}
	return users
}

// waitSession waits up to d for user to have a login session, as GDM makes one when it gets to
// it, and answers whether they had and the sessions sessionsScript printed last.
func (g *guest) waitSession(user string, d time.Duration) (bool, string) {
	var sessions string
	in := until(d, 2*time.Second, func() bool {
		sessions, _ = g.run(sessionsScript, "")
		return slices.Contains(sessionUsers(sessions), user)
	})
	return in, sessions
}

// installAsTheInstaller runs the command construct-installer's Erase and Install runs - which
// construct-installer --install-argv prints, so it is written once - from inside the live session
// (GNOME Shell starts it, so polkit sees the session's process), the password on standard input
// as the installer gives it, and answers what construct printed: its JSON records, then its
// errors. Installing with a security key stays the walk's (cmd/image test): the VM has no FIDO2
// key at install time.
func (g *guest) installAsTheInstaller() (string, error) {
	if err := g.waitShell(5 * time.Minute); err != nil {
		// Which session the seat shows - a greeter in front of the live one, once - and what GDM said.
		outs, _ := g.run(sessionsScript+`journalctl -b -q -o short-monotonic --no-pager -u gdm -u construct-live -t gdm-autologin -t gnome-shell -t systemd-logind | tail -60`, "")
		return outs, err
	}
	run := liveRuntime + "/install"
	// The session in Spanish, its keyboard Spanish too, which the installer passes on: the
	// machine's boot screen and keyboard are checked to be the person's, not the image's.
	script := `gsettings set org.gnome.desktop.input-sources sources "[('xkb', 'es')]" && ` +
		`LANG=es_ES.UTF-8 construct-installer --install-argv --disk /dev/nvme0n1 --user ` + lifecycleUser +
		` --real-name 'Ada Lovelace' --hostname ` + lifecycleHostname + ` > ` + run + `.argv 2> ` + run + `.err && ` +
		`printf '%s\n' '` + lifecyclePassword + `' | python3 -c 'import json, os, sys; a = json.load(open(sys.argv[1])); os.execvp(a[0], a)' ` +
		run + `.argv > ` + run + `.json 2>> ` + run + `.err; echo $? > ` + run + `.rc`
	if _, err := g.eval(`GLib.spawn_async(null, ["sh", "-c", ` + strconv.Quote(script) + `], null, GLib.SpawnFlags.SEARCH_PATH, null); "started"`); err != nil {
		return "", err
	}
	var rc string
	if until(15*time.Minute, 5*time.Second, func() bool {
		out, err := g.run(`cat `+run+`.rc 2>/dev/null`, "")
		rc = strings.TrimSpace(out)
		return err == nil && rc != ""
	}) {
		outs, _ := g.run(`cat `+run+`.argv `+run+`.json `+run+`.err`, "")
		if rc != "0" {
			return outs, fmt.Errorf("construct install exited %s", rc)
		}
		return outs, nil
	}
	// What it was doing when the time ran out: its progress so far, its errors, a password the
	// session was asked for, and the journal's last words.
	outs, _ := g.run(`tail -3 `+run+`.json; tail -5 `+run+`.err; ps -eo pid,etime,args | grep -E 'pkexec|construct install|polkit' | grep -v grep; `+
		sessionsScript+`journalctl -b -q -o short-monotonic -n 25 --no-pager`, "")
	return outs, fmt.Errorf("construct install did not end")
}

// cryptFlags checks /var's mapping carries crypttab's flags (image/initrd's etc/crypttab): TRIM
// through it and no workqueues. var-key opens it by other words than crypttab's, and a flag either
// drops shows nowhere else - the disk still opens.
func (r *report) cryptFlags(g *guest, name string) {
	out, _ := g.run(`cryptsetup status var | sed -n 's/^ *flags: *//p'`, "")
	r.add(name, strings.Join(strings.Fields(out), " ") == "discards no_read_workqueue no_write_workqueue", oneLine(out))
}

// tpmUnlocked is whether systemd-cryptsetup opened /var with the TPM: the PIN typed is cached for
// the passphrase prompt that follows a TPM refusal, so a boot that came up says nothing, and the
// unit's log does.
func tpmUnlocked(g *guest) (bool, string) {
	out, err := g.run(`systemctl is-active systemd-cryptsetup@var.service; journalctl -b -o cat -u systemd-cryptsetup@var.service | grep -iE 'unseal|falling back|failed' | tail -3`, "")
	return err == nil && strings.HasPrefix(out, "active") && strings.TrimSpace(strings.TrimPrefix(out, "active")) == "", oneLine(out)
}

// typeSecret is a boot that stops at the disk for a secret, typed as a person types it: sshd still
// silent after 45 s is the boot asking. It saves the screen then as dir/<shot>.png and, with frames,
// that many screens half a second apart once the secret is in, <shot>-after-<i>.png; then it waits
// for sshd. It answers whether the boot asked, and why it did not come up once the secret was typed.
func typeSecret(v *qemu.VM, g *guest, dir, shot, secret string, frames int) (bool, error) {
	asked := g.wait(45*time.Second) != nil
	_ = v.PNG(filepath.Join(dir, shot+".png"))
	err := v.TypeText(secret)
	for i := range frames {
		_ = v.PNG(filepath.Join(dir, fmt.Sprintf("%s-after-%d.png", shot, i)))
		time.Sleep(500 * time.Millisecond)
	}
	if err == nil {
		err = g.wait(5 * time.Minute)
	}
	return asked, err
}

// noSplash boots the kernel image's profile without the splash once (usb.go), as a person picks
// it in systemd-boot's menu: the boot is text, and the TPM still opens /var - the profile's PCR 11
// policy is signed as the main one's is - with the password typed at a text prompt.
func (r *report) noSplash(v *qemu.VM, g *guest, dir, entry string) {
	if _, err := g.run(`bootctl set-oneshot `+entry+`@no-splash`, ""); err != nil {
		r.add("the boot without the splash", false, "bootctl set-oneshot: "+err.Error())
		return
	}
	if err := g.reboot(); err != nil {
		r.add("the boot without the splash", false, err.Error())
		return
	}
	asked, err := typeSecret(v, g, dir, "no-splash-password", lifecyclePassword, 0)
	cmdline, _ := g.run(`cat /proc/cmdline`, "")
	r.add("the boot without the splash", err == nil && asked && strings.Contains(cmdline, "plymouth.enable=0") && strings.Contains(cmdline, "rd.plymouth=0"),
		"asked for the password "+fmt.Sprint(asked)+"; "+oneLine(cmdline)+errText(err)+"; screen: no-splash-password.png")
	if err == nil {
		unlocked, why := tpmUnlocked(g)
		r.add("the TPM unlocked it without the splash", unlocked, why)
	}
}

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/Construct-Linux/os/internal/account"
)

// refs checks that what the baked root's configuration names exists in it: the units it runs
// (enabled, or started by the bus) and the programs, units, users and groups they name; the PAM
// files and modules a PAM file includes; the users and groups tmpfiles and udev hand files to; the
// libraries its programs and libraries link (checkELF).
// A package built without its unit, a PAM file in another distribution's dialect, a group nobody
// declares: each of these booted, logged nothing at error level, and broke something - Bluetooth,
// polkit, sshd's keys - until a person noticed. The check makes the build notice.
func refs(root string) []string {
	r := refChecker{root: root, users: names(root, "etc/passwd"), groups: names(root, "etc/group"),
		aliases: declaredAliases(root)}
	r.units()
	r.presets()
	r.dbus()
	r.pam()
	r.owners()
	r.shells()
	r.cups()
	r.tmpfilesOverrides()
	r.shellKeys()
	r.keyd()
	r.locales()
	r.libraries()
	sort.Strings(r.problems)
	return slices.Compact(r.problems)
}

type refChecker struct {
	root          string
	users, groups map[string]bool
	// aliases are the names units declare in [Install] Alias=: they exist once the unit is enabled.
	aliases  map[string]bool
	problems []string
}

func (r *refChecker) fail(format string, args ...any) {
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
}

func (r *refChecker) exists(p string) bool {
	_, err := os.Stat(r.resolve(p))
	return err == nil
}

// resolve follows p's links inside the root: an absolute link target is the root's, not the host's.
func (r *refChecker) resolve(p string) string {
	p = clean(p)
	for range 40 {
		fi, err := os.Lstat(filepath.Join(r.root, p))
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			break
		}
		t, err := os.Readlink(filepath.Join(r.root, p))
		if err != nil {
			break
		}
		if !path.IsAbs(t) {
			t = path.Join(path.Dir("/"+p), t)
		}
		p = clean(t)
	}
	return filepath.Join(r.root, p)
}

// unitDirs are where systemd looks for units, in its order; a unit's name resolves in the first.
var unitDirs = map[string][]string{
	"system": {"etc/systemd/system", "usr/lib/systemd/system"},
	"user":   {"etc/systemd/user", "usr/lib/systemd/user"},
}

// unitFile is the file a unit name resolves to for scope, or "".
func (r *refChecker) unitFile(scope, name string) string {
	for _, d := range unitDirs[scope] {
		if p := filepath.Join(d, name); r.exists(p) {
			return p
		}
		// An instance of a template: foo@bar.service is foo@.service's.
		if at := strings.Index(name, "@"); at > 0 {
			if p := filepath.Join(d, name[:at+1]+name[strings.LastIndex(name, "."):]); r.exists(p) {
				return p
			}
		}
	}
	return ""
}

// units checks every link that enables a unit or names it by alias, and the programs and users
// of the units those links run.
func (r *refChecker) units() {
	for scope, dirs := range unitDirs {
		for _, d := range dirs {
			_ = filepath.WalkDir(filepath.Join(r.root, d), func(p string, e fs.DirEntry, err error) error {
				if err != nil || e.Type()&fs.ModeSymlink == 0 {
					return nil
				}
				rel, _ := filepath.Rel(r.root, p)
				t, _ := os.Readlink(p)
				if t == "/dev/null" {
					return nil // masked
				}
				if !r.exists(rel) {
					r.fail("%s links to %s, which is not in the root", rel, t)
					return nil
				}
				r.unit(scope, r.resolve(rel))
				return nil
			})
		}
	}
}

// constructPreset is the image's preset file, in each scope: what it lists runs, and nothing else.
const constructPreset = "10-construct.preset"

// presetDirs are where systemctl preset reads each scope's preset files: a file in etc replaces
// one of the same name in usr/lib.
var presetDirs = map[string][]string{
	"system": {"etc/systemd/system-preset", "usr/lib/systemd/system-preset"},
	"user":   {"etc/systemd/user-preset", "usr/lib/systemd/user-preset"},
}

// presets checks that every unit a preset enables is in the root: systemctl preset-all passes
// over a line whose unit no package ships any more, and the service stays off without a word.
// The first line that matches a unit decides it, so nothing after a catch-all ("disable *", the
// end of 10-construct.preset) takes effect, and it is not checked; and a package's file that
// sorts before 10-construct.preset would decide before it, which is to decide alone.
func (r *refChecker) presets() {
	for scope, dirs := range presetDirs {
		files := map[string]string{}
		for _, d := range dirs {
			entries, _ := os.ReadDir(filepath.Join(r.root, d))
			for _, e := range entries {
				if _, ok := files[e.Name()]; !ok && strings.HasSuffix(e.Name(), ".preset") {
					files[e.Name()] = d + "/" + e.Name()
				}
			}
		}
		names := slices.Sorted(maps.Keys(files))
	file:
		for _, n := range names {
			rel := files[n]
			var lines []string
			eachLine(r.resolve(rel), func(line string) { lines = append(lines, line) })
			for _, line := range lines {
				w := strings.Fields(line)
				if len(w) < 2 {
					continue
				}
				if n < constructPreset {
					r.fail("%s: %s %s, read before %s, which alone decides what runs", rel, w[0], w[1], constructPreset)
					continue
				}
				if w[1] == "*" {
					break file
				}
				if w[0] == "enable" && !strings.ContainsAny(w[1], "*?[") && r.unitFile(scope, w[1]) == "" && !r.aliases[w[1]] {
					r.fail("%s: enables %s, which is not in the root", rel, w[1])
				}
			}
		}
	}
}

// unit checks one unit file's programs and the users it runs as.
func (r *refChecker) unit(scope, file string) {
	rel, _ := filepath.Rel(r.root, file)
	for _, kv := range keys(file) {
		switch {
		case strings.HasPrefix(kv[0], "Exec"):
			if prog := program(kv[1]); prog != "" && !r.program(prog) {
				r.fail("%s: %s=%s: no such program", rel, kv[0], prog)
			}
		case kv[0] == "User" && scope == "system" && !r.users[kv[1]] && !dynamic(file):
			r.fail("%s: User=%s is declared nowhere", rel, kv[1])
		case kv[0] == "Group" && scope == "system" && !r.groups[kv[1]] && !dynamic(file):
			r.fail("%s: Group=%s is declared nowhere", rel, kv[1])
		}
	}
}

// dbus checks the system bus's activatable services: the program, the user, the systemd unit.
func (r *refChecker) dbus() {
	dir := filepath.Join(r.root, "usr/share/dbus-1/system-services")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		file := filepath.Join(dir, e.Name())
		rel := "usr/share/dbus-1/system-services/" + e.Name()
		for _, kv := range keys(file) {
			switch kv[0] {
			case "Exec":
				if prog := program(kv[1]); prog != "" && prog != "/bin/false" && !r.program(prog) {
					r.fail("%s: Exec=%s: no such program", rel, prog)
				}
			case "User":
				if !r.users[kv[1]] {
					r.fail("%s: User=%s is declared nowhere", rel, kv[1])
				}
			case "SystemdService":
				// A unit the presets leave off (networkd, oomd) is not started by the bus either, as
				// meant; a name no unit answers to is a package that came without its unit.
				f := r.unitFile("system", kv[1])
				if f == "" && !r.aliases[kv[1]] {
					r.fail("%s: SystemdService=%s: no unit is or declares it", rel, kv[1])
					continue
				}
				if f != "" {
					r.unit("system", r.resolve(f))
				}
			}
		}
	}
}

// pam checks every PAM file's includes and the modules it requires; a "-" line is optional.
func (r *refChecker) pam() {
	for _, d := range []string{"etc/pam.d", "usr/lib/pam.d"} {
		entries, _ := os.ReadDir(filepath.Join(r.root, d))
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			rel := d + "/" + e.Name()
			eachLine(r.resolve(rel), func(line string) {
				w := strings.Fields(strings.SplitN(line, "#", 2)[0])
				if len(w) < 3 || strings.HasPrefix(w[0], "-") {
					return
				}
				switch {
				case w[1] == "include" || w[1] == "substack":
					if !r.exists("etc/pam.d/"+w[2]) && !r.exists("usr/lib/pam.d/"+w[2]) {
						r.fail("%s: includes %s, which is not in the root", rel, w[2])
					}
				case strings.HasSuffix(w[2], ".so"):
					mod := w[2]
					if !path.IsAbs(mod) {
						mod = "usr/lib/security/" + mod
					}
					if !r.exists(mod) {
						r.fail("%s: needs %s, which is not in the root", rel, w[2])
					}
				}
			})
		}
	}
}

// owners checks the users and groups tmpfiles.d and udev rules give files to.
func (r *refChecker) owners() {
	for _, d := range []string{"usr/lib/tmpfiles.d", "etc/tmpfiles.d"} {
		entries, _ := os.ReadDir(filepath.Join(r.root, d))
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".conf") {
				continue
			}
			rel := d + "/" + e.Name()
			eachLine(r.resolve(rel), func(line string) {
				w := strings.Fields(line)
				if len(w) < 5 {
					return
				}
				if u := w[3]; named(u) && !r.users[u] {
					r.fail("%s: user %s is declared nowhere", rel, u)
				}
				if g := w[4]; named(g) && !r.groups[g] {
					r.fail("%s: group %s is declared nowhere", rel, g)
				}
			})
		}
	}
	for _, d := range []string{"usr/lib/udev/rules.d", "etc/udev/rules.d"} {
		entries, _ := os.ReadDir(filepath.Join(r.root, d))
		for _, e := range entries {
			rel := d + "/" + e.Name()
			eachLine(r.resolve(rel), func(line string) {
				for _, f := range strings.Split(line, ",") {
					f = strings.TrimSpace(f)
					for key, known := range map[string]map[string]bool{"OWNER": r.users, "GROUP": r.groups} {
						if v, ok := strings.CutPrefix(f, key+"="); ok || strings.HasPrefix(f, key+":=") {
							if !ok {
								v = strings.TrimPrefix(f, key+":=")
							}
							v = strings.Trim(v, `"`)
							if v != "" && !strings.Contains(v, "$") && !known[v] {
								r.fail("%s: %s %s is declared nowhere", rel, strings.ToLower(key), v)
							}
						}
					}
				}
			})
		}
	}
}

// program is whether name - absolute, or a bare name systemd looks up in its PATH - is a program
// in the root.
func (r *refChecker) program(name string) bool {
	if path.IsAbs(name) {
		return r.exists(name)
	}
	for _, d := range []string{"usr/local/bin", "usr/bin", "usr/lib/systemd"} {
		if r.exists(d + "/" + name) {
			return true
		}
	}
	return false
}

// program is the program an Exec= line runs: its first word, past systemd's prefixes (-@:+!).
func program(line string) string {
	w := strings.Fields(line)
	if len(w) == 0 {
		return ""
	}
	p := strings.TrimLeft(w[0], "-@:+!|")
	if strings.HasPrefix(p, "$") || p == "" {
		return ""
	}
	return p
}

// named is whether a tmpfiles owner field names a user or group: not "-", a specifier, or a number.
func named(v string) bool {
	if v == "-" || strings.ContainsAny(v, "%:") {
		return false
	}
	return strings.Trim(v, "0123456789") != ""
}

// declaredAliases are the Alias= names every unit file in the root declares.
func declaredAliases(root string) map[string]bool {
	m := map[string]bool{}
	for _, dirs := range unitDirs {
		for _, d := range dirs {
			entries, _ := os.ReadDir(filepath.Join(root, d))
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				for _, kv := range keys(filepath.Join(root, d, e.Name())) {
					if kv[0] == "Alias" {
						for _, a := range strings.Fields(kv[1]) {
							m[a] = true
						}
					}
				}
			}
		}
	}
	return m
}

// dynamic is whether a unit runs as a user systemd makes for it.
func dynamic(file string) bool {
	for _, kv := range keys(file) {
		if kv[0] == "DynamicUser" && (kv[1] == "yes" || kv[1] == "true" || kv[1] == "1") {
			return true
		}
	}
	return false
}

// keys are an ini-style file's key=value lines, in order.
func keys(file string) [][2]string {
	var out [][2]string
	eachLine(file, func(line string) {
		if k, v, ok := strings.Cut(line, "="); ok {
			out = append(out, [2]string{strings.TrimSpace(k), strings.TrimSpace(v)})
		}
	})
	return out
}

// eachLine calls fn with each line of file that is not empty or a comment.
func eachLine(file string, fn func(string)) {
	f, err := os.Open(file)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		fn(line)
	}
}

// names are the names in the first field of a passwd or group file.
func names(root, file string) map[string]bool {
	m := map[string]bool{}
	eachLine(filepath.Join(root, file), func(line string) {
		if n, _, ok := strings.Cut(line, ":"); ok {
			m[n] = true
		}
	})
	return m
}

// shells checks that root's login shell and the one a person is given (internal/account) are
// programs the root has and that /etc/shells names: pkexec, chsh and GDM
// refuse any other, and Wolfi's base layout names only BusyBox's.
func (r *refChecker) shells() {
	listed := map[string]bool{}
	eachLine(filepath.Join(r.root, "etc/shells"), func(line string) { listed[line] = true })
	// The shells that log in: root's and a person's. sync, halt and shutdown's are commands.
	want := map[string]bool{account.Shell: true}
	eachLine(filepath.Join(r.root, "etc/passwd"), func(line string) {
		if f := strings.Split(line, ":"); len(f) == 7 && f[0] == "root" {
			want[f[6]] = true
		}
	})
	for sh := range want {
		if !listed[sh] {
			r.fail("etc/shells does not name %s, a user's shell", sh)
		}
		if !r.exists(sh) {
			r.fail("%s, a user's shell, is not in the root", sh)
		}
	}
}

// tmpfilesDepartures are what the image's tmpfiles.d overrides change in the package's lines, each
// for the reason its file gives: root's home, which is /var/roothome here (provision.conf), and
// /tmp's files kept three days, not ten (tmp.conf).
var tmpfilesDepartures = strings.NewReplacer(" /root", " /var/roothome", "q /tmp 1777 root root 10d", "q /tmp 1777 root root 3d")

// tmpfilesOverrides checks the tmpfiles.d files the image replaces by name (etc/tmpfiles.d) still
// say what the package's do, but for tmpfilesDepartures: a copy left behind when systemd changes
// its own would quietly drop what the new one makes.
func (r *refChecker) tmpfilesOverrides() {
	ours, _ := filepath.Glob(filepath.Join(r.root, "etc/tmpfiles.d/*.conf"))
	for _, f := range ours {
		vendor := filepath.Join(r.root, "usr/lib/tmpfiles.d", filepath.Base(f))
		if _, err := os.Stat(vendor); err != nil {
			continue
		}
		var want, got []string
		eachLine(vendor, func(line string) {
			want = append(want, tmpfilesDepartures.Replace(line))
		})
		eachLine(f, func(line string) { got = append(got, line) })
		if !slices.Equal(want, got) {
			r.fail("etc/tmpfiles.d/%s no longer matches the package's usr/lib/tmpfiles.d/%s", filepath.Base(f), filepath.Base(f))
		}
	}
}

// shellKeys checks the shell's half of keys.json, which construct-keys (Super+K) shows a person,
// against what the root's GSettings binds for a new user: GNOME, Mutter, the settings daemon or
// an extension rebinding a key would otherwise leave the table telling them what is no longer so.
// Each chord an entry shows is held by the key it names; a custom keybinding, only at a path
// gnome-settings-daemon's list of them names, as it runs no other.
func (r *refChecker) shellKeys() {
	table, err := readKeysTable(filepath.Join(r.root, keysJSON))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		r.fail("%v", err)
		return
	}
	g, err := readGSettings(r.root)
	if err != nil {
		r.fail("the root's GSettings schemas: %v", err)
		return
	}
	const customs = "org.gnome.settings-daemon.plugins.media-keys"
	listed, _ := g.value(customs, "custom-keybindings")
	for _, e := range table.Shell {
		chords := e.chords()
		if len(chords) != len(e.Bound) {
			r.fail("%s: %s (%s) shows %d chords and names %d keys", keysJSON, e.label(), e.Does, len(chords), len(e.Bound))
			continue
		}
		for i, b := range e.Bound {
			schema, key, _ := strings.Cut(b, " ")
			v, ok := g.value(schema, key)
			switch _, path, custom := strings.Cut(schema, customs+".custom-keybinding:"); {
			case !ok:
				r.fail("%s: %s (%s): %s is in no schema of the root", keysJSON, e.label(), e.Does, b)
			case custom && !slices.Contains(gvariantStrings(listed), path):
				r.fail("%s: %s (%s): %s custom-keybindings does not name %s", keysJSON, e.label(), e.Does, customs, path)
			case !slices.ContainsFunc(gvariantStrings(v), func(a string) bool { return accelChord(a) == chords[i] }):
				r.fail("%s: %s (%s): %s is %s", keysJSON, e.label(), e.Does, b, v)
			}
		}
	}
}

// keyd checks every file keyd reads, etc/keyd/*.conf, against keys.json: each binds what the
// keyboards it matches do, so each holds the chords the table says copy, paste and cut send, and
// nothing else - every other Super chord is GNOME's.
func (r *refChecker) keyd() {
	files, _ := filepath.Glob(filepath.Join(r.root, "etc/keyd/*.conf"))
	if len(files) == 0 {
		return
	}
	table, err := readKeysTable(filepath.Join(r.root, keysJSON))
	if err != nil {
		r.fail("etc/keyd: %v", err)
		return
	}
	for _, f := range files {
		conf, err := os.ReadFile(f)
		if err != nil {
			r.fail("%v", err)
			continue
		}
		for _, s := range keydStrays(table, string(conf)) {
			r.fail("etc/keyd/%s: %s", filepath.Base(f), s)
		}
	}
}

// gvariantStrings are the strings of a GVariant's text form: one ('<Super>k'), or an array of
// them (['<Super>m'], @as []).
func gvariantStrings(v string) []string {
	var out []string
	for _, m := range gvariantString.FindAllStringSubmatch(v, -1) {
		out = append(out, m[1]+m[2])
	}
	return out
}

var gvariantString = regexp.MustCompile(`'([^']*)'|"([^"]*)"`)

// locales checks that the locales etc/locale.conf gives the system are ones the root compiles.
// The installer gives a machine the live session's locale, which starts at this one and changes
// only in GNOME's chooser, and the chooser lists the locales the root has: so this is the one an
// installer could offer without its glibc-locale-*, and glibc would fall back to C, the desktop
// speaking English whatever its catalogs.
func (r *refChecker) locales() {
	eachLine(filepath.Join(r.root, "etc/locale.conf"), func(line string) {
		k, v, ok := strings.Cut(line, "=")
		if v = strings.Trim(v, `"`); ok && (k == "LANG" || strings.HasPrefix(k, "LC_")) && !r.compiledLocale(v) {
			r.fail("etc/locale.conf: %s=%s is no locale the root has: its glibc-locale-* in image/apko.yaml", k, v)
		}
	})
}

// compiledLocale is whether glibc finds name's data in the root: under its name, or with its
// codeset normalized as glibc names the directory (UTF-8 is utf8), or built in (C, POSIX).
func (r *refChecker) compiledLocale(name string) bool {
	if name == "C" || name == "POSIX" {
		return true
	}
	dirs := []string{name}
	lang, modifier, hasModifier := strings.Cut(name, "@")
	if base, codeset, ok := strings.Cut(lang, "."); ok {
		n := base + "." + strings.Map(func(c rune) rune {
			if unicode.IsLetter(c) || unicode.IsDigit(c) {
				return unicode.ToLower(c)
			}
			return -1
		}, codeset)
		if hasModifier {
			n += "@" + modifier
		}
		dirs = append(dirs, n)
	}
	return slices.ContainsFunc(dirs, func(d string) bool { return r.exists("usr/lib/locale/" + d + "/LC_CTYPE") })
}

// libraries checks that the loader finds every library the root's ELF files link.
func (r *refChecker) libraries() {
	problems, err := checkELF(dirLayer{dir: r.root})
	if err != nil {
		r.fail("the root's ELF files: %v", err)
	}
	r.problems = append(r.problems, problems...)
}

// cups checks the users and groups CUPS's configuration names: cupsd refuses to start on a
// SystemGroup nobody declares, and Wolfi's cups declares none.
func (r *refChecker) cups() {
	eachLine(filepath.Join(r.root, "etc/cups/cups-files.conf"), func(line string) {
		f := strings.Fields(line)
		if len(f) < 2 {
			return
		}
		switch f[0] {
		case "User":
			if !r.users[f[1]] {
				r.fail("etc/cups/cups-files.conf: User %s is declared nowhere", f[1])
			}
		case "Group", "SystemGroup":
			for _, g := range f[1:] {
				if !r.groups[g] {
					r.fail("etc/cups/cups-files.conf: %s %s is declared nowhere", f[0], g)
				}
			}
		}
	})
}

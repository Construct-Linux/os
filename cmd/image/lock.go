package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Construct-Linux/os/internal/apkver"
	"github.com/Construct-Linux/os/internal/lock"
	"github.com/Construct-Linux/os/internal/melange"
)

// A build installs the versions its lock says, not the newest Wolfi has that hour: two builds of
// one commit are the same root, a release's packages are the commit's, and a Wolfi bump reaches a
// build only when a commit takes it. The lock is an apko configuration apko builds instead of the
// hand-written one, which it includes: apko.yaml names what the root is for, the lock pins every
// package that follows, name=version. apko's own lock file (apko lock, apko build --lockfile) is
// not used: it pins a package to its apk's checksum, and the checksum of a package recipes/ builds
// changes with the commit it is built at (melange writes the commit into .PKGINFO), so a lock
// made on one machine refuses the builder's own build of the same recipe.
//
// The pins come from apko's resolution (task lock: apko lock writes it as JSON, image lock write
// reads it): the recipes' packages at their build in packages/, and Wolfi's at the lock's
// versions, or at Wolfi's newest with -all. Nothing else writes a pin: a version taken from Wolfi's
// index without resolving can need what no other pin satisfies (nettle 4.0 beside a gnutls built
// for nettle~3) or bring a dependency no pin carries, and the builder finds that out two hours
// later. image lock outdated, which the lock workflow runs every Monday, says what task lock -all
// would move, and moves nothing.

// configList is a list of a configuration's contents, packages or repositories, in its order.
func configList(path, list string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var names []string
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case line == "  "+list+":":
			in = true
		case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    "):
			in = false
		case in && strings.HasPrefix(line, "    - "):
			names = append(names, strings.TrimPrefix(line, "    - "))
		}
	}
	return names, nil
}

// resolvedPackage is one package of apko lock's JSON: where it was resolved from says whose it
// is, packages/ (a path) or Wolfi (a URL).
type resolvedPackage struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Version string `json:"version"`
}

func (p resolvedPackage) ours() bool { return !strings.Contains(p.URL, "://") }

// readResolution reads the packages apko lock resolved.
func readResolution(path string) ([]resolvedPackage, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var l struct {
		Contents struct {
			Packages []resolvedPackage `json:"packages"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(l.Contents.Packages) == 0 {
		return nil, fmt.Errorf("%s resolves no package", path)
	}
	return l.Contents.Packages, nil
}

// lockResolution is the lock apko's resolution makes: the recipes' packages as resolved, Wolfi's
// at old's versions where old pins them, or as resolved with all. It fails when a recipe's
// package is missing from packages/ (apko resolved Wolfi's, or nothing, in its place), when
// Wolfi's version of one has climbed above the recipe's (an override's whole point is what
// Wolfi's lacks), or when apko took from packages/ what no recipe makes now: it resolves the
// newest build there, which can be an older checkout's or an uncommitted recipe's, or a package of
// a recipe that is gone. ours is packages/' index.
func lockResolution(resolved []resolvedPackage, old lock.File, all bool, recipes []melange.Recipe, ours []apkPackage) (lock.File, error) {
	made := map[string]bool{}
	origin := map[string]string{}
	for _, p := range ours {
		made[p.Name+"="+p.Version] = true
		origin[p.Name] = p.Origin
	}
	makes := byOrigin(recipes)
	var fails []string
	for _, r := range recipes {
		if !made[r.Name+"="+r.PkgVer()] {
			fails = append(fails, fmt.Sprintf("packages/ lacks what recipes/%s.yaml makes: task build -- %s", r.File, r.File))
		}
	}
	l := lock.File{Config: old.Config}
	kept := old.Pinned()
	for _, p := range resolved {
		switch {
		case p.ours():
			l.Ours = append(l.Ours, lock.Pin{Name: p.Name, Version: p.Version, Origin: origin[p.Name]})
		case makes[origin[p.Name]].Name != "":
			r := makes[origin[p.Name]]
			fails = append(fails, fmt.Sprintf("%s resolved to Wolfi's %s, above the recipe's %s: give recipes/%s.yaml a version or epoch above it",
				p.Name, p.Version, r.PkgVer(), r.File))
		case !all && kept[p.Name] != "":
			l.Wolfi = append(l.Wolfi, lock.Pin{Name: p.Name, Version: kept[p.Name]})
		default:
			l.Wolfi = append(l.Wolfi, lock.Pin{Name: p.Name, Version: p.Version})
		}
	}
	for _, off := range offRecipe(l.Ours, recipes) {
		fails = append(fails, "packages/ holds "+off+": task packages:prune, then task lock")
	}
	if len(fails) > 0 {
		sort.Strings(fails)
		return lock.File{}, errors.New(strings.Join(fails, "\n"))
	}
	return l, nil
}

// offRecipe are the pins of recipes/' packages that are not what a recipe makes now, a line each:
// one at another version or epoch than its recipe's (an older build, an uncommitted recipe's, a
// recipe bumped since), and one of a recipe that is gone. A pin's origin says its recipe, so a
// subpackage is held to it as the recipe's own package is.
func offRecipe(pins []lock.Pin, recipes []melange.Recipe) []string {
	makes := byOrigin(recipes)
	var off []string
	for _, p := range pins {
		r, ok := makes[p.Origin]
		if !ok {
			off = append(off, fmt.Sprintf("%s=%s, which no recipe makes now", p.Name, p.Version))
		} else if want := r.PkgVer(); p.Version != want {
			off = append(off, fmt.Sprintf("%s=%s, not recipes/%s.yaml's %s", p.Name, p.Version, r.File, want))
		}
	}
	return off
}

// lockWorld is the configuration task lock resolves a second time: root's own, with Wolfi's
// packages that apko resolved from it at Wolfi's newest pinned where the old lock pins them.
// Resolving the configuration alone is what says which packages the root asks for now, but at
// Wolfi's newest a package can depend on names its pinned version never needed (openssl 4.0.4-r5's
// PQC metapackages, beside a lock at 4.0.4-r0), and taking every resolved name would pin and
// install them. Resolved again with the pins, only what the pinned versions need comes in; a
// package new to the configuration is still at Wolfi's newest, and one it dropped is not pinned.
// With all, nothing is pinned and the second resolution is the first.
func lockWorld(config string, resolved []resolvedPackage, old lock.File, all bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "include: %s\ncontents:\n  packages:\n", config)
	if all {
		return b.String()
	}
	kept := map[string]string{}
	for _, p := range old.Wolfi {
		kept[p.Name] = p.Version
	}
	var pins []string
	for _, p := range resolved {
		if !p.ours() && kept[p.Name] != "" {
			pins = append(pins, p.Name+"="+kept[p.Name])
		}
	}
	sort.Strings(pins)
	for _, p := range pins {
		fmt.Fprintf(&b, "    - %s\n", p)
	}
	return b.String()
}

// changes says what differs from old to new, a line per package, sorted: bumps, then what came
// and went.
func changes(old, new lock.File) []string {
	before, after := old.Pinned(), new.Pinned()
	var out []string
	for name, v := range after {
		switch was := before[name]; {
		case was == "":
			out = append(out, fmt.Sprintf("+ %s=%s", name, v))
		case was != v:
			out = append(out, fmt.Sprintf("  %s %s -> %s", name, was, v))
		}
	}
	for name, was := range before {
		if after[name] == "" {
			out = append(out, fmt.Sprintf("- %s=%s", name, was))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][2:] < out[j][2:] }) //nomutant:conditionals-boundary a line starts with its package's name, one line a name: no two sort equal
	return out
}

// outdated are the lines of what task lock -all would look at in l: each Wolfi pin the index has
// a newer version of, "name pinned newest", sorted. Only apko's resolution says which of the
// newer versions a lock can take together.
func outdated(l lock.File, index []apkPackage) []string {
	newest := map[string]string{}
	for _, p := range index {
		if cur, ok := newest[p.Name]; !ok || apkver.Compare(p.Version, cur) > 0 { //nomutant:conditionals-boundary versions apk orders equal are one version, newer than a pin or not alike
			newest[p.Name] = p.Version
		}
	}
	var pins []string
	for _, p := range l.Wolfi {
		if v := newest[p.Name]; v != "" && apkver.Compare(v, p.Version) > 0 {
			pins = append(pins, p.Name+" "+p.Version+" "+v)
		}
	}
	sort.Strings(pins)
	return pins
}

// passed are the recipes Wolfi's own package of has climbed above, by origin, a subpackage too:
// "recipe ours Wolfi's", sorted. task lock refuses them until the recipe's version or epoch is
// above Wolfi's. They are the recipes' and the index's, whichever lock pins them.
func passed(recipes []melange.Recipe, index []apkPackage) []string {
	newestOf := map[string]string{}
	for _, p := range index {
		if cur, ok := newestOf[p.Origin]; !ok || apkver.Compare(p.Version, cur) > 0 { //nomutant:conditionals-boundary versions apk orders equal are one version, above a recipe's or not alike
			newestOf[p.Origin] = p.Version
		}
	}
	var over []string
	for _, r := range recipes {
		want := r.PkgVer()
		if v := newestOf[r.Name]; v != "" && apkver.Compare(v, want) > 0 {
			over = append(over, r.File+" "+want+" "+v)
		}
	}
	sort.Strings(over)
	return over
}

// unlocked are the packages of db the lock does not pin at their version: what came in without
// task lock, a package added to the configuration or a dependency Wolfi's bump brought.
func unlocked(l lock.File, db []apkPackage) []string {
	pinned := l.Pinned()
	var out []string
	for _, p := range db {
		if pinned[p.Name] != p.Version {
			out = append(out, p.Name+"="+p.Version)
		}
	}
	sort.Strings(out)
	return out
}

// lockCmd is image lock write [-all], which writes the locks from what apko lock resolved into
// _output/lock and says what changed, image lock outdated, which says as Markdown what Wolfi
// has newer than the locks and writes nothing, or image lock pins tools, what task tools installs.
func lockCmd(args []string) error {
	const usage = "lock world [-all] | lock write [-all] | lock outdated | lock passed | lock pins tools"
	if len(args) == 2 && args[0] == "pins" && args[1] == "tools" {
		return lockPins(os.Stdout, lock.Roots["tools"])
	}
	if len(args) == 0 || (args[0] != "world" && args[0] != "write" && args[0] != "outdated" && args[0] != "passed") {
		return errors.New(usage)
	}
	// An argument it does not take is refused: a misspelt -all taken for nothing would make a
	// lock that keeps Wolfi's pins, without a word.
	fl := flag.NewFlagSet("lock "+args[0], flag.ContinueOnError)
	var all bool
	if args[0] == "world" || args[0] == "write" {
		fl.BoolVar(&all, "all", false, "move every Wolfi pin to Wolfi's newest")
	}
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}
	if fl.NArg() > 0 {
		return fmt.Errorf("lock %s takes no %q: %s", args[0], fl.Arg(0), usage)
	}
	roots := []lock.Root{lock.Roots["rootfs.tar"], lock.Roots["initrd.tar"], lock.Roots["tools"]}
	switch args[0] {
	case "outdated":
		return lockOutdated(roots)
	case "passed":
		return lockPassed()
	}
	if args[0] == "world" {
		for _, root := range roots {
			resolved, err := readResolution(filepath.Join(out, "lock", root.Name+".newest.json"))
			if err != nil {
				return err
			}
			old, err := lock.Read(root.Lock)
			if err != nil {
				return err
			}
			world := lockWorld(root.Config, resolved, old, all)
			if err := os.WriteFile(filepath.Join(out, "lock", root.Name+".world.yaml"), []byte(world), 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	recipes, err := melange.ReadDir("recipes")
	if err != nil {
		return err
	}
	ours, err := readIndex(filepath.Join("packages", "x86_64", "APKINDEX.tar.gz"))
	if err != nil {
		return fmt.Errorf("packages/ has no index: task build -- <recipe> makes it: %w", err)
	}
	// Every root is resolved before any lock is written: one written before the next root's
	// resolution fails would leave the tree half moved, and the next build would install it.
	olds := make([]lock.File, len(roots))
	locks := make([]lock.File, len(roots))
	for i, root := range roots {
		resolved, err := readResolution(filepath.Join(out, "lock", root.Name+".lock.json"))
		if err != nil {
			return err
		}
		old, err := lock.Read(root.Lock)
		if err != nil {
			return err
		}
		old.Config = root.Config
		l, err := lockResolution(resolved, old, all, recipes, ours)
		if err != nil {
			return err
		}
		names, err := configList(root.Config, "packages")
		if err != nil {
			return err
		}
		l.Provided = l.Uncovered(names)
		olds[i], locks[i] = old, l
	}
	for i, root := range roots {
		if err := locks[i].Write(root); err != nil {
			return err
		}
		ch := changes(olds[i], locks[i])
		fmt.Printf("%s: %d packages, %d changed\n", root.Lock, len(locks[i].Ours)+len(locks[i].Wolfi), len(ch))
		for _, c := range ch {
			fmt.Println(c)
		}
	}
	return nil
}

// lockPins writes to w every pin of root's lock, name=version a line, for apk add to install
// exactly those: construct-tools is no apko build, so nothing else holds it to its lock. A name
// root's configuration asks for that the lock neither pins nor knows as provided fails it, as
// apk would install it at whatever Wolfi has that hour.
func lockPins(w io.Writer, root lock.Root) error {
	l, err := lock.Read(root.Lock)
	if err != nil {
		return err
	}
	names, err := configList(root.Config, "packages")
	if err != nil {
		return err
	}
	var unpinned []string
	for _, n := range l.Uncovered(names) {
		if !slices.Contains(l.Provided, n) {
			unpinned = append(unpinned, n)
		}
	}
	if len(unpinned) > 0 || len(names) == 0 {
		return fmt.Errorf("%s names what %s does not pin, %s: task lock", root.Config, root.Lock, strings.Join(unpinned, " "))
	}
	for _, p := range append(l.Ours, l.Wolfi...) {
		if _, err := fmt.Fprintf(w, "%s=%s\n", p.Name, p.Version); err != nil {
			return err
		}
	}
	return nil
}

// lockOutdated prints what outdated finds in each lock against Wolfi's index of now, then the
// recipes Wolfi passed.
func lockOutdated(roots []lock.Root) error {
	index, err := readWolfiIndex()
	if err != nil {
		return err
	}
	recipes, err := melange.ReadDir("recipes")
	if err != nil {
		return err
	}
	fmt.Printf("Wolfi's index on %s, against the locks. task lock -- -all resolves what can move together; task build -- <recipe> first for a recipe Wolfi passed.\n", time.Now().UTC().Format("2006-01-02"))
	table := func(title, head string, rows []string) {
		if len(rows) == 0 {
			return
		}
		fmt.Printf("\n### %s\n\n| %s |\n|---|---|---|\n", title, head)
		for _, r := range rows {
			fmt.Printf("| %s |\n", strings.Join(strings.Fields(r), " | "))
		}
	}
	for _, root := range roots {
		l, err := lock.Read(root.Lock)
		if err != nil {
			return err
		}
		table(root.Lock, "package | pinned | Wolfi's newest", outdated(l, index))
	}
	table("recipes Wolfi's package passed", "recipe | ours | Wolfi's", passed(recipes, index))
	return nil
}

// lockPassed (image lock passed) fails when Wolfi's index has a recipe's package at a version
// above the recipe's: apko then resolves Wolfi's in its place, and lock -all ends in a conflict
// between the two (mesa-libgallium 26.3.1 beside our mesa 26.3.0) instead of naming the recipe.
func lockPassed() error {
	index, err := readWolfiIndex()
	if err != nil {
		return err
	}
	recipes, err := melange.ReadDir("recipes")
	if err != nil {
		return err
	}
	over := passed(recipes, index)
	if len(over) == 0 {
		return nil
	}
	return fmt.Errorf("Wolfi passed these recipes (recipe, ours, Wolfi's): move each to Wolfi's version from its recipe, with an epoch above, and task build -- <recipe>:\n%s", strings.Join(over, "\n"))
}

// checkLock (image check-lock rootfs.tar|initrd.tar) fails when a root apko built holds a
// package its lock does not pin, or Wolfi's package where a recipe's should be. It runs after
// apko in task rootfs and task initrd: a package added to the configuration, or brought by a
// Wolfi bump, comes in unpinned until task lock; and a Wolfi bump above an override's version
// takes the override's place without a word otherwise, and shows up as whatever the override
// carried - a sysusers file, a unit, a build option.
func checkLock(tar string) error {
	root, ok := lock.Roots[tar]
	if !ok {
		return errors.New("check-lock rootfs.tar|initrd.tar")
	}
	recipes, err := melange.ReadDir("recipes")
	if err != nil {
		return err
	}
	l, err := lock.Read(root.Lock)
	if err != nil {
		return err
	}
	db, err := installedDB(filepath.Join(out, tar))
	if err != nil {
		return err
	}
	var fails []string
	if un := unlocked(l, db); len(un) > 0 {
		fails = append(fails, fmt.Sprintf("%s installs what %s does not pin, so a build may differ; task lock:\n  %s", tar, root.Lock, strings.Join(un, "\n  ")))
	}
	if over := overtaken(recipes, db); len(over) > 0 {
		fails = append(fails, fmt.Sprintf("%s holds Wolfi's package where a recipe's should be:\n  %s", tar, strings.Join(over, "\n  ")))
	}
	if len(fails) > 0 {
		return errors.New(strings.Join(fails, "\n"))
	}
	return nil
}

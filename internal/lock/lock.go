// Package lock is the locks' format: image/apko.lock.yaml and image/initrd/apko.lock.yaml, the
// apko configurations the root and the initrd are built from. Each includes the configuration a
// person writes and pins every package its root installs, name=version, in two parts: the
// packages recipes/ builds, as task lock resolved them from packages/, and Wolfi's. cmd/image
// writes them and holds the roots to them; what they pin from packages/ is how the scan report
// and the weekly watch tell a recipe's package from Wolfi's.
package lock

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// File is a lock: the configuration it includes, its pins in two parts, the packages recipes/
// builds and Wolfi's, and the names the configuration asks for that no pin carries, because a
// package pinned under another name provides them (glibc-locale-en is glibc-2.43-locale-en's):
// the test that holds a configuration to its lock knows them by this.
type File struct {
	Config      string
	Ours, Wolfi []Pin
	Provided    []string
}

// Pin is a package at one version, as apko takes it: name=version. Origin, for one of recipes/'
// packages, is the package of the recipe that made it, as its apk says: the lock follows a pin
// with it, so a subpackage is known as its recipe's without reading the recipe, whose names
// melange makes from ranges and variables.
type Pin struct{ Name, Version, Origin string }

// Root is a root that is built from a lock: the configuration a person writes, the lock apko
// builds, and the task that builds it.
type Root struct{ Name, Config, Lock, Task string }

// Roots are the roots that are locked, by the tar task rootfs or task initrd makes, and tools,
// construct-tools, which task tools installs from its lock over wolfi-base: what lays the roots
// into disks is as much the release as they are.
var Roots = map[string]Root{
	"rootfs.tar": {"rootfs", "image/apko.yaml", "image/apko.lock.yaml", "rootfs"},
	"initrd.tar": {"initrd", "image/initrd/apko.yaml", "image/initrd/apko.lock.yaml", "initrd"},
	"tools":      {"tools", "build/tools/apko.yaml", "build/tools/apko.lock.yaml", "tools"},
}

// The marks that open the lock's two parts.
const (
	oursMark     = "    # recipes/' packages, at their build in packages/."
	wolfiMark    = "    # Wolfi's: as pinned, or at Wolfi's newest with task lock -- -all."
	providedMark = "    # Named by the configuration, provided by a package above under another name:"
)

// Read reads a lock; one that does not exist yet is empty.
func Read(path string) (File, error) {
	var l File
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	var part *[]Pin
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case strings.HasPrefix(line, "include: "):
			l.Config = strings.TrimPrefix(line, "include: ")
		case line == oursMark:
			part = &l.Ours
		case line == wolfiMark:
			part = &l.Wolfi
		case line == providedMark:
			part = nil
		case strings.HasPrefix(line, "    #   "):
			l.Provided = strings.Fields(line)[1:]
		case strings.HasPrefix(line, "    - "):
			p, origin, _ := strings.Cut(strings.TrimPrefix(line, "    - "), " # ")
			name, version, ok := strings.Cut(p, "=")
			if !ok || part == nil {
				return l, fmt.Errorf("%s: %q is not name=version under a part of the lock", path, line)
			}
			if part == &l.Ours && origin == "" {
				return l, fmt.Errorf("%s: %q does not say the recipe that made it: task lock", path, line)
			}
			*part = append(*part, Pin{name, version, origin})
		}
	}
	return l, nil
}

// Write writes the lock for root, its parts sorted by name.
func (l File) Write(root Root) error {
	var b strings.Builder
	fmt.Fprintf(&b, `# Every package this root installs, pinned to the version it installs. Written by task lock;
# built by apko in task %s, in place of the configuration it includes, where a package comes
# and goes - task lock pins what follows. Never edited by hand. A Wolfi bump reaches a build only
# here, through task lock: it resolves the set again with apko, takes a bumped recipe's package
# and keeps Wolfi's lines, or with -- -all takes Wolfi's newest too, and builds both roots.
# After each of recipes/' packages, the package of the recipe that made it: its apk's origin.
include: %s
contents:
  packages:
`, root.Task, root.Config)
	for _, part := range []struct {
		mark string
		pins []Pin
	}{{oursMark, l.Ours}, {wolfiMark, l.Wolfi}} {
		sort.Slice(part.pins, func(i, j int) bool { return part.pins[i].Name < part.pins[j].Name }) //nomutant:conditionals-boundary a part pins a name once: no two pins tie, so none has an order to keep
		b.WriteString(part.mark + "\n")
		for _, p := range part.pins {
			fmt.Fprintf(&b, "    - %s=%s", p.Name, p.Version)
			if p.Origin != "" {
				b.WriteString(" # " + p.Origin)
			}
			b.WriteString("\n")
		}
	}
	if len(l.Provided) > 0 {
		sort.Strings(l.Provided)
		fmt.Fprintf(&b, "%s\n    #   %s\n", providedMark, strings.Join(l.Provided, " "))
	}
	return os.WriteFile(root.Lock, []byte(b.String()), 0o644)
}

// Uncovered are the names of a configuration that the lock pins under no name: what a pinned
// package provides, or what came in without task lock.
func (l File) Uncovered(names []string) []string {
	pinned := l.Pinned()
	var out []string
	for _, n := range names {
		if pinned[n] == "" {
			out = append(out, n)
		}
	}
	return out
}

// Pinned is every pin of the lock, by name.
func (l File) Pinned() map[string]string {
	m := make(map[string]string, len(l.Ours)+len(l.Wolfi)) //nomutant:arithmetic-base the hint only sizes the first allocation, and the runtime takes a negative one as none
	for _, p := range l.Ours {
		m[p.Name] = p.Version
	}
	for _, p := range l.Wolfi {
		m[p.Name] = p.Version
	}
	return m
}

// RecipePackages are the packages of recipes/ that the locks of the checkout at dir pin. They are
// what task lock found in packages/, which holds what melange made: a subpackage a recipe names
// from a range or a variable is one, and a recipe's line that names no package is not.
func RecipePackages(dir string) (map[string]bool, error) {
	names := map[string]bool{}
	for _, root := range Roots {
		path := filepath.Join(dir, root.Lock)
		l, err := Read(path)
		if err != nil {
			return nil, err
		}
		if len(l.Ours)+len(l.Wolfi) == 0 {
			return nil, fmt.Errorf("%s pins nothing, so nothing says which packages are recipes/'", path)
		}
		for _, p := range l.Ours {
			names[p.Name] = true
		}
	}
	return names, nil
}

package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"debug/elf"
	"io"
	"path"
	"slices"
	"sort"
	"strings"
)

// checkELF reads a root - the baked one, the initrd's - and answers, one line each, the NEEDED
// libraries of its ELF files that the dynamic loader would not find in it: a package whose
// dependency was not declared - a provider that publishes no so: names, a library in a private
// directory - or a library trimmed from the initrd that something there still links, shows up
// here, not as a crash at boot. It answers too each directory an ELF file's RUNPATH or RPATH
// names outside the image's own (ownDir).
func checkELF(root layer) ([]string, error) {
	type obj struct {
		needed, runpath []string
		// program is whether the loader starts it, by the interpreter it names.
		program bool
	}
	files := map[string]bool{}
	links := map[string]string{}
	objs := map[string]obj{}
	var problems []string
	err := root.walk(func(h *tar.Header, r io.Reader) error {
		switch h.Typeflag {
		case tar.TypeSymlink:
			links[h.Name] = h.Linkname
			return nil
		case tar.TypeReg:
		default:
			return nil
		}
		files[h.Name] = true
		if h.Size < 64 { //nomutant:conditionals-boundary a 64-byte ELF file is its header alone, with no dynamic section to need a library
			return nil
		}
		br := bufio.NewReader(r)
		if b, _ := br.Peek(4); !bytes.Equal(b, []byte(elf.ELFMAG)) {
			return nil
		}
		data, err := io.ReadAll(br)
		if err != nil {
			return err
		}
		f, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil
		}
		defer f.Close()
		needed, _ := f.DynString(elf.DT_NEEDED)
		rp, _ := f.DynString(elf.DT_RUNPATH)
		rp2, _ := f.DynString(elf.DT_RPATH)
		var runpath []string
		for _, v := range append(rp, rp2...) {
			for _, d := range strings.Split(v, ":") {
				d = strings.ReplaceAll(strings.ReplaceAll(d, "${ORIGIN}", "$ORIGIN"), "$ORIGIN", "/"+path.Dir(h.Name))
				if !ownDir(d) {
					problems = append(problems, h.Name+": searches "+d+", which is not the image's")
					continue
				}
				runpath = append(runpath, d)
			}
		}
		program := slices.ContainsFunc(f.Progs, func(p *elf.Prog) bool { return p.Type == elf.PT_INTERP })
		if len(needed) > 0 {
			objs[h.Name] = obj{needed, runpath, program}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	exists := func(name string) bool {
		for range 16 {
			if files[name] {
				return true
			}
			t, ok := links[name]
			if !ok {
				return false
			}
			if !strings.HasPrefix(t, "/") {
				t = path.Join(path.Dir(name), t)
			}
			name = clean(t)
		}
		return false
	}
	// The directories the root's objects search by their RUNPATH: a plugin its host dlopens
	// (GNOME Software's) NEEDs a library from there without a RUNPATH of its own, and finds it
	// already loaded by its host. A program has no host: the loader starts it with what its own
	// RUNPATH and the system's directories hold.
	var hosts []string
	for _, o := range objs {
		hosts = append(hosts, o.runpath...)
	}
	for name, o := range objs {
		dirs := append(o.runpath, "/usr/lib", "/lib", "/usr/lib64", "/lib64")
		if !o.program {
			dirs = append(dirs, hosts...)
		}
		// Mozilla's applications load their own directory's libraries first, in the order its
		// dependentlibs.list gives, before anything that NEEDs them.
		if files[path.Join(path.Dir(name), "dependentlibs.list")] {
			dirs = append(dirs, "/"+path.Dir(name))
		}
		for _, lib := range o.needed {
			found := false
			for _, d := range dirs {
				if exists(clean(path.Join(d, lib))) {
					found = true
					break
				}
			}
			if !found {
				problems = append(problems, name+": "+lib+" not found")
			}
		}
	}
	sort.Strings(problems)
	return problems, nil
}

// ownDir is whether d, a directory the loader searches by an object's RUNPATH or RPATH, is in the
// image's read-only /usr, by itself or by the loader's own /lib and /lib64, which link there. A
// relative one is resolved against the working directory the program is started in, and one
// elsewhere - a build's home, /var, /etc - is whoever writes there: either chooses the program's
// libraries.
func ownDir(d string) bool {
	if !path.IsAbs(d) {
		return false
	}
	d = path.Clean(d)
	return slices.ContainsFunc([]string{"/usr", "/lib", "/lib64"}, func(own string) bool {
		return d == own || strings.HasPrefix(d, own+"/")
	})
}

package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// elfObject writes at name under root the least of an x86-64 ELF file that checkELF reads, by its
// section headers as debug/elf does: a dynamic section that NEEDs needed and searches runpath
// (DT_RUNPATH, when not empty), and for a program the interpreter that starts it (PT_INTERP). It
// has no code or segments to load: nothing runs it.
func elfObject(t *testing.T, root, name string, program bool, runpath string, needed ...string) {
	t.Helper()
	strtab := []byte{0}
	str := func(s string) uint64 {
		off := len(strtab)
		strtab = append(append(strtab, s...), 0)
		return uint64(off)
	}
	var dyn []elf.Dyn64
	for _, n := range needed {
		dyn = append(dyn, elf.Dyn64{Tag: int64(elf.DT_NEEDED), Val: str(n)})
	}
	if runpath != "" {
		dyn = append(dyn, elf.Dyn64{Tag: int64(elf.DT_RUNPATH), Val: str(runpath)})
	}
	dyn = append(dyn, elf.Dyn64{Tag: int64(elf.DT_NULL)})
	interp := []byte("/lib/ld-linux-x86-64.so.2\x00")

	const ehsize, phentsize, shentsize, dynsize = 64, 56, 64, 16
	var phnum uint16
	if program {
		phnum = 1
	}
	interpOff := uint64(ehsize + int(phnum)*phentsize)
	strOff := interpOff
	if program {
		strOff += uint64(len(interp))
	}
	dynOff := (strOff + uint64(len(strtab)) + 7) &^ 7
	shOff := dynOff + uint64(len(dyn)*dynsize)

	h := elf.Header64{
		Type: uint16(elf.ET_DYN), Machine: uint16(elf.EM_X86_64), Version: uint32(elf.EV_CURRENT),
		Shoff: shOff, Ehsize: ehsize, Phentsize: phentsize, Phnum: phnum,
		Shentsize: shentsize, Shnum: 3,
	}
	copy(h.Ident[:], elf.ELFMAG)
	h.Ident[elf.EI_CLASS], h.Ident[elf.EI_DATA], h.Ident[elf.EI_VERSION] = byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)
	if program {
		h.Phoff = ehsize
	}
	var b bytes.Buffer
	write := func(v any) {
		if err := binary.Write(&b, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	write(h)
	if program {
		write(elf.Prog64{Type: uint32(elf.PT_INTERP), Flags: uint32(elf.PF_R), Off: interpOff,
			Filesz: uint64(len(interp)), Memsz: uint64(len(interp)), Align: 1})
		b.Write(interp)
	}
	b.Write(strtab)
	b.Write(make([]byte, dynOff-uint64(b.Len())))
	write(dyn)
	write([]elf.Section64{
		{},
		{Type: uint32(elf.SHT_STRTAB), Off: strOff, Size: uint64(len(strtab)), Addralign: 1},
		{Type: uint32(elf.SHT_DYNAMIC), Off: dynOff, Size: uint64(len(dyn) * dynsize), Link: 1,
			Addralign: 8, Entsize: dynsize},
	})
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b.Bytes(), 0o755); err != nil {
		t.Fatal(err)
	}
}

// What the loader finds, checkELF finds: a library through a link, on the object's own RUNPATH
// by $ORIGIN, beside a Mozilla application, and a dlopened plugin's library its host loaded.
func TestCheckELFFindsWhatTheLoaderFinds(t *testing.T) {
	root := tree(t, map[string]string{
		"usr/lib/libc.so.6":                  "->libc.so-2.44",
		"usr/lib/firefox/dependentlibs.list": "libmozsandbox.so\n",
	})
	elfObject(t, root, "usr/lib/libc.so-2.44", false, "")
	elfObject(t, root, "usr/bin/tool", true, "$ORIGIN/../lib/tool", "libc.so.6", "libtool-private.so.1")
	elfObject(t, root, "usr/lib/tool/libtool-private.so.1", false, "", "libc.so.6")
	elfObject(t, root, "usr/lib/firefox/firefox", true, "", "libc.so.6", "libmozsandbox.so")
	elfObject(t, root, "usr/lib/firefox/libmozsandbox.so", false, "", "libc.so.6")
	elfObject(t, root, "usr/bin/gnome-software", true, "/usr/lib/gnome-software", "libgnomesoftware.so.23")
	elfObject(t, root, "usr/lib/gnome-software/libgnomesoftware.so.23", false, "", "libc.so.6")
	elfObject(t, root, "usr/lib/gnome-software/plugins-23/libgs_plugin_flatpak.so", false, "", "libgnomesoftware.so.23")
	problems, err := checkELF(dirLayer{dir: root})
	if err != nil || len(problems) > 0 {
		t.Fatalf("checkELF = %q, %v; want nothing", problems, err)
	}
}

// A program starts with what its own RUNPATH and the system's directories hold: a library only
// another program's RUNPATH reaches is not loaded, and the program does not start.
func TestCheckELFRefusesAProgramAnotherProgramsRunpathReaches(t *testing.T) {
	root := t.TempDir()
	elfObject(t, root, "usr/lib/plug/libq.so", false, "")
	elfObject(t, root, "usr/lib/other/host", true, "/usr/lib/plug", "libq.so")
	elfObject(t, root, "usr/bin/needsq", true, "", "libq.so")
	problems, err := checkELF(dirLayer{dir: root})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"usr/bin/needsq: libq.so not found"}; !slices.Equal(problems, want) {
		t.Fatalf("checkELF = %q, want %q", problems, want)
	}
}

// The loader searches an object's RUNPATH before the system's directories: a directory relative to
// the working directory (ghostty's .zig-cache), one a build left (espeak-ng's /home/build), or one
// $ORIGIN climbs out of /usr to lets whoever writes there choose the program's libraries, and
// checkELF refuses each, even when the system's directories hold every library.
func TestCheckELFRefusesARunpathOutsideTheImage(t *testing.T) {
	for _, runpath := range []string{".zig-cache/o/081e30f8654a31c5059610359808d22e", "/home/build/src/.libs", "$ORIGIN/../../home/build"} {
		t.Run(runpath, func(t *testing.T) {
			root := tree(t, map[string]string{"usr/lib/libc.so.6": "->libc.so-2.44"})
			elfObject(t, root, "usr/lib/libc.so-2.44", false, "")
			elfObject(t, root, "usr/bin/tool", true, runpath, "libc.so.6")
			problems, err := checkELF(dirLayer{dir: root})
			if err != nil {
				t.Fatal(err)
			}
			if len(problems) != 1 || !strings.HasPrefix(problems[0], "usr/bin/tool: ") {
				t.Errorf("checkELF = %q, want one problem with usr/bin/tool's RUNPATH %q", problems, runpath)
			}
		})
	}
}

// dlopen is libc's: an object that NEEDs no library loads none, so its RUNPATH finds nothing for
// a plugin, and a plugin's library only that RUNPATH reaches is not found.
func TestCheckELFRefusesAPluginWhoseOnlyHostNeedsNothing(t *testing.T) {
	root := t.TempDir()
	elfObject(t, root, "usr/lib/plug/libq.so", false, "")
	elfObject(t, root, "usr/lib/other/host", false, "/usr/lib/plug")
	elfObject(t, root, "usr/lib/other/plugin.so", false, "", "libq.so")
	problems, err := checkELF(dirLayer{dir: root})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"usr/lib/other/plugin.so: libq.so not found"}; !slices.Equal(problems, want) {
		t.Fatalf("checkELF = %q, want %q", problems, want)
	}
}

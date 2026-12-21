package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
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

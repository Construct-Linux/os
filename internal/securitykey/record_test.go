package securitykey

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pam_u2f's file has a line an account, its credentials in the order they were added.
func TestMappingsOf(t *testing.T) {
	got := mappings([]Key{
		{Name: "YubiKey", User: "ada", U2F: "a1"},
		{Name: "Backup", User: "ada", U2F: "a2"},
		{Name: "Theirs", User: "ben", U2F: "b1"},
		{Name: "Disk only", User: "ben"},
	})
	if want := "ada:a1:a2\nben:b1\n"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// The record and the mappings are written together, and read back as they were.
func TestKeysRoundTrip(t *testing.T) {
	etc := t.TempDir()
	keys := []Key{{Name: "YubiKey", User: "ada", Slot: 2, U2F: "kh,pk,es256,+presence", Added: "2026-10-05"}}
	if err := Write(etc, keys); err != nil {
		t.Fatal(err)
	}
	got, err := Read(etc)
	if err != nil || len(got) != 1 || got[0] != keys[0] {
		t.Fatalf("%+v %v", got, err)
	}
	m, err := os.ReadFile(filepath.Join(etc, mappingsFile))
	if err != nil || string(m) != "ada:kh,pk,es256,+presence\n" {
		t.Errorf("%q %v", m, err)
	}
	if fi, err := os.Stat(filepath.Join(etc, mappingsFile)); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("%v %v", fi.Mode(), err)
	}
	if none, err := Read(t.TempDir()); err != nil || none != nil {
		t.Errorf("nothing registered: %+v %v", none, err)
	}
}

// A user is the first field of a line pam_u2f reads: one that could end the field or the line - or
// none at all - is refused, and neither file is written.
func TestAKeysUserThatWouldSplitTheMappingsIsRefused(t *testing.T) {
	for _, user := range []string{"", "ada:root", "ada\nroot", "ada root", "ada,root"} {
		etc := t.TempDir()
		if err := Write(etc, []Key{{Name: "YubiKey", User: user, U2F: "kh,pk,es256,+presence"}}); err == nil {
			t.Errorf("%q owned a key", user)
		}
		if entries, _ := os.ReadDir(etc); len(entries) != 0 {
			t.Errorf("%q: %d files written before the refusal", user, len(entries))
		}
	}
}

// The record and pam_u2f's mappings are two files, and a Write whose mappings cannot be written
// (a full /var) leaves the record as it was: one naming a key the mappings do not would hold a key
// add that failed, whose slot was taken back, until the next Write gave it a sign-in; one without a
// key the mappings still sign in with would hide a removed key from construct key remove.
func TestAFailedWriteLeavesTheRecordAsItWas(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a directory its mode refuses")
	}
	etc := t.TempDir()
	ada := Key{Name: "YubiKey", User: "ada", Slot: 2, U2F: "kh,pk,es256,+presence", Added: "2026-10-05"}
	if err := Write(etc, []Key{ada}); err != nil {
		t.Fatal(err)
	}
	// The record's directory writable, the mappings' not.
	if err := os.Chmod(etc, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(etc, 0o755) })
	for what, keys := range map[string][]Key{
		"a key added":   {ada, {Name: "Backup", User: "ada", Slot: 3, U2F: "kh2,pk2,es256,+presence"}},
		"a key removed": nil,
	} {
		err := Write(etc, keys)
		if err == nil {
			t.Fatalf("%s: written with the mappings' directory read-only", what)
		}
		// The error says which file is not as it was: the mappings, never the record put back.
		if msg := err.Error(); !strings.Contains(msg, filepath.Join(etc, mappingsFile)+", which is not put back") || strings.Contains(msg, recordFile+", which is not put back") {
			t.Errorf("%s: %v", what, err)
		}
		if got, err := Read(etc); err != nil || len(got) != 1 || got[0] != ada {
			t.Errorf("%s, the mappings unwritten: the record holds %+v %v", what, got, err)
		}
	}
}

package main

import (
	"os"
	"strings"
	"testing"
)

// keyd's file holds exactly the chords the table says copy, paste and cut send, and nothing else:
// every other Super chord is GNOME's.
func TestKeydFollowsTheKeysTable(t *testing.T) {
	t.Chdir("../..")
	table, err := readKeysTable("image/rootfs/usr/share/construct/keys.json")
	if err != nil {
		t.Fatal(err)
	}
	want, err := table.keydLines()
	if err != nil {
		t.Fatal(err)
	}
	conf, err := os.ReadFile("image/rootfs/etc/keyd/default.conf")
	if err != nil {
		t.Fatal(err)
	}
	if got := keydBindings(string(conf)); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("etc/keyd/default.conf's [meta] layer:\n%s\nkeys.json says:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeydChord(t *testing.T) {
	for accel, want := range map[string]string{"<Control>Insert": "C-insert", "<Shift>Delete": "S-delete", "<Control><Shift>t": "C-S-t", "<Control>x": "C-x"} {
		if got, err := keydChord(accel); err != nil || got != want {
			t.Errorf("%s: %q %v", accel, got, err)
		}
	}
	if _, err := keydChord("<Super>"); err == nil {
		t.Error("an accelerator without a key")
	}
}

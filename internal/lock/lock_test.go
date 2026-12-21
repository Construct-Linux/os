package lock

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A lock written is the lock read back: the configuration it includes and its two parts, each
// sorted by name.
func TestLockFileRoundTrip(t *testing.T) {
	root := Root{Name: "rootfs", Config: "image/apko.yaml", Lock: filepath.Join(t.TempDir(), "apko.lock.yaml"), Task: "rootfs"}
	l := File{Config: root.Config, Ours: []Pin{{"pcsc-lite", "2.5.3-r1"}, {"mesa", "26.2.5-r1"}}, Wolfi: []Pin{{"zlib", "1.3.2.1_rc20260921-r0"}, {"glib", "2.86.0-r0"}}, Provided: []string{"glibc-locale-es", "glibc-locale-en"}}
	if err := l.Write(root); err != nil {
		t.Fatal(err)
	}
	got, err := Read(root.Lock)
	if err != nil {
		t.Fatal(err)
	}
	want := File{Config: root.Config, Ours: []Pin{{"mesa", "26.2.5-r1"}, {"pcsc-lite", "2.5.3-r1"}}, Wolfi: []Pin{{"glib", "2.86.0-r0"}, {"zlib", "1.3.2.1_rc20260921-r0"}}}
	if !slices.Equal(got.Ours, want.Ours) || !slices.Equal(got.Wolfi, want.Wolfi) || got.Config != want.Config || strings.Join(got.Provided, " ") != "glibc-locale-en glibc-locale-es" {
		t.Errorf("read back %+v, want %+v", got, want)
	}
	if un := got.Uncovered([]string{"mesa", "glibc-locale-en", "new"}); strings.Join(un, " ") != "glibc-locale-en new" {
		t.Errorf("uncovered: %v", un)
	}
	if none, err := Read(filepath.Join(t.TempDir(), "none")); err != nil || len(none.Pinned()) != 0 {
		t.Errorf("a lock not written yet is empty: %+v, %v", none, err)
	}
}

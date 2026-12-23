package update

import (
	"slices"
	"testing"
)

// versionOrder is what Compare(a, b) is; Compare(b, a) is its opposite.
type versionOrder struct {
	a, b string
	want int
}

// ordered says each of versions is newer than every one before it.
func ordered(versions ...string) []versionOrder {
	var orders []versionOrder
	for i, older := range versions {
		for _, newer := range versions[i+1:] {
			orders = append(orders, versionOrder{newer, older, 1})
		}
	}
	return orders
}

// Versions are ordered as systemd orders them, since systemd-boot picks the kernel image to boot
// by that order, and every version is as new as itself.
func TestCompare(t *testing.T) {
	orders := slices.Concat(
		// As systemd's own test of strverscmp_improved lists them.
		ordered("~1", "ab", "abb", "abc", "0001", "002", "12", "122", "122.9", "123~rc1", "123", "123-a",
			"123-a.1", "123-a1", "123-a1.1", "123-3", "123-3.1", "123^patch1", "123^1", "123.a-1", "123.1-1",
			"123a-1", "124"),
		// The desktop's versions as cmd/image usb writes them - a release's day and build number,
		// 20261001.2, or a development build's UTC time, 20261001.134321 - are ordered by the day,
		// then by the number: a day's 10th release after its 9th, and a development build after the
		// day's releases.
		ordered("20260930.235959", "20261001.1", "20261001.9", "20261001.10", "20261001.090000",
			"20261001.134321", "20261002.1", "20261002.010101", "20270101.000000"),
		[]versionOrder{
			// The pairs systemd's test holds.
			{"123.45-67.89", "123.45-67.88", 1},
			{"123.45-67.89a", "123.45-67.89", 1},
			{"123.45-67.89", "123.45-67.ab", 1},
			{"123.45-67.89", "123.45-67.9", 1},
			{"123.45-67.89", "123.45-67", 1},
			{"123.45-67.89", "123.45-66.89", 1},
			{"123.45-67.89", "123.45-9.99", 1},
			{"123.45-67.89", "123.42-99.99", 1},
			{"123.45-67.89", "123-99.99", 1},
			{"123.45-67.89", "123~rc1-99.99", 1},
			{"123-45.67.89", "123~rc1-99.99", 1},
			{"123~rc2-67.89", "123~rc1-99.99", 1},
			{"123^aa2-67.89", "123~rc1-99.99", 1},
			{"123aa2-67.89", "123~rc1-99.99", 1},
			{"123^aa2-67.89", "123-99.99", 1},
			{"123aa2-67.89", "123-99.99", 1},
			{"123.45-67.89", "123^45-67.89", 1},
			{"123^aa2-67.89", "123^aa1-99.99", 1},
			{"123aa2-67.89", "123^aa2-67.89", 1},
			{"123.aa2-67.89", "123.aa1-99.99", 1},
			{"123aa2-67.89", "123.aa2-67.89", 1},
			// Letters of either case, and a segment of letters past the first, longer than another.
			{"123.B", "123.A", 1},
			{"123Z", "123", 1},
			{"1.abc", "1.ab", 1},
			{"1.b", "1.abc", 1},
			// Bare metal's own: a commit's time, a later commit's, and the update lane's builds after
			// one, which add a segment.
			{"20260930.085458", "20260930.051343", 1},
			{"20261001.000000", "20260930.235959", 1},
			{"20260930.051343.1", "20260930.051343", 1},
			{"20260930.051343.2", "20260930.051343.1", 1},
			{"20260930.051343.10", "20260930.051343.9", 1},
			// What is not a version character is skipped, and leading zeros are no part of a number.
			{"123_aa2-67.89", "123aa+2-67.89", 0},
			{"1.0010", "1.10", 0},
			{"20260930.051343", "20260930.51343", 0},
			// No version is older than any.
			{"", "1", -1},
			// Right past a '~' systemd skips nothing before it looks for the end, and compares the
			// character there as x86-64's signed char: a byte from 0x80 up is older than the end,
			// any other newer. These run without systemd-analyze, which
			// TestCompareAgreesWithSystemdPastATilde needs.
			{"~", "~\x80", 1},
			{"1~", "1~\xff", 1},
			{"~_", "~", 1},
			{"1~+", "1~", 1},
		},
	)
	for _, o := range orders {
		if got := Compare(o.a, o.b); got != o.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", o.a, o.b, got, o.want)
		}
		if got := Compare(o.b, o.a); got != -o.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", o.b, o.a, got, -o.want)
		}
	}
	// A Compare that takes a character for a version's that is none can step past nothing and
	// compare a version with itself forever: what it says of two versions fails it first.
	if t.Failed() {
		return
	}
	for _, o := range orders {
		for _, v := range []string{o.a, o.b} {
			if got := Compare(v, v); got != 0 {
				t.Errorf("Compare(%q, %q) = %d, want 0", v, v, got)
			}
		}
	}
}

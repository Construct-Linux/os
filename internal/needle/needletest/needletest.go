// Package needletest writes the specs the needles' tests compare views by.
package needletest

import (
	"testing"

	"github.com/Construct-Linux/os/internal/needle"
)

// Screen is a 100x100 test view's screen.
var Screen = needle.Screen{W: 100, H: 100, Scale: 1, StageW: 100, StageH: 100}

// Spec is a whole spec for a test view; a needle's is approved.
func Spec(approved bool, ignore, actors []needle.Rect) needle.Spec {
	s := needle.Spec{Group: needle.GroupShell, About: "a test view", Rules: []string{"S1"}, Scheme: "dark", Screen: Screen, Ignore: ignore, Actors: actors}
	if approved {
		share := 0.01
		s.Approved = &needle.Approval{Build: "20261004.1", OS: "abc", Share: &share}
	}
	return s
}

// WriteSpec writes s at p, failing the test when it cannot.
func WriteSpec(t testing.TB, p string, s needle.Spec) {
	t.Helper()
	if err := s.Write(p); err != nil {
		t.Fatal(err)
	}
}

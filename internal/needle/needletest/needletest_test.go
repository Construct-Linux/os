package needletest

import (
	"path/filepath"
	"testing"

	"github.com/Construct-Linux/os/internal/needle"
)

// A test view's spec is whole, so needle reads back what was written; a needle's is approved.
func TestSpec(t *testing.T) {
	p := filepath.Join(t.TempDir(), "shell-x.json")
	ignore := []needle.Rect{{X: 1, Y: 2, W: 3, H: 4, Why: "a face"}}
	WriteSpec(t, p, Spec(true, ignore, nil))
	got, err := needle.ReadSpec(p, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.Screen != Screen || len(got.Ignore) != 1 || got.Approved == nil || got.Approved.Share == nil {
		t.Errorf("read back %+v", got)
	}
	if s := Spec(false, nil, nil); s.Approved != nil {
		t.Errorf("a run's spec approved: %+v", s.Approved)
	}
}

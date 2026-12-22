package testns

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The run Again makes writes its coverage counters where its caller's are merged as it ends: the
// directory go test -cover names, or, for a binary given only -test.coverprofile - as gremlins
// runs each test for its map - one made beside the profile, which the caller then merges from. A
// caller that counts no coverage passes nothing on. Its run is the calling test alone, with env.
func TestAgainWritesItsCoverageWhereTheCallersIsMerged(t *testing.T) {
	dir, profile := flag.Lookup("test.gocoverdir").Value, flag.Lookup("test.coverprofile").Value
	was := [2]string{dir.String(), profile.String()}
	t.Cleanup(func() { _ = dir.Set(was[0]); _ = profile.Set(was[1]) })
	set := func(d, p string) {
		_ = dir.Set(d)
		_ = profile.Set(p)
	}
	// forwarded says whether the run Again makes writes its counters where the caller merges.
	forwarded := func() bool {
		cmd := Again(t, "CONSTRUCT_TEST_RUN=1")
		if cmd.Args[0] != os.Args[0] || cmd.Args[1] != "-test.run=^"+t.Name()+"$" || !slices.Contains(cmd.Env, "CONSTRUCT_TEST_RUN=1") {
			t.Errorf("Again runs %v", cmd.Args)
		}
		d := dir.String()
		return d != "" && slices.Contains(cmd.Args, "-test.gocoverdir="+d) && slices.Contains(cmd.Env, "GOCOVERDIR="+d)
	}

	beside := t.TempDir()
	set("", filepath.Join(beside, "profile.cov"))
	if !forwarded() || filepath.Dir(dir.String()) != beside {
		t.Errorf("a profile alone: the run writes to %q", dir.String())
	}
	named := t.TempDir()
	set(named, filepath.Join(beside, "profile.cov"))
	if !forwarded() || dir.String() != named {
		t.Errorf("a directory named: the run writes to %q", dir.String())
	}
	for _, p := range []string{"", "profile.cov"} {
		set("", p)
		if cmd := Again(t); len(cmd.Args) != 2 || dir.String() != "" {
			t.Errorf("profile %q: the run is %v, the caller merges from %q", p, cmd.Args, dir.String())
		}
	}
}

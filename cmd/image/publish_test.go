package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/update"
)

// taskSteps are the commands task runs for args (a task, and its variables), in order and with
// the tasks it calls among them, as task --dry --force prints them: what the Taskfile does, read by
// task itself. It reads a copy of Taskfile.yml, so no checkout's .env names a key, in env (nil:
// the test's). Without colour: task colours its lines when CI is set, as GitHub's runners set it,
// and a coloured line does not start "task: [".
func taskSteps(t *testing.T, env []string, args ...string) []string {
	t.Helper()
	if _, err := exec.LookPath("task"); err != nil {
		t.Skip("task is not installed")
	}
	taskfile, err := os.ReadFile(filepath.Join("..", "..", "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Taskfile.yml"), taskfile)
	cmd := exec.Command("task", append([]string{"--color=false", "--dry", "--force"}, args...)...)
	cmd.Dir, cmd.Env = dir, env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("task --dry %s: %v\n%s", strings.Join(args, " "), err, stderr.Bytes())
	}
	var steps []string
	for _, line := range strings.Split(strings.TrimSpace(stderr.String()), "\n") {
		if _, step, ok := strings.Cut(line, "] "); ok && strings.HasPrefix(line, "task: [") {
			steps = append(steps, step)
		} else if len(steps) > 0 {
			steps[len(steps)-1] += "\n" + line
		}
	}
	return steps
}

// signs is whether a step signs: an image command given a key.
func signs(step string) bool {
	args, ok := strings.CutPrefix(step, "go run ./cmd/image ")
	return ok && strings.Contains(" "+args+" ", " -key ")
}

// publishes is whether a step puts something where machines or people take it from: a GitHub
// Release, or a write to or a removal from the bucket. A copy from the bucket into the checkout -
// an index to change - is not; any other use of aws s3 or gh release is taken for one.
func publishes(step string) bool {
	f := strings.Fields(step)
	for i := 0; i+2 < len(f); i++ {
		switch {
		case f[i] == "gh" && f[i+1] == "release":
			if f[i+2] != "list" && f[i+2] != "download" && f[i+2] != "view" {
				return true
			}
		case f[i] == "aws" && f[i+1] == "s3":
			var paths []string
			for _, a := range f[i+3:] {
				if !strings.HasPrefix(a, "-") {
					paths = append(paths, a)
				}
			}
			fetch := f[i+2] == "cp" && len(paths) == 2 && strings.HasPrefix(paths[0], "s3://") && !strings.HasPrefix(paths[1], "s3://")
			if !fetch {
				return true
			}
		}
	}
	return false
}

// Publishing and promoting a release make each signature before they publish anything, but an
// index's, which is made where the index is put up, last (TestReleaseTasksChangeAnIndexOnlyWhereTheyReadIt):
// a signing step refused - a build the release key is not to sign, KMS unreachable - then leaves
// nothing half published, such as a GitHub Release, a stick at dl or a release's files with no
// index that lists them. A withdrawal is not held to it: each index it puts up offers the release
// to fewer.
func TestReleaseTasksSignBeforeTheyPublish(t *testing.T) {
	for name, args := range map[string][]string{
		"release:publish":            {"release:publish", "VERSION=20261004.1", "CONSTRUCT_DIST_BUCKET=dist"},
		"release:publish, the first": {"release:publish", "VERSION=20261004.1", "CONSTRUCT_DIST_BUCKET=dist", "NEW=true"},
		"release:promote":            {"release:promote", "VERSION=20261004.1", "CONSTRUCT_DIST_BUCKET=dist"},
	} {
		t.Run(name, func(t *testing.T) {
			steps := taskSteps(t, nil, args...)
			firstPublish := slices.IndexFunc(steps, func(s string) bool {
				changes, _ := indexStep(s)
				return publishes(s) || changes
			})
			if firstPublish < 0 || !slices.ContainsFunc(steps, signs) {
				t.Fatalf("no step signs, or none publishes:\n%s", strings.Join(steps, "\n"))
			}
			for _, s := range steps[firstPublish+1:] {
				if changes, _ := indexStep(s); signs(s) && !changes {
					t.Errorf("%q publishes before %q signs", steps[firstPublish], s)
				}
			}
		})
	}
}

// indexStep is whether step changes an index in the bucket: channel-index against it (-bucket),
// which reads the index, changes it and puts it up only over the index it read. With -check it
// changes nothing.
func indexStep(step string) (changes, checks bool) {
	args, ok := strings.CutPrefix(step, "go run ./cmd/image channel-index ")
	if !ok || !strings.Contains(" "+args+" ", " -bucket ") {
		return false, false
	}
	check := strings.Contains(" "+args+" ", " -check ")
	return !check, check
}

// An index in the bucket is changed only by the step that reads it, which puts it up over the
// index it read alone: a release published, promoted or withdrawn meanwhile is not undone by an
// index read before it went up. No other step puts an index up or takes a stick it named away,
// and release:publish changes dl's index and then the channel's last, once what they name is up,
// each checked as it will be changed before anything is published.
func TestReleaseTasksChangeAnIndexOnlyWhereTheyReadIt(t *testing.T) {
	for name, args := range map[string][]string{
		"release:publish":            {"release:publish", "VERSION=20261004.1", "CONSTRUCT_DIST_BUCKET=dist"},
		"release:publish, the first": {"release:publish", "VERSION=20261004.1", "CONSTRUCT_DIST_BUCKET=dist", "NEW=true"},
		"release:promote":            {"release:promote", "VERSION=20261004.1", "CONSTRUCT_DIST_BUCKET=dist"},
		"release:withdraw":           {"release:withdraw", "VERSION=20261004.1", "CHANNEL=testing", "CONSTRUCT_DIST_BUCKET=dist"},
		"release:withdraw, dl":       {"release:withdraw", "VERSION=20261004.1", "CHANNEL=dl", "CONSTRUCT_DIST_BUCKET=dist"},
	} {
		t.Run(name, func(t *testing.T) {
			steps := taskSteps(t, nil, args...)
			var changes []string
			for _, s := range steps {
				if c, _ := indexStep(s); c {
					changes = append(changes, s)
				} else if publishes(s) && (strings.Contains(s, update.SumsFile) || strings.Contains(s, " rm ")) {
					t.Errorf("%q puts an index up, or takes a stick away, apart from the index's change", strings.SplitN(s, "\n", 2)[0])
				}
			}
			if len(changes) == 0 {
				t.Fatalf("no step changes an index:\n%s", strings.Join(steps, "\n"))
			}
			if args[0] != "release:publish" {
				return
			}
			n := len(steps)
			if len(changes) != 2 || steps[n-2] != changes[0] || steps[n-1] != changes[1] ||
				!strings.Contains(changes[0], " -kind dl ") || !strings.Contains(changes[1], " -channel testing ") {
				t.Errorf("release:publish ends with %q; want dl's index changed, then testing's", steps[n-2:])
			}
			firstPublish := slices.IndexFunc(steps, publishes)
			for _, c := range changes {
				at := " -kind dl "
				if i := strings.Index(c, " -channel "); i >= 0 {
					at = " -channel " + strings.Fields(c[i:])[1] + " "
				}
				if i := slices.IndexFunc(steps, func(s string) bool {
					_, check := indexStep(s)
					return check && strings.Contains(s, at)
				}); i < 0 || i > firstPublish {
					t.Errorf("%s's index is not checked before anything is published", at)
				}
			}
		})
	}
}

// release:publish's image steps, run in order on the release build task usb made - as the builder
// runs them, but with no KMS to reach - get as far as the release key with the sticks' SHA256SUMS,
// which dl's index lists: it is the build's own stick, compressed from the disk task usb laid,
// and the signing step lets it by. The step goes on to read the release key's public half, which
// this checkout lacks, and stops there.
func TestReleasePublishSignsTheSticksSumsOfItsBuild(t *testing.T) {
	const version = "20261004.1"
	steps := taskSteps(t, nil, "release:publish", "VERSION="+version, "CONSTRUCT_DIST_BUCKET=dist", "NEW=true")
	stageRelease(t, built{Version: version, Release: true, RootHash: testRootHash})
	co, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	disk := []byte("the stick's disk, as usb-disk laid it")
	writeFile(t, filepath.Join(out, "usb", "disk.raw"), disk)
	// What release:publish's earlier steps read and make: the baked root's packages, its directory.
	writeFile(t, filepath.Join(out, "usb", "root", "usr/lib/apk/db/installed"), []byte("P:glibc\nV:2.42-r0\n\n"))
	if err := os.MkdirAll(filepath.Join(out, "publish"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stopped, stderr string
	for _, step := range steps {
		args, ok := strings.CutPrefix(step, "go run ./cmd/image ")
		if !ok {
			continue
		}
		if said, err := runImage(t, co, strings.Fields(args)...); err != nil {
			stopped, stderr = step, said
			break
		}
	}
	if !signs(stopped) || !strings.Contains(stopped, "-dir _output/stick") {
		t.Fatalf("release:publish stopped at %q, not at the sticks' signature: %s", stopped, stderr)
	}
	if strings.Contains(stderr, "signed with a release's key") || !strings.Contains(stderr, "keys/release.pgp") {
		t.Fatalf("%q is refused on the release build it publishes: %s", stopped, stderr)
	}
	sums, err := os.ReadFile(filepath.Join(out, "stick", update.SumsFile))
	if err != nil {
		t.Fatal(err)
	}
	stick := filepath.Join(out, "stick", update.ImageID+"_"+version+".raw.xz")
	xz, err := os.ReadFile(stick)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(xz)
	if want := hex.EncodeToString(sum[:]) + "  " + filepath.Base(stick) + "\n"; string(sums) != want {
		t.Errorf("the sticks' SHA256SUMS is %q, want %q", sums, want)
	}
	if got, err := exec.Command("xz", "-dc", stick).Output(); err != nil || !bytes.Equal(got, disk) {
		t.Errorf("%s is not the stage's disk compressed: %v", stick, err)
	}
}

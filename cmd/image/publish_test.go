package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/update"
)

// fakeAWS is the dist bucket as aws s3 sees it, in a directory: each object a file at
// $FAKE_S3/dist/<key>. cp puts a file at a key, sync a directory's files under one, and rm
// --recursive deletes what --include names. Every call is logged, in order, to $FAKE_S3/calls, and
// one its log line FAKE_FAIL matches, a shell pattern, fails as one the network refused, changing
// nothing. $FAKE_S3/meanwhile, when there, runs once before a put of testing's index: another change.
const fakeAWS = `#!/bin/bash
set -u
store=$FAKE_S3/dist
printf '%s\n' "$*" >> "$FAKE_S3/calls"
[ -n "${FAKE_FAIL:-}" ] && case "$*" in $FAKE_FAIL) echo "aws: connection reset" >&2; exit 255 ;; esac
[ "$1" = s3 ] && [ "$3" = --only-show-errors ] || exit 252
op=$2
shift 3
case "$op" in
cp)
  if [ "$2" = s3://dist/updates/testing/SHA256SUMS ] && [ -f "$FAKE_S3/meanwhile" ]; then
    mv "$FAKE_S3/meanwhile" "$FAKE_S3/ran" && bash "$FAKE_S3/ran"
  fi
  key=${2#s3://dist/} && mkdir -p "$(dirname "$store/$key")" && cp "$1" "$store/$key" ;;
sync) key=${2#s3://dist/} && mkdir -p "$store/$key" && cp -r "$1/." "$store/$key" ;;
rm)
  [ "$1 $2 $3 $4" = "--recursive s3://dist/dl/ --exclude *" ] || exit 252
  shift 4
  while [ $# -gt 0 ]; do [ "$1" = --include ] || exit 252; rm -f "$store/dl/$2"; shift 2; done ;;
*) exit 252 ;;
esac
`

// fakeGH is GitHub as gh sees it: its refs are those of $FAKE_GH/origin.git, the checkout's origin,
// and each release's assets are under $FAKE_GH/releases/<tag>, the newest's tag in $FAKE_GH/latest.
// Creating a ref that is there fails as GitHub's 422 does; a call with another GH_TOKEN than the
// builder's fails, and so does a release created without --verify-tag, which would make a tag gh
// found missing. Calls are logged and fail as the bucket's do, "gh" first.
const fakeGH = `#!/bin/bash
set -u
gh=$FAKE_GH
printf 'gh %s\n' "$*" >> "$FAKE_S3/calls"
[ -n "${FAKE_FAIL:-}" ] && case "gh $*" in $FAKE_FAIL) echo "gh: HTTP 502" >&2; exit 1 ;; esac
[ "${GH_TOKEN:-}" = "` + builderToken + `" ] || { echo "gh: GH_TOKEN ${GH_TOKEN:-unset}" >&2; exit 4; }
case "$1 $2" in
"release list") cat "$gh/latest" 2>/dev/null; exit 0 ;;
"release download")
  tag=$3 dir= files=()
  shift 3
  while [ $# -gt 0 ]; do case "$1" in -D) dir=$2; shift 2 ;; -p) files+=("$gh/releases/$tag/$2"); shift 2 ;; *) shift ;; esac; done
  mkdir -p "$dir" && cp "${files[@]}" "$dir/" ;;
"release create")
  tag=$3
  shift 3
  case " $* " in *" --verify-tag "*) ;; *) echo "release create without --verify-tag" >&2; exit 1 ;; esac
  git -C "$gh/origin.git" rev-parse -q --verify "refs/tags/$tag" >/dev/null || { echo "tag $tag does not exist" >&2; exit 1; }
  d=$gh/releases/$tag
  mkdir -p "$d"
  while [ $# -gt 0 ]; do
    case "$1" in
    --verify-tag) shift ;;
    --title) printf '%s' "$2" > "$gh/title"; shift 2 ;;
    --notes-file) cp "$2" "$gh/notes"; shift 2 ;;
    *) cp "$1" "$d/"; shift ;;
    esac
  done ;;
api*)
  shift
  method=GET ref= sha= p=
  while [ $# -gt 0 ]; do
    case "$1" in
    --silent) shift ;;
    --method) method=$2; shift 2 ;;
    --jq) shift 2 ;;
    -f) case "$2" in ref=*) ref=${2#ref=} ;; sha=*) sha=${2#sha=} ;; esac; shift 2 ;;
    *) p=$1; shift ;;
    esac
  done
  if [ "$method" = POST ]; then
    [ "$p" = 'repos/{owner}/{repo}/git/refs' ] || exit 1
    git -C "$gh/origin.git" update-ref "$ref" "$sha" 0000000000000000000000000000000000000000 || { echo 'Reference already exists (HTTP 422)' >&2; exit 1; }
    exit 0
  fi
  git -C "$gh/origin.git" rev-parse -q --verify "refs/${p#'repos/{owner}/{repo}/git/ref/'}" || { echo 'Not Found (HTTP 404)' >&2; exit 1; } ;;
*) echo "gh: $1 $2 is not GitHub's" >&2; exit 1 ;;
esac
`

const builderToken = "the builder's token"

// fakeToken is construct-github-token, which answers the builder's token, or fails when FAKE_FAIL
// matches its name.
const fakeToken = `#!/bin/sh
[ -n "${FAKE_FAIL:-}" ] && case construct-github-token in $FAKE_FAIL) echo "no installation token" >&2; exit 1 ;; esac
echo "` + builderToken + `"
`

// releaseWorld is a release's world: the dist bucket, GitHub, the release key, and a checkout, the
// test's directory.
type releaseWorld struct {
	s3, gh, bin, co string
	key             testRelease
	version         string
}

func newReleaseWorld(t *testing.T) releaseWorld {
	t.Helper()
	w := releaseWorld{s3: t.TempDir(), gh: t.TempDir(), bin: t.TempDir(), key: newTestRelease(t), version: "20261004.1"}
	pubring, err := os.ReadFile(w.key.pubring)
	must(t, err)
	w.co = gitRepo(t, map[string][]byte{releasePubring: pubring, "keys/pcr-public.pem": []byte("the PCR key's half")})
	gitIn(t, w.co, "clone", "-q", "--bare", w.co, filepath.Join(w.gh, "origin.git"))
	gitIn(t, w.co, "remote", "add", "origin", filepath.Join(w.gh, "origin.git"))
	for name, script := range map[string]string{"aws": fakeAWS, "gh": fakeGH, "construct-github-token": fakeToken} {
		writeFile(t, filepath.Join(w.bin, name), []byte(script))
		must(t, os.Chmod(filepath.Join(w.bin, name), 0o755))
	}
	t.Setenv("FAKE_S3", w.s3)
	t.Setenv("FAKE_GH", w.gh)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("PATH", w.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(w.co)
	return w
}

// past lays the release v as publish left it, given to channels: its tags, its signed SHA256SUMS
// and its stick's on GitHub, and its stick at dl.
func (w releaseWorld) past(t *testing.T, v string, channels ...string) {
	t.Helper()
	for _, tag := range append([]string{""}, channels...) {
		gitIn(t, w.co, "push", "-q", "origin", "HEAD:refs/tags/"+filepath.Join(tag, "v"+v))
	}
	gitIn(t, w.co, "tag", "v"+v)
	at := filepath.Join(w.gh, "releases", "v"+v)
	for name, sums := range map[string]string{update.SumsFile: releaseSums(v), stickSumsFile: stickSums(v)} {
		writeFile(t, filepath.Join(at, name), []byte(sums))
		w.key.sign(t, filepath.Join(at, name))
	}
	writeFile(t, filepath.Join(at, "packages.txt"), []byte("glibc 2.41-r0\n"))
	writeFile(t, filepath.Join(w.gh, "latest"), []byte("v"+v+"\n"))
	writeFile(t, w.object("dl/"+stickName(v)), []byte("stick "+v))
}

// stage lays what task usb and task scan leave for release:publish: the release usb-sign wrote,
// signed with the release key, the stick's disk, the baked root's packages, the SBOM and Grype's
// report.
func (w releaseWorld) stage(t *testing.T) {
	t.Helper()
	dir := releaseDir(w.version)
	writeReleaseDir(t, dir, w.version, testRootHash)
	w.key.sign(t, filepath.Join(dir, update.SumsFile))
	raw, err := json.Marshal(built{Version: w.version, Release: true, RootHash: testRootHash})
	must(t, err)
	writeFile(t, filepath.Join(out, "usb", builtFile), raw)
	writeFile(t, filepath.Join(out, "usb", "disk.raw"), []byte("the stick's disk, as usb-disk laid it"))
	writeFile(t, filepath.Join(out, "usb", "root", apkDB), []byte("P:glibc\nV:2.42-r0\n\n"))
	for f, data := range map[string]string{"sbom.spdx.json": "{}", "grype.json": `{"matches": []}`, "report.md": "# Grype\n"} {
		writeFile(t, filepath.Join(out, "scan", f), []byte(data))
	}
}

// release runs image release with the change, of version unless it is "", in the bucket with the
// release key.
func (w releaseWorld) release(change, version string) error {
	args := []string{change, "-bucket", "dist", "-key", w.key.key}
	if version != "" {
		args = append(args, "-version", version)
	}
	return releaseCmd(args)
}

// object is the path of the bucket's object at key.
func (w releaseWorld) object(key string) string { return filepath.Join(w.s3, "dist", key) }

// lists are the versions the index at at lists, "none" for no index, once its signature is checked
// as a machine checks it.
func (w releaseWorld) lists(t *testing.T, at string) string {
	t.Helper()
	sums, err := os.ReadFile(w.object(at + "/" + update.SumsFile))
	if os.IsNotExist(err) {
		return "none"
	}
	must(t, err)
	sig, err := os.ReadFile(w.object(at + "/" + update.SignatureFile))
	must(t, err)
	pubring, err := os.ReadFile(w.key.pubring)
	must(t, err)
	keys, err := update.ParseKeyring(pubring)
	must(t, err)
	if err := update.Verify(keys, sums, sig); err != nil {
		t.Fatalf("%s's index does not verify: %v\n%s", at, err, sums)
	}
	var versions []string
	for _, line := range strings.Split(string(sums), "\n") {
		_, name, _ := strings.Cut(line, "  ")
		v, ok := strings.CutSuffix(strings.TrimPrefix(name, update.ImageID+"_"), ".raw.xz")
		if at != sticks {
			v, ok = strings.CutSuffix(strings.TrimPrefix(name, update.ImageID+"_"), ".efi")
		}
		if ok {
			versions = append(versions, v)
		}
	}
	return strings.Join(versions, " ")
}

// holds fails the test for an index that does not list what want says, by its place.
func (w releaseWorld) holds(t *testing.T, want map[string]string) {
	t.Helper()
	for at, versions := range want {
		if got := w.lists(t, at); got != versions {
			t.Errorf("%s lists %q, want %q", at, got, versions)
		}
	}
}

// tagged is the commit origin's tag is on, "" for none.
func (w releaseWorld) tagged(t *testing.T, tag string) string {
	t.Helper()
	commit, _, _ := strings.Cut(gitIn(t, w.co, "ls-remote", "origin", "refs/tags/"+tag), "\t")
	return commit
}

// writes are the calls to the bucket and GitHub that change them, in order, whether they did or
// were refused: "tag <ref>", "release <tag>", "cp <key>", "sync <key>" and "rm <sticks>".
func (w releaseWorld) writes(t *testing.T) []string {
	t.Helper()
	calls, err := os.ReadFile(filepath.Join(w.s3, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var writes []string
	for _, c := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		f := strings.Fields(c)
		switch {
		case len(f) == 0:
		case f[0] == "gh" && slices.Contains(f, "POST"):
			writes = append(writes, "tag "+strings.TrimPrefix(f[slices.Index(f, "-f")+1], "ref=refs/tags/"))
		case f[0] == "gh" && f[1] == "release" && f[2] == "create":
			writes = append(writes, "release "+f[3])
		case f[0] == "s3" && f[1] == "rm":
			writes = append(writes, strings.Join(append([]string{"rm"}, f[7:]...), " "))
		case f[0] == "s3":
			writes = append(writes, f[1]+" "+strings.TrimPrefix(f[4], "s3://dist/"))
		}
	}
	return writes
}

// publishWrites are the writes of the staged release's publishing, in order, with no other release
// before it.
func (w releaseWorld) publishWrites(t *testing.T) []string {
	t.Helper()
	files, err := os.ReadDir(releaseDir(w.version))
	must(t, err)
	want := []string{"tag v" + w.version}
	for _, f := range files {
		if cdnFile(f.Name()) {
			want = append(want, "cp updates/releases/"+w.version+"/"+f.Name())
		}
	}
	return append(want, "release v"+w.version, "cp dl/"+stickName(w.version), "sync keys/", "tag testing/v"+w.version,
		"cp updates/testing/SHA256SUMS", "cp updates/testing/SHA256SUMS.gpg", "cp dl/SHA256SUMS", "cp dl/SHA256SUMS.gpg", "rm")
}

// A release is published: the version's tag first, before anything is uploaded; the files machines
// download on the update CDN, the other files, its stick's SHA256SUMS and the notes as its GitHub
// Release, its stick at dl, the public keys at keys/; and last, once all of it is up, its record
// and the indexes, which list it before the releases there were, dl's oldest stick gone.
func TestAReleaseIsPublished(t *testing.T) {
	for name, earlier := range map[string][]string{"the first": nil, "a later one": {"20261001.1", "20261002.1", "20261003.1"}} {
		t.Run(name, func(t *testing.T) {
			w := newReleaseWorld(t)
			w.stage(t)
			lists := w.version
			want := w.publishWrites(t)
			for _, v := range earlier {
				w.past(t, v, "testing")
			}
			if earlier != nil {
				lists = w.version + " 20261003.1 20261002.1"
				want[len(want)-1] = "rm --include " + stickName("20261001.1")
			}
			must(t, w.release("publish", w.version))
			if got := w.writes(t); !slices.Equal(got, want) {
				t.Errorf("wrote\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			w.holds(t, map[string]string{"updates/testing": lists, sticks: lists, "updates/stable": "none"})
			head := gitIn(t, w.co, "rev-parse", "HEAD")
			for _, tag := range []string{"v" + w.version, "testing/v" + w.version} {
				if got := w.tagged(t, tag); got != head {
					t.Errorf("%s tags %q, want the checkout's commit %s", tag, got, head)
				}
			}
			same := func(object, file string) {
				t.Helper()
				got, _ := os.ReadFile(object)
				if data, err := os.ReadFile(file); err != nil || !bytes.Equal(got, data) {
					t.Errorf("%s is not %s (%v)", object, file, err)
				}
			}
			rel, stick, onGitHub := releaseDir(w.version), filepath.Join(out, "stick"), filepath.Join(w.gh, "releases", "v"+w.version)
			files, err := os.ReadDir(rel)
			must(t, err)
			wantAssets := []string{"grype.json", "grype.md", "packages.txt", "release.pgp", "sbom.spdx.json", stickSumsFile, stickSumsFile + ".gpg"}
			for _, f := range files {
				if cdnFile(f.Name()) {
					same(w.object("updates/releases/"+w.version+"/"+f.Name()), filepath.Join(rel, f.Name()))
				} else {
					wantAssets = append(wantAssets, f.Name())
					same(filepath.Join(onGitHub, f.Name()), filepath.Join(rel, f.Name()))
				}
			}
			if len(files)-(len(wantAssets)-7) != 3 {
				t.Errorf("the CDN takes %d files, want the root, its verity tree and the kernel image", len(files)-(len(wantAssets)-7))
			}
			got, err := os.ReadDir(onGitHub)
			must(t, err)
			var assets []string
			for _, a := range got {
				assets = append(assets, a.Name())
			}
			slices.Sort(wantAssets)
			if !slices.Equal(assets, wantAssets) {
				t.Errorf("GitHub Release v%s holds %q, want %q", w.version, assets, wantAssets)
			}
			same(filepath.Join(onGitHub, stickSumsFile), filepath.Join(stick, update.SumsFile))
			same(w.object("dl/"+stickName(w.version)), filepath.Join(stick, stickName(w.version)))
			same(w.object("keys/release.pgp"), releasePubring)
			if disk, err := exec.Command("xz", "-dc", filepath.Join(stick, stickName(w.version))).Output(); err != nil || string(disk) != "the stick's disk, as usb-disk laid it" {
				t.Errorf("the stick is not the build's disk compressed: %v", err)
			}
			if title, _ := os.ReadFile(filepath.Join(w.gh, "title")); string(title) != "CONSTRUCT "+w.version {
				t.Errorf("the release is titled %q", title)
			}
			notes, _ := os.ReadFile(filepath.Join(w.gh, "notes"))
			if compares := strings.Contains(string(notes), "2.41-r0"); compares != (earlier != nil) {
				t.Errorf("the notes compare with the release before: %v\n%s", compares, notes)
			}
		})
	}
}

// A publish whose step fails goes no further: nothing is published before all of it is made and
// signed, and no index lists what is not all up. The next release is published over it, and the
// version, reserved and never given to testing, is in no index.
func TestAReleaseFailingAStepGoesNoFurther(t *testing.T) {
	for name, c := range map[string]struct {
		fail string // the shell pattern FAKE_FAIL fails calls by
		set  func(t *testing.T, w *releaseWorld)
		upTo string // the prefix of the last write made, the failing one when it is a write; "" for none
	}{
		"the builder's token": {fail: "construct-github-token"},
		"its tag is there": {set: func(t *testing.T, w *releaseWorld) {
			gitIn(t, w.co, "push", "-q", "origin", "HEAD:refs/tags/v"+w.version)
		}, upTo: "tag v"},
		"another key than the release key": {set: func(t *testing.T, w *releaseWorld) { w.key.key = newTestRelease(t).key }, upTo: "tag v"},
		"the stick compressed": {set: func(t *testing.T, w *releaseWorld) {
			must(t, os.Remove(filepath.Join(out, "usb", "disk.raw")))
		}, upTo: "tag v"},
		"the newest release listed": {fail: "gh release list *", upTo: "tag v"},
		"the newest release's packages": {fail: "gh release download *", set: func(t *testing.T, w *releaseWorld) {
			// An earlier publish's, which the notes must not compare with.
			writeFile(t, filepath.Join(out, "prev", "packages.txt"), []byte("glibc 2.40-r0\n"))
		}, upTo: "tag v"},
		"a file on the CDN":  {fail: "s3 cp * s3://dist/updates/releases/*", upTo: "cp updates/releases/"},
		"the GitHub Release": {fail: "gh release create *", upTo: "release "},
		"the stick at dl":    {fail: "s3 cp * s3://dist/dl/*", upTo: "cp dl/"},
		"the public keys":    {fail: "s3 sync *", upTo: "sync keys/"},
		"testing's record":   {fail: "gh api *ref=refs/tags/testing/*", upTo: "tag testing/"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newReleaseWorld(t)
			w.stage(t)
			w.past(t, "20261003.1", "testing")
			want := w.publishWrites(t)
			want = want[:slices.IndexFunc(want, func(write string) bool { return c.upTo != "" && strings.HasPrefix(write, c.upTo) })+1]
			key := w.key
			if c.set != nil {
				c.set(t, &w)
			}
			t.Setenv("FAKE_FAIL", c.fail)
			if err := w.release("publish", w.version); err == nil {
				t.Error("published")
			}
			if got := w.writes(t); !slices.Equal(got, want) {
				t.Errorf("wrote\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			t.Setenv("FAKE_FAIL", "")
			w.key, w.version = key, "20261004.2"
			w.stage(t)
			must(t, w.release("publish", w.version))
			w.holds(t, map[string]string{"updates/testing": "20261004.2 20261003.1", sticks: "20261004.2 20261003.1"})
		})
	}
}

// A change recorded whose index cannot go up fails, and every other index has it all the same;
// asked again, or with release index alone, it is finished.
func TestAChangeStoppedAfterItsRecordIsFinishedByTheNext(t *testing.T) {
	for _, finish := range []string{"withdraw", "index"} {
		w := newReleaseWorld(t)
		w.past(t, "20261003.1", "testing", "stable")
		w.past(t, w.version, "testing", "stable")
		must(t, w.release("index", ""))
		t.Setenv("FAKE_FAIL", "s3 cp * s3://dist/updates/testing/SHA256SUMS")
		if err := w.release("withdraw", w.version); !refusedFor(err, "testing's index") {
			t.Errorf("withdrawn with testing's index refused: %v", err)
		}
		both := w.version + " 20261003.1"
		w.holds(t, map[string]string{"updates/testing": both, "updates/stable": "20261003.1", sticks: "20261003.1"})
		t.Setenv("FAKE_FAIL", "")
		version := w.version
		if finish == "index" {
			version = ""
		}
		must(t, w.release(finish, version))
		w.holds(t, map[string]string{"updates/testing": "20261003.1", "updates/stable": "20261003.1", sticks: "20261003.1"})
	}
}

// A release testing offers is promoted: recorded on its commit, and in stable's index, which names
// stable. One testing was not given, or that was withdrawn, is not, and nothing is recorded.
func TestAReleaseIsPromoted(t *testing.T) {
	w := newReleaseWorld(t)
	w.past(t, "20261002.1", "testing", withdrawnTag)
	w.past(t, "20261003.1")
	w.past(t, w.version, "testing")
	for _, v := range []string{"20261002.1", "20261003.1"} {
		if err := w.release("promote", v); !refusedFor(err, "does not offer") {
			t.Errorf("promoted %s: %v", v, err)
		}
	}
	if got := w.writes(t); len(got) != 0 {
		t.Errorf("wrote %q", got)
	}
	must(t, w.release("promote", w.version))
	w.holds(t, map[string]string{"updates/stable": w.version, "updates/testing": w.version})
	if index, _ := os.ReadFile(w.object("updates/stable/SHA256SUMS")); !strings.Contains(string(index), "CONSTRUCT-CHANNEL-stable\n") {
		t.Errorf("stable's index does not name it:\n%s", index)
	}
	if got, want := w.tagged(t, "stable/v"+w.version), w.tagged(t, "v"+w.version); got != want {
		t.Errorf("the promotion is recorded at %q, want the release's commit %s", got, want)
	}
}

// A withdrawal is recorded on the release's commit and takes the release out of every channel, and
// its stick from dl, before a channel's index is short of what it may list; the last release of a
// channel leaves an index that lists nothing. A withdrawal not recorded, or of no release, changes
// nothing.
func TestAReleaseIsWithdrawn(t *testing.T) {
	w := newReleaseWorld(t)
	for _, v := range []string{"20261001.1", "20261002.1", "20261003.1"} {
		w.past(t, v, "testing")
	}
	w.past(t, w.version, "testing", "stable")
	must(t, os.Remove(w.object("dl/"+stickName("20261001.1")))) // gone when the fourth was published
	t.Setenv("FAKE_FAIL", "gh api *ref=refs/tags/withdrawn/*")
	if err := w.release("withdraw", w.version); !refusedFor(err, "is not recorded") {
		t.Errorf("withdrawn with no record: %v", err)
	}
	t.Setenv("FAKE_FAIL", "")
	if err := w.release("withdraw", "20261009.1"); !refusedFor(err, "the release v20261009.1") {
		t.Errorf("withdrew no release: %v", err)
	}
	w.holds(t, map[string]string{"updates/testing": "none", "updates/stable": "none", sticks: "none"})
	must(t, w.release("withdraw", w.version))
	w.holds(t, map[string]string{"updates/testing": "20261003.1 20261002.1 20261001.1", "updates/stable": "", sticks: "20261003.1 20261002.1 20261001.1"})
	if got, want := w.tagged(t, "withdrawn/v"+w.version), w.tagged(t, "v"+w.version); got != want {
		t.Errorf("the withdrawal is recorded at %q, want the release's commit %s", got, want)
	}
	for v, want := range map[string]bool{w.version: false, "20261003.1": true, "20261002.1": true} {
		if _, err := os.Stat(w.object("dl/" + stickName(v))); (err == nil) != want {
			t.Errorf("the stick of %s is there: %v, want %v", v, err == nil, want)
		}
	}
}

// Of two changes at once neither is lost: one recorded while this one puts its indexes up, by a
// change whose own go up first, is in them by the end. And what whoever may write the bucket put in
// an index's place is written over, never read: here an index another key signed.
func TestAChangeMadeMeanwhileIsKept(t *testing.T) {
	w := newReleaseWorld(t)
	w.past(t, "20261002.1", "testing")
	w.past(t, "20261003.1", "testing")
	forged := w.object("updates/testing/SHA256SUMS")
	writeFile(t, forged, []byte(releaseSums("20261009.1")))
	newTestRelease(t).sign(t, forged)
	writeFile(t, filepath.Join(w.s3, "meanwhile"), []byte("git -C '"+w.co+"' push -q origin HEAD:refs/tags/withdrawn/v20261003.1\n"))
	must(t, w.release("index", ""))
	w.holds(t, map[string]string{"updates/testing": "20261002.1", sticks: "20261002.1"})
}

// image release asks for the bucket, the key and, but for index, the version, and runs only its
// four changes.
func TestReleaseNeedsItsVersionBucketKeyAndChange(t *testing.T) {
	newReleaseWorld(t)
	for _, c := range []struct {
		args []string
		why  string
	}{
		{nil, "publish|promote|withdraw|index"},
		{[]string{"index", "-version", "20261004.1", "-bucket", "dist", "-key", "k"}, "index takes no -version"},
		{[]string{"index", "-key", "k"}, "-version, -bucket and -key are required"},
		{[]string{"publish", "-bucket", "dist", "-key", "k"}, "-version, -bucket and -key are required"},
		{[]string{"publish", "-version", "20261004.1", "-bucket", "dist"}, "-version, -bucket and -key are required"},
		{[]string{"resign", "-version", "20261004.1", "-bucket", "dist", "-key", "k"}, "neither publish, promote, withdraw nor index"},
		{[]string{"withdraw", "-channel", "testing"}, "not defined"},
	} {
		if err := releaseCmd(c.args); !refusedFor(err, c.why) {
			t.Errorf("release %q: %v, want it refused for %q", c.args, err, c.why)
		}
	}
}

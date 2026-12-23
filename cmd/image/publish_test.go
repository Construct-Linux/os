package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/update"
)

// fakeGH is GitHub as gh sees it, in a directory: each ref a file at <dir>/<ref> holding its
// commit, each release's files under <dir>/releases/<tag>, and the newest release's tag in
// <dir>/latest. Creating a ref that is there fails as GitHub's 422 does, and so does every ref's
// creation with FAKE_GH_REFUSE set; a call with another GH_TOKEN than FAKE_GH_TOKEN fails, and so
// does a release created without --verify-tag, which would make a tag gh found missing. Every call
// is logged, "gh" first, to the fake bucket's calls, so that the two are in one order, and fails
// when FAKE_FAIL matches its log line, as the bucket's do. A ref made is pushed to the origin of
// the checkout FAKE_GH_CHECKOUT names, when set, as GitHub's are the origin's tags.
const fakeGH = `#!/bin/bash
set -u
gh=$FAKE_GH
printf 'gh %s\n' "$*" >> "$FAKE_S3/calls"
[ -n "${FAKE_FAIL:-}" ] && case "gh $*" in $FAKE_FAIL) echo "gh: HTTP 502" >&2; exit 1 ;; esac
[ "${GH_TOKEN:-}" = "${FAKE_GH_TOKEN:-}" ] || { echo "gh: GH_TOKEN ${GH_TOKEN:-unset}" >&2; exit 4; }
case "$1 $2" in
"release list") cat "$gh/latest" 2>/dev/null; exit 0 ;;
"release download")
  tag=$3 dir=
  shift 3
  while [ $# -gt 0 ]; do case "$1" in -D) dir=$2; shift 2 ;; *) shift ;; esac; done
  mkdir -p "$dir" && cp "$gh/releases/$tag/packages.txt" "$dir/" ;;
"release create")
  tag=$3
  shift 3
  case " $* " in *" --verify-tag "*) ;; *) echo "release create without --verify-tag" >&2; exit 1 ;; esac
  [ -f "$gh/refs/tags/$tag" ] || { echo "tag $tag does not exist" >&2; exit 1; }
  d=$gh/releases/$tag
  mkdir -p "$d/assets"
  while [ $# -gt 0 ]; do
    case "$1" in
    --verify-tag) shift ;;
    --title) printf '%s' "$2" > "$d/title"; shift 2 ;;
    --notes-file) cp "$2" "$d/notes"; shift 2 ;;
    *) cp "$1" "$d/assets/"; shift ;;
    esac
  done ;;
api*)
  shift
  method=GET jq= ref= sha= p=
  while [ $# -gt 0 ]; do
    case "$1" in
    --silent) shift ;;
    --method) method=$2; shift 2 ;;
    --jq) jq=$2; shift 2 ;;
    -f) case "$2" in ref=*) ref=${2#ref=} ;; sha=*) sha=${2#sha=} ;; esac; shift 2 ;;
    *) p=$1; shift ;;
    esac
  done
  if [ "$method" = POST ]; then
    [ "$p" = 'repos/{owner}/{repo}/git/refs' ] || exit 1
    if [ -e "$gh/$ref" ] || [ -n "${FAKE_GH_REFUSE:-}" ]; then echo 'Reference already exists (HTTP 422)' >&2; exit 1; fi
    mkdir -p "$(dirname "$gh/$ref")" && echo "$sha" > "$gh/$ref"
    if [ -n "${FAKE_GH_CHECKOUT:-}" ]; then git -C "$FAKE_GH_CHECKOUT" push -q origin "$sha:$ref" || exit 1; fi
    exit 0
  fi
  f=$gh/refs/${p#'repos/{owner}/{repo}/git/ref/'}
  [ -f "$f" ] || { echo 'Not Found (HTTP 404)' >&2; exit 1; }
  if [ -n "$jq" ]; then cat "$f"; fi ;;
*) echo "gh: $1 $2 is not GitHub's" >&2; exit 1 ;;
esac
`

// releaseWorld is a release's world: the dist bucket, GitHub, the release key, and a checkout,
// the test's directory, whose origin records no withdrawal.
type releaseWorld struct {
	b       fakeBucket
	gh, co  string
	key     testRelease
	version string
}

const builderToken = "the builder's token"

// fakeToken is construct-github-token, which answers the builder's token, or fails when FAKE_FAIL
// matches its name.
const fakeToken = `#!/bin/sh
[ -n "${FAKE_FAIL:-}" ] && case construct-github-token in $FAKE_FAIL) echo "no installation token" >&2; exit 1 ;; esac
echo "` + builderToken + `"
`

func newReleaseWorld(t *testing.T) releaseWorld {
	t.Helper()
	w := releaseWorld{b: newFakeBucket(t), gh: t.TempDir(), key: newTestRelease(t), version: "20261004.1"}
	pubring, err := os.ReadFile(w.key.pubring)
	if err != nil {
		t.Fatal(err)
	}
	w.co = gitRepo(t, map[string][]byte{releasePubring: pubring, "keys/pcr-public.pem": []byte("the PCR key's half")})
	gitIn(t, w.co, "tag", "v20261003.1")
	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, w.co, "clone", "-q", "--bare", w.co, origin)
	gitIn(t, w.co, "remote", "add", "origin", origin)
	writeFile(t, filepath.Join(w.b.bin, "gh"), []byte(fakeGH))
	writeFile(t, filepath.Join(w.b.bin, "construct-github-token"), []byte(fakeToken))
	must(t, os.Chmod(filepath.Join(w.b.bin, "gh"), 0o755))
	must(t, os.Chmod(filepath.Join(w.b.bin, "construct-github-token"), 0o755))
	t.Setenv("FAKE_GH", w.gh)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("PATH", w.b.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(w.co)
	return w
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
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(out, "usb", builtFile), raw)
	writeFile(t, filepath.Join(out, "usb", "disk.raw"), []byte("the stick's disk, as usb-disk laid it"))
	writeFile(t, filepath.Join(out, "usb", "root", apkDB), []byte("P:glibc\nV:2.42-r0\n\n"))
	for f, data := range map[string]string{"sbom.spdx.json": "{}", "grype.json": `{"matches": []}`, "report.md": "# Grype\n"} {
		writeFile(t, filepath.Join(out, "scan", f), []byte(data))
	}
}

// index puts up at at an index of sums, signed with the release key.
func (w releaseWorld) index(t *testing.T, at, sums string) {
	t.Helper()
	index, sig := w.key.signedIndex(t, sums)
	w.b.put(t, at+"/"+update.SumsFile, index)
	w.b.put(t, at+"/"+update.SignatureFile, sig)
}

// release runs image release with args, the release's version, the bucket and the release key.
func (w releaseWorld) release(t *testing.T, args ...string) error {
	t.Helper()
	return releaseCmd(append(args, "-version", w.version, "-bucket", "dist", "-key", w.key.key))
}

// writes are the calls to the bucket and GitHub that change them, in order, whether they did or
// were refused: "tag <ref>", "release <tag>", "cp <key>", "sync <key>", "put <key>" and "delete
// <key>".
func (w releaseWorld) writes(t *testing.T) []string {
	t.Helper()
	var writes []string
	for _, c := range w.b.calls(t) {
		f := strings.Fields(c)
		arg := func(flag string) string {
			if i := slices.Index(f, flag); i >= 0 && i+1 < len(f) {
				return f[i+1]
			}
			return ""
		}
		switch {
		case f[0] == "gh" && slices.Contains(f, "POST"):
			writes = append(writes, "tag "+strings.TrimPrefix(arg("-f"), "ref="))
		case f[0] == "gh" && f[1] == "release" && f[2] == "create":
			writes = append(writes, "release "+f[3])
		case f[0] == "s3" && (f[1] == "cp" || f[1] == "sync"):
			writes = append(writes, f[1]+" "+strings.TrimPrefix(f[4], "s3://dist/"))
		case f[0] == "s3api" && f[1] == "put-object":
			writes = append(writes, "put "+arg("--key"))
		case f[0] == "s3api" && f[1] == "delete-object":
			writes = append(writes, "delete "+arg("--key"))
		}
	}
	return writes
}

// A release is published: the version's tag first, before anything is uploaded; the files
// machines download on the update CDN, the other files and the notes as its GitHub Release, its
// stick at dl, the public keys at keys/; and last dl's index, with the stick its new index drops
// taken away, then the first channel's, each once all it names is up. What goes up verifies as a
// machine checks it: the indexes and the sticks' SHA256SUMS under the release key, the stick the
// build's disk compressed.
func TestAReleaseIsPublished(t *testing.T) {
	for name, first := range map[string]bool{"the first": true, "a later one": false} {
		t.Run(name, func(t *testing.T) {
			w := newReleaseWorld(t)
			w.stage(t)
			t.Setenv("FAKE_GH_TOKEN", builderToken)
			args := []string{"publish", "-new"}
			wantDL, wantTesting := w.version, w.version
			if !first {
				args = args[:1]
				w.earlier(t)
				wantDL, wantTesting = w.version+" 20261003.1 20261002.1", w.version+" 20261003.1"
			}
			want := w.publishWrites(t, first)
			if err := w.release(t, args...); err != nil {
				t.Fatal(err)
			}
			rel := releaseDir(w.version)
			files, err := os.ReadDir(rel)
			if err != nil {
				t.Fatal(err)
			}
			head := gitIn(t, w.co, "rev-parse", "HEAD")
			var cdn, onGitHub []string
			for _, f := range files {
				if cdnFile(f.Name()) {
					cdn = append(cdn, f.Name())
				} else {
					onGitHub = append(onGitHub, f.Name())
				}
			}
			if got := w.writes(t); !slices.Equal(got, want) {
				t.Errorf("wrote\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if len(cdn) != 3 {
				t.Errorf("the CDN takes %q, want the root, its verity tree and the kernel image", cdn)
			}
			for _, f := range cdn {
				if data, _ := os.ReadFile(filepath.Join(rel, f)); !bytes.Equal(w.b.get(t, "updates/releases/"+w.version+"/"+f), data) {
					t.Errorf("%s is not on the CDN as it was built", f)
				}
			}
			if tag, _ := os.ReadFile(filepath.Join(w.gh, "refs", "tags", "v"+w.version)); strings.TrimSpace(string(tag)) != head {
				t.Errorf("v%s tags %q, want the checkout's commit %s", w.version, tag, head)
			}
			gotAssets, err := os.ReadDir(filepath.Join(w.gh, "releases", "v"+w.version, "assets"))
			if err != nil {
				t.Fatal(err)
			}
			var assets []string
			for _, a := range gotAssets {
				assets = append(assets, a.Name())
			}
			wantAssets := append(onGitHub, "grype.json", "grype.md", "packages.txt", "release.pgp", "sbom.spdx.json")
			slices.Sort(wantAssets)
			if !slices.Equal(assets, wantAssets) {
				t.Errorf("GitHub Release v%s holds %q, want %q", w.version, assets, wantAssets)
			}
			if title, _ := os.ReadFile(filepath.Join(w.gh, "releases", "v"+w.version, "title")); string(title) != "CONSTRUCT "+w.version {
				t.Errorf("the release is titled %q", title)
			}
			notes, _ := os.ReadFile(filepath.Join(w.gh, "releases", "v"+w.version, "notes"))
			if comparesPrev := strings.Contains(string(notes), "2.41-r0"); comparesPrev == first {
				t.Errorf("the notes compare with the release before: %v, want %v\n%s", comparesPrev, !first, notes)
			}
			if got := w.b.versionsIn(t, w.key, "dl", dlKind); got != wantDL {
				t.Errorf("dl lists %s, want %s", got, wantDL)
			}
			if got := w.b.versionsIn(t, w.key, "updates/testing", channelKind); got != wantTesting {
				t.Errorf("testing lists %s, want %s", got, wantTesting)
			}
			stick := w.b.get(t, "dl/"+stickName(w.version))
			if got, err := exec.Command("xz", "-dc", filepath.Join(out, "stick", stickName(w.version))).Output(); err != nil ||
				!bytes.Equal(got, []byte("the stick's disk, as usb-disk laid it")) {
				t.Errorf("the stick is not the build's disk compressed: %v", err)
			}
			sum := sha256.Sum256(stick)
			if lines := string(w.b.get(t, "dl/SHA256SUMS")); !strings.Contains(lines, hex.EncodeToString(sum[:])+"  "+stickName(w.version)+"\n") {
				t.Errorf("dl's index does not list the stick at dl:\n%s", lines)
			}
			if pubring, _ := os.ReadFile(releasePubring); !bytes.Equal(w.b.get(t, "keys/release.pgp"), pubring) {
				t.Error("keys/ at the bucket is not the repository's")
			}
		})
	}
}

// earlier lays the releases before this one: three sticks at dl, testing offering 20261003.1, and
// GitHub's newest release, its packages.
func (w releaseWorld) earlier(t *testing.T) {
	t.Helper()
	w.index(t, "dl", stickSums("20261003.1", "20261002.1", "20261001.1"))
	for _, v := range []string{"20261003.1", "20261002.1", "20261001.1"} {
		w.b.put(t, "dl/"+stickName(v), []byte("stick "+v))
	}
	w.index(t, "updates/testing", releaseSums("20261003.1"))
	writeFile(t, filepath.Join(w.gh, "latest"), []byte("v20261003.1\n"))
	writeFile(t, filepath.Join(w.gh, "releases", "v20261003.1", "packages.txt"), []byte("glibc 2.41-r0\n"))
}

// publishWrites are the writes of the staged release's publishing, in order: into the first
// indexes, or after earlier's releases.
func (w releaseWorld) publishWrites(t *testing.T, first bool) []string {
	t.Helper()
	files, err := os.ReadDir(releaseDir(w.version))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tag refs/tags/v" + w.version}
	for _, f := range files {
		if cdnFile(f.Name()) {
			want = append(want, "cp updates/releases/"+w.version+"/"+f.Name())
		}
	}
	want = append(want, "release v"+w.version, "cp dl/"+stickName(w.version), "sync keys/",
		"put dl/SHA256SUMS", "put dl/SHA256SUMS.gpg")
	if !first {
		want = append(want, "delete dl/"+stickName("20261001.1"))
	}
	return append(want, "tag refs/tags/testing/v"+w.version, "put updates/testing/SHA256SUMS", "put updates/testing/SHA256SUMS.gpg")
}

// A publish whose step fails - an upload, GitHub, the builder's token, the stick's compression -
// fails, and nothing goes after the step: no index lists what is not all up, and testing, last,
// does not offer a release whose stick dl's index does not list.
func TestAReleaseFailingAStepGoesNoFurther(t *testing.T) {
	for name, c := range map[string]struct {
		fail string // the shell pattern FAKE_FAIL fails calls by
		set  func(t *testing.T, w releaseWorld)
		upTo string // the prefix of the last write made, the failing one when it is a write; "" for none
	}{
		"the builder's token": {fail: "construct-github-token", set: func(t *testing.T, w releaseWorld) {
			// gh would take a call with no token at all: only the token's failure stops it.
			t.Setenv("FAKE_GH_TOKEN", "")
		}},
		"the newest release listed": {fail: "gh release list *", upTo: "tag "},
		"the newest release's packages": {fail: "gh release download *", set: func(t *testing.T, w releaseWorld) {
			// An earlier publish's, which the notes must not compare with.
			writeFile(t, filepath.Join(out, "prev", "packages.txt"), []byte("glibc 2.40-r0\n"))
		}, upTo: "tag "},
		"the stick compressed": {set: func(t *testing.T, w releaseWorld) {
			// usb-xz compresses the stick, then cannot record it in built.json.
			xz, err := exec.LookPath("xz")
			if err != nil {
				t.Fatal(err)
			}
			built := filepath.Join(w.co, out, "usb", builtFile)
			writeFile(t, filepath.Join(w.b.bin, "xz"), []byte("#!/bin/sh\nrm "+built+" && mkdir "+built+" && exec "+xz+" \"$@\"\n"))
			must(t, os.Chmod(filepath.Join(w.b.bin, "xz"), 0o755))
		}, upTo: "tag "},
		"a file on the CDN":  {fail: "s3 cp * s3://dist/updates/releases/*", upTo: "cp updates/releases/"},
		"the GitHub Release": {fail: "gh release create *", upTo: "release "},
		"the stick at dl":    {fail: "s3 cp * s3://dist/dl/*", upTo: "cp dl/"},
		"the public keys":    {fail: "s3 sync *", upTo: "sync keys/"},
		"dl's index":         {fail: "s3api put-object *--key dl/SHA256SUMS *", upTo: "put dl/SHA256SUMS"},
		"testing's record":   {fail: "gh api *ref=refs/tags/testing/*", upTo: "tag refs/tags/testing/"},
		"testing's index":    {fail: "s3api put-object *--key updates/testing/SHA256SUMS *", upTo: "put updates/testing/SHA256SUMS"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newReleaseWorld(t)
			w.stage(t)
			w.earlier(t)
			t.Setenv("FAKE_GH_TOKEN", builderToken)
			want := w.publishWrites(t, false)
			want = want[:slices.IndexFunc(want, func(write string) bool { return c.upTo != "" && strings.HasPrefix(write, c.upTo) })+1]
			if c.set != nil {
				c.set(t, w)
			}
			t.Setenv("FAKE_FAIL", c.fail)
			if err := w.release(t, "publish"); err == nil {
				t.Error("published")
			}
			if got := w.writes(t); !slices.Equal(got, want) {
				t.Errorf("wrote\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// A release refused before it is published leaves nothing out - no GitHub Release, no stick at
// dl, no file on the CDN that no index lists, no index changed: every signature but the indexes'
// is made, and each index checked as it will be changed, first. A version whose tag is there - a
// second builder's of the same version - stops before anything else.
func TestAReleaseRefusedIsNotPublished(t *testing.T) {
	for name, c := range map[string]struct {
		set func(t *testing.T, w *releaseWorld)
		why string
	}{
		"its tag is there": {func(t *testing.T, w *releaseWorld) {
			writeFile(t, filepath.Join(w.gh, "refs", "tags", "v"+w.version), []byte("another builder's\n"))
		}, "HTTP 422"},
		"another key than the release key": {func(t *testing.T, w *releaseWorld) {
			w.key.key = newTestRelease(t).key
		}, "the release keyring has no key"},
		"dl has no index": {func(t *testing.T, w *releaseWorld) {
			must(t, os.Remove(filepath.Join(w.b.dir, "dist", "dl", update.SumsFile)))
		}, "dl's index: "},
		"testing keeps newer releases": {func(t *testing.T, w *releaseWorld) {
			w.index(t, "updates/testing", releaseSums("20261007.1")+releaseSums("20261006.1")+releaseSums("20261005.1")+dated("testing"))
		}, "older than the 3 versions"},
		"testing's index another key signed": {func(t *testing.T, w *releaseWorld) {
			_, sig := newTestRelease(t).signedIndex(t, releaseSums("20261003.1"))
			w.b.put(t, "updates/testing/SHA256SUMS.gpg", sig)
		}, "do not verify together"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newReleaseWorld(t)
			w.stage(t)
			t.Setenv("FAKE_GH_TOKEN", builderToken)
			w.index(t, "dl", stickSums("20261003.1"))
			w.index(t, "updates/testing", releaseSums("20261003.1"))
			c.set(t, &w)
			err := releaseCmd([]string{"publish", "-version", w.version, "-bucket", "dist", "-key", w.key.key})
			if !refusedFor(err, c.why) {
				t.Errorf("not refused for %q: %v", c.why, err)
			}
			writes := w.writes(t)
			if len(writes) > 1 || len(writes) == 1 && writes[0] != "tag refs/tags/v"+w.version {
				t.Errorf("wrote %q", writes)
			}
		})
	}
}

// A release testing offers is promoted to stable from testing's own lines of it, which the release
// key signed: recorded first, as the tag stable/v<version> on the release's commit, and then
// stable's index is the only thing that changes; the first time, only with -new.
func TestAReleaseIsPromoted(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	w := newReleaseWorld(t)
	w.index(t, "updates/testing", dated("testing")+releaseSums(w.version)+releaseSums("20261003.1"))
	writeFile(t, filepath.Join(w.gh, "refs", "tags", "v"+w.version), []byte(commit+"\n"))
	if err := w.release(t, "promote"); err == nil {
		t.Error("promoted to a stable with no index, without -new")
	}
	if err := w.release(t, "promote", "-new"); err != nil {
		t.Fatal(err)
	}
	if got := w.b.versionsIn(t, w.key, "updates/stable", channelKind); got != w.version {
		t.Errorf("stable lists %s, want %s", got, w.version)
	}
	if _, ch, _ := parseIndex(w.b.get(t, "updates/stable/SHA256SUMS"), channelKind); ch.Channel != "stable" {
		t.Errorf("stable's index names %q", ch.Channel)
	}
	want := []string{"tag refs/tags/stable/v" + w.version, "tag refs/tags/stable/v" + w.version, "put updates/stable/SHA256SUMS", "put updates/stable/SHA256SUMS.gpg"}
	if got := w.writes(t); !slices.Equal(got, want) {
		t.Errorf("wrote %q, want %q", got, want)
	}
	if rec, _ := os.ReadFile(filepath.Join(w.gh, "refs", "tags", "stable", "v"+w.version)); strings.TrimSpace(string(rec)) != commit {
		t.Errorf("the promotion is recorded at %q, want the release's commit", rec)
	}
}

// A withdrawal is recorded on GitHub, as the tag withdrawn/v<version> on the release's commit,
// before any index changes: channel-index signs no index that lists a version recorded so. A
// record there already - a withdrawal tried before - is taken; with none there and none made, no
// index changes. The channel's index goes up before dl's, which then takes the stick away; with
// channel dl, the stick alone. A version the channel's index never listed - a publish that failed
// after its reservation - is out of it already, and its stick goes all the same.
func TestAReleaseIsWithdrawn(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	for name, c := range map[string]struct {
		channel     string
		made, there bool
		want        []string
		unlisted    bool
	}{
		"never in testing's index": {"testing", true, false, []string{"tag refs/tags/withdrawn/v20261004.1",
			"put dl/SHA256SUMS", "put dl/SHA256SUMS.gpg", "delete dl/" + stickName("20261004.1")}, true},
		"recorded": {"testing", true, false, []string{"tag refs/tags/withdrawn/v20261004.1",
			"put updates/testing/SHA256SUMS", "put updates/testing/SHA256SUMS.gpg",
			"put dl/SHA256SUMS", "put dl/SHA256SUMS.gpg", "delete dl/" + stickName("20261004.1")}, false},
		"recorded before": {"testing", false, true, []string{"tag refs/tags/withdrawn/v20261004.1", "put updates/testing/SHA256SUMS", "put updates/testing/SHA256SUMS.gpg",
			"put dl/SHA256SUMS", "put dl/SHA256SUMS.gpg", "delete dl/" + stickName("20261004.1")}, false},
		"not recorded": {"testing", false, false, []string{"tag refs/tags/withdrawn/v20261004.1"}, false},
		"the stick alone": {"dl", true, false, []string{"tag refs/tags/withdrawn/v20261004.1",
			"put dl/SHA256SUMS", "put dl/SHA256SUMS.gpg", "delete dl/" + stickName("20261004.1")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newReleaseWorld(t)
			testing := releaseSums(w.version) + releaseSums("20261003.1") + dated("testing")
			if c.unlisted {
				testing = releaseSums("20261003.1") + dated("testing")
			}
			w.index(t, "updates/testing", testing)
			w.index(t, "dl", stickSums(w.version, "20261003.1"))
			w.b.put(t, "dl/"+stickName(w.version), []byte("the stick"))
			writeFile(t, filepath.Join(w.gh, "refs", "tags", "v"+w.version), []byte(commit+"\n"))
			if c.there {
				writeFile(t, filepath.Join(w.gh, "refs", "tags", "withdrawn", "v"+w.version), []byte(commit+"\n"))
			}
			if !c.made {
				t.Setenv("FAKE_GH_REFUSE", "1")
			}
			err := w.release(t, "withdraw", "-channel", c.channel)
			if recorded := c.made || c.there; (err == nil) != recorded {
				t.Fatalf("withdraw: %v, want it to pass %v", err, recorded)
			}
			if got := w.writes(t); !slices.Equal(got, c.want) {
				t.Errorf("wrote\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
			if c.made {
				if rec, _ := os.ReadFile(filepath.Join(w.gh, "refs", "tags", "withdrawn", "v"+w.version)); strings.TrimSpace(string(rec)) != commit {
					t.Errorf("the withdrawal is recorded at %q, want the release's commit", rec)
				}
			}
			wantTesting := w.version + " 20261003.1"
			if c.channel == "testing" && err == nil || c.unlisted {
				wantTesting = "20261003.1"
			}
			if got := w.b.versionsIn(t, w.key, "updates/testing", channelKind); got != wantTesting {
				t.Errorf("testing lists %s, want %s", got, wantTesting)
			}
		})
	}
}

// image release asks for the version, the bucket and the key, and a withdrawal for its channel,
// and runs only its three changes; a promotion, from a channel, one that has an index.
func TestReleaseNeedsItsVersionBucketKeyAndChange(t *testing.T) {
	newReleaseWorld(t)
	for _, c := range []struct {
		args []string
		why  string
	}{
		{nil, "publish|promote|withdraw|resign"},
		{[]string{"resign", "-version", "20261004.1", "-bucket", "dist", "-key", "k"}, "resign takes no -version"},
		{[]string{"resign", "-key", "k"}, "-version, -bucket and -key are required"},
		{[]string{"publish", "-bucket", "dist", "-key", "k"}, "-version, -bucket and -key are required"},
		{[]string{"publish", "-version", "20261004.1", "-key", "k"}, "-version, -bucket and -key are required"},
		{[]string{"publish", "-version", "20261004.1", "-bucket", "dist"}, "-version, -bucket and -key are required"},
		{[]string{"withdraw", "-version", "20261004.1", "-bucket", "dist", "-key", "k"}, "-channel is required"},
		{[]string{"index", "-version", "20261004.1", "-bucket", "dist", "-key", "k"}, "neither publish, promote, withdraw nor resign"},
		{[]string{"promote", "-from", "../dl", "-version", "20261004.1", "-bucket", "dist", "-key", "k"}, `-from "../dl" is none of testing, stable`},
	} {
		if err := releaseCmd(c.args); !refusedFor(err, c.why) {
			t.Errorf("release %q: %v, want it refused for %q", c.args, err, c.why)
		}
	}
	if w := newReleaseWorld(t); !refusedFor(w.release(t, "promote", "-from", "stable", "-to", "testing"), "updates/stable: no SHA256SUMS") {
		t.Error("promoted from a channel with no index")
	}
}

// A publish that fails after its version's tag, before testing's index lists it, leaves the version
// reserved and not given to testing: the next release is published over testing's index as it was,
// and is the one recorded given (testing/v<version>).
func TestAReleaseFailedLeavesTheNextOnePublishable(t *testing.T) {
	w := newReleaseWorld(t)
	w.earlier(t)
	w.index(t, "updates/testing", releaseSums("20261003.1")+dated("testing"))
	t.Setenv("FAKE_GH_TOKEN", builderToken)
	t.Setenv("FAKE_GH_CHECKOUT", w.co)
	w.stage(t)
	t.Setenv("FAKE_FAIL", "s3 cp * s3://dist/dl/*")
	if err := w.release(t, "publish"); err == nil {
		t.Fatal("published with its stick refused")
	}
	t.Setenv("FAKE_FAIL", "")
	w.version = "20261004.2"
	w.stage(t)
	if err := w.release(t, "publish"); err != nil {
		t.Fatalf("the release after one that failed: %v", err)
	}
	if got := w.b.versionsIn(t, w.key, "updates/testing", channelKind); got != "20261004.2 20261003.1" {
		t.Errorf("testing lists %s", got)
	}
	tags := gitIn(t, w.co, "ls-remote", "--tags", "origin")
	for tag, want := range map[string]bool{"refs/tags/v20261004.1": true, "refs/tags/testing/v20261004.1": false, "refs/tags/testing/v20261004.2": true} {
		if got := strings.Contains(tags, tag+"\n") || strings.HasSuffix(tags, tag); got != want {
			t.Errorf("%s recorded: %v, want %v\n%s", tag, got, want, tags)
		}
	}
}

// Every channel's index the bucket holds is signed again as it is; a channel with none - stable,
// before its first promotion - is left without one, and nothing else changes.
func TestEveryChannelsIndexIsSignedAgain(t *testing.T) {
	w := newReleaseWorld(t)
	w.index(t, "updates/testing", releaseSums("20261003.1")+update.MarkersAt("testing", time.Now().Add(-2*update.IndexLife)).Lines())
	if err := releaseCmd([]string{"resign", "-bucket", "dist", "-key", w.key.key}); err != nil {
		t.Fatal(err)
	}
	if got := w.b.versionsIn(t, w.key, "updates/testing", channelKind); got != "20261003.1" {
		t.Errorf("testing lists %s", got)
	}
	if _, m, err := parseIndex(w.b.get(t, "updates/testing/SHA256SUMS"), channelKind); err != nil || !m.BestBefore.After(time.Now()) {
		t.Errorf("testing's index is current until %s (%v)", m.BestBefore, err)
	}
	want := []string{"put updates/testing/SHA256SUMS", "put updates/testing/SHA256SUMS.gpg"}
	if got := w.writes(t); !slices.Equal(got, want) {
		t.Errorf("wrote %q, want %q", got, want)
	}
	// One refused is the command's failure, after every other is signed again.
	w.index(t, "updates/stable", releaseSums("20261003.1"))
	if err := releaseCmd([]string{"resign", "-bucket", "dist", "-key", w.key.key}); !refusedFor(err, "stable's index") {
		t.Errorf("stable's undated index signed again: %v", err)
	}
}

// A withdrawal whose channel's index cannot go up fails, and dl's index and the stick stay: the
// release is offered to none only once the machines' channel no longer lists it.
func TestAWithdrawalStopsAtTheChannelsIndex(t *testing.T) {
	w := newReleaseWorld(t)
	w.index(t, "updates/testing", releaseSums(w.version)+releaseSums("20261003.1")+dated("testing"))
	w.index(t, "dl", stickSums(w.version, "20261003.1"))
	w.b.put(t, "dl/"+stickName(w.version), []byte("the stick"))
	writeFile(t, filepath.Join(w.gh, "refs", "tags", "v"+w.version), []byte("0123456789abcdef0123456789abcdef01234567\n"))
	t.Setenv("FAKE_FAIL", "s3api put-object *--key updates/testing/SHA256SUMS *")
	if err := w.release(t, "withdraw", "-channel", "testing"); err == nil {
		t.Error("withdrawn with testing's index refused")
	}
	want := []string{"tag refs/tags/withdrawn/v" + w.version, "put updates/testing/SHA256SUMS"}
	if got := w.writes(t); !slices.Equal(got, want) {
		t.Errorf("wrote %q, want %q", got, want)
	}
}

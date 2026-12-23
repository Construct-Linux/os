package main

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/update"
)

// fakeBucket is the dist bucket as aws s3api sees it, in a directory: each object a file at
// <dir>/<bucket>/<key>, its ETag its content's MD5, as S3's is for an object put whole. A put on
// a condition that does not hold - --if-match an ETag the object no longer has, --if-none-match
// '*' over an object - fails as S3's does (412 PreconditionFailed), and nothing is written. A
// hook, run once at its point of a call, is another writer between this one's steps. With
// FAKE_S3_NO_ETAG set, a get answers no ETag. aws s3 cp puts a file at a key, and aws s3 sync a
// directory's files under one. Every call is logged, in order, to <dir>/calls, and a call its log
// line FAKE_FAIL matches, a shell pattern, fails as one S3 or the network refused, changing nothing.
type fakeBucket struct{ dir, bin string }

const fakeAWS = `#!/bin/bash
set -u
store=$FAKE_S3/dist
printf '%s\n' "$*" >> "$FAKE_S3/calls"
[ -n "${FAKE_FAIL:-}" ] && case "$*" in $FAKE_FAIL) echo "aws: $1 $2: connection reset" >&2; exit 255 ;; esac
etag() { printf '"%s"' "$(md5sum < "$1" | cut -d' ' -f1)"; }
hook() {
  local h=$FAKE_S3/hooks/$1-${key//\//_}
  if [ -f "$h" ]; then STORE=$store bash "$h" && rm "$h"; fi
}
refuse() { echo "An error occurred ($1) when calling the $2 operation: $3" >&2; exit 254; }
if [ "$1" = s3 ]; then
  op=$2
  [ "$3" = --only-show-errors ] || exit 252
  src=$4 dst=$5
  case "$dst" in s3://dist/*) key=${dst#s3://dist/} ;; *) refuse NoSuchBucket "$op" "The specified bucket does not exist" ;; esac
  case "$op" in
  cp) mkdir -p "$(dirname "$store/$key")" && cp "$src" "$store/$key" ;;
  sync) mkdir -p "$store/$key" && cp -r "$src/." "$store/$key" ;;
  *) exit 252 ;;
  esac
  exit
fi
cmd="$1 $2"
shift 2
bucket= key= body= ifmatch= ifnone= file=
while [ $# -gt 0 ]; do
  case "$1" in
  --bucket) bucket=$2; shift 2 ;;
  --key) key=$2; shift 2 ;;
  --body) body=$2; shift 2 ;;
  --if-match) ifmatch=$2; shift 2 ;;
  --if-none-match) ifnone=$2; shift 2 ;;
  --output) [ "$2" = json ] || exit 252; shift 2 ;;
  -*) echo "aws: unknown option $1" >&2; exit 252 ;;
  *) file=$1; shift ;;
  esac
done
[ "$bucket" = dist ] || refuse NoSuchBucket "$cmd" "The specified bucket does not exist"
obj=$store/$key
case "$cmd" in
"s3api get-object")
  [ -f "$obj" ] || refuse NoSuchKey GetObject "The specified key does not exist."
  cp "$obj" "$file"
  if [ -n "${FAKE_S3_NO_ETAG:-}" ]; then echo '{"AcceptRanges": "bytes"}'; exit 0; fi
  printf '{"AcceptRanges": "bytes", "ETag": "%s"}\n' "$(etag "$obj" | sed 's/"/\\"/g')"
  hook after-get
  ;;
"s3api put-object")
  hook before-put
  if [ -n "$ifmatch" ] && { [ ! -f "$obj" ] || [ "$(etag "$obj")" != "$ifmatch" ]; }; then
    refuse PreconditionFailed PutObject "At least one of the pre-conditions you specified did not hold"
  fi
  if [ -n "$ifnone" ] && { [ "$ifnone" != '*' ] || [ -f "$obj" ]; }; then
    refuse PreconditionFailed PutObject "At least one of the pre-conditions you specified did not hold"
  fi
  mkdir -p "$(dirname "$obj")"
  cp "$body" "$obj"
  printf '{"ETag": "%s"}\n' "$(etag "$obj" | sed 's/"/\\"/g')"
  ;;
"s3api delete-object")
  rm -f "$obj"
  ;;
*) echo "aws: $cmd is not the bucket's" >&2; exit 252 ;;
esac
`

func newFakeBucket(t *testing.T) fakeBucket {
	t.Helper()
	b := fakeBucket{dir: t.TempDir(), bin: t.TempDir()}
	writeFile(t, filepath.Join(b.bin, "aws"), []byte(fakeAWS))
	must(t, os.Chmod(filepath.Join(b.bin, "aws"), 0o755))
	must(t, os.MkdirAll(filepath.Join(b.dir, "hooks"), 0o755))
	t.Setenv("FAKE_S3", b.dir)
	return b
}

func (b fakeBucket) put(t *testing.T, key string, data []byte) {
	t.Helper()
	writeFile(t, filepath.Join(b.dir, "dist", key), data)
}

// get is the object at key, or nil when there is none.
func (b fakeBucket) get(t *testing.T, key string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(b.dir, "dist", key))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return data
}

// at runs once, when a call reaches point (after-get or before-put) for key: another writer
// putting objects up, and taking away those whose value is nil.
func (b fakeBucket) at(t *testing.T, point, key string, objects map[string][]byte) {
	t.Helper()
	staged := t.TempDir()
	var script strings.Builder
	for k, data := range objects {
		if data == nil {
			script.WriteString("rm -f \"$STORE/" + k + "\"\n")
			continue
		}
		writeFile(t, filepath.Join(staged, k), data)
		script.WriteString("mkdir -p \"$(dirname \"$STORE/" + k + "\")\" && cp " + filepath.Join(staged, k) + " \"$STORE/" + k + "\"\n")
	}
	writeFile(t, filepath.Join(b.dir, "hooks", point+"-"+strings.ReplaceAll(key, "/", "_")), []byte(script.String()))
}

// calls are the aws command lines run, in order.
func (b fakeBucket) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(b.dir, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' })
}

// signedIndex is an index of sums signed with r, as image release leaves one: SHA256SUMS and
// SHA256SUMS.gpg.
func (r testRelease) signedIndex(t *testing.T, sums string) (index, sig []byte) {
	t.Helper()
	p := filepath.Join(t.TempDir(), update.SumsFile)
	writeFile(t, p, []byte(sums))
	r.sign(t, p)
	sig, err := os.ReadFile(p + ".gpg")
	if err != nil {
		t.Fatal(err)
	}
	return []byte(sums), sig
}

// dated is the markers channel-index ends channel's index with when it signs it now.
func dated(channel string) string { return update.MarkersAt(channel, time.Now()).Lines() }

// stickSums is dl's lines for the sticks of versions.
func stickSums(versions ...string) string {
	var b strings.Builder
	for _, v := range versions {
		b.WriteString(strings.Repeat("b", 64) + "  " + stickName(v) + "\n")
	}
	return b.String()
}

// indexCheckout is a checkout whose repository's release key is r's, as channel-index holds every
// index to it, with a release of version's SHA256SUMS signed with r, at the path it answers. Its
// origin is a repository of its own, which records no release (recordIn records some).
func indexCheckout(t *testing.T, r testRelease, sums string) (co, add string) {
	t.Helper()
	pubring, err := os.ReadFile(r.pubring)
	if err != nil {
		t.Fatal(err)
	}
	co = gitRepo(t, map[string][]byte{releasePubring: pubring})
	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, co, "clone", "-q", "--bare", co, origin)
	gitIn(t, co, "remote", "add", "origin", origin)
	add = filepath.Join(co, "add", update.SumsFile)
	writeFile(t, add, []byte(sums))
	r.sign(t, add)
	return co, add
}

// recordIn records tags in co's origin as image release does: v<version> reserved,
// <channel>/v<version> given to channel, withdrawn/v<version> withdrawn.
func recordIn(t *testing.T, co string, tags ...string) {
	t.Helper()
	for _, tag := range tags {
		gitIn(t, co, "tag", tag)
		gitIn(t, co, "push", "-q", "origin", "refs/tags/"+tag)
	}
}

// versionsIn are the versions the signed index at key lists, newest first, once its signature is
// checked as a machine checks it against r's key.
func (b fakeBucket) versionsIn(t *testing.T, r testRelease, at string, kind indexKind) string {
	t.Helper()
	pubring, err := os.ReadFile(r.pubring)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := update.ParseKeyring(pubring)
	if err != nil {
		t.Fatal(err)
	}
	sums, sig := b.get(t, at+"/"+update.SumsFile), b.get(t, at+"/"+update.SignatureFile)
	if err := update.Verify(keys, sums, sig); err != nil {
		t.Fatalf("%s's index does not verify: %v\n%s", at, err, sums)
	}
	idx, _, err := parseIndex(sums, kind)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(idx.versions(), " ")
}

// channelIndex runs channel-index against the bucket b in the checkout co, with args, and
// answers what it said of a refusal.
func (b fakeBucket) channelIndex(t *testing.T, co string, args ...string) (string, error) {
	t.Helper()
	t.Chdir(co)
	t.Setenv("PATH", b.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := channelIndex(append([]string{"-bucket", "dist"}, args...)); err != nil {
		return err.Error(), err
	}
	return "", nil
}

// A change to an index the bucket holds is made from an index the release key signed and put up
// only over that index: a withdrawal another run put up between this one's read and its write is
// kept, not undone, and the release this one adds goes into the index it left; an index whose
// signature is not yet over it - its writer between its two puts - is read again once it is. What
// goes up is the index and its signature, which verify together.
func TestAnIndexChangeKeepsWhatWasPutUpMeanwhile(t *testing.T) {
	key := newTestRelease(t)
	both, bothSig := key.signedIndex(t, releaseSums("20261005.1")+releaseSums("20261004.1")+dated("testing"))
	one, oneSig := key.signedIndex(t, releaseSums("20261004.1")+dated("testing"))
	for name, tc := range map[string]struct {
		sig              []byte
		point, key, want string
		meanwhile        map[string][]byte
	}{
		"a withdrawal between the read and the write": {bothSig, "before-put", "updates/testing/SHA256SUMS", "20261006.1 20261004.1",
			map[string][]byte{"updates/testing/SHA256SUMS": one, "updates/testing/SHA256SUMS.gpg": oneSig}},
		"its writer between the index and its signature": {oneSig, "after-get", "updates/testing/SHA256SUMS.gpg", "20261006.1 20261005.1 20261004.1",
			map[string][]byte{"updates/testing/SHA256SUMS.gpg": bothSig}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBucket(t)
			b.put(t, "updates/testing/SHA256SUMS", both)
			b.put(t, "updates/testing/SHA256SUMS.gpg", tc.sig)
			b.at(t, tc.point, tc.key, tc.meanwhile)
			co, add := indexCheckout(t, key, releaseSums("20261006.1"))
			if said, err := b.channelIndex(t, co, "-channel", "testing", "-key", key.key, "-add", add, "-version", "20261006.1", "-o", "testing"); err != nil {
				t.Fatalf("channel-index: %v\n%s", err, said)
			}
			if got := b.versionsIn(t, key, "updates/testing", channelKind); got != tc.want {
				t.Errorf("testing lists %s, want %s", got, tc.want)
			}
		})
	}
}

// dl's index is changed the same way, and the sticks it no longer names go only once the index
// that names them no more is up, and only those: a stick a withdrawal meanwhile took out is not
// put back, and one the new index keeps stays.
func TestDLsIndexChangeKeepsAWithdrawalMadeMeanwhile(t *testing.T) {
	key := newTestRelease(t)
	b := newFakeBucket(t)
	before, beforeSig := key.signedIndex(t, stickSums("20261006.1", "20261005.1", "20261004.1", "20261003.1"))
	b.put(t, "dl/SHA256SUMS", before)
	b.put(t, "dl/SHA256SUMS.gpg", beforeSig)
	for _, v := range []string{"20261006.1", "20261005.1", "20261004.1", "20261003.1"} {
		b.put(t, "dl/"+stickName(v), []byte("stick "+v))
	}
	// The withdrawal of 20261006.1, as release:withdraw puts it up: its index, and its stick gone.
	withdrawn, withdrawnSig := key.signedIndex(t, stickSums("20261005.1", "20261004.1", "20261003.1"))
	b.at(t, "before-put", "dl/SHA256SUMS", map[string][]byte{
		"dl/SHA256SUMS": withdrawn, "dl/SHA256SUMS.gpg": withdrawnSig, "dl/" + stickName("20261006.1"): nil,
	})
	co, add := indexCheckout(t, key, stickSums("20261007.1"))
	if said, err := b.channelIndex(t, co, "-kind", "dl", "-key", key.key, "-add", add, "-version", "20261007.1", "-o", "dl"); err != nil {
		t.Fatalf("channel-index: %v\n%s", err, said)
	}
	if got := b.versionsIn(t, key, "dl", dlKind); got != "20261007.1 20261005.1 20261004.1" {
		t.Errorf("dl lists %s, want 20261007.1 20261005.1 20261004.1", got)
	}
	for v, want := range map[string]bool{"20261006.1": false, "20261005.1": true, "20261004.1": true, "20261003.1": false} {
		if got := b.get(t, "dl/"+stickName(v)) != nil; got != want {
			t.Errorf("the stick of %s is there: %v, want %v", v, got, want)
		}
	}
	// The stick dropped goes after the index that no longer names it, and its signature, are up.
	var writes []string
	for _, c := range b.calls(t) {
		f := strings.Fields(c)
		for i := 0; i+1 < len(f); i++ {
			if f[i] == "--key" && f[1] != "get-object" {
				writes = append(writes, f[1]+" "+f[i+1])
			}
		}
	}
	want := []string{"put-object dl/SHA256SUMS", "put-object dl/SHA256SUMS", "put-object dl/SHA256SUMS.gpg", "delete-object dl/" + stickName("20261003.1")}
	if strings.Join(writes, ", ") != strings.Join(want, ", ") {
		t.Errorf("wrote %q, want %q: the index refused once, then it and its signature, then the stick it dropped", writes, want)
	}
}

// A channel's first index (-new) goes up only where there is none: over an index that is there,
// it would replace the versions machines fall back to with one release. It is refused and the
// index stays as it was.
func TestAFirstIndexIsNotPutOverOneThatIsThere(t *testing.T) {
	key := newTestRelease(t)
	b := newFakeBucket(t)
	there, thereSig := key.signedIndex(t, releaseSums("20261004.1"))
	b.put(t, "updates/testing/SHA256SUMS", there)
	b.put(t, "updates/testing/SHA256SUMS.gpg", thereSig)
	co, add := indexCheckout(t, key, releaseSums("20261005.1"))
	first := []string{"-channel", "testing", "-new", "-key", key.key, "-add", add, "-version", "20261005.1", "-o", "testing"}
	if said, err := b.channelIndex(t, co, first...); err == nil {
		t.Errorf("a first index over testing's: %s", said)
	}
	if !bytes.Equal(b.get(t, "updates/testing/SHA256SUMS"), there) || !bytes.Equal(b.get(t, "updates/testing/SHA256SUMS.gpg"), thereSig) {
		t.Error("testing's index changed")
	}
	// Where there is none, it is the index.
	b2 := newFakeBucket(t)
	if said, err := b2.channelIndex(t, co, first...); err != nil {
		t.Fatalf("a first index: %v\n%s", err, said)
	}
	if got := b2.versionsIn(t, key, "updates/testing", channelKind); got != "20261005.1" {
		t.Errorf("the first index lists %s", got)
	}
}

// -check makes the index a change would put up, refusing it as the change would, and signs and
// puts up nothing: release:publish asks it of each index before it publishes anything.
func TestAnIndexCheckPutsNothingUp(t *testing.T) {
	key := newTestRelease(t)
	b := newFakeBucket(t)
	there, thereSig := key.signedIndex(t, releaseSums("20261006.1")+releaseSums("20261005.1")+releaseSums("20261004.1")+dated("testing"))
	b.put(t, "updates/testing/SHA256SUMS", there)
	b.put(t, "updates/testing/SHA256SUMS.gpg", thereSig)
	for v, ok := range map[string]bool{"20261007.1": true, "20261003.1": false} {
		co, add := indexCheckout(t, key, releaseSums(v))
		if said, err := b.channelIndex(t, co, "-channel", "testing", "-check", "-add", add, "-version", v, "-o", "testing"); (err == nil) != ok {
			t.Errorf("-check of %s: %v\n%s", v, err, said)
		}
	}
	for _, c := range b.calls(t) {
		if !strings.HasPrefix(c, "s3api get-object ") {
			t.Errorf("-check ran aws %s", c)
		}
	}
	if !bytes.Equal(b.get(t, "updates/testing/SHA256SUMS"), there) {
		t.Error("testing's index changed")
	}
}

// An index whose signature never comes to be over it - put there by whoever may write the bucket
// but not sign with the release key, or with no signature at all - is read again indexTries
// times, each pause twice the one before, for as long as a writer's put of a signature takes
// (3 s and more), then refused, and nothing is put up.
func TestAnIndexThatNeverVerifiesIsRefused(t *testing.T) {
	defer func(f func(time.Duration)) { indexSleep = f }(indexSleep)
	key := newTestRelease(t)
	sums, _ := key.signedIndex(t, releaseSums("20261005.1")+releaseSums("20261004.1"))
	_, otherSig := key.signedIndex(t, releaseSums("20261004.1"))
	for name, sig := range map[string][]byte{"another index's signature": otherSig, "no signature": nil} {
		t.Run(name, func(t *testing.T) {
			var pauses []time.Duration
			indexSleep = func(d time.Duration) { pauses = append(pauses, d) }
			b := newFakeBucket(t)
			b.put(t, "updates/testing/SHA256SUMS", sums)
			if sig != nil {
				b.put(t, "updates/testing/SHA256SUMS.gpg", sig)
			}
			co, add := indexCheckout(t, key, releaseSums("20261006.1"))
			_, err := b.channelIndex(t, co, "-channel", "testing", "-key", key.key, "-add", add, "-version", "20261006.1", "-o", "testing")
			if !errors.Is(err, errUnsigned) {
				t.Errorf("an index its signature is not over: %v", err)
			}
			var waited time.Duration
			for i, p := range pauses {
				if i > 0 && p != 2*pauses[i-1] {
					t.Errorf("paused %v, then %v: not twice as long", pauses[i-1], p)
				}
				waited += p
			}
			if len(pauses) != indexTries-1 || waited < 3*time.Second {
				t.Errorf("paused %v between its reads, %s in all: want %d pauses, 3 s and more", pauses, waited, indexTries-1)
			}
			reads := 0
			for _, c := range b.calls(t) {
				if strings.HasPrefix(c, "s3api get-object --bucket dist --key updates/testing/SHA256SUMS ") {
					reads++
				} else if !strings.HasPrefix(c, "s3api get-object ") {
					t.Errorf("ran aws %s", c)
				}
			}
			if reads != indexTries {
				t.Errorf("read the index %d times, want %d", reads, indexTries)
			}
		})
	}
}

// Every stick dl's index no longer names goes once the index is up: an index that listed more
// versions than it keeps drops them all at once.
func TestDLsIndexChangeDeletesEveryStickItDrops(t *testing.T) {
	key := newTestRelease(t)
	b := newFakeBucket(t)
	versions := []string{"20261006.1", "20261005.1", "20261004.1", "20261003.1"}
	before, beforeSig := key.signedIndex(t, stickSums(versions...))
	b.put(t, "dl/SHA256SUMS", before)
	b.put(t, "dl/SHA256SUMS.gpg", beforeSig)
	for _, v := range versions {
		b.put(t, "dl/"+stickName(v), []byte("stick "+v))
	}
	co, add := indexCheckout(t, key, stickSums("20261007.1"))
	if said, err := b.channelIndex(t, co, "-kind", "dl", "-key", key.key, "-add", add, "-version", "20261007.1", "-o", "dl"); err != nil {
		t.Fatalf("channel-index: %v\n%s", err, said)
	}
	for v, want := range map[string]bool{"20261006.1": true, "20261005.1": true, "20261004.1": false, "20261003.1": false} {
		if got := b.get(t, "dl/"+stickName(v)) != nil; got != want {
			t.Errorf("the stick of %s is there: %v, want %v", v, got, want)
		}
	}
}

// An index put back in the bucket from before a withdrawal - signed, as every index was - is never
// signed again with the withdrawn version in it: release:withdraw records each version it takes
// out in the repository's tags, which whoever may write the bucket cannot unmake, and
// channel-index refuses to add to such an index, to check a change of it, or to promote the
// version, and puts nothing up. Taking the version out again is what it takes.
func TestAWithdrawnVersionIsInNoIndexSignedAgain(t *testing.T) {
	key := newTestRelease(t)
	for name, c := range map[string]struct {
		channel, sums string
		args          []string
		want          string // the versions in the channel's index once it is changed; "" when it is refused
	}{
		"a release added":    {"testing", releaseSums("20261007.1"), []string{"-add", "", "-version", "20261007.1", "-key", key.key}, ""},
		"a release checked":  {"testing", releaseSums("20261007.1"), []string{"-add", "", "-version", "20261007.1", "-check"}, ""},
		"it promoted":        {"stable", releaseSums("20261006.1"), []string{"-add", "", "-version", "20261006.1", "-key", key.key}, ""},
		"it taken out again": {"testing", "", []string{"-withdraw", "-version", "20261006.1", "-key", key.key}, "20261005.1 20261004.1"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBucket(t)
			for ch, versions := range map[string][]string{"testing": {"20261006.1", "20261005.1", "20261004.1"}, "stable": {"20261005.1", "20261004.1"}} {
				sums := dated(ch)
				for _, v := range versions {
					sums += releaseSums(v)
				}
				index, sig := key.signedIndex(t, sums)
				b.put(t, "updates/"+ch+"/SHA256SUMS", index)
				b.put(t, "updates/"+ch+"/SHA256SUMS.gpg", sig)
			}
			co, add := indexCheckout(t, key, c.sums)
			recordIn(t, co, "withdrawn/v20261006.1")
			at := "updates/" + c.channel
			args := append([]string{"-channel", c.channel, "-o", "out"}, c.args...)
			if i := slices.Index(args, "-add"); i >= 0 {
				args[i+1] = add
			}
			was := b.get(t, at+"/SHA256SUMS")
			said, err := b.channelIndex(t, co, args...)
			if c.want != "" {
				if err != nil {
					t.Fatalf("%v: %s", err, said)
				}
				if got := b.versionsIn(t, key, at, channelKind); got != c.want {
					t.Errorf("%s lists %s, want %s", at, got, c.want)
				}
				return
			}
			if err == nil || !strings.Contains(said, "20261006.1") || !strings.Contains(said, "withdrawn") {
				t.Errorf("not refused for 20261006.1, withdrawn: %v: %s", err, said)
			}
			if !bytes.Equal(b.get(t, at+"/SHA256SUMS"), was) {
				t.Errorf("%s changed", at)
			}
			for _, call := range b.calls(t) {
				if !strings.HasPrefix(call, "s3api get-object ") {
					t.Errorf("ran aws %s", call)
				}
			}
		})
	}
}

// A change channel-index cannot make is refused with nothing put up: a file that is not a stick
// given to dl's index, which lists sticks alone: a release's kernel image beside its stick.
func TestAnIndexChangeThatCannotBeMadeIsRefused(t *testing.T) {
	key := newTestRelease(t)
	for name, c := range map[string]struct {
		sums string
		args []string
		why  string
	}{
		"a kernel image at dl": {stickSums("20261007.1") + strings.Repeat("a", 64) + "  construct_20261007.1.efi\n",
			[]string{"-kind", "dl", "-add", "", "-version", "20261007.1"}, `"construct_20261007.1.efi" is not a release's file`},
	} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBucket(t)
			for at, sums := range map[string]string{"updates/testing": releaseSums("20261005.1") + releaseSums("20261004.1") + dated("testing"), "dl": stickSums("20261005.1", "20261004.1")} {
				index, sig := key.signedIndex(t, sums)
				b.put(t, at+"/SHA256SUMS", index)
				b.put(t, at+"/SHA256SUMS.gpg", sig)
			}
			co, add := indexCheckout(t, key, c.sums)
			args := append([]string{"-key", key.key, "-o", "out"}, c.args...)
			if i := slices.Index(args, "-add"); i >= 0 {
				args[i+1] = add
			}
			if said, err := b.channelIndex(t, co, args...); err == nil || !strings.Contains(said, c.why) {
				t.Errorf("not refused for %s: %v: %s", c.why, err, said)
			}
			for _, call := range b.calls(t) {
				if !strings.HasPrefix(call, "s3api get-object ") {
					t.Errorf("ran aws %s", call)
				}
			}
		})
	}
}

// An index the bucket gives without its ETag is refused, and nothing is put up: a put on no
// condition would replace whatever change another run put up meanwhile.
func TestAnIndexReadWithoutItsETagIsRefused(t *testing.T) {
	key := newTestRelease(t)
	b := newFakeBucket(t)
	there, thereSig := key.signedIndex(t, releaseSums("20261005.1")+releaseSums("20261004.1"))
	b.put(t, "updates/testing/SHA256SUMS", there)
	b.put(t, "updates/testing/SHA256SUMS.gpg", thereSig)
	co, add := indexCheckout(t, key, releaseSums("20261006.1"))
	t.Setenv("FAKE_S3_NO_ETAG", "1")
	if said, err := b.channelIndex(t, co, "-channel", "testing", "-key", key.key, "-add", add, "-version", "20261006.1", "-o", "testing"); !strings.Contains(said, "no ETag") {
		t.Errorf("an index without its ETag: %v", err)
	}
	for _, call := range b.calls(t) {
		if !strings.HasPrefix(call, "s3api get-object ") {
			t.Errorf("ran aws %s", call)
		}
	}
}

// An index put back in the bucket from before a release - signed, as every index was - is not
// signed again: the repository's tags record what each channel was given (<channel>/v<version>,
// published to testing or promoted to another), out of reach of whoever may write the bucket, and
// a change of an index that lists nothing as new as the newest of them - a release added, checked,
// promoted or signed again, a version withdrawn - is refused with nothing put up, since it would
// roll machines back past that release or keep them from it. The release a change brings is
// recorded before its index goes up, one withdrawn is no longer the channel's, and a version
// reserved alone (v<version>), a publish that failed before testing's index, was given none.
func TestAnIndexPutBackIsNotSignedAgain(t *testing.T) {
	key := newTestRelease(t)
	published := []string{"testing/v20261004.1", "testing/v20261005.1", "testing/v20261006.1"}
	for name, c := range map[string]struct {
		channel string
		record  []string
		args    []string
		want    string // the versions in the channel's index once changed; "" when refused
	}{
		"a release added":   {"testing", published, []string{"-add", "", "-version", "20261007.1", "-key", key.key}, ""},
		"a release checked": {"testing", published, []string{"-add", "", "-version", "20261007.1", "-check"}, ""},
		"signed again":      {"testing", published, []string{"-resign", "-key", key.key}, ""},
		"a version withdrawn": {"testing", append(published, "withdrawn/v20261004.1"),
			[]string{"-withdraw", "-version", "20261004.1", "-key", key.key}, ""},
		"a release promoted": {"stable", []string{"stable/v20261005.1", "stable/v20261006.1"},
			[]string{"-add", "", "-version", "20261007.1", "-key", key.key}, ""},
		"the release the change brings": {"testing", append(published[:2:2], "testing/v20261007.1"),
			[]string{"-add", "", "-version", "20261007.1", "-key", key.key}, "20261007.1 20261005.1 20261004.1"},
		"a version reserved alone": {"testing", append(published[:2:2], "v20261004.1", "v20261005.1", "v20261006.1"),
			[]string{"-add", "", "-version", "20261007.1", "-key", key.key}, "20261007.1 20261005.1 20261004.1"},
		"the newest withdrawn": {"testing", append(published, "withdrawn/v20261006.1"),
			[]string{"-add", "", "-version", "20261007.1", "-key", key.key}, "20261007.1 20261005.1 20261004.1"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBucket(t)
			for ch, sums := range map[string]string{"testing": releaseSums("20261005.1") + releaseSums("20261004.1"), "stable": releaseSums("20261005.1")} {
				index, sig := key.signedIndex(t, sums+dated(ch))
				b.put(t, "updates/"+ch+"/SHA256SUMS", index)
				b.put(t, "updates/"+ch+"/SHA256SUMS.gpg", sig)
			}
			co, add := indexCheckout(t, key, releaseSums("20261007.1"))
			recordIn(t, co, c.record...)
			at := "updates/" + c.channel
			args := append([]string{"-channel", c.channel, "-o", "out"}, c.args...)
			if i := slices.Index(args, "-add"); i >= 0 {
				args[i+1] = add
			}
			was := b.get(t, at+"/SHA256SUMS")
			said, err := b.channelIndex(t, co, args...)
			if c.want != "" {
				if err != nil {
					t.Fatalf("%v: %s", err, said)
				}
				if got := b.versionsIn(t, key, at, channelKind); got != c.want {
					t.Errorf("%s lists %s, want %s", at, got, c.want)
				}
				return
			}
			if err == nil || !strings.Contains(said, "20261006.1") {
				t.Errorf("not refused for 20261006.1, the newest %s was given: %v: %s", c.channel, err, said)
			}
			if !bytes.Equal(b.get(t, at+"/SHA256SUMS"), was) {
				t.Errorf("%s changed", at)
			}
			for _, call := range b.calls(t) {
				if !strings.HasPrefix(call, "s3api get-object ") {
					t.Errorf("ran aws %s", call)
				}
			}
		})
	}
}

// testing's live index is from before indexes were dated. One undated is taken while its newest
// release is the newest published, as the last index signed undated is - every one since lists a
// newer - and what is made from it is dated and names testing. One whose newest is older, or with
// no release recorded, could be any put back for ever, and is refused; at stable's place it is
// testing's, which stable's index never is.
func TestTestingsUndatedIndexIsTakenWhileItListsTheNewestRelease(t *testing.T) {
	key := newTestRelease(t)
	for name, c := range map[string]struct {
		channel string
		sums    string
		record  []string
		taken   bool
	}{
		"its newest the newest published": {"testing", releaseSums("20261005.1") + releaseSums("20261004.1"), []string{"v20261004.1", "v20261005.1"}, true},
		"a release published since":       {"testing", releaseSums("20261004.1"), []string{"v20261004.1", "v20261005.1"}, false},
		"no release recorded":             {"testing", releaseSums("20261005.1"), nil, false},
		"at stable's place":               {"stable", releaseSums("20261005.1"), []string{"v20261005.1", "stable/v20261005.1"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBucket(t)
			at := "updates/" + c.channel
			index, sig := key.signedIndex(t, c.sums)
			b.put(t, at+"/SHA256SUMS", index)
			b.put(t, at+"/SHA256SUMS.gpg", sig)
			co, add := indexCheckout(t, key, releaseSums("20261006.1"))
			recordIn(t, co, c.record...)
			said, err := b.channelIndex(t, co, "-channel", c.channel, "-o", "out", "-add", add, "-version", "20261006.1", "-key", key.key)
			if !c.taken {
				if err == nil {
					t.Errorf("taken: %s lists %s", at, b.versionsIn(t, key, at, channelKind))
				}
				if !bytes.Equal(b.get(t, at+"/SHA256SUMS"), index) {
					t.Errorf("%s changed", at)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v: %s", err, said)
			}
			if got := b.versionsIn(t, key, at, channelKind); got != "20261006.1 20261005.1 20261004.1" {
				t.Errorf("%s lists %s", at, got)
			}
			sums, err := update.ParseSums(b.get(t, at+"/SHA256SUMS"))
			if err != nil {
				t.Fatal(err)
			}
			if m, err := update.TakeMarkers(sums); err != nil || m.Channel != "testing" || !m.BestBefore.After(time.Now()) {
				t.Errorf("the index made from it names %q, current until %s (%v)", m.Channel, m.BestBefore, err)
			}
		})
	}
}

// A channel's index is signed again as it is (-resign), the same versions and lines, naming its
// channel and current for update.IndexLife from now: one past its day, which every machine
// refuses, and testing's from before indexes were dated, held to the versions reserved. Each is
// held to the record as any change is (TestAnIndexPutBackIsNotSignedAgain).
func TestAChannelsIndexIsSignedAgainAsItIs(t *testing.T) {
	key := newTestRelease(t)
	lines := releaseSums("20261005.1") + releaseSums("20261004.1")
	for name, c := range map[string]struct {
		markers string
		record  []string
	}{
		"past its day": {update.MarkersAt("testing", time.Now().Add(-2*update.IndexLife)).Lines(), []string{"testing/v20261005.1"}},
		"undated":      {"", []string{"v20261004.1", "v20261005.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBucket(t)
			index, sig := key.signedIndex(t, lines+c.markers)
			b.put(t, "updates/testing/SHA256SUMS", index)
			b.put(t, "updates/testing/SHA256SUMS.gpg", sig)
			co, _ := indexCheckout(t, key, "")
			recordIn(t, co, c.record...)
			if said, err := b.channelIndex(t, co, "-channel", "testing", "-resign", "-key", key.key, "-o", "out"); err != nil {
				t.Fatalf("%v: %s", err, said)
			}
			if got := b.versionsIn(t, key, "updates/testing", channelKind); got != "20261005.1 20261004.1" {
				t.Errorf("testing lists %s", got)
			}
			sums, err := update.ParseSums(b.get(t, "updates/testing/SHA256SUMS"))
			if err != nil {
				t.Fatal(err)
			}
			m, err := update.TakeMarkers(sums)
			if err != nil || m.Channel != "testing" || !m.BestBefore.After(time.Now().Add(update.IndexLife-48*time.Hour)) {
				t.Errorf("the index signed again names %q, current until %s (%v)", m.Channel, m.BestBefore, err)
			}
			was, err := update.ParseSums([]byte(lines))
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(sums, was) {
				t.Errorf("signed again with other lines:\n%s", b.get(t, "updates/testing/SHA256SUMS"))
			}
		})
	}
}

// A withdrawal of a version the index does not list - one a publish that failed never put in it,
// or one out already - is done already: it passes, and puts nothing up.
func TestAWithdrawalOfAVersionNotListedPutsNothingUp(t *testing.T) {
	key := newTestRelease(t)
	for name, args := range map[string][]string{"testing": {"-channel", "testing"}, "dl": {"-kind", "dl"}} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBucket(t)
			for at, sums := range map[string]string{"updates/testing": releaseSums("20261005.1") + releaseSums("20261004.1") + dated("testing"), "dl": stickSums("20261005.1", "20261004.1")} {
				index, sig := key.signedIndex(t, sums)
				b.put(t, at+"/SHA256SUMS", index)
				b.put(t, at+"/SHA256SUMS.gpg", sig)
			}
			co, _ := indexCheckout(t, key, "")
			recordIn(t, co, "withdrawn/v20261006.1")
			if said, err := b.channelIndex(t, co, append(args, "-withdraw", "-version", "20261006.1", "-key", key.key, "-o", "out")...); err != nil {
				t.Fatalf("%v: %s", err, said)
			}
			for _, call := range b.calls(t) {
				if !strings.HasPrefix(call, "s3api get-object ") {
					t.Errorf("ran aws %s", call)
				}
			}
		})
	}
}

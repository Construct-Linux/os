package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Construct-Linux/os/internal/update"
)

// What a release's builder and a person change in the dist bucket and on GitHub: a release
// published, promoted or withdrawn. Each is recorded as a tag, and then every index is made again
// from the tags (channel.go), so that a change stopped after its record is finished by the next, or
// by release index alone. aws, git and gh are the only programs they run.

// releasePubring is the release key's public half: the repository's, which machines trust, and
// what every line an index is signed over is held to.
const releasePubring = "keys/release.pgp"

// releaseChange is a release's change, as the flags of image release say it.
type releaseChange struct{ version, bucket, key string }

// releaseCmd runs image release publish, promote, withdraw or index.
func releaseCmd(args []string) error {
	if len(args) < 1 { //nomutant:conditionals-boundary one argument alone lacks the flags every change requires, and is refused for them
		return errors.New("release publish|promote|withdraw|index")
	}
	fl := flag.NewFlagSet("release "+args[0], flag.ContinueOnError)
	var c releaseChange
	fl.StringVar(&c.version, "version", "", "the release's version, without the v")
	fl.StringVar(&c.bucket, "bucket", "", "the dist bucket (infra output buckets.dist)")
	fl.StringVar(&c.key, "key", "", "the release key, which signs the indexes: a PEM file, or kms:<key>")
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}
	if (c.version == "") != (args[0] == "index") || c.bucket == "" || c.key == "" {
		return fmt.Errorf("release %s: -version, -bucket and -key are required, and index takes no -version", args[0])
	}
	switch args[0] {
	case "publish":
		return c.publish()
	case "promote":
		return c.promote()
	case "withdraw":
		return c.withdraw()
	case "index":
		return c.indexes()
	}
	return fmt.Errorf("release %q is neither publish, promote, withdraw nor index", args[0])
}

// cdnFile is whether a release's file goes to the update CDN rather than its GitHub Release: what
// machines download, the root past a GitHub asset's 2 GiB, and the repository private. The CDN
// redirects a channel's file to it (infra updates/redirect.js).
func cdnFile(name string) bool {
	return strings.HasSuffix(name, ".raw.xz") || strings.HasSuffix(name, ".efi")
}

// publish publishes the release task usb just built: its files on the update CDN, its other files
// and notes as GitHub Release v<version>, its stick at dl, the public keys at keys.<domain>, and
// last the release given to the first channel.
func (c releaseChange) publish() error {
	// The version's tag first, before anything is uploaded: GitHub refuses a ref that exists, so a
	// second builder that took the same version - release-version reads the tags hours before this
	// - stops here instead of overwriting the files the first one's signed index names. The version
	// is spent even if a later step fails: some of its files may be up.
	head, err := output(exec.Command("git", "rev-parse", "HEAD"))
	if err != nil {
		return err
	}
	if err := c.tag("refs/tags/v"+c.version, head); err != nil {
		return fmt.Errorf("the tag v%s: %w", c.version, err)
	}
	// Everything made and signed before anything is published: a signing step refused, or KMS out of
	// reach, leaves nothing half out. The stick, compressed, is larger than a GitHub asset may be;
	// its SHA256SUMS is signed as its build's own (usb-xz records it in built.json).
	if err := usbXZ(nil); err != nil {
		return err
	}
	stick := filepath.Join(out, "stick")
	if err := signRelease([]string{"-key", c.key, "-pubring", releasePubring, "-dir", stick}); err != nil {
		return err
	}
	assets, cdn, err := c.assets(releaseDir(c.version), stick)
	if err != nil {
		return err
	}
	for _, f := range cdn {
		if err := c.s3("cp", f, "updates/releases/"+c.version+"/"+filepath.Base(f)); err != nil {
			return err
		}
	}
	notes := filepath.Join(out, "publish", "notes.md")
	create := append([]string{"release", "create", "v" + c.version, "--verify-tag", "--title", "CONSTRUCT " + c.version, "--notes-file", notes}, assets...)
	if _, err := c.gh(create...); err != nil {
		return err
	}
	if err := c.s3("cp", filepath.Join(stick, stickName(c.version)), "dl/"+stickName(c.version)); err != nil {
		return err
	}
	// The public keys at keys.<domain>, whose addresses do not move: the same files every release,
	// the PCR key's half among them.
	if err := c.s3("sync", "keys/", "keys/"); err != nil {
		return err
	}
	// Last, once all the indexes will name is up.
	return c.recorded(recordTag(update.DefaultChannel, c.version))
}

// assets lays the GitHub Release's files in _output/publish - the release's files but those for
// the CDN, its stick's signed SHA256SUMS, the release key's public half, packages.txt, the SBOM and Grype's report as task scan
// left them, and the notes - and answers them, notes.md aside, and the CDN's, each sorted.
func (c releaseChange) assets(rel, stick string) (assets, cdn []string, err error) {
	pub := filepath.Join(out, "publish")
	if err := os.RemoveAll(pub); err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(rel)
	if err != nil {
		return nil, nil, err
	}
	copies := map[string]string{releasePubring: "release.pgp",
		filepath.Join(stick, update.SumsFile):        stickSumsFile,
		filepath.Join(stick, update.SignatureFile):   stickSumsFile + ".gpg",
		filepath.Join(out, "scan", "sbom.spdx.json"): "sbom.spdx.json",
		filepath.Join(out, "scan", "grype.json"):     "grype.json",
		filepath.Join(out, "scan", "report.md"):      "grype.md"}
	for _, e := range entries {
		if f := filepath.Join(rel, e.Name()); cdnFile(e.Name()) {
			cdn = append(cdn, f)
		} else {
			copies[f] = e.Name()
		}
	}
	if err := os.MkdirAll(pub, 0o755); err != nil {
		return nil, nil, err
	}
	for from, name := range copies {
		data, err := os.ReadFile(from)
		if err != nil {
			return nil, nil, err
		}
		writeTo := filepath.Join(pub, name)
		if err := os.WriteFile(writeTo, data, 0o644); err != nil {
			return nil, nil, err
		}
		assets = append(assets, writeTo)
	}
	packages := filepath.Join(pub, "packages.txt")
	if err := packagesList([]string{"-o", packages}); err != nil {
		return nil, nil, err
	}
	assets = append(assets, packages)
	// The notes compare with the newest release published, the one before this.
	prev, err := c.gh("release", "list", "--exclude-drafts", "--exclude-pre-releases", "--limit", "1", "--json", "tagName", "--jq", `.[0].tagName // ""`)
	if err != nil {
		return nil, nil, err
	}
	notes := []string{"-version", c.version, "-prev", prev, "-packages", packages, "-o", filepath.Join(pub, "notes.md")}
	if prev != "" {
		at := filepath.Join(out, "prev")
		if _, err := c.gh("release", "download", prev, "-p", "packages.txt", "-D", at, "--clobber"); err != nil {
			return nil, nil, err
		}
		notes = append(notes, "-prev-packages", filepath.Join(at, "packages.txt"))
	}
	if err := releaseNotes(notes); err != nil {
		return nil, nil, err
	}
	slices.Sort(assets)
	slices.Sort(cdn)
	return assets, cdn, nil
}

// promote gives stable a release the first channel offers.
func (c releaseChange) promote() error {
	r, err := readRecord()
	if err != nil {
		return err
	}
	if !slices.Contains(r.offered[update.DefaultChannel], c.version) || r.withdrawn[c.version] {
		return fmt.Errorf("release promote: %s does not offer %s", update.DefaultChannel, c.version)
	}
	return c.recorded(recordTag("stable", c.version))
}

// withdraw takes the release out of every channel, so machines that have not taken it never will,
// and its stick out of dl, so no new machine installs it. Whoever may write the bucket can put back
// an index signed before, and machines take it until its best-before day (update.IndexLife).
func (c releaseChange) withdraw() error { return c.recorded(recordTag(withdrawnTag, c.version)) }

// recorded records a change to the release as the tag ref, on the release's commit, and makes the
// indexes again. A record there already is a change tried before, whose indexes may lack it.
func (c releaseChange) recorded(ref string) error {
	sha, err := c.gh("api", "repos/{owner}/{repo}/git/ref/tags/v"+c.version, "--jq", ".object.sha")
	if err != nil {
		return fmt.Errorf("the release v%s: %w", c.version, err)
	}
	if err := c.tag(ref, sha); err != nil {
		if _, none := c.gh("api", "--silent", "repos/{owner}/{repo}/git/ref/"+strings.TrimPrefix(ref, "refs/")); none != nil {
			return fmt.Errorf("%s is not recorded: %w", ref, err)
		}
	}
	return c.indexes()
}

// tag makes ref on GitHub at the commit sha, which fails when it is there.
func (c releaseChange) tag(ref, sha string) error {
	_, err := c.gh("api", "--silent", "--method", "POST", "repos/{owner}/{repo}/git/refs", "-f", "ref="+ref, "-f", "sha="+sha)
	return err
}

// s3 copies (cp) a file, or syncs a directory, to key in the bucket: aws s3, which uploads a file
// past S3's 5 GiB put in parts.
func (c releaseChange) s3(op, from, key string) error {
	_, err := output(exec.Command("aws", "s3", op, "--only-show-errors", from, "s3://"+c.bucket+"/"+key))
	return err
}

// gh runs gh with args and answers what it printed. On the builder each call takes a token of its
// own (construct-github-token): one lasts an hour, and a publish compresses a stick and uploads
// gigabytes between its first call and its last. Elsewhere gh is whoever it is logged in as.
func (c releaseChange) gh(args ...string) (string, error) {
	cmd := exec.Command("gh", args...)
	if _, err := exec.LookPath("construct-github-token"); err == nil {
		token, err := output(exec.Command("construct-github-token"))
		if err != nil {
			return "", err
		}
		cmd.Env = append(os.Environ(), "GH_TOKEN="+token)
	}
	return output(cmd)
}

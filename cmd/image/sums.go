package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Construct-Linux/os/internal/melange"
)

// Renovate moves a version and knows no more (.github/renovate.json): what follows from it is
// image sums', which Renovate runs over each file it changed, before it commits. A recipe's new
// version moves its series, its epoch, the SHA-256 of each fetch and the commit of each tag that
// changed with it; build/versions.env's and build/host.env's, the _SHA256 beside it. What changed
// is what differs from HEAD, so a second run changes nothing. The digest is of what upstream
// serves now, as a person's was: the pull request's review is of the release, not of its bytes.

// sumURL is where the pins of build/*.env that carry a digest are downloaded from, by the name
// before _VERSION: what kernel/, firmware/, build/qemu and build/host-tools.sh fetch.
var sumURL = map[string]func(v string) string{
	"KERNEL": func(v string) string {
		major, _, _ := strings.Cut(v, ".")
		return "https://cdn.kernel.org/pub/linux/kernel/v" + major + ".x/linux-" + v + ".tar.xz"
	},
	"LINUX_FIRMWARE": func(v string) string {
		return "https://cdn.kernel.org/pub/linux/kernel/firmware/linux-firmware-" + v + ".tar.xz"
	},
	"INTEL_MICROCODE": func(v string) string {
		return "https://github.com/intel/Intel-Linux-Processor-Microcode-Data-Files/archive/refs/tags/" + v + ".tar.gz"
	},
	"QEMU": func(v string) string { return "https://download.qemu.org/qemu-" + v + ".tar.xz" },
	"GO":   func(v string) string { return "https://go.dev/dl/go" + v + ".linux-amd64.tar.gz" },
	"TASK": func(v string) string {
		return "https://github.com/go-task/task/releases/download/v" + v + "/task_linux_amd64.tar.gz"
	},
	"GH": func(v string) string {
		return "https://github.com/cli/cli/releases/download/v" + v + "/gh_" + v + "_linux_amd64.tar.gz"
	},
}

// sumsCmd (image sums FILE...) is what a moved version brings with it in each file.
func sumsCmd(files []string) error {
	if len(files) == 0 {
		return errors.New("sums FILE...: the recipes and build/*.env whose versions moved")
	}
	for _, f := range files {
		was, err := exec.Command("git", "show", "HEAD:./"+f).Output()
		if err != nil {
			return fmt.Errorf("%s at HEAD: %w", f, err)
		}
		now, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		sums := envSums
		if filepath.Ext(f) == ".yaml" {
			sums = recipeSums
		}
		text, err := sums(context.Background(), string(was), string(now))
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// envSums is now, a dotenv file that was was, with the digest of each version that moved.
func envSums(ctx context.Context, was, now string) (string, error) {
	before, after := envLines(was), envLines(now)
	for key, v := range after {
		name, ok := strings.CutSuffix(key, "_VERSION")
		if !ok || before[key] == v || sumURL[name] == nil {
			continue
		}
		sum, err := sumOf(ctx, sumURL[name](v))
		if err != nil {
			return "", err
		}
		if now, err = replaceOnce(now, name+"_SHA256="+after[name+"_SHA256"], name+"_SHA256="+sum); err != nil {
			return "", err
		}
	}
	return now, nil
}

func envLines(s string) map[string]string {
	env := map[string]string{}
	for line := range strings.Lines(s) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		env[k] = v
	}
	return env
}

var (
	epochLine  = regexp.MustCompile(`(?m)^  epoch: *[0-9]+`)
	seriesLine = regexp.MustCompile(`(?m)^  series: *"?([0-9.]+)"?`)
)

// recipeSums is now, a recipe that was was, with what its new version or its fork's new commit
// moves: a version starts at epoch 0, a commit alone takes the next epoch.
func recipeSums(ctx context.Context, was, now string) (string, error) {
	old, err := readText(was)
	if err != nil {
		return "", err
	}
	r, err := readText(now)
	if err != nil {
		return "", err
	}
	if len(r.Fetches) != len(old.Fetches) || len(r.Checkouts) != len(old.Checkouts) {
		return "", errors.New("its fetches or git-checkouts are not HEAD's: a person's change")
	}
	epoch := old.Epoch
	if r.Version != old.Version {
		epoch = 0
		// GNOME's directories: 51 of 51.2, 3.8 of 3.8.2. A series that is not the version's is its own.
		if m := seriesLine.FindStringSubmatch(now); m != nil && strings.HasPrefix(old.Version+".", m[1]+".") {
			parts := strings.Split(r.Version, ".")
			n := min(len(parts), strings.Count(m[1], ".")+1)
			now = seriesLine.ReplaceAllLiteralString(now, `  series: "`+strings.Join(parts[:n], ".")+`"`)
		}
	} else {
		for i, c := range r.Checkouts {
			if c.Commit != old.Checkouts[i].Commit {
				epoch = old.Epoch + 1
			}
		}
	}
	now = epochLine.ReplaceAllLiteralString(now, "  epoch: "+strconv.Itoa(epoch))
	if r, err = readText(now); err != nil {
		return "", err
	}
	for i, f := range r.Fetches {
		if f.URI == old.Fetches[i].URI {
			continue
		}
		if f.SHA256 == "" {
			return "", fmt.Errorf("%s moved and has no expected-sha256", f.URI)
		}
		sum, err := sumOf(ctx, f.URI)
		if err != nil {
			return "", err
		}
		if now, err = replaceOnce(now, f.SHA256, sum); err != nil {
			return "", err
		}
	}
	for i, c := range r.Checkouts {
		if c.Tag == old.Checkouts[i].Tag {
			continue
		}
		commit, err := remoteCommit(ctx, c)
		if err != nil {
			return "", err
		}
		if commit == "" {
			return "", fmt.Errorf("%s has no tag %s", c.Repository, c.Tag)
		}
		if now, err = replaceOnce(now, c.Commit, commit); err != nil {
			return "", err
		}
	}
	return now, nil
}

// readText is the recipe whose file holds text.
func readText(text string) (melange.Recipe, error) {
	f, err := os.CreateTemp("", "recipe-*.yaml")
	if err != nil {
		return melange.Recipe{}, err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(text)
	if err := errors.Join(err, f.Close()); err != nil {
		return melange.Recipe{}, err
	}
	return melange.Read(f.Name())
}

// replaceOnce refuses a digest the file does not hold once: the one replaced could be another's.
func replaceOnce(s, old, new string) (string, error) {
	if n := strings.Count(s, old); old == "" || n != 1 {
		return "", fmt.Errorf("%q is there %d times, not once", old, n)
	}
	return strings.Replace(s, old, new, 1), nil
}

// sumOf is the SHA-256 of what url serves.
func sumOf(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }() // read to its end or given up on
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", url, resp.Status)
	}
	h := sha256.New()
	if _, err := io.Copy(h, resp.Body); err != nil {
		return "", fmt.Errorf("%s: %w", url, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Package onepassword installs 1Password for Linux on the machine, from 1Password's own servers -
// the image does not carry it, as nothing confirms it may be redistributed - checked against
// their code-signing key, which the verified root carries and which is pinned here by its
// fingerprint as well. The native app, not the Flatpak: a Flatpak cannot reach the browser
// extension, the SSH agent or the system unlock. What its own after-install.sh would write in
// /usr - the polkit actions, the groups, the desktop entry - the image carries already.
package onepassword

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/Construct-Linux/os/internal/fsx"
)

const (
	// fingerprint is 1Password's code-signing key's: a key file that is not it is refused.
	fingerprint = "3fef9748469adbe15da7ca80ac2d62742012ea22"
	// etagFile records the ETag of the tarball installed: an update asks for the headers alone
	// and downloads 200 MB only when they changed.
	etagFile = ".construct-etag"
	// versionFile records the version installed, below which no tarball installs.
	versionFile = ".construct-version"
)

// An app is where 1Password comes from, the key file its signature is checked against, and the
// directory it is installed in.
type app struct {
	url, keyFile, dir string
}

// stable is the machine's: the stable channel's newest tarball, its detached signature at
// url+".sig"; the key the verified root carries; and /opt, which is /var/opt.
var stable = app{
	url:     "https://downloads.1password.com/linux/tar/stable/x86_64/1password-latest.tar.gz",
	keyFile: "/usr/share/construct/1password.asc",
	dir:     "/opt/1Password",
}

// Installed says whether 1Password is installed.
func Installed() bool {
	_, err := os.Stat(filepath.Join(stable.dir, "1password"))
	return err == nil
}

// Install downloads the tarball and its signature, checks them, extracts it beside the
// installed tree refusing anything that would leave it, and swaps it in whole: a 1Password
// running from the old tree keeps its open files. It answers the version installed, or "" when
// the tree installed is the tarball the server has (its ETag).
func Install(ctx context.Context) (string, error) {
	return stable.install(ctx)
}

func (a app) install(ctx context.Context) (string, error) {
	// No other install runs meanwhile, by a lock on dir.lock beside the trees an install writes:
	// two installs at once - two clicks on the launcher during the first, the timer's - would
	// extract into the same dir.new and rename over each other. The second then finds the first's
	// ETag installed.
	unlock, err := fsx.Lock(ctx, a.dir+".lock")
	if err != nil {
		return "", err
	}
	defer unlock()
	keys, err := keyring(a.keyFile)
	if err != nil {
		return "", err
	}
	etag, err := headETag(ctx, a.url)
	if err != nil {
		return "", err
	}
	if was, _ := os.ReadFile(filepath.Join(a.dir, etagFile)); etag != "" && string(was) == etag {
		return "", nil
	}
	tmp, err := os.MkdirTemp("/var/tmp", "construct-1password-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	tarball, sig := filepath.Join(tmp, "1password.tar.gz"), filepath.Join(tmp, "1password.tar.gz.sig")
	if err := download(ctx, a.url, tarball); err != nil {
		return "", err
	}
	if err := download(ctx, a.url+".sig", sig); err != nil {
		return "", err
	}
	if err := checkDetached(keys, tarball, sig); err != nil {
		return "", err
	}
	return a.put(tarball, etag)
}

// put installs tarball, which 1Password signed, as the tree served with etag: extracted beside the
// installed tree, and swapped in whole, unless it is older than that tree. The signature says the
// tarball is 1Password's, not that it is their newest: an old one a cache or a mirror serves
// again would bring back what the newer one fixed.
func (a app) put(tarball, etag string) (string, error) {
	staged := a.dir + ".new"
	if err := os.RemoveAll(staged); err != nil {
		return "", err
	}
	version, err := extractTop(tarball, staged)
	if err != nil {
		return "", err
	}
	if installed, err := os.ReadFile(filepath.Join(a.dir, versionFile)); err == nil && older(version, string(installed)) {
		_ = os.RemoveAll(staged)
		return "", fmt.Errorf("1Password %s is older than the %s installed", version, installed)
	}
	if err := permissions(staged); err != nil {
		return "", err
	}
	for file, record := range map[string]string{etagFile: etag, versionFile: version} {
		if err := os.WriteFile(filepath.Join(staged, file), []byte(record), 0o644); err != nil {
			return "", err
		}
	}
	old := a.dir + ".old"
	_ = os.RemoveAll(old)
	if err := os.Rename(a.dir, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(staged, a.dir); err != nil {
		// The installed app back where it was: a failed update is no update, not no 1Password.
		_ = os.Rename(old, a.dir)
		return "", err
	}
	_ = os.RemoveAll(old)
	return version, nil
}

// older is whether version v is below installed, compared number by number until one differs
// (8.12.9 is below 8.12.10). Where v has no number to compare, it is older: what cannot be
// ordered does not replace the installed tree. Where installed has none, nothing holds v back.
func older(v, installed string) bool {
	a, b := strings.Split(v, "."), strings.Split(installed, ".")
	for i := range max(len(a), len(b)) {
		x, y := 0, 0
		var errX, errY error
		if i < len(a) {
			x, errX = strconv.Atoi(a[i])
		}
		if i < len(b) {
			y, errY = strconv.Atoi(b[i])
		}
		if errY != nil {
			return false
		}
		if errX != nil {
			return true
		}
		if x != y {
			return x < y //nomutant:conditionals-boundary x and y differ here, so x <= y is x < y
		}
	}
	return false
}

// keyring is 1Password's code-signing key, refused unless it is the one pinned.
func keyring(path string) (openpgp.EntityList, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	keys, err := openpgp.ReadArmoredKeyRing(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(keys) != 1 || hex.EncodeToString(keys[0].PrimaryKey.Fingerprint) != fingerprint {
		return nil, fmt.Errorf("%s is not 1Password's code-signing key %s", path, fingerprint)
	}
	return keys, nil
}

// checkDetached checks file against its detached signature sig, made by a key in keys.
func checkDetached(keys openpgp.KeyRing, file, sig string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	s, err := os.ReadFile(sig)
	if err != nil {
		return err
	}
	check := openpgp.CheckDetachedSignature
	if bytes.HasPrefix(bytes.TrimSpace(s), []byte("-----BEGIN PGP SIGNATURE")) {
		check = openpgp.CheckArmoredDetachedSignature
	}
	if _, err := check(keys, f, bytes.NewReader(s), nil); err != nil {
		return fmt.Errorf("%s is not signed by 1Password: %w", filepath.Base(file), err)
	}
	return nil
}

func headETag(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", url, resp.Status)
	}
	return resp.Header.Get("ETag"), nil
}

func download(ctx context.Context, url, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// extractTop extracts the gzipped tarball's one top directory into dest, and answers the version
// its name carries (1password-8.12.38.x64: 8.12.38). Nothing is written outside dest: every
// write goes through an os.Root, which refuses a name or a chain of links that resolves outside
// it, and a link may only descend from where it is made, wherever earlier links put that.
func extractTop(tarball, dest string) (string, error) {
	f, err := os.Open(tarball)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return "", err
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	top := ""
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		first, rest, _ := strings.Cut(strings.TrimPrefix(filepath.ToSlash(h.Name), "./"), "/")
		if top == "" {
			top = first
		}
		if first != top {
			return "", fmt.Errorf("%s: a second top directory, %s", filepath.Base(tarball), first)
		}
		rest = strings.TrimSuffix(rest, "/")
		if rest == "" {
			continue
		}
		name := filepath.FromSlash(rest)
		if !filepath.IsLocal(name) {
			return "", fmt.Errorf("%s leaves the tree", h.Name)
		}
		if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return "", err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return "", err
			}
		case tar.TypeReg:
			// Neither setuid nor setgid from the archive: permissions sets the one bit
			// that is wanted.
			out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o755)
			if err != nil {
				return "", err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return "", err
			}
			if err := out.Close(); err != nil {
				return "", err
			}
		case tar.TypeSymlink:
			// Judged from its name, a target with .. can stay inside and still leave it: made
			// through l -> ., l/l/x -> ../y is in the top, where ../y is outside. One that only
			// descends stays inside wherever it is made, and so does any chain of them.
			if filepath.IsAbs(h.Linkname) || slices.Contains(strings.Split(filepath.ToSlash(h.Linkname), "/"), "..") {
				return "", fmt.Errorf("%s links out of the tree, to %s", h.Name, h.Linkname)
			}
			if err := root.Symlink(h.Linkname, name); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("%s: a %c entry", h.Name, h.Typeflag)
		}
	}
	version := strings.TrimSuffix(strings.TrimPrefix(top, "1password-"), ".x64")
	if top == "" || version == top {
		return "", fmt.Errorf("%s: no 1password-<version> directory", filepath.Base(tarball))
	}
	if _, err := root.Stat("1password"); err != nil {
		return "", fmt.Errorf("%s: no 1password in it: %w", filepath.Base(tarball), err)
	}
	return version, nil
}

// helpers are the programs of the tree that are setgid, each to its group: the browser helper and
// the MCP server, to groups of their own (usr/lib/sysusers.d/construct-1password.conf), which only
// guards them against their environment being tampered with, as 1Password says.
var helpers = map[string]string{"1Password-BrowserSupport": "onepassword", "1password-mcp": "onepassword-mcp"}

// permissions does what 1Password's after-install.sh does to the tree, but for
// chrome-sandbox's setuid bit: the kernel gives unprivileged user namespaces, which Electron's
// sandbox uses instead, as VS Code's does (recipes/code).
func permissions(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	for file, group := range helpers {
		path := filepath.Join(dir, file)
		// The helper itself, opened without following a link and changed by its descriptor:
		// never what a link the tarball made in its place names.
		fd, err := syscall.Openat(int(d.Fd()), file, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if errors.Is(err, syscall.ENOENT) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		f := os.NewFile(uintptr(fd), path)
		defer f.Close()
		if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a file", path)
		}
		g, err := user.LookupGroup(group)
		if err != nil {
			return err
		}
		gid, err := strconv.Atoi(g.Gid)
		if err != nil {
			return err
		}
		if err := f.Chown(0, gid); err != nil {
			return err
		}
		if err := f.Chmod(0o755 | os.ModeSetgid); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "1password-mcp")); err == nil {
		_ = os.Symlink("1password-mcp", filepath.Join(dir, "onepassword-mcp"))
	}
	return nil
}

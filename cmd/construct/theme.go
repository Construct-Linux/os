package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Construct-Linux/os/internal/fsx"
)

// themeStamp records, in each directory theme writes, each file it wrote and its digest: how it
// tells its own copy, which it may refresh, from a theme the user put there. While it replaces
// files the stamp holds a line for a file's old digest and one for its new one.
const themeStamp = ".construct-theme"

// ghosttySeed is the Ghostty configuration a user starts with. The Construct themes are the
// image's (/usr/share/ghostty/themes), and their background is the GTK view's, Orchis's
// headerbar, so the window is one surface; on that surface the default raised toolbar's shadow
// does not show, and raised-border gives the tab bar an edge. Balanced padding centres the grid
// in what the cells leave over. The font is Ghostty's own JetBrains Mono at 11 pt - at its 12
// the X9's 200% drew text near a quarter larger than a MacBook's terminal - and without
// ligatures, which turned != >= -> in shell output into symbols. Ghostty says it is xterm-ghostty,
// which a server's terminfo seldom has: ncurses programs there refuse to start ("missing or
// unsuitable terminal"). Its shell integration's ssh wrapper copies the entry over once with tic
// (ssh-terminfo, remembered per host by ghostty +ssh-cache) and, where that fails, connects as
// xterm-256color with COLORTERM kept (ssh-env). Locally the root carries the entry, so sudo needs
// nothing.
const ghosttySeed = `# Written once by construct theme; it is yours to change.
theme = light:Construct Light,dark:Construct Dark
font-family = JetBrains Mono
font-size = 11
font-feature = -calt
font-feature = -liga
font-feature = -dlig
window-padding-x = 12
window-padding-y = 8
window-padding-balance = true
gtk-toolbar-style = raised-border
shell-integration-features = ssh-env,ssh-terminfo
`

// themeCmd copies the image's GTK themes where apps take them from: Orchis's light GTK 4 theme
// (which carries the dark styles) into ~/.config/gtk-4.0, the only place libadwaita apps read,
// and each Orchis variant's GTK 3 theme into ~/.themes/<name>/gtk-3.0, where GTK 3 finds a theme
// even inside a Flatpak, whose own /usr has none of the image's and whose XDG_DATA_HOME is the
// app's. Copies, not links: a Flatpak sees both directories (the image's read-only override) but
// not the host's /usr, where links would point. Run at every login, it brings an updated image's
// themes along, and leaves a directory alone once the user has put their own gtk.css there. It
// also seeds Ghostty's configuration (seedGhostty).
func themeCmd(args []string, stdout io.Writer) error {
	fl := flag.NewFlagSet("theme", flag.ContinueOnError)
	themes := fl.String("themes", "/usr/share/themes", "where the image's themes are")
	home := fl.String("home", "", "the user's home directory (default: $HOME)")
	config := fl.String("config", "", "the user's configuration directory (default: $XDG_CONFIG_HOME)")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		*home = dir
	}
	if *config == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		*config = dir
	}
	copies := [][2]string{{filepath.Join(*themes, "Orchis-Construct-Light/gtk-4.0"), filepath.Join(*config, "gtk-4.0")}}
	for _, name := range []string{"Orchis-Construct-Dark", "Orchis-Construct-Light"} {
		copies = append(copies, [2]string{filepath.Join(*themes, name, "gtk-3.0"), filepath.Join(*home, ".themes", name, "gtk-3.0")})
	}
	for _, c := range copies {
		synced, err := syncTheme(c[0], c[1])
		if err != nil {
			return err
		}
		if !synced {
			fmt.Fprintf(stdout, "%s holds the user's own theme: left as it is\n", c[1])
		}
	}
	return seedGhostty(*config)
}

// seedGhostty writes ghosttySeed to <config>/ghostty/config.ghostty when Ghostty has no
// configuration there, neither config.ghostty nor the legacy config it also reads. Ghostty reads
// no system-wide file, so this is the only way the desktop's terminal theme reaches it; and it is
// written once, never refreshed: from then on the file is the user's. It runs before the session,
// ahead of Ghostty's first start, which would otherwise write a template there that sets nothing.
func seedGhostty(config string) error {
	dir := filepath.Join(config, "ghostty")
	for _, name := range []string{"config", "config.ghostty"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// O_EXCL: a Ghostty started meanwhile wrote its own file, which is then the one to keep.
	f, err := os.OpenFile(filepath.Join(dir, "config.ghostty"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString(ghosttySeed)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// A half-written seed would count as the user's file at the next login.
		_ = os.Remove(f.Name())
	}
	return err
}

// syncTheme makes dst a copy of src, unless dst's gtk.css is not one theme wrote (absent counts as
// its own: there is nothing to keep). It reports whether it copied. It writes only the files that
// differ, and none at a login after which nothing changed.
func syncTheme(src, dst string) (bool, error) {
	stampPath := filepath.Join(dst, themeStamp)
	stamp, err := readThemeStamp(stampPath)
	if err != nil {
		return false, err
	}
	own, err := ownedByStamp(filepath.Join(dst, "gtk.css"), stamp["gtk.css"])
	if err != nil || !own {
		return false, err
	}

	type file struct {
		rel  string
		body []byte
	}
	var changed []file
	written := map[string][]string{}
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		rel = filepath.ToSlash(rel)
		sum := digest(body)
		written[rel] = []string{sum}
		if got, err := fileSum(filepath.Join(dst, filepath.FromSlash(rel))); err != nil || got != sum {
			changed = append(changed, file{rel, body})
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if len(changed) > 0 {
		// A login cut off while the files are replaced leaves each with a digest this stamp knows,
		// so the next login takes them for its own and finishes.
		both := maps.Clone(written)
		for rel, sums := range stamp {
			both[rel] = append(slices.Clone(both[rel]), sums...)
		}
		if err := writeThemeStamp(stampPath, both); err != nil {
			return false, err
		}
	}
	// fsx syncs each file and its directory: one after another, a home's first copy of the theme's
	// 214 files took 0.64 s of the login on an NVMe disk, side by side 0.12 s, the file system's
	// journal committing their syncs together.
	errs := make([]error, len(changed))
	var wg sync.WaitGroup
	limit := make(chan struct{}, 16)
	for i, f := range changed {
		limit <- struct{}{}
		wg.Go(func() {
			defer func() { <-limit }()
			target := filepath.Join(dst, filepath.FromSlash(f.rel))
			// A link or directory the user left there is theirs to keep, which rename would
			// replace or refuse.
			if info, err := os.Lstat(target); err == nil && !info.Mode().IsRegular() {
				errs[i] = fmt.Errorf("%s is not a regular file", target)
				return
			}
			errs[i] = fsx.WriteFile(target, f.body, 0o644)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return false, err
	}
	// What an earlier image's theme had and this one has not.
	for rel, sums := range stamp {
		if _, ok := written[rel]; ok {
			continue
		}
		path := filepath.Join(dst, filepath.FromSlash(rel))
		if own, _ := ownedByStamp(path, sums); own {
			_ = os.Remove(path)
		}
	}
	if maps.EqualFunc(stamp, written, slices.Equal) {
		return true, nil
	}
	return true, writeThemeStamp(stampPath, written)
}

// ownedByStamp is true when path is absent, or a regular file whose digest is one of sums.
func ownedByStamp(path string, sums []string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || len(sums) == 0 {
		return false, nil
	}
	got, err := fileSum(path)
	return slices.Contains(sums, got), err
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// readThemeStamp reads "<digest> <path>" lines into each path's digests; a missing stamp is an
// empty one.
func readThemeStamp(path string) (map[string][]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string][]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stamp := map[string][]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		sum, rel, ok := strings.Cut(sc.Text(), " ")
		if ok {
			stamp[rel] = append(stamp[rel], sum)
		}
	}
	return stamp, sc.Err()
}

func writeThemeStamp(path string, stamp map[string][]string) error {
	var b strings.Builder
	for _, rel := range slices.Sorted(maps.Keys(stamp)) {
		for _, sum := range stamp[rel] {
			fmt.Fprintf(&b, "%s %s\n", sum, rel)
		}
	}
	return fsx.WriteFile(path, []byte(b.String()), 0o644)
}

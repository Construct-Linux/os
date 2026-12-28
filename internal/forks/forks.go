// Package forks reads what a recipe pins of a Construct-Linux fork: the repository,
// branch and commit its git-checkout names. The theme, the icons, the cursor and the extensions a recipe builds this way are upstream plus the
// fixes triaged against this stack, and a pin is how the image follows them.
package forks

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/Construct-Linux/os/internal/melange"
)

// Pin is one recipe's git-checkout of a Construct-Linux repository.
type Pin struct {
	Recipe string // the recipe's path, as given
	Name   string // the repository under Construct-Linux
	Branch string
	Commit string // expected-commit, the fork's head the recipe builds
}

// full is a full commit hash: a pin follows the commit a git-checkout expects, never a ref.
var full = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Read is every fork the recipes in dir build from, in the recipes' order.
func Read(dir string) ([]Pin, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var pins []Pin
	for _, p := range paths {
		found, err := read(p)
		if err != nil {
			return nil, err
		}
		pins = append(pins, found...)
	}
	return pins, nil
}

// read is the pins of the recipe at path: each git-checkout of a branch of a Construct-Linux
// repository at the full commit it expects, as melange reads the recipe.
func read(path string) ([]Pin, error) {
	r, err := melange.Read(path)
	if err != nil {
		return nil, err
	}
	var pins []Pin
	for _, c := range r.Checkouts {
		name, ok := strings.CutPrefix(strings.TrimSuffix(c.Repository, ".git"), "https://github.com/Construct-Linux/")
		if !ok || strings.Contains(name, "/") || c.Branch == "" || !full.MatchString(c.Commit) {
			continue
		}
		pins = append(pins, Pin{Recipe: path, Name: name, Branch: c.Branch, Commit: c.Commit})
	}
	return pins, nil
}

// Find is the fork the recipe name names (recipes/<name>.yaml), or the one whose repository is
// called name.
func Find(dir, name string) (Pin, error) {
	name = strings.TrimSuffix(name, ".yaml")
	pins, err := Read(dir)
	if err != nil {
		return Pin{}, err
	}
	for _, p := range pins {
		if strings.TrimSuffix(filepath.Base(p.Recipe), ".yaml") == name || p.Name == name {
			return p, nil
		}
	}
	return Pin{}, fmt.Errorf("no recipe in %s builds from Construct-Linux/%s", dir, name)
}

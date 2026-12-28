// Package melange reads the recipes in recipes/, melange's YAML, for what the build, the locks,
// the forks and Renovate's bumps need of them: the package a recipe makes and at which version
// and epoch, its subpackages, what its build and its package need, what it fetches and clones
// and what its patch steps apply. It is the one reader of them, line by line - no YAML library -
// in the layout melange's own recipes use, two spaces a level; a name or a source it cannot make
// is refused, not guessed.
package melange

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Recipe is what the build needs to know of a recipe.
type Recipe struct {
	// File is the recipe's name, as task build takes it: recipes/<File>.yaml. Name is its
	// package's, which may differ; Version and Epoch are what every package of it is built at.
	File, Name, Version string
	Epoch               int
	// Needs are the packages its build and its package need, constraints dropped: some are
	// other recipes'.
	Needs []string
	// Makes are its package and each subpackage it declares, named as melange names them: from
	// the package's name or a var, and once for each item of a range of the recipe's data.
	Makes []string
	// Checkouts are its git-checkouts, in the recipe's order.
	Checkouts []Checkout
	// Fetches are its fetches, in the recipe's order.
	Fetches []Fetch
	// Patches are what its patch steps apply, in order, named as the steps name them: from the
	// directory melange builds in, the recipes'.
	Patches []string
}

// Checkout is a git-checkout, its ${{...}} substituted: the repository, the branch or the tag it
// clones, and the commit it expects.
type Checkout struct{ Repository, Branch, Tag, Commit string }

// Fetch is a fetch, its ${{...}} substituted: what it downloads and the SHA-256 it expects, "" for
// one that expects another digest.
type Fetch struct{ URI, SHA256 string }

// PkgVer is the version every package of the recipe is built at, as apk and the apk's .PKGINFO
// say it: version-r<epoch>.
func (r Recipe) PkgVer() string { return fmt.Sprintf("%s-r%d", r.Version, r.Epoch) }

// APK is the file a recipe's own package is: name-version-r<epoch>.apk.
func (r Recipe) APK() string { return r.Name + "-" + r.PkgVer() + ".apk" }

var (
	substitution = regexp.MustCompile(`\$\{\{([a-z]+)\.([A-Za-z0-9_-]+)\}\}`)
	// blockScalar ends a line whose value is a block scalar (runs: |, description: >-): the lines
	// indented under it are its text, never the recipe's structure.
	blockScalar = regexp.MustCompile(`^[|>][-+0-9]*$`)
)

// Read reads the recipe at path.
func Read(path string) (Recipe, error) {
	f, err := os.Open(path)
	if err != nil {
		return Recipe{}, err
	}
	defer f.Close()
	r := Recipe{File: strings.TrimSuffix(filepath.Base(path), ".yaml")}
	vals := map[string]string{} // what ${{group.key}} stands for, by "group.key"
	var transforms, checkouts, fetches, patches, subs []map[string]string
	data := map[string][]string{} // the keys of each of the recipe's data ranges, by its name
	var top, list, dataRange string
	var cur map[string]string // the git-checkout, fetch, patch step or var-transform being read
	// The lists of what the recipe needs, by the top-level key they are under: its package's
	// runtime dependencies and its build's environment.
	needs := map[string]string{"package": "runtime:", "environment": "packages:"}
	// The steps whose inputs the reader takes, by the pipeline they use.
	steps := map[string]*[]map[string]string{"git-checkout": &checkouts, "fetch": &fetches, "patch": &patches}
	// block is the column of the key whose block scalar's text is being passed over; 0, where no
	// key under the top level is, when none.
	curIndent, block := 0, 0
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := s.Text()
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if block > 0 && (trimmed == "" || indent > block) {
			continue
		}
		block = 0
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if indent == 0 {
			top, list, cur = strings.TrimSuffix(trimmed, ":"), "", nil
			continue
		}
		item := strings.HasPrefix(trimmed, "- ")
		key, raw, isKey := strings.Cut(strings.TrimPrefix(trimmed, "- "), ":")
		key, value := strings.Trim(key, `"'`), scalar(raw)
		// An item's key is past its dash, at the column of the other keys of its mapping.
		col := indent
		if item {
			col += 2
		}
		if isKey && blockScalar.MatchString(value) {
			block = col
		}
		if cur != nil && indent < curIndent {
			cur = nil
		}
		if top == "subpackages" && indent == 2 && item {
			subs = append(subs, map[string]string{})
		}
		switch {
		case top == "package" && indent == 2 && isKey && key == "name" && r.Name == "":
			r.Name = value
		case top == "package" && indent == 2 && isKey && key == "version" && r.Version == "":
			r.Version = value
		case top == "package" && indent == 2 && isKey && key == "epoch":
			if r.Epoch, err = strconv.Atoi(value); err != nil {
				return Recipe{}, fmt.Errorf("%s: epoch %q", path, value)
			}
		case indent == 4 && trimmed == needs[top]: //nomutant:invert-logical melange's schema has a package's runtime: and an environment's packages: at indent 4 alone
			list = top
		case list != "" && indent == 6 && item:
			// A constraint (name=version, name>=version) names the same package.
			name := scalar(strings.TrimPrefix(trimmed, "- "))
			if i := strings.IndexAny(name, "=<>~"); i >= 0 {
				name = name[:i]
			}
			r.Needs = append(r.Needs, name)
		case list != "" && indent <= 4:
			list = ""
		case top == "vars" && indent == 2 && isKey:
			vals["vars."+key] = value
		case top == "var-transforms" && item:
			cur, curIndent = map[string]string{key: value}, col
			transforms = append(transforms, cur)
		case top == "data" && indent == 2 && item && isKey && key == "name":
			dataRange = value
		case top == "data" && indent == 6 && isKey && dataRange != "":
			data[dataRange] = append(data[dataRange], key)
		case top == "subpackages" && len(subs) > 0 && ((indent == 2 && item) || indent == 4) && isKey && (key == "name" || key == "range"):
			subs[len(subs)-1][key] = value
		case key == "uses" && steps[value] != nil:
			cur, curIndent = map[string]string{}, col
			*steps[value] = append(*steps[value], cur)
		case cur != nil && isKey && key != "with":
			cur[key] = value
		}
	}
	if err := s.Err(); err != nil {
		return Recipe{}, err
	}
	if r.Name == "" || r.Version == "" {
		return Recipe{}, fmt.Errorf("%s: no package name or version", path)
	}
	vals["package.name"], vals["package.version"] = r.Name, r.Version
	subst := func(v string) string {
		return substitution.ReplaceAllStringFunc(v, func(m string) string {
			g := substitution.FindStringSubmatch(m)
			if val, ok := vals[g[1]+"."+g[2]]; ok {
				return val
			}
			return m
		})
	}
	// Each transform may read the ones before it, as melange applies them in order.
	for _, t := range transforms {
		re, err := regexp.Compile(t["match"])
		if err != nil {
			return Recipe{}, fmt.Errorf("%s: var-transform %s: %w", path, t["to"], err)
		}
		vals["vars."+t["to"]] = re.ReplaceAllString(subst(t["from"]), t["replace"])
	}
	for i, need := range r.Needs {
		if r.Needs[i] = subst(need); r.Needs[i] == "" || strings.Contains(r.Needs[i], "${{") {
			return Recipe{}, fmt.Errorf("%s: need %q is not a name this reader makes", path, need)
		}
	}
	r.Makes = []string{r.Name}
	for _, sub := range subs {
		names := []string{sub["name"]}
		if rng := sub["range"]; rng != "" {
			names = nil
			for _, k := range data[rng] {
				names = append(names, strings.ReplaceAll(sub["name"], "${{range.key}}", k))
			}
			if len(names) == 0 {
				return Recipe{}, fmt.Errorf("%s: subpackage %s ranges over %s, which the recipe's data does not hold", path, sub["name"], rng)
			}
		}
		for _, name := range names {
			// A name made otherwise is refused, not guessed: what a recipe makes orders the builds.
			if name = subst(name); name == "" || strings.Contains(name, "${{") {
				return Recipe{}, fmt.Errorf("%s: subpackage %q is not a name this reader makes", path, sub["name"])
			}
			r.Makes = append(r.Makes, name)
		}
	}
	for _, c := range checkouts {
		co := Checkout{Repository: subst(c["repository"]), Branch: subst(c["branch"]), Tag: subst(c["tag"]), Commit: c["expected-commit"]}
		for _, v := range []string{co.Repository, co.Branch, co.Tag} {
			if strings.Contains(v, "${{") {
				return Recipe{}, fmt.Errorf("%s: git-checkout: %s is not one this reader substitutes", path, v)
			}
		}
		if co.Repository == "" || (co.Branch == "") == (co.Tag == "") {
			return Recipe{}, fmt.Errorf("%s: git-checkout: a repository and one of branch or tag", path)
		}
		r.Checkouts = append(r.Checkouts, co)
	}
	for _, f := range fetches {
		uri := subst(f["uri"])
		if uri == "" || strings.Contains(uri, "${{") {
			return Recipe{}, fmt.Errorf("%s: fetch: %q is not one this reader substitutes", path, f["uri"])
		}
		r.Fetches = append(r.Fetches, Fetch{URI: uri, SHA256: f["expected-sha256"]})
	}
	for _, p := range patches {
		for _, name := range strings.Fields(subst(p["patches"])) {
			if strings.Contains(name, "${{") {
				return Recipe{}, fmt.Errorf("%s: patch %s is not one this reader substitutes", path, name)
			}
			r.Patches = append(r.Patches, name)
		}
	}
	return r, nil
}

// scalar is a YAML scalar's value: a quoted one without its quotes, a plain one without the
// comment after it.
func scalar(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) > 0 && (v[0] == '"' || v[0] == '\'') {
		if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
			return v[1 : 1+end]
		}
	}
	v, _, _ = strings.Cut(v, " #")
	return strings.TrimSpace(v)
}

// ReadDir reads every recipe in dir, in the order of their files' names.
func ReadDir(dir string) ([]Recipe, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	var recipes []Recipe
	for _, p := range paths {
		r, err := Read(p)
		if err != nil {
			return nil, err
		}
		recipes = append(recipes, r)
	}
	return recipes, nil
}

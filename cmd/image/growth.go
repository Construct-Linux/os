package main

import (
	"bufio"
	"bytes"
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The growth check: an area of the repository has no more lines at HEAD than at the base
// (baseCommit) unless a commit between them says why, in a trailer of its message,
//
//	Grows: <area> <code|tests> <lines> <why>
//
// so that a line earns its place by a reason, as AGENTS.md's rules do. Trailers of several
// commits add up. A line is one that is neither blank nor only a comment, and an area's code and
// its tests are counted apart. What is not committed is not counted: the trailer is in a commit.

// A measure is what the check counts and a trailer declares: an area's code or its tests.
type measure struct{ area, kind string }

// checkGrowth writes how many lines each measure gained or lost since the base, and fails naming
// those that grew past what their trailers declare.
func checkGrowth(dir string, w io.Writer) error {
	base, err := baseCommit(dir)
	if err != nil {
		return err
	}
	grew, err := growthSince(dir, base)
	if err != nil {
		return err
	}
	declared, err := declaredGrowth(dir, base)
	if err != nil {
		return err
	}
	var measures []measure
	for m, n := range grew {
		if n != 0 {
			measures = append(measures, m)
		}
	}
	slices.SortFunc(measures, func(a, b measure) int {
		return strings.Compare(a.area+" "+a.kind, b.area+" "+b.kind)
	})
	fmt.Fprintf(w, "growth since %.12s:\n", base)
	var over []string
	for _, m := range measures {
		fmt.Fprintf(w, "  %-24s %-5s %+6d  declared %d\n", m.area, m.kind, grew[m], declared[m])
		if grew[m] > declared[m] {
			over = append(over, fmt.Sprintf("%s %s grew by %d lines, %d declared", m.area, m.kind, grew[m], declared[m]))
		}
	}
	if over != nil {
		return fmt.Errorf("%s; a commit says why in a trailer, Grows: <area> <code|tests> <lines> <why>", strings.Join(over, "; "))
	}
	return nil
}

// growthSince is how many lines each measure gained from base to HEAD, less what it lost.
func growthSince(dir, base string) (map[measure]int, error) {
	names, err := gitOutput(dir, "diff", "--no-renames", "-z", "--name-only", base, "HEAD")
	if err != nil {
		return nil, err
	}
	var paths, specs []string
	for _, p := range strings.Split(names, "\x00") {
		if areaOf(p) != "" {
			paths = append(paths, p)
			specs = append(specs, base+":"+p, "HEAD:"+p)
		}
	}
	contents, err := blobs(dir, specs)
	if err != nil {
		return nil, err
	}
	grew := map[measure]int{}
	for i, p := range paths {
		grew[measure{areaOf(p), kindOf(p)}] += lines(p, contents[2*i+1]) - lines(p, contents[2*i])
	}
	return grew, nil
}

// declaredGrowth sums the Grows: trailers of the commits from base to HEAD.
func declaredGrowth(dir, base string) (map[measure]int, error) {
	// A person's log.showSignature would put gpg's word among the trailers.
	out, err := gitOutput(dir, "log", "--no-show-signature", "-z", "--format=%h%n%(trailers:key=Grows,valueonly,unfold)", base+"..HEAD")
	if err != nil {
		return nil, err
	}
	declared := map[measure]int{}
	for _, commit := range strings.Split(out, "\x00") {
		hash, values, _ := strings.Cut(commit, "\n")
		for _, v := range strings.Split(values, "\n") {
			if strings.TrimSpace(v) == "" {
				continue
			}
			f := strings.Fields(v)
			n := 0
			if len(f) >= 4 {
				n, _ = strconv.Atoi(f[2])
			}
			if n <= 0 || (f[1] != "code" && f[1] != "tests") {
				return nil, fmt.Errorf("commit %s: Grows: %s: want <area> <code|tests> <lines> <why>", hash, v)
			}
			declared[measure{strings.TrimSuffix(f[0], "/"), f[1]}] += n
		}
	}
	return declared, nil
}

// areaOf is the area a path's lines count in, or "" for a path no area holds: each command and
// each internal package alone, and the Taskfile, the recipes, the image's files and .github each
// as one. A lock is in none: task lock writes it, a pin for each package the configuration's lines
// name, and those lines are counted.
func areaOf(path string) string {
	if filepath.Base(path) == "apko.lock.yaml" {
		return ""
	}
	if parts := strings.SplitN(path, "/", 3); len(parts) == 3 && (parts[0] == "cmd" || parts[0] == "internal") {
		return parts[0] + "/" + parts[1]
	}
	if path == "Taskfile.yml" {
		return path
	}
	for _, dir := range []string{"recipes", "image", ".github"} {
		if strings.HasPrefix(path, dir+"/") {
			return dir
		}
	}
	return ""
}

func kindOf(path string) string {
	if strings.HasSuffix(path, "_test.go") || slices.Contains(strings.Split(path, "/"), "testdata") {
		return "tests"
	}
	return "code"
}

// lines counts the lines of content that are neither blank nor only a comment: Go's by Go's own
// scanner, so that a // in a string is code and a /* */ comment is not; any other file's by #,
// the comment of YAML, shell and systemd's files. A binary file, one with a NUL as git judges
// it, has none.
func lines(path string, content []byte) int {
	if bytes.Contains(content, []byte{0}) {
		return 0
	}
	if !strings.HasSuffix(path, ".go") {
		n := 0
		for _, l := range strings.Split(string(content), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				n++
			}
		}
		return n
	}
	fset := token.NewFileSet()
	file := fset.AddFile(path, fset.Base(), len(content))
	var s scanner.Scanner
	s.Init(file, content, nil, 0)
	code := map[int]bool{}
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return len(code)
		}
		if tok == token.SEMICOLON {
			continue // the scanner puts one at a line's end, after the line's code
		}
		// A raw string's lines are all code.
		line := file.Line(pos)
		code[line] = true
		for range strings.Count(lit, "\n") {
			line++
			code[line] = true
		}
	}
}

// blobs reads each rev:path of specs in one git cat-file, nil for one the revision lacks.
func blobs(dir string, specs []string) ([][]byte, error) {
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(strings.Join(specs, "\n")+"\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	r := bufio.NewReader(bytes.NewReader(out))
	contents := make([][]byte, len(specs))
	for i, spec := range specs {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("git cat-file: no answer for %s", spec)
		}
		if strings.HasSuffix(header, " missing\n") {
			continue
		}
		var oid, kind string
		var size int
		if _, err := fmt.Sscan(header, &oid, &kind, &size); err != nil {
			return nil, fmt.Errorf("git cat-file: %s: %q: %w", spec, header, err)
		}
		// The content, and the newline cat-file ends it with.
		contents[i] = make([]byte, size+1)
		if _, err := io.ReadFull(r, contents[i]); err != nil {
			return nil, fmt.Errorf("git cat-file: %s: %w", spec, err)
		}
		contents[i] = contents[i][:size]
	}
	return contents, nil
}

package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
)

// task mutate tests a change's tests: every function the change makes or changes since the base
// (baseCommit, against the working tree, so what is not committed yet too) is mutated by gremlins,
// which build/gremlins/go.mod pins, and the run fails unless the tests kill every mutant. One that
// lives is a behaviour no test holds; one that times out has no verdict. It is the gate of a merge
// or a delete commit, whose tests must hold what the copies held, and it is minutes long, so task
// check does not run it.
//
// gremlins' own --diff mutates the lines a diff adds, and a delete adds none: the change is taken
// by function instead, which gremlins names its mutants by (path:function:TYPE#n). Its dry run
// lists the functions' mutants and times their packages' tests, and --mutant runs those alone.

// mutant is one of gremlins' report's mutants.
type mutant struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Reason   string `json:"reason"`
	Original string `json:"original"`
	Mutated  string `json:"mutated"`
	Line     int    `json:"line"`
}

// mutantArgs bounds the bytes of one run's --mutant: the kernel refuses an argument over 128 KiB.
const mutantArgs = 100_000

func mutate(args []string) error {
	start := time.Now()
	base, err := baseCommit(".")
	if err != nil {
		return err
	}
	gremlins, err := output(exec.Command("go", "-C", "build/gremlins", "tool", "-n", "gremlins"))
	if err != nil {
		return err
	}
	err = mutateSince(".", base, gremlins, filepath.Join(out, "mutate"), args, os.Stdout)
	fmt.Printf("mutate: %s\n", time.Since(start).Round(time.Second))
	return err
}

// mutateSince runs gremlins in dir over the mutants of the functions changed since base, of the
// packages pkgs names when it names any, its reports in reports, which it empties first.
func mutateSince(dir, base, gremlins, reports string, pkgs []string, w io.Writer) error {
	changed, err := changedFuncs(dir, base)
	if err != nil {
		return err
	}
	var targets []string
	for path := range changed {
		pkg := filepath.Dir(path)
		if len(pkgs) > 0 && !slices.ContainsFunc(pkgs, func(p string) bool { return filepath.Clean(p) == pkg }) {
			delete(changed, path)
		} else if !slices.Contains(targets, "./"+pkg) {
			targets = append(targets, "./"+pkg)
		}
	}
	if len(changed) == 0 {
		fmt.Fprintf(w, "mutate: no function changed since %.12s\n", base)
		return nil
	}
	for _, path := range slices.Sorted(maps.Keys(changed)) {
		fmt.Fprintf(w, "mutate: changed since %.12s: %s: %s\n", base, path, strings.Join(changed[path], ", "))
	}
	if err := os.RemoveAll(reports); err != nil {
		return err
	}
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return err
	}
	gremlinsRun := func(args ...string) *exec.Cmd {
		cmd := exec.Command(gremlins, append([]string{"unleash"}, args...)...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = dir, w, os.Stderr
		return cmd
	}
	listed := filepath.Join(reports, "listed.json")
	if err := gremlinsRun(append([]string{"--dry-run", "--test-selection=false", "-o", listed}, targets...)...).Run(); err != nil {
		return fmt.Errorf("gremlins' dry run: %w", err)
	}
	all, timeout, err := readMutants(listed)
	if err != nil {
		return err
	}
	var selected []string
	var batches [][]string
	size := 0
	for _, m := range all {
		path, rest, _ := strings.Cut(m.ID, ":")
		name, kind, _ := strings.Cut(rest, ":")
		if !strings.HasSuffix(path, ".go") || kind == "" {
			// Selected by another name, the change's mutants would be none, and the gate pass.
			return fmt.Errorf("gremlins named a mutant %q, not path:function:TYPE#n as mutate selects them by", m.ID)
		}
		if !slices.Contains(changed[path], name) {
			continue
		}
		if batches == nil || size+len(m.ID) >= mutantArgs { //nomutant:conditionals-boundary the kernel takes any argument under 128 KiB; nothing holds mutantArgs to the byte
			batches, size = append(batches, nil), 0
		}
		batches[len(batches)-1] = append(batches[len(batches)-1], m.ID)
		selected, size = append(selected, m.ID), size+len(m.ID)+1
	}
	var results []mutant
	for i, batch := range batches {
		report := filepath.Join(reports, fmt.Sprintf("report-%d.json", i))
		// The dry run's bound for the packages' tests, in place of the 5 minutes a mutant gets
		// without one (or with 0): a mutant that makes a loop endless takes all of it. gremlins
		// exits non-zero for a mutant that lived; its report says which.
		_ = gremlinsRun("--mutant="+strings.Join(batch, ","), "-o", report, fmt.Sprintf("--timeout-min=%gs", timeout)).Run()
		ran, _, err := readMutants(report)
		if err != nil {
			return fmt.Errorf("gremlins wrote no report: %w", err)
		}
		results = append(results, ran...)
	}
	return judgeMutants(w, selected, results)
}

// readMutants reads a gremlins report: its mutants, and the seconds it gave each mutant's tests.
func readMutants(file string) ([]mutant, float64, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, 0, err
	}
	var r struct {
		Timeout float64 `json:"timeout"`
		Files   []struct {
			Mutations []mutant `json:"mutations"`
		} `json:"files"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, 0, fmt.Errorf("%s: %w", file, err)
	}
	var ms []mutant
	for _, f := range r.Files {
		ms = append(ms, f.Mutations...)
	}
	return ms, r.Timeout, nil
}

// judgeMutants writes each mutant's verdict, and fails unless the tests killed every selected
// mutant that compiles. A //nomutant: directive at a mutant's line, with its reason, is a person's
// word that the mutant changes nothing a caller sees, and passes too.
func judgeMutants(w io.Writer, selected []string, results []mutant) error {
	verdict := map[string]bool{}
	counts := map[string]int{}
	var failed []string
	for _, m := range results {
		verdict[m.ID] = true
		status := m.Status
		if status == "SKIPPED" && m.Reason == "suppressed" {
			status = "SUPPRESSED"
		}
		counts[status]++
		line := fmt.Sprintf("%-13s %s, line %d", status, m.ID, m.Line)
		if status != "KILLED" && status != "NOT VIABLE" && status != "SUPPRESSED" {
			failed = append(failed, m.ID)
			if m.Mutated != "" {
				line += fmt.Sprintf(": %s -> %s", strings.TrimSpace(m.Original), strings.TrimSpace(m.Mutated))
			}
		}
		fmt.Fprintln(w, line)
	}
	for _, id := range selected {
		if !verdict[id] {
			counts["NO VERDICT"]++
			failed = append(failed, id)
			fmt.Fprintf(w, "%-13s %s\n", "NO VERDICT", id)
		}
	}
	var summary []string
	for status, n := range counts {
		summary = append(summary, fmt.Sprintf("%d %s", n, strings.ToLower(status)))
	}
	slices.Sort(summary)
	fmt.Fprintf(w, "%d mutants: %s\n", len(selected), strings.Join(summary, ", "))
	if failed != nil {
		return fmt.Errorf("%d of %d mutants not killed by the tests: %s", len(failed), len(selected), strings.Join(failed, ", "))
	}
	return nil
}

// changedFuncs names, by file, the declarations of the working tree's Go code, its tests aside,
// that are new since base or whose syntax is not base's: a change to a comment or the layout
// alone changes no function.
func changedFuncs(dir, base string) (map[string][]string, error) {
	tracked, err := gitOutput(dir, "diff", "--no-renames", "-z", "--name-only", base, "--")
	if err != nil {
		return nil, err
	}
	untracked, err := gitOutput(dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	var paths, specs []string
	for _, p := range strings.Split(tracked+"\x00"+untracked, "\x00") {
		if _, err := os.Stat(filepath.Join(dir, p)); err == nil && strings.HasSuffix(p, ".go") && kindOf(p) == "code" {
			paths, specs = append(paths, p), append(specs, base+":"+p)
		}
	}
	was, err := blobs(dir, specs)
	if err != nil {
		return nil, err
	}
	changed := map[string][]string{}
	for i, p := range paths {
		src, err := os.ReadFile(filepath.Join(dir, p))
		if err != nil {
			return nil, err
		}
		now, err := declSyntax(p, src)
		if err != nil {
			return nil, err
		}
		// A file the base lacks, or cannot parse, has no declaration to keep.
		before, _ := declSyntax(p, was[i])
		for name, syntax := range now {
			if before[name] != syntax {
				changed[p] = append(changed[p], name)
			}
		}
		slices.Sort(changed[p])
	}
	return changed, nil
}

// declSyntax is each top-level declaration of a Go file, by the name gremlins gives its mutants
// (a function's name, a method's receiver type and name, a var's, const's or type's first name),
// as its syntax tree.
func declSyntax(path string, src []byte) (map[string]string, error) {
	if src == nil {
		return nil, nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	decls := map[string]string{}
	add := func(name string, n ast.Node) {
		// The declaration's syntax without its positions (parsed without its comments): what it
		// says, not how it is laid out. init and _ can be declared more than once; a change to
		// either is the name's.
		var b strings.Builder
		ast.Fprint(&b, nil, n, func(field string, v reflect.Value) bool {
			return v.Type() != reflect.TypeFor[token.Pos]() && ast.NotNilFilter(field, v)
		})
		decls[name] += b.String()
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) == 1 {
				name = receiverType(d.Recv.List[0].Type) + "." + name
			}
			add(name, d)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.ValueSpec:
					add(s.Names[0].Name, s)
				case *ast.TypeSpec:
					add(s.Name.Name, s)
				}
			}
		}
	}
	return decls, nil
}

func receiverType(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return receiverType(e.X)
	case *ast.IndexExpr:
		return receiverType(e.X)
	case *ast.IndexListExpr:
		return receiverType(e.X)
	case *ast.ParenExpr:
		return receiverType(e.X)
	case *ast.Ident:
		return e.Name
	}
	return ""
}

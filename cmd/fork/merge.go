package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Construct-Linux/os/internal/forks"
)

// outcome is what merge came to for one fork, as propose reads it.
type outcome struct {
	Recipe string `json:"recipe"` // the recipe's name, as the commands take it
	Fork   string `json:"fork"`
	Branch string `json:"branch"`
	// Result is sync's (at-head, merged, conflicts), checkFailed for a merge check refused, or
	// syncFailed when sync stopped before its report. merged is a merge that check passed.
	Result string `json:"result"`
	Commit string `json:"commit,omitempty"` // the merge's, when it was clean
}

const (
	checkFailed = "merged, check failed"
	syncFailed  = "sync failed"
)

// outcomes is merge's file of them, in its -out directory.
const outcomes = "merge.json"

// mergeCmd (fork merge) syncs every fork whose checkout is in -forks with an upstream remote
// (fork clone makes them), checks each clean merge, and writes what each came to: merge.json,
// for propose, and summary.md for a person, with each fork's report. A conflict is left in
// progress in its checkout, for a person or the fork-merge skill; a fork that failed is said in
// the summary, and the others go on.
func mergeCmd(ctx context.Context, args []string, out io.Writer) error {
	fl := flag.NewFlagSet("merge", flag.ContinueOnError)
	var w where
	w.flags(fl, checkouts|reports)
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() > 0 {
		return fmt.Errorf("merge takes no recipe: it merges every fork\n%s", usage)
	}
	// What an earlier merge found is no longer so: propose must never read it.
	if err := os.Remove(filepath.Join(w.out, outcomes)); err != nil && !os.IsNotExist(err) {
		return err
	}
	pins, err := forks.Read(w.recipes)
	if err != nil {
		return err
	}
	results := []outcome{}
	var summary strings.Builder
	for _, p := range pins {
		if _, err := (repo{filepath.Join(w.forks, p.Name)}).git(ctx, "remote", "get-url", "upstream"); err != nil {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(p.Recipe), ".yaml")
		o := outcome{Recipe: name, Fork: p.Name, Branch: p.Branch}
		var said bytes.Buffer
		rep, err := syncFork(ctx, w, name, false, &said)
		switch {
		case rep == nil:
			o.Result = syncFailed
			fmt.Fprintln(&said, err)
		case rep.Result == "merged":
			o.Result, o.Commit = rep.Result, rep.MergeCommit
			if checkFork(ctx, w, name, &said) != nil {
				o.Result = checkFailed
			}
		default:
			o.Result = rep.Result
		}
		results = append(results, o)
		fmt.Fprintf(out, "%s: %s\n", p.Name, o.Result)
		fmt.Fprintf(&summary, "## %s: %s\n\n```\n%s```\n\n", p.Name, o.Result, said.String())
		if md, err := os.ReadFile(filepath.Join(w.out, p.Name, "report.md")); err == nil && rep != nil {
			lines := strings.SplitAfter(string(md), "\n")
			summary.WriteString(strings.Join(lines[:min(len(lines), 40)], "") + "\n")
		}
	}
	if err := os.MkdirAll(w.out, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(w.out, "summary.md"), []byte(summary.String()), 0o644); err != nil {
		return err
	}
	b, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(w.out, outcomes), append(b, '\n'), 0o644)
}

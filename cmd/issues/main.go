// Command issues files what release:check's harness found on the builder as the repository's issues:
//
//	issues -commit SHA [-builder ID] [-dry-run]
//
// A check that fails opens an issue naming the commit, the check and the end of its task's log, or
// comments on the open one; a check that passes closes its issue, naming the commit that fixed it.
// Each issue carries a hidden marker, by which the next run finds it.
//
// It talks to the repository GITHUB_REPOSITORY names with GITHUB_TOKEN, which release:harness sets
// on the builder; -dry-run reads the repository when they are set and writes nothing.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// run files what args say, and is the status issues exits with.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if err := harnessCmd(ctx, args, stdout); err != nil {
		fmt.Fprintln(stderr, "issues:", err)
		return 1
	}
	return 0
}

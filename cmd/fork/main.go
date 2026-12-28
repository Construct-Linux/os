// Command fork keeps the Construct-Linux forks the recipes build from:
//
//	fork propose         a pull request in each fork behind its upstream, from upstream's branch (cmd/fork/propose.go)
//	fork check <recipe>  the fork's tree holds: no conflict left, every .js parses, the schemas compile, JSON and
//	                     XML parse, metadata declares GNOME Shell 51 alone, the recipe's patches apply (cmd/fork/check.go)
//	fork brand <recipe>  the fork's copies of brand's files (the palette), at the brand commit the image pins
//	                     (cmd/fork/brand.go); check fails a copy or a brand.ref other than that commit's
//
// A fork is upstream plus the fixes triaged against this stack, one commit each, on the branch
// the recipe names; a checkout is <-forks>/<repository>, beside this repository by default.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage:
  fork propose [-recipes dir]
  fork check <recipe> [-recipes dir] [-forks dir]
  fork brand <recipe> [-recipes dir] [-forks dir]`

// where is what a command is told: the recipes, and the checkouts for one that reads them.
type where struct {
	recipes, forks string
}

const checkouts = 1

func (w *where) flags(fl *flag.FlagSet, takes int) {
	fl.StringVar(&w.recipes, "recipes", "recipes", "the recipes directory")
	if takes&checkouts != 0 {
		fl.StringVar(&w.forks, "forks", "..", "the directory holding the forks' checkouts, one per repository")
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// run is the command args name, and the status fork exits with.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "check":
		err = checkCmd(ctx, args[1:], stdout)
	case "propose":
		err = proposeCmd(ctx, args[1:], stdout)
	case "brand":
		err = brandCmd(ctx, args[1:], stdout)
	default:
		err = fmt.Errorf("unknown command %q\n%s", args[0], usage)
	}
	if err != nil {
		fmt.Fprintln(stderr, "fork:", err)
		return 1
	}
	return 0
}

// parse reads the flags and the one recipe argument, in either order.
func parse(fl *flag.FlagSet, args []string) (string, error) {
	// Flags after the recipe name too: fork check vitals -forks dir.
	var name string
	var rest []string
	for _, a := range args {
		if name == "" && len(a) > 0 && a[0] != '-' {
			name = a
			continue
		}
		rest = append(rest, a)
	}
	if err := fl.Parse(rest); err != nil {
		return "", err
	}
	if name == "" || fl.NArg() > 0 {
		return "", fmt.Errorf("one recipe name is needed\n%s", usage)
	}
	return name, nil
}

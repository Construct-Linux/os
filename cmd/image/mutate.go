package main

import "io"

// The gate task mutate runs, which the next commit writes: these stubs select and fail nothing.

type mutant struct {
	ID, Status, Reason, Original, Mutated string
	Line                                  int
}

const mutantArgs = 100_000

func changedFuncs(dir, base string) (map[string][]string, error) { return nil, nil }

func judgeMutants(w io.Writer, selected []string, results []mutant) error { return nil }

func mutateSince(dir, base, gremlins, reports string, pkgs []string, w io.Writer) error {
	return nil
}

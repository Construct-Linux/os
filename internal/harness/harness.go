// Package harness is the harness's report as other programs read it: every check a run made, by
// name, and whether it passed. cmd/image writes it beside report.txt, whose "MARK name: detail"
// lines cannot be read back when a name holds ": " ("refuse a stick: ..."); cmd/issues reads it to
// file the checks release:check fails.
package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// File is the report's name in a run's directory.
const File = "report.json"

// The runs' directories, from the repository's root, where every program runs: the image's
// tests' (task test, test:usb, with what they drew) and the lifecycle's (with the sticks
// test:lifecycle makes). cmd/image writes them, cmd/issues and the release notes read them, and
// infra's builder copies them under their base names.
const (
	TestDir      = "_output/test"
	LifecycleDir = "_output/lifecycle"
)

// Status is what became of a check.
type Status string

const (
	Pass Status = "pass"
	Fail Status = "fail"
	// Skip is a check the machine could not run: never a pass.
	Skip Status = "skip"
)

// Check is one check of a run.
type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Seconds is how long the run took to it from the check before, or from the run's start:
	// every second of a run is in one check's, so the slow ones are found by their own.
	Seconds float64 `json:"seconds,omitempty"`
}

// Write writes a run's checks as dir's report.
func Write(dir string, checks []Check) error {
	b, err := json.MarshalIndent(checks, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, File), append(b, '\n'), 0o644)
}

// Read is dir's report; an error satisfying errors.Is(err, fs.ErrNotExist) says the run wrote
// none, having stopped before its checks were done.
func Read(dir string) ([]Check, error) {
	b, err := os.ReadFile(filepath.Join(dir, File))
	if err != nil {
		return nil, err
	}
	var checks []Check
	if err := json.Unmarshal(b, &checks); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, File), err)
	}
	for _, c := range checks {
		switch c.Status {
		case Pass, Fail, Skip:
		default:
			return nil, fmt.Errorf("%s: check %q has status %q", filepath.Join(dir, File), c.Name, c.Status)
		}
	}
	return checks, nil
}

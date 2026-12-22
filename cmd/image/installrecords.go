package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Construct-Linux/os/internal/update"
)

// installRecords checks what construct install --json wrote, as the graphical installer reads
// it: every record names a step of update.Steps, in their order, slot A's progress reaches 100%,
// and the install says done. It answers the done record.
func installRecords(outs string) (string, error) {
	at, done, copied := 0, "", false
	for _, line := range strings.Split(outs, "\n") {
		var rec struct {
			Msg     string      `json:"msg"`
			Step    update.Step `json:"step"`
			Percent *int        `json:"percent"`
		}
		// Its standard error follows its records: the programs it ran, its own error.
		if !strings.HasPrefix(line, "{") || json.Unmarshal([]byte(line), &rec) != nil || rec.Msg == "" {
			continue
		}
		i := slices.Index(update.Steps, rec.Step)
		if i < at {
			return "", fmt.Errorf("%q is at step %q, which is none of update.Steps after %q", rec.Msg, rec.Step, update.Steps[at])
		}
		at = i
		copied = copied || rec.Step == update.StepSlotA && rec.Percent != nil && *rec.Percent == 100
		if rec.Step == update.StepDone {
			done = line
		}
	}
	if !copied || done == "" {
		return "", fmt.Errorf("no 100%% or done record")
	}
	return done, nil
}

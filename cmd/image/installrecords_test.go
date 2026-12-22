package main

import (
	"strings"
	"testing"
)

// An install's records pass when each names its step in order, slot A reaches 100% and the
// install says done; a record without a step, one out of order, or an install that stops short
// fails.
func TestInstallRecords(t *testing.T) {
	const (
		table  = `{"level":"INFO","msg":"writing the partition table","step":"table"}`
		copied = `{"level":"INFO","msg":"progress","step":"slot-a","file":"root","percent":100}`
		tpm    = `{"level":"INFO","msg":"enrolling the TPM","step":"tpm"}`
		done   = `{"level":"INFO","msg":"done","step":"done","recovery_key":"abcd"}`
	)
	if said, err := installRecords(strings.Join([]string{table, copied, tpm, done, "an error a program wrote"}, "\n")); err != nil || said != done {
		t.Errorf("a whole install: %q, %v", said, err)
	}
	for name, outs := range map[string][]string{
		"a record without a step":     {table, `{"level":"INFO","msg":"writing slot A"}`, copied, done},
		"a step out of order":         {table, tpm, copied, done},
		"slot A not written":          {table, done},
		"no done":                     {table, copied, tpm},
		"a done record without a msg": {table, copied, tpm, `{"level":"INFO","step":"done"}`},
		"slot A short of 100%, another step at it": {table, `{"level":"INFO","msg":"progress","step":"slot-a","percent":50}`,
			`{"level":"INFO","msg":"progress","step":"tpm","percent":100}`, done},
	} {
		if _, err := installRecords(strings.Join(outs, "\n")); err == nil {
			t.Errorf("%s passed", name)
		}
	}
}

package grype

import (
	"encoding/json"
	"testing"
)

// A report's matches are fixed; those it ignored are unfixed, unless a rule of build/grype.yaml
// keeps them; an EPSS Grype knows is a percentage, one it does not know is none.
func TestVerdicts(t *testing.T) {
	var r Report
	if err := json.Unmarshal([]byte(`{
		"matches": [{"vulnerability": {"id": "CVE-1", "epss": [{"epss": 0.1234}]}, "artifact": {"name": "glib"}}],
		"ignoredMatches": [
			{"vulnerability": {"id": "CVE-2"}, "appliedIgnoreRules": [{"vulnerability": "", "reason": ""}]},
			{"vulnerability": {"id": "CVE-3"}, "appliedIgnoreRules": [{"vulnerability": "CVE-3", "reason": "a third party's binary"}]}
		]}`), &r); err != nil {
		t.Fatal(err)
	}
	v := r.Verdicts()
	if len(v.Fixed) != 1 || v.Fixed[0].Vulnerability.ID != "CVE-1" {
		t.Errorf("fixed: %+v", v.Fixed)
	}
	if len(v.Unfixed) != 1 || v.Unfixed[0].Vulnerability.ID != "CVE-2" {
		t.Errorf("unfixed: %+v", v.Unfixed)
	}
	if len(v.Kept) != 1 || v.Kept[0].Kept() != "a third party's binary" {
		t.Errorf("kept: %+v", v.Kept)
	}
	if got := v.Fixed[0].EPSSPercent(); got != "12.34%" {
		t.Errorf("EPSS %q", got)
	}
	if got := v.Unfixed[0].EPSSPercent(); got != "" {
		t.Errorf("an unknown EPSS: %q", got)
	}
}

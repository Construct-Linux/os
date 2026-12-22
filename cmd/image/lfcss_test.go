package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/css"
)

// G1 holds every surface to a ring of 1 px in the ring's colour: one of 2 px in it fails, as does
// one of 1 px in another colour, and the detail counts every surface of the elevation table.
func TestCSSContractRing(t *testing.T) {
	p, err := parsePalette([]byte(tPalette), lfTokens)
	must(t, err)
	surfaces := fmt.Sprintf("%d surfaces: ", len(slices.Concat(cssBars, cssLevel2, cssLevel3, cssRingsOnly)))
	for ring, ok := range map[string]bool{"1px solid #2A3843": true, "2px solid #2A3843": false, "1px solid #00E5FF": false} {
		var sheet strings.Builder
		for _, s := range cssBars {
			sheet.WriteString(s + " { background-color: #172028; border: 1px solid #2A3843; }\n")
		}
		for _, s := range slices.Concat(cssLevel2, cssLevel3) {
			sheet.WriteString(s + " { background-color: #1F2A33; border: 1px solid #2A3843; }\n")
		}
		for _, s := range cssRingsOnly {
			sheet.WriteString(s + " { border: " + ring + "; }\n")
		}
		got, detail := cssContract(css.Parse(sheet.String()), p)
		if got != ok || !strings.HasPrefix(detail, surfaces) {
			t.Errorf("a ring of %s: G1 %v, want %v: %s", ring, got, ok, detail)
		}
	}
}

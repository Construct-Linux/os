package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// keysTable is usr/share/construct/keys.json: copy, paste and cut with Super, as keyd sends them
// (etc/keyd/default.conf says why those chords), and what the shell binds. Its reader is
// construct-keys; here it is checked against keyd's file, and the shell's half against the
// GSettings keys each entry names (refs).
type keysTable struct {
	Everywhere []keyEntry `json:"everywhere"`
	Shell      []keyEntry `json:"shell"`
}

type keyEntry struct {
	Key   string `json:"key"`
	Does  string `json:"does"`
	Sends string `json:"sends"`
	// Bound are the GSettings keys, "schema key", that bind the entry's chords, one a chord.
	Bound []string `json:"bound"`
}

// keysJSON is where the root carries the table.
const keysJSON = "usr/share/construct/keys.json"

// chords are the chords a shell entry shows, in chordKey's spelling: Super alone, Super with each
// key of a range ("1 to 9"), or Super with its key.
func (e keyEntry) chords() []string {
	if e.Key == "Super" {
		return []string{chordKey([]string{"super"})}
	}
	if from, to, ok := strings.Cut(e.Key, " to "); ok && len(from) == 1 && len(to) == 1 {
		var out []string
		for c := from[0]; c <= to[0]; c++ {
			out = append(out, chordKey([]string{"super", string(c)}))
		}
		return out
	}
	return []string{chordKey([]string{"super", e.Key})}
}

// label is how the table shows the entry's chord.
func (e keyEntry) label() string {
	if e.Key == "Super" {
		return e.Key
	}
	return "Super+" + e.Key
}

func readKeysTable(path string) (keysTable, error) {
	var t keysTable
	b, err := os.ReadFile(path)
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return t, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}

// keydLines are the bindings keyd's file must hold for the table, in keyd's own spelling.
func (t keysTable) keydLines() ([]string, error) {
	var lines []string
	for _, e := range t.Everywhere {
		chord, err := keydChord(e.Sends)
		if err != nil {
			return nil, err
		}
		lines = append(lines, e.Key+" = "+chord)
	}
	return lines, nil
}

var chordPart = regexp.MustCompile(`<(Control|Shift|Alt)>`)

// keydChord spells a GTK accelerator ("<Control>Insert") as keyd does ("C-insert").
func keydChord(accel string) (string, error) {
	mods := ""
	for _, m := range chordPart.FindAllStringSubmatch(accel, -1) {
		mods += map[string]string{"Control": "C-", "Shift": "S-", "Alt": "A-"}[m[1]]
	}
	key := chordPart.ReplaceAllString(accel, "")
	if key == "" || strings.ContainsAny(key, "<>") {
		return "", fmt.Errorf("%q is no accelerator", accel)
	}
	return mods + strings.ToLower(key), nil
}

// keydBindings are the bindings a keyd file's [meta] layer holds.
func keydBindings(conf string) []string {
	var lines []string
	in := false
	for _, l := range strings.Split(conf, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "["):
			in = l == "[meta]"
		case in && l != "" && !strings.HasPrefix(l, "#"):
			lines = append(lines, l)
		}
	}
	return lines
}

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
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

// keydConf is a keyd file as keyd reads it: each section's bindings, key to what it sends, with
// what comes before the first section under "". A line without "=" ([ids]' devices) is kept
// under its own text, so a section that holds only such lines is still there.
func keydConf(conf string) map[string]map[string]string {
	sections := map[string]map[string]string{}
	section := ""
	for _, l := range strings.Split(conf, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case l == "" || strings.HasPrefix(l, "#"):
			continue
		case strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]"):
			section = strings.TrimSpace(l[1 : len(l)-1])
			if sections[section] == nil {
				sections[section] = map[string]string{}
			}
			continue
		}
		if sections[section] == nil {
			sections[section] = map[string]string{}
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			k, v = l, ""
		}
		sections[section][strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return sections
}

// keydStrays are where a keyd file departs from the table: a part of it but [ids] and [meta],
// where it could bind or remap Super, and a [meta] binding the table does not list, lists sending
// another chord, or lists and the file lacks.
func keydStrays(table keysTable, conf string) []string {
	sections := keydConf(conf)
	var out []string
	for name := range sections {
		if name != "ids" && name != "meta" {
			out = append(out, fmt.Sprintf("[%s]: keyd's file holds only [ids] and [meta]", name))
		}
	}
	want := map[string]string{}
	for _, e := range table.Everywhere {
		want[strings.ToLower(e.Key)] = accelChord(e.Sends)
	}
	got := map[string]string{}
	for k, v := range sections["meta"] {
		got[strings.ToLower(k)] = keydChordKey(v)
	}
	for k, v := range got {
		if want[k] != v {
			out = append(out, fmt.Sprintf("[meta] %s sends %s; keys.json says %q", k, v, want[k]))
		}
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			out = append(out, fmt.Sprintf("[meta] lacks %s", k))
		}
	}
	sort.Strings(out)
	return out
}

// keydMods are keyd's modifier prefixes, by chordKey's name for each.
var keydMods = map[string]string{"C": "ctrl", "S": "shift", "A": "alt", "M": "super"}

// keydChordKey is what keyd sends for a binding ("C-insert") in chordKey's spelling, or the
// binding itself, marked, when it is no chord (layer(control), macro(...)).
func keydChordKey(sends string) string {
	parts := strings.Split(sends, "-")
	keys := []string{parts[len(parts)-1]}
	for _, m := range parts[:len(parts)-1] {
		keys = append(keys, keydMods[m])
	}
	if strings.ContainsAny(sends, "()") || slices.Contains(keys, "") {
		return "keyd:" + sends
	}
	return chordKey(keys)
}

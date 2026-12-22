package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
)

// keyd's file holds exactly the chords the table says copy, paste and cut send, and nothing else:
// every other Super chord is GNOME's.
func TestKeydFollowsTheKeysTable(t *testing.T) {
	t.Chdir("../..")
	table, err := readKeysTable("image/rootfs/usr/share/construct/keys.json")
	if err != nil {
		t.Fatal(err)
	}
	conf, err := os.ReadFile("image/rootfs/etc/keyd/default.conf")
	if err != nil {
		t.Fatal(err)
	}
	if strays := keydStrays(table, string(conf)); len(strays) > 0 {
		t.Errorf("etc/keyd/default.conf departs from keys.json:\n%s", strings.Join(strays, "\n"))
	}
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

// What keyd reads, not how the file spells it, is compared, and every part of the file: a
// composite layer ([meta+shift]), a remap of the Super key itself in another layer or a file it
// includes bind Super chords as surely as [meta] does.
func TestKeydStraysAreFound(t *testing.T) {
	table := keysTable{Everywhere: []keyEntry{
		{Key: "c", Sends: "<Control>Insert"}, {Key: "v", Sends: "<Shift>Insert"}, {Key: "x", Sends: "<Control>x"},
	}}
	const meta = "[ids]\n*\n\n[meta]\nc = C-insert\nv = S-insert\nx = C-x\n"
	for conf, strays := range map[string]bool{
		meta: false,
		"# keyd's own spelling\n[ids]\n*\n[meta]\nc=C-insert\nv = S-Insert\nx  =  C-x\n": false,
		meta + "\n[meta+shift]\nt = C-S-t\n":                                             true,
		meta + "\n[main]\nleftmeta = layer(control)\n":                                   true,
		"include common\n" + meta:                                                        true,
		meta + "z = C-z\n":                                                               true,
		"[ids]\n*\n\n[meta]\nc = C-insert\nv = S-insert\n":                               true,
		"[ids]\n*\n\n[meta]\nc = C-insert\nv = S-insert\nx = S-delete\n":                 true,
	} {
		if got := keydStrays(table, conf); (len(got) > 0) != strays {
			t.Errorf("keyd file %q: strays %q, want any: %v", conf, got, strays)
		}
	}
}

// The shell's half of keys.json, which construct-keys shows a person, says what the root's
// GSettings binds for a new user: each schema's default, the vendor overrides compiled over it
// (GNOME's own over the rest), and the dconf databases the profile names, which a new user's
// empty database falls through to. Each chord an entry shows is held by the key it names, and a
// custom keybinding counts only at a path the list of them names.
func TestTheShellKeysAreWhatTheRootBinds(t *testing.T) {
	const keys = "org.gnome.shell.keybindings"
	const custom = "org.gnome.settings-daemon.plugins.media-keys.custom-keybinding:/org/gnome/settings-daemon/plugins/media-keys/custom-keybindings/"
	entry := func(key, does string, bound ...string) map[string]any {
		return map[string]any{"key": key, "does": does, "bound": bound}
	}
	table, err := json.Marshal(map[string]any{"shell": []map[string]any{
		entry("Super", "The overview", "org.gnome.mutter overlay-key"),
		entry("1 to 2", "The dock's apps", keys+" switch-to-application-1", keys+" switch-to-application-2"),
		entry("m", "Notifications", keys+" toggle-message-tray"),
		entry("n", "The newest notification", keys+" focus-active-notification"),
		entry("l", "Lock the screen", "org.gnome.settings-daemon.plugins.media-keys screensaver"),
		entry("k", "This table", custom+"keys/ binding"),
		// GNOME's default for the app grid is another chord here.
		entry("a", "The app grid", keys+" toggle-application-view"),
		// The image's dconf database takes Super+V from the notification list.
		entry("v", "Notifications", keys+" toggle-message-tray"),
		// GNOME's own override moves quick settings.
		entry("s", "Quick settings", keys+" toggle-quick-settings"),
		// A binding the list of custom keybindings does not name runs nothing.
		entry("u", "Unlisted", custom+"unlisted/ binding"),
		// A key no schema of the root has.
		entry("h", "Hide the window", "org.gnome.desktop.wm.keybindings minimize"),
		// Three chords and one key.
		entry("7 to 9", "Apps", keys+" switch-to-application-1"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	root := tree(t, map[string]string{
		"usr/share/construct/keys.json": string(table),
		"usr/share/glib-2.0/schemas/org.gnome.shell.gschema.xml": `<schemalist>
  <schema id="org.gnome.shell.keybindings" path="/org/gnome/shell/keybindings/">
    <key name="toggle-application-view" type="as"><default>["&lt;Super&gt;space"]</default></key>
    <key name="toggle-message-tray" type="as"><default>["&lt;Super&gt;v","&lt;Super&gt;m"]</default></key>
    <key name="toggle-quick-settings" type="as"><default>["&lt;Super&gt;s"]</default></key>
    <key name="focus-active-notification" type="as"><default>["&lt;Super&gt;n"]</default></key>
    <key name="switch-to-application-1" type="as"><default>["&lt;Super&gt;1"]</default></key>
    <key name="switch-to-application-2" type="as"><default><![CDATA[['<Super>2']]]></default></key>
  </schema>
</schemalist>`,
		"usr/share/glib-2.0/schemas/org.gnome.mutter.gschema.xml": `<schemalist>
  <schema id="org.gnome.mutter" path="/org/gnome/mutter/"><key name="overlay-key" type="s"><default>'Super'</default></key></schema>
</schemalist>`,
		"usr/share/glib-2.0/schemas/org.gnome.settings-daemon.plugins.media-keys.gschema.xml": `<schemalist>
  <schema id="org.gnome.settings-daemon.plugins.media-keys" path="/org/gnome/settings-daemon/plugins/media-keys/">
    <key name="custom-keybindings" type="as"><default>[]</default></key>
    <key name="screensaver" type="as"><default>['&lt;Super&gt;l']</default></key>
  </schema>
  <schema id="org.gnome.settings-daemon.plugins.media-keys.custom-keybinding">
    <key name="binding" type="s"><default>''</default></key>
  </schema>
</schemalist>`,
		"usr/share/glib-2.0/schemas/00_vendor.gschema.override": "[org.gnome.shell.keybindings:GNOME]\n" +
			"toggle-quick-settings=['<Super>q']\nfocus-active-notification=['<Super>n']\n\n" +
			"[org.gnome.shell.keybindings]\nfocus-active-notification=['<Super>x']\n",
		"etc/dconf/profile/user": "user-db:user\nsystem-db:local\n",
		"etc/dconf/db/local.d/00-construct": "[org/gnome/shell/keybindings]\ntoggle-message-tray=['<Super>m']\n\n" +
			"[org/gnome/settings-daemon/plugins/media-keys]\n" +
			"custom-keybindings=['/org/gnome/settings-daemon/plugins/media-keys/custom-keybindings/keys/']\n\n" +
			"[org/gnome/settings-daemon/plugins/media-keys/custom-keybindings/keys]\nbinding='<Super>k'\n\n" +
			"[org/gnome/settings-daemon/plugins/media-keys/custom-keybindings/unlisted]\nbinding='<Super>u'\n",
	})
	var got []string
	for _, p := range refs(root) {
		if rest, ok := strings.CutPrefix(p, "usr/share/construct/keys.json: "); ok {
			chord, _, _ := strings.Cut(rest, " (")
			got = append(got, chord)
		}
	}
	sort.Strings(got)
	if want := []string{"Super+7 to 9", "Super+a", "Super+h", "Super+s", "Super+u", "Super+v"}; !slices.Equal(got, want) {
		t.Errorf("keys.json's shell entries the root does not bind: %q, want %q\n%s", got, want, strings.Join(refs(root), "\n"))
	}
}

package main

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Every keyd file the checkout lays in the root holds exactly the chords the table says copy,
// paste and cut send, and nothing else: every other Super chord is GNOME's. The build holds the
// baked root's to it as well (refs), whatever laid them.
func TestKeydFollowsTheKeysTable(t *testing.T) {
	r := refChecker{root: "../../image/rootfs"}
	r.keyd()
	if len(r.problems) > 0 {
		t.Errorf("image/rootfs/etc/keyd departs from keys.json:\n%s", strings.Join(r.problems, "\n"))
	}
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
		// A section given twice is one section, as keyd reads it.
		"[ids]\n*\n[meta]\nc = C-insert\n[ids]\n*\n[meta]\nv = S-insert\nx = C-x\n": false,
		// A modifier keyd has no name for sends no chord.
		meta + "z = Q-x\n": true,
	} {
		if got := keydStrays(table, conf); (len(got) > 0) != strays {
			t.Errorf("keyd file %q: strays %q, want any: %v", conf, got, strays)
		}
	}
}

// A binding that sends ] is a binding, and says what it sends, not a section.
func TestKeydBindingThatSendsABracket(t *testing.T) {
	table := keysTable{Everywhere: []keyEntry{{Key: "x", Sends: "<Control>x"}}}
	got := keydStrays(table, "[ids]\n*\n[meta]\nx = C-]\n")
	if want := []string{`[meta] x sends ctrl+]; keys.json says "ctrl+x"`}; !slices.Equal(got, want) {
		t.Errorf("keydStrays = %q, want %q", got, want)
	}
}

// A shell entry's chords: Super alone, Super with each key of a range of one key to another, or
// Super with its key, a range of more than one key's name included.
func TestShellEntryChords(t *testing.T) {
	for key, want := range map[string][]string{
		"Super":   {"super+"},
		"1 to 3":  {"super+1", "super+2", "super+3"},
		"m":       {"super+m"},
		"F1 to 9": {"super+f1 to 9"},
	} {
		if got := (keyEntry{Key: key}).chords(); !slices.Equal(got, want) {
			t.Errorf("%q: chords %q, want %q", key, got, want)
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
		// Bound by the second of a key's chords.
		entry("o", "The overview", keys+" toggle-overview"),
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
    <key name="toggle-overview" type="as"><default>['&lt;Super&gt;s', '&lt;Super&gt;o']</default></key>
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
		// A line that assigns nothing sets nothing.
		"etc/dconf/db/local.d/00-construct": "[org/gnome/shell/keybindings]\ntoggle-message-tray=['<Super>m']\nfocus-active-notification\n\n" +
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

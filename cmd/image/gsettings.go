package main

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// gsettingsDefaults is what GSettings reads in a root for a user who has changed nothing: each
// schema's defaults, the vendor overrides glib-compile-schemas compiles over them - GNOME's own,
// [schema:GNOME], over the rest, as the session's XDG_CURRENT_DESKTOP is GNOME - and the system
// databases the dconf profile names, which a new user's empty database falls through to.
type gsettingsDefaults struct {
	schemas map[string]gschema
	// dconf is the system databases' values by key path (/org/gnome/shell/keybindings/...).
	dconf map[string]string
}

type gschema struct {
	path string
	keys map[string]string
}

const schemaDir = "usr/share/glib-2.0/schemas"

func readGSettings(root string) (gsettingsDefaults, error) {
	g := gsettingsDefaults{schemas: map[string]gschema{}, dconf: map[string]string{}}
	files, err := filepath.Glob(filepath.Join(root, schemaDir, "*.gschema.xml"))
	if err != nil {
		return g, err
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return g, err
		}
		var list struct {
			Schemas []struct {
				ID   string `xml:"id,attr"`
				Path string `xml:"path,attr"`
				Keys []struct {
					Name    string `xml:"name,attr"`
					Default string `xml:"default"`
				} `xml:"key"`
			} `xml:"schema"`
		}
		if err := xml.Unmarshal(b, &list); err != nil {
			return g, err
		}
		for _, s := range list.Schemas {
			sc := gschema{path: s.Path, keys: map[string]string{}}
			for _, k := range s.Keys {
				sc.keys[k.Name] = strings.TrimSpace(k.Default)
			}
			g.schemas[s.ID] = sc
		}
	}
	// Override files in name order, a later file's value over an earlier one's; GNOME's own after
	// every file's general one, so it wins whichever file it is in.
	overrides, err := filepath.Glob(filepath.Join(root, schemaDir, "*.gschema.override"))
	if err != nil {
		return g, err
	}
	sort.Strings(overrides)
	for _, desktop := range []string{"", "GNOME"} {
		for _, f := range overrides {
			eachKey(f, func(group, key, value string) {
				id, d, _ := strings.Cut(group, ":")
				if s, ok := g.schemas[id]; ok && d == desktop {
					if _, ok := s.keys[key]; ok {
						s.keys[key] = value
					}
				}
			})
		}
	}
	// A system database is its keyfiles (the image's has one); a database the profile names
	// earlier is consulted first.
	var dbs []string
	eachLine(filepath.Join(root, "etc/dconf/profile/user"), func(line string) {
		if db, ok := strings.CutPrefix(line, "system-db:"); ok {
			dbs = append(dbs, db)
		}
	})
	for i := len(dbs) - 1; i >= 0; i-- {
		keyfiles, err := filepath.Glob(filepath.Join(root, "etc/dconf/db", dbs[i]+".d", "*"))
		if err != nil {
			return g, err
		}
		sort.Strings(keyfiles)
		for _, f := range keyfiles {
			eachKey(f, func(group, key, value string) { g.dconf["/"+group+"/"+key] = value })
		}
	}
	return g, nil
}

// value is key's value in schema, or in a relocatable schema at a path, "schema:/path/"; ok is
// false when no schema of the root has the key.
func (g gsettingsDefaults) value(schema, key string) (string, bool) {
	id, path, _ := strings.Cut(schema, ":")
	s, ok := g.schemas[id]
	if !ok {
		return "", false
	}
	v, ok := s.keys[key]
	if !ok {
		return "", false
	}
	if path == "" {
		path = s.path
	}
	if d, ok := g.dconf[path+key]; ok && path != "" {
		return d, true
	}
	return v, true
}

// eachKey calls fn with each key=value line of a keyfile and the [group] it is in.
func eachKey(file string, fn func(group, key, value string)) {
	group := ""
	eachLine(file, func(line string) {
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			group = line[1 : len(line)-1]
			return
		}
		if k, v, ok := strings.Cut(line, "="); ok && group != "" {
			fn(group, strings.TrimSpace(k), strings.TrimSpace(v))
		}
	})
}

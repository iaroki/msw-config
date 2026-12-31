package gvariant

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// Schemas maps dconf directories to the GSettings keys declared for them, with their types and defaults.
type Schemas struct {
	paths map[string]map[string]schemaKey
}

type schemaKey struct{ typ, def string }

type xmlSchema struct {
	ID        string        `xml:"id,attr"`
	Path      string        `xml:"path,attr"`
	Extends   string        `xml:"extends,attr"`
	Keys      []xmlKey      `xml:"key"`
	Overrides []xmlOverride `xml:"override"`
	Children  []xmlChild    `xml:"child"`
	dir       string
	vendor    map[string]string
}

type xmlKey struct {
	Name    string `xml:"name,attr"`
	Type    string `xml:"type,attr"`
	Enum    string `xml:"enum,attr"`
	Flags   string `xml:"flags,attr"`
	Default string `xml:"default"`
}

type xmlOverride struct {
	Name  string `xml:"name,attr"`
	Value string `xml:",chardata"`
}

type xmlChild struct {
	Name   string `xml:"name,attr"`
	Schema string `xml:"schema,attr"`
}

func (k xmlKey) typ() string {
	switch {
	case k.Type != "":
		return k.Type
	case k.Enum != "":
		return "s"
	case k.Flags != "":
		return "as"
	}
	return ""
}

// DefaultSchemaDirs lists the existing GSettings schema directories in GLib's lookup order: GSETTINGS_SCHEMA_DIR,
// the user data dir, the system data dirs (XDG_DATA_DIRS), then the schemas of GNOME Shell extensions in those data dirs.
func DefaultSchemaDirs(home string, getenv func(string) string) []string {
	userData := getenv("XDG_DATA_HOME")
	if userData == "" && home != "" {
		userData = filepath.Join(home, ".local", "share")
	}
	sysData := getenv("XDG_DATA_DIRS")
	if sysData == "" {
		sysData = "/usr/local/share:/usr/share"
	}
	var dataDirs []string
	for _, d := range append([]string{userData}, strings.Split(sysData, ":")...) {
		if d != "" {
			dataDirs = append(dataDirs, d)
		}
	}
	cands := strings.Split(getenv("GSETTINGS_SCHEMA_DIR"), ":")
	for _, d := range dataDirs {
		cands = append(cands, filepath.Join(d, "glib-2.0", "schemas"))
	}
	for _, d := range dataDirs {
		m, _ := filepath.Glob(filepath.Join(d, "gnome-shell", "extensions", "*", "schemas"))
		cands = append(cands, m...)
	}
	var dirs []string
	for _, d := range cands {
		if d == "" || slices.Contains(dirs, d) {
			continue
		}
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// LoadSchemas parses *.gschema.xml in dirs, where the first definition of a schema id wins, as in GLib, and the
// *.gschema.override files beside it, whose values replace its defaults, later files in name order winning.
// It skips missing dirs and returns what parsed alongside any file errors.
func LoadSchemas(dirs []string) (*Schemas, error) {
	byID := map[string]*xmlSchema{}
	var errs []error
	var overrideFiles []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			switch {
			case e.IsDir():
			case strings.HasSuffix(e.Name(), ".gschema.xml"):
				if err := readSchemaFile(path, byID); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", path, err))
				}
			case strings.HasSuffix(e.Name(), ".gschema.override"):
				overrideFiles = append(overrideFiles, path)
			}
		}
	}
	for _, path := range overrideFiles {
		if err := readOverrideFile(path, byID); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
		}
	}
	s := &Schemas{paths: map[string]map[string]schemaKey{}}
	for _, sc := range byID {
		if sc.Path != "" {
			s.add(byID, sc.Path, sc.ID, 0)
		}
	}
	return s, errors.Join(errs...)
}

func readSchemaFile(path string, byID map[string]*xmlSchema) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var list struct {
		Schemas []*xmlSchema `xml:"schema"`
	}
	if err := xml.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, sc := range list.Schemas {
		if _, ok := byID[sc.ID]; !ok {
			sc.dir = filepath.Dir(path)
			byID[sc.ID] = sc
		}
	}
	return nil
}

// readOverrideFile applies a vendor keyfile to the schemas defined in its own dir, as glib-compile-schemas does; a file that does not parse is ignored whole.
func readOverrideFile(path string, byID map[string]*xmlSchema) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	groups, err := parseKeyFile(data)
	if err != nil {
		return err
	}
	// [id:desktop] groups match no schema id: GLib applies them only when XDG_CURRENT_DESKTOP names that desktop.
	for id, keys := range groups {
		if sc := byID[id]; sc != nil && sc.dir == filepath.Dir(path) {
			if sc.vendor == nil {
				sc.vendor = map[string]string{}
			}
			maps.Copy(sc.vendor, keys)
		}
	}
	return nil
}

func (s *Schemas) add(byID map[string]*xmlSchema, path, id string, depth int) {
	sc := byID[id]
	if sc == nil || depth > 16 {
		return
	}
	if s.paths[path] == nil {
		s.paths[path] = map[string]schemaKey{}
	}
	maps.Copy(s.paths[path], keysOf(byID, id, 0))
	for _, c := range sc.Children {
		if cs := byID[c.Schema]; cs != nil && cs.Path == "" {
			s.add(byID, path+strings.Trim(c.Name, "/")+"/", c.Schema, depth+1)
		}
	}
}

func keysOf(byID map[string]*xmlSchema, id string, depth int) map[string]schemaKey {
	sc := byID[id]
	if sc == nil || depth > 16 {
		return nil
	}
	keys := map[string]schemaKey{}
	if sc.Extends != "" {
		maps.Copy(keys, keysOf(byID, sc.Extends, depth+1))
	}
	own := map[string]bool{}
	for _, o := range sc.Overrides {
		if k, ok := keys[o.Name]; ok {
			k.def = strings.TrimSpace(o.Value)
			keys[o.Name], own[o.Name] = k, true
		}
	}
	for _, k := range sc.Keys {
		keys[k.Name], own[k.Name] = schemaKey{typ: k.typ(), def: strings.TrimSpace(k.Default)}, true
	}
	// GLib reads inherited keys from the base schema, so vendor overrides reach only keys this schema declares or overrides.
	for name, v := range sc.vendor {
		if k := keys[name]; own[name] && v != "" {
			k.def = v
			keys[name] = k
		}
	}
	return keys
}

func dirPath(dir string) string {
	if t := strings.Trim(dir, "/"); t != "" {
		return "/" + t + "/"
	}
	return "/"
}

// Lookup returns the type of key under dconf dir, whether the key is declared, and whether any schema covers dir.
func (s *Schemas) Lookup(dir, key string) (typ string, keyKnown, dirKnown bool) {
	if s == nil {
		return "", false, false
	}
	keys, ok := s.paths[dirPath(dir)]
	if !ok {
		return "", false, false
	}
	k, keyKnown := keys[key]
	return k.typ, keyKnown, true
}

// Default returns the default GVariant text of key under dconf dir: the last value the vendor *.gschema.override
// files beside its schema set, else the schema's <default>, or its <override> of an inherited key.
// It returns false when the key or its default is unknown.
func (s *Schemas) Default(dir, key string) (string, bool) {
	if s == nil {
		return "", false
	}
	k := s.paths[dirPath(dir)][key]
	return k.def, k.def != ""
}

// Keys lists the keys declared for a dconf dir, sorted.
func (s *Schemas) Keys(dir string) []string {
	if s == nil {
		return nil
	}
	keys := s.paths[dirPath(dir)]
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

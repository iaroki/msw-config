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

// Schemas maps dconf directories to the GSettings key types declared for them.
type Schemas struct {
	paths map[string]map[string]string
}

type xmlSchema struct {
	ID       string     `xml:"id,attr"`
	Path     string     `xml:"path,attr"`
	Extends  string     `xml:"extends,attr"`
	Keys     []xmlKey   `xml:"key"`
	Children []xmlChild `xml:"child"`
}

type xmlKey struct {
	Name  string `xml:"name,attr"`
	Type  string `xml:"type,attr"`
	Enum  string `xml:"enum,attr"`
	Flags string `xml:"flags,attr"`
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

// LoadSchemas parses *.gschema.xml in dirs, where the first definition of a schema id wins, as in GLib.
// It skips missing dirs and returns what parsed alongside any file errors.
func LoadSchemas(dirs []string) (*Schemas, error) {
	byID := map[string]*xmlSchema{}
	var errs []error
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
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".gschema.xml") {
				continue
			}
			path := filepath.Join(dir, e.Name())
			if err := readSchemaFile(path, byID); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", path, err))
			}
		}
	}
	s := &Schemas{paths: map[string]map[string]string{}}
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
			byID[sc.ID] = sc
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
		s.paths[path] = map[string]string{}
	}
	maps.Copy(s.paths[path], keysOf(byID, id, 0))
	for _, c := range sc.Children {
		if cs := byID[c.Schema]; cs != nil && cs.Path == "" {
			s.add(byID, path+strings.Trim(c.Name, "/")+"/", c.Schema, depth+1)
		}
	}
}

func keysOf(byID map[string]*xmlSchema, id string, depth int) map[string]string {
	sc := byID[id]
	if sc == nil || depth > 16 {
		return nil
	}
	keys := map[string]string{}
	if sc.Extends != "" {
		maps.Copy(keys, keysOf(byID, sc.Extends, depth+1))
	}
	for _, k := range sc.Keys {
		keys[k.Name] = k.typ()
	}
	return keys
}

// Lookup returns the type of key under dconf dir, whether the key is declared, and whether any schema covers dir.
func (s *Schemas) Lookup(dir, key string) (typ string, keyKnown, dirKnown bool) {
	if s == nil {
		return "", false, false
	}
	p := "/"
	if t := strings.Trim(dir, "/"); t != "" {
		p = "/" + t + "/"
	}
	keys, ok := s.paths[p]
	if !ok {
		return "", false, false
	}
	typ, keyKnown = keys[key]
	return typ, keyKnown, true
}

// Keys lists the keys declared for a dconf dir, sorted.
func (s *Schemas) Keys(dir string) []string {
	if s == nil {
		return nil
	}
	p := "/"
	if t := strings.Trim(dir, "/"); t != "" {
		p = "/" + t + "/"
	}
	out := make([]string, 0, len(s.paths[p]))
	for k := range s.paths[p] {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

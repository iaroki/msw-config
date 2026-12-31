package gvariant

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadSchemas(t *testing.T) {
	s, err := LoadSchemas([]string{
		"testdata/system",
		"testdata/ext/demo@example.com/schemas",
		"testdata/missing",
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		dir, key, typ  string
		known, dirKnow bool
	}{
		{"/org/example/interface", "clock-show-weekday", "b", true, true},
		{"/org/example/interface/", "idle-delay", "u", true, true},
		{"org/example/interface", "clock-format", "s", true, true},
		{"/org/example/interface", "days", "as", true, true},
		{"/org/example/interface", "typo", "", false, true},
		{"/org/example/interface/plugin", "active", "b", true, true},
		{"/org/example/derived", "name", "s", true, true},
		{"/org/example/derived", "sources", "a(ss)", true, true},
		{"/org/example/derived", "scale", "d", true, true},
		{"/org/example/keybinding", "binding", "", false, false},
		{"/org/gnome/shell/extensions/demo", "panel-size", "i", true, true},
		{"/org/unknown", "x", "", false, false},
		{"/", "x", "", false, false},
	}
	for _, c := range cases {
		typ, known, dirKnown := s.Lookup(c.dir, c.key)
		if typ != c.typ || known != c.known || dirKnown != c.dirKnow {
			t.Errorf("Lookup(%q, %q) = %q, %v, %v; want %q, %v, %v", c.dir, c.key, typ, known, dirKnown, c.typ, c.known, c.dirKnow)
		}
	}
}

func TestLoadSchemasBrokenFile(t *testing.T) {
	s, err := LoadSchemas([]string{"testdata/broken", "testdata/system"})
	if err == nil || !strings.Contains(err.Error(), "bad.gschema.xml") {
		t.Fatalf("want error naming bad.gschema.xml, got %v", err)
	}
	if _, known, _ := s.Lookup("/org/example/interface", "idle-delay"); !known {
		t.Fatal("schemas from valid files should still load")
	}
}

func TestLookupNil(t *testing.T) {
	var s *Schemas
	if typ, known, dirKnown := s.Lookup("/org/a", "b"); typ != "" || known || dirKnown {
		t.Fatal("nil Schemas should know nothing")
	}
}

func TestDefaultSchemaDirs(t *testing.T) {
	root := t.TempDir()
	mk := func(rel string) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	extra := mk("extra")
	home := mk("home")
	userSchemas := mk("home/.local/share/glib-2.0/schemas")
	userExt := mk("home/.local/share/gnome-shell/extensions/demo@example.com/schemas")
	mk("home/.local/share/gnome-shell/extensions/noschemas")
	sysA := mk("sys-a/glib-2.0/schemas")
	sysB := mk("sys-b/glib-2.0/schemas")
	sysExt := mk("sys-b/gnome-shell/extensions/x@example.com/schemas")
	env := map[string]string{"GSETTINGS_SCHEMA_DIR": extra + ":" + filepath.Join(root, "missing"), "XDG_DATA_DIRS": filepath.Join(root, "sys-a") + "::" + filepath.Join(root, "sys-b")}
	getenv := func(k string) string { return env[k] }
	want := []string{extra, userSchemas, sysA, sysB, userExt, sysExt}
	if got := DefaultSchemaDirs(home, getenv); !slices.Equal(got, want) {
		t.Fatalf("DefaultSchemaDirs =\n%v\nwant\n%v", got, want)
	}
	env["XDG_DATA_HOME"] = filepath.Join(root, "sys-b")
	if got := DefaultSchemaDirs(home, getenv); !slices.Equal(got, []string{extra, sysB, sysA, sysExt}) {
		t.Fatalf("XDG_DATA_HOME: %v", got)
	}
}

// The first directory that defines a schema id wins, as in GLib's schema source chain.
func TestLoadSchemasFirstDefinitionWins(t *testing.T) {
	dir := t.TempDir()
	write := func(sub, typ string) string {
		d := filepath.Join(dir, sub)
		xml := `<schemalist><schema id="org.example.dup" path="/org/example/dup/"><key name="k" type="` + typ + `"/></schema></schemalist>`
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "dup.gschema.xml"), []byte(xml), 0o644); err != nil {
			t.Fatal(err)
		}
		return d
	}
	s, err := LoadSchemas([]string{write("user", "u"), write("system", "i")})
	if err != nil {
		t.Fatal(err)
	}
	if typ, _, _ := s.Lookup("/org/example/dup", "k"); typ != "u" {
		t.Fatalf("type %q; want the user dir's u", typ)
	}
}

func TestSchemaDefaults(t *testing.T) {
	s, err := LoadSchemas([]string{"testdata/system", "testdata/ext/demo@example.com/schemas"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		dir, key, want string
		ok             bool
	}{
		{"/org/example/interface", "clock-show-weekday", "false", true},
		{"/org/example/interface", "days", "[]", true},
		{"/org/example/interface", "greeting", "'Hello'", true},
		{"/org/example/interface", "close", "['<Super>q']", true},
		{"/org/example/interface", "clock-format", "'12h'", true},
		{"org/example/interface/", "idle-delay", "uint32 900", true},
		{"/org/example/interface/plugin", "active", "false", true},
		{"/org/example/derived", "name", "'derived'", true},
		{"/org/example/derived", "scale", "2.0", true},
		{"/org/example/derived", "sources", "[('xkb', 'de')]", true},
		{"/org/gnome/shell/extensions/demo", "panel-size", "32", true},
		{"/org/example/interface", "typo", "", false},
		{"/org/example/keybinding", "binding", "", false},
		{"/org/unknown", "x", "", false},
	}
	for _, c := range cases {
		if got, ok := s.Default(c.dir, c.key); got != c.want || ok != c.ok {
			t.Errorf("Default(%q, %q) = %q, %v; want %q, %v", c.dir, c.key, got, ok, c.want, c.ok)
		}
	}
	var none *Schemas
	if got, ok := none.Default("/org/example/interface", "days"); got != "" || ok {
		t.Errorf("nil Schemas: Default = %q, %v", got, ok)
	}
}

// Override files apply to the schemas compiled from their own dir, later files in name order winning,
// and a file that does not parse is ignored as a whole.
func TestSchemaOverridePrecedence(t *testing.T) {
	root := t.TempDir()
	write := func(rel, data string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	xml := func(def string) string {
		return `<schemalist><schema id="org.example.dup" path="/org/example/dup/">` +
			`<key name="k" type="i"><default>` + def + `</default></key>` +
			`<key name="j" type="i"><default>` + def + `</default></key>` +
			`<key name="m" type="i"><default>` + def + `</default></key>` +
			`<key name="e" type="i"><default>` + def + `</default></key></schema></schemalist>`
	}
	write("user/dup.gschema.xml", xml("1"))
	write("user/50_a.gschema.override", "[org.example.dup]\nk=10\nj=20\n")
	write("user/90_b.gschema.override", "[org.example.dup]\nk=30\nk=31\ne=\n")
	write("user/99_bad.gschema.override", "m=99\n")
	write("system/dup.gschema.xml", xml("100"))
	write("system/00.gschema.override", "[org.example.dup]\nm=999\n")
	write("vendor/00.gschema.override", "[org.example.dup]\nm=777\n")
	s, err := LoadSchemas([]string{filepath.Join(root, "user"), filepath.Join(root, "system"), filepath.Join(root, "vendor")})
	if err == nil || !strings.Contains(err.Error(), "99_bad.gschema.override") {
		t.Fatalf("want error naming 99_bad.gschema.override, got %v", err)
	}
	for key, want := range map[string]string{"k": "31", "j": "20", "m": "1", "e": "1"} {
		if got, ok := s.Default("/org/example/dup", key); got != want || !ok {
			t.Errorf("Default(%q) = %q, %v; want %q", key, got, ok, want)
		}
	}
}

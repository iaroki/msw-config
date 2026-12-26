package dconf

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"msw/internal/facts"
	"msw/internal/modules"
	"msw/internal/resource"
	"msw/internal/spec"
	"msw/internal/ytree"
)

func testMod(env map[string]string, busFile bool) *Mod {
	m := New()
	m.SchemaDirs = func(string) []string { return []string{filepath.Join("testdata", "schemas")} }
	m.LookPath = func(string) (string, error) { return "/usr/bin/dconf", nil }
	m.Getenv = func(k string) string { return env[k] }
	m.Stat = func(p string) (fs.FileInfo, error) {
		if busFile && p == "/run/user/1000/bus" {
			return nil, nil
		}
		return nil, fs.ErrNotExist
	}
	return m
}

func TestSupported(t *testing.T) {
	linux := facts.Facts{OS: "linux", UID: 1000, Home: "/home/tester"}
	cases := []struct {
		name    string
		facts   facts.Facts
		env     map[string]string
		busFile bool
		noBin   bool
		ok      bool
		reason  string
		cmdEnv  []string
	}{
		{name: "darwin", facts: facts.Facts{OS: "darwin"}, reason: "no dconf on darwin"},
		{name: "no binary", facts: linux, env: map[string]string{busEnv: "unix:path=/x"}, noBin: true, reason: "dconf is not installed"},
		{name: "no bus", facts: linux, reason: "no session bus"},
		{name: "inherited bus", facts: linux, env: map[string]string{busEnv: "unix:path=/x"}, ok: true},
		{name: "fallback bus", facts: linux, busFile: true, ok: true, cmdEnv: []string{busEnv + "=unix:path=/run/user/1000/bus"}},
		{name: "facts bus", facts: facts.Facts{OS: "linux", SessionBus: "unix:path=/b"}, ok: true, cmdEnv: []string{busEnv + "=unix:path=/b"}},
	}
	for _, c := range cases {
		m := testMod(c.env, c.busFile)
		if c.noBin {
			m.LookPath = func(string) (string, error) { return "", errors.New("not found") }
		}
		ok, reason := m.Supported(&modules.Runtime{Facts: c.facts})
		if ok != c.ok || reason != c.reason {
			t.Errorf("%s: Supported = %v, %q; want %v, %q", c.name, ok, reason, c.ok, c.reason)
		}
		if ok && !slices.Equal(m.env, c.cmdEnv) {
			t.Errorf("%s: command env %v, want %v", c.name, m.env, c.cmdEnv)
		}
	}
}

func node(t *testing.T, src string) *ytree.Node {
	t.Helper()
	n, err := ytree.Parse("t.yaml", []byte("v: "+src))
	if err != nil {
		t.Fatal(err)
	}
	return n.Get("v")
}

func planOne(t *testing.T, dir, key string, v *ytree.Node, live string) (*resource.Change, error) {
	t.Helper()
	m := testMod(nil, false)
	rt := &modules.Runtime{Facts: facts.Facts{OS: "linux", Home: "/home/tester"}}
	l := &resource.Live{}
	if live != "" {
		l = &resource.Live{Exists: true, Data: live}
	}
	d := &resource.Desired{Addr: Addr(dir, key), Data: &Data{Dir: dir, Key: key, Value: v}, Sensitive: v.AnySensitive()}
	return m.Plan(context.Background(), rt, &modules.PlanItem{Addr: d.Addr, Desired: d, Live: l})
}

func TestPlanEncodesWithSchemaType(t *testing.T) {
	c, err := planOne(t, "/org/gnome/desktop/session", "idle-delay", node(t, "300"), "")
	if err != nil {
		t.Fatal(err)
	}
	if d := c.Desired.Data.(*Data); d.Encoded != "uint32 300" || d.Type != "u" || c.Detail != "default -> uint32 300" {
		t.Fatalf("encoded %q type %q detail %q", d.Encoded, d.Type, c.Detail)
	}
	c, err = planOne(t, "/org/gnome/desktop/session", "idle-delay", node(t, "300"), "uint32 300")
	if err != nil || c.Action != resource.Adopt || c.NewState.String("previous") != "uint32 300" || c.NewState.String("value") != "uint32 300" {
		t.Fatalf("adopt: %+v, %v", c, err)
	}
	// GSettings ignores an int32 300 where the schema says uint32, so the value is rewritten with its type.
	c, err = planOne(t, "/org/gnome/desktop/session", "idle-delay", node(t, "300"), "300")
	if err != nil || c.Action != resource.Recreate && c.Action != resource.Update || !strings.Contains(c.Detail, "uint32 300") {
		t.Fatalf("wrong live type: %+v, %v", c, err)
	}
	c, err = planOne(t, "/org/gnome/desktop/wm/keybindings", "close", node(t, `["<Alt>q"]`), "[ '<Super>q' ]")
	if err != nil || c.Action != resource.Update || c.Detail != "['<Super>q'] -> ['<Alt>q']" {
		t.Fatalf("update: %+v, %v", c, err)
	}
}

func TestPlanRejectsSensitive(t *testing.T) {
	v := node(t, `"hunter2"`)
	v.Sensitive = true
	if _, err := planOne(t, "/org/example", "token", v, ""); err == nil || !strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("got %v", err)
	}
	list := node(t, `["a", "b"]`)
	list.Items[1].Sensitive = true
	if _, err := planOne(t, "/org/example", "tokens", list, ""); err == nil || !strings.Contains(err.Error(), "command line") {
		t.Fatalf("got %v", err)
	}
}

func TestDesiredSplitsSubdirKeys(t *testing.T) {
	m := testMod(nil, false)
	sp := map[string]map[string]*ytree.Node{"/org/gnome/desktop/input-sources": {"sources/per-window": node(t, "true")}}
	rt := &modules.Runtime{Spec: &spec.Spec{Dconf: sp}}
	ds, err := m.Desired(rt)
	if err != nil {
		t.Fatal(err)
	}
	d := ds.Resources[0].Data.(*Data)
	if ds.Resources[0].Addr.String() != "dconf:/org/gnome/desktop/input-sources/sources/per-window" || d.Dir != "/org/gnome/desktop/input-sources/sources" || d.Key != "per-window" {
		t.Fatalf("got %s %+v", ds.Resources[0].Addr, d)
	}
}

func TestCloseKey(t *testing.T) {
	m := testMod(nil, false)
	s := m.schemaSet(&modules.Runtime{})
	cases := map[string]string{
		"enable_animations":  "enable-animations",
		"enable-animation":   "enable-animations",
		"enable-animatoins":  "enable-animations",
		"enable-animationss": "enable-animations",
		"enabel-animatoins":  "enable-animations",
		"gtk-themes":         "gtk-theme",
		"zzzz":               "",
		"cursor-sise":        "cursor-size",
	}
	for in, want := range cases {
		if got := closeKey(s, "/org/gnome/desktop/interface", in); got != want {
			t.Errorf("closeKey(%q) = %q, want %q", in, got, want)
		}
	}
}

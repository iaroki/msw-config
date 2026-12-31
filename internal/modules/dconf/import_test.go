package dconf

import (
	"context"
	"io"
	"strings"
	"testing"

	"msw/internal/config"
	"msw/internal/facts"
	"msw/internal/modules"
	"msw/internal/runner"
	"msw/internal/spec"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

func TestToYAML(t *testing.T) {
	cases := []struct{ raw, typ, want string }{
		{"true", "b", "true\n"},
		{"'prefer-dark'", "s", "\"prefer-dark\"\n"},
		{"uint32 300", "u", "300\n"},
		{"uint32 300", "", "gvariant: \"uint32 300\"\n"},
		{"1.5", "d", "1.5\n"},
		{"['a', 'b']", "as", "- \"a\"\n- \"b\"\n"},
		{"@as []", "as", "[]\n"},
		{"[('xkb', 'us')]", "a(ss)", "gvariant: \"[('xkb', 'us')]\"\n"},
		{"<'x'>", "v", "gvariant: \"<'x'>\"\n"},
		{"{'a': 'b'}", "a{ss}", "gvariant: \"{'a': 'b'}\"\n"},
	}
	for _, c := range cases {
		n := ToYAML(c.raw, c.typ)
		if got := marshal(n); got != c.want {
			t.Errorf("%s (%s): got %q, want %q", c.raw, c.typ, got, c.want)
		}
		if err := spec.CheckDconfValue(n); err != nil {
			t.Errorf("%s: output fails validation: %v", c.raw, err)
		}
	}
}

func TestIgnore(t *testing.T) {
	ig := NewIgnore(DefaultIgnore, []string{"/org/custom/*"})
	for p, want := range map[string]bool{
		"/org/gnome/nautilus/window-state/maximized":       true,
		"/org/gnome/gedit/state/window/window-size":        true,
		"/org/gtk/settings/file-chooser/sort-column":       true,
		"/org/gnome/desktop/notifications/application/foo": true,
		"/org/custom/anything":                             true,
		"/org/gnome/desktop/interface/color-scheme":        false,
		"/org/gnome/desktop/notifications/show-banners":    false,
	} {
		if ig.Match(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
}

const fullDump = `[org/gnome/desktop/interface]
clock-show-weekday=true
enable-animations=false
cursor-size=24

[org/gnome/nautilus/window-state]
maximized=true

[org/gnome/desktop/input-sources]
sources=[('xkb', 'us'), ('xkb', 'ua')]

[org/custom]
k=uint32 7
`

func importRT() (*modules.Runtime, *runner.Fake) {
	f := &runner.Fake{}
	f.On("dconf dump /", fullDump)
	return &modules.Runtime{Facts: facts.Facts{OS: "linux", Home: "/home/tester"}, Run: f, Config: &config.Config{}}, f
}

func TestImport(t *testing.T) {
	m := testMod(nil, false)
	rt, _ := importRT()
	frag, err := m.Import(context.Background(), rt)
	if err != nil {
		t.Fatal(err)
	}
	got := marshal(frag)
	want := `dconf:
  /org/custom:
    k:
      gvariant: "uint32 7"
  /org/gnome/desktop/input-sources:
    sources:
      gvariant: "[('xkb', 'us'), ('xkb', 'ua')]"
  /org/gnome/desktop/interface:
    clock-show-weekday: true
    cursor-size: 24
`
	if got != want {
		t.Fatalf("import:\n%s", got)
	}
	if n := strings.Join(rt.Notices(), "\n"); !strings.Contains(n, "kept 4 keys; left out 1") || !strings.Contains(n, "and 1 equal to their schema default") {
		t.Fatalf("notice: %q", n)
	}
	rt.Config.Dconf.Ignore = []string{"/org/custom/*"}
	frag, _ = m.Import(context.Background(), rt)
	if strings.Contains(marshal(frag), "custom") {
		t.Fatal("dconf.ignore not applied")
	}
}

func TestParseWatch(t *testing.T) {
	var got []string
	ParseWatch(strings.NewReader("/org/a/x\n  true\n\n/org/a/y\n\n/org/a/z\n  ['a',\n   'b']\n"), func(p, v string) { got = append(got, p+"="+v) })
	if strings.Join(got, ";") != "/org/a/x=true;/org/a/y=;/org/a/z=['a', 'b']" {
		t.Fatal(got)
	}
}

func TestRecord(t *testing.T) {
	m := testMod(nil, false)
	f := &runner.Fake{}
	dumps := []string{
		"[/]\nclock-show-weekday=false\ncursor-size=24\nwindow-width=100\n",
		"[/]\nclock-show-weekday=true\nwindow-width=200\nenable-animations=false\n",
	}
	calls := 0
	f.OnFunc("dconf dump /org/gnome/desktop/interface/", func(runner.Cmd) (runner.Output, error) {
		calls++
		return runner.Output{Stdout: []byte(dumps[min(calls-1, 1)])}, nil
	})
	rt := &modules.Runtime{Facts: facts.Facts{OS: "linux"}, Run: f, Config: &config.Config{}}
	var echoed []string
	var argv []string
	rec, err := m.Record(context.Background(), rt, RecordOptions{
		Dir:  "/org/gnome/desktop/interface",
		Echo: func(p, v string) { echoed = append(echoed, p) },
		Watch: func(_ context.Context, a, _ []string) (io.ReadCloser, func() error, error) {
			argv = a
			return io.NopCloser(strings.NewReader("/org/gnome/desktop/interface/clock-show-weekday\n  true\n\n")), func() error { return nil }, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(argv, " ") != "dconf watch /org/gnome/desktop/interface/" || len(echoed) != 1 {
		t.Fatalf("watch %v, echoed %v", argv, echoed)
	}
	got := marshal(m.Layer(rt, rec))
	if got != "/org/gnome/desktop/interface:\n  clock-show-weekday: true\n  enable-animations: false\n" {
		t.Fatalf("layer:\n%s", got)
	}
	if strings.Join(rec.Reset, ",") != "/org/gnome/desktop/interface/cursor-size" || rec.Ignored != 1 {
		t.Fatalf("reset %v, ignored %d", rec.Reset, rec.Ignored)
	}
}

func marshal(n *ytree.Node) string { return strings.TrimPrefix(string(yamlout.Marshal(n)), "---\n") }

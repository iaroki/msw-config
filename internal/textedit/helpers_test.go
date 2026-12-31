package textedit

import (
	"strings"
	"testing"

	"msw/internal/ytree"
)

func node(t *testing.T, yaml string) *ytree.Node {
	t.Helper()
	n, err := ytree.Parse("t.yaml", []byte("v: "+yaml+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	return n.Get("v")
}

type step struct {
	path  []string
	value string
	unset bool
}

func set(value string, path ...string) step { return step{path: path, value: value} }
func unset(path ...string) step             { return step{path: path, unset: true} }

type golden struct {
	name  string
	in    string
	o     Options
	steps []step
	want  string
}

func apply(t *testing.T, f Format, o Options, in string, steps []step) string {
	t.Helper()
	d, err := Parse(f, []byte(in), o)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.unset {
			err = d.Unset(s.path)
		} else {
			err = d.Set(s.path, node(t, s.value))
		}
		if err != nil {
			t.Fatalf("%v: %v", s.path, err)
		}
	}
	return string(d.Bytes())
}

func runGoldens(t *testing.T, f Format, cases []golden) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := apply(t, f, c.o, c.in, c.steps)
			if out != c.want {
				t.Fatalf("got:\n%s\nwant:\n%s\n(%q)", out, c.want, out)
			}
			if again := apply(t, f, c.o, out, c.steps); again != out {
				t.Errorf("re-applying changed the output:\n%s", again)
			}
			d, err := Parse(f, []byte(out), c.o)
			if err != nil {
				t.Fatal(err)
			}
			final := map[string]step{}
			for _, s := range c.steps {
				final[strings.Join(s.path, "\x00")] = s
			}
			for _, s := range final {
				raw, ok := d.Get(s.path)
				switch {
				case s.unset && ok:
					t.Errorf("%v: still present as %q", s.path, raw)
				case !s.unset && (!ok || !Equal(f, raw, node(t, s.value))):
					t.Errorf("%v: Get = %q, %v; want a value equal to %s", s.path, raw, ok, s.value)
				}
			}
		})
	}
}

func setErr(t *testing.T, f Format, o Options, in string, s step) error {
	t.Helper()
	d, err := Parse(f, []byte(in), o)
	if err != nil {
		return err
	}
	if s.unset {
		err = d.Unset(s.path)
	} else {
		err = d.Set(s.path, node(t, s.value))
	}
	return err
}

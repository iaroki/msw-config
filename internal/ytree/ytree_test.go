package ytree

import (
	"strings"
	"testing"
)

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"a: 1\na: 2\n":        `f.yaml:2: duplicate key "a" (first defined at line 1)`,
		"a: True\n":           `f.yaml:1: boolean "True" must be written as true`,
		"a: 1\n---\nb: 2\n":   "multiple YAML documents are not supported",
		"<<: {a: 1}\n":        "merge keys (<<) are not supported",
		"a: *nope\n":          "unknown alias *nope",
		"a: \"unterminated\n": "f.yaml: [1:4]",
	}
	for in, want := range cases {
		if _, err := Parse("f.yaml", []byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want %q, got %v", in, want, err)
		}
	}
}

func TestParseScalars(t *testing.T) {
	n, err := Parse("f.yaml", []byte("# c\n---\na: 0644\nb: \"0644\"\nc: 12\nd: !!str 5\ne: &x\n  - 1\nf: *x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a := n.Get("a"); !a.Octal || a.Value != "0644" {
		t.Errorf("octal literal: %+v", a)
	}
	if b := n.Get("b"); b.Octal || !b.Quoted || !b.IsString() {
		t.Errorf("quoted string: %+v", b)
	}
	if c := n.Get("c"); c.Type != IntType || c.Pos.String() != "f.yaml:5" {
		t.Errorf("int: %+v", c)
	}
	if d := n.Get("d"); !d.IsString() {
		t.Errorf("!!str: %+v", d)
	}
	n.Get("f").Items[0].Value = "changed"
	if n.Get("e").Items[0].Value != "1" {
		t.Error("an alias must be a copy of its anchor")
	}
	for _, in := range []string{"", "# only a comment\n", "---\n"} {
		if n, err := Parse("f.yaml", []byte(in)); err != nil || !n.IsNull() {
			t.Errorf("%q: want null, got %v %v", in, n, err)
		}
	}
}

func TestLookup(t *testing.T) {
	n, err := Parse("f.yaml", []byte("a:\n  - b: \"x\"\n  - \"y\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{"a.0.b": "x", "a.1": "y", "a.2": "", "a.x": "", "a.0.b.c": "", "z": ""}
	for p, want := range cases {
		got := n.Lookup(strings.Split(p, ".")...)
		if (want == "") != (got == nil) || got != nil && got.Value != want {
			t.Errorf("%s: want %q, got %+v", p, want, got)
		}
	}
	var nilNode *Node
	if nilNode.Lookup("a") != nil || nilNode.Lookup() != nil {
		t.Error("lookup on nil must return nil")
	}
}

func TestDecode(t *testing.T) {
	type item struct {
		Name string `json:"name"`
		Pos  Pos    `json:"-" ytree:"pos"`
	}
	type doc struct {
		Items []item          `json:"items"`
		Flags map[string]bool `json:"flags,omitempty"`
		Count int             `json:"count"`
	}
	cases := map[string]string{
		"items:\n  - name: \"a\"\n    bogus: 1\n": `f.yaml:3: items.0: unknown key "bogus" (allowed: name)`,
		"flags:\n  x: \"yes\"\n":                  "f.yaml:2: flags.x: expected true or false, got string",
		"count: \"3\"\n":                          "f.yaml:1: count: expected integer, got string",
		"items: \"a\"\n":                          "f.yaml:1: items: expected list, got string",
	}
	for in, want := range cases {
		n, err := Parse("f.yaml", []byte(in))
		if err != nil {
			t.Fatal(err)
		}
		var d doc
		if err := Decode(n, &d); err == nil || err.Error() != want {
			t.Errorf("%q: want %q, got %v", in, want, err)
		}
	}
	n, _ := Parse("f.yaml", []byte("items:\n  - name: \"a\"\ncount: 2\n"))
	var d doc
	if err := Decode(n, &d); err != nil || d.Count != 2 || d.Items[0].Name != "a" || d.Items[0].Pos.Line != 2 {
		t.Fatalf("decode: %+v %v", d, err)
	}
}

func TestFromValueOmit(t *testing.T) {
	type inner struct {
		A string `json:"a,omitempty"`
	}
	type outer struct {
		Z inner  `json:"z,omitzero"`
		E string `json:"e,omitempty"`
		K int    `json:"k"`
	}
	if got := FromValue(outer{}).Keys(); len(got) != 1 || got[0] != "k" {
		t.Fatalf("keys: %v", got)
	}
	if got := FromValue(outer{Z: inner{A: "x"}}).Lookup("z", "a"); got == nil || got.Value != "x" {
		t.Fatalf("non-zero omitzero field dropped: %v", got)
	}
}

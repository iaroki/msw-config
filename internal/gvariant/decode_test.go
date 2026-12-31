package gvariant

import (
	"strconv"
	"strings"
	"testing"

	"msw/internal/ytree"
)

func flow(n *ytree.Node) string {
	switch {
	case n.IsSeq():
		parts := make([]string, len(n.Items))
		for i, it := range n.Items {
			parts[i] = flow(it)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case n.IsMap():
		parts := make([]string, len(n.Entries))
		for i, e := range n.Entries {
			parts[i] = strconv.Quote(e.Key) + ": " + flow(e.Value)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case n.IsString():
		return strconv.Quote(n.Value)
	}
	return n.Value
}

func checkRoundTrip(t *testing.T, n *ytree.Node, text, typ string) {
	t.Helper()
	enc, err := Encode(n, typ)
	if err != nil {
		t.Fatalf("Encode(%s, %q): %v", flow(n), typ, err)
	}
	if typ == "" && !Equal(enc, text) || typ != "" && !EqualAs(enc, text, typ) {
		t.Fatalf("Encode(%s, %q) = %q; not equal to %q", flow(n), typ, enc, text)
	}
	again, err := Encode(yamlValue(t, flow(n)), typ)
	if err != nil || again != enc {
		t.Fatalf("YAML %s encodes as %q, %v; want %q", flow(n), again, err, enc)
	}
}

func TestDecode(t *testing.T) {
	cases := []struct{ text, typ, want string }{
		{"true", "", "true"},
		{"false", "b", "false"},
		{"5", "", "5"},
		{"-3", "i", "-3"},
		{"uint32 5", "", "5"},
		{"uint32 300", "u", "300"},
		{"@u 7", "u", "7"},
		{"int64 -1", "", "-1"},
		{"int64 -1", "x", "-1"},
		{"int64 5000000000", "", "5000000000"},
		{"byte 0x10", "", "16"},
		{"byte 0x10", "y", "16"},
		{"int16 -7", "n", "-7"},
		{"uint16 7", "q", "7"},
		{"uint64 18446744073709551615", "t", "18446744073709551615"},
		{"0x10", "", "16"},
		{"1.0", "", "1.0"},
		{"1.0", "d", "1.0"},
		{"1.5", "d", "1.5"},
		{"double 2", "", "2.0"},
		{"@d 2", "d", "2.0"},
		{"1e3", "", "1000.0"},
		{"1e21", "d", "1.0e+21"},
		{"0.00001", "d", "1.0e-05"},
		{"-0.0", "d", "-0.0"},
		{"inf", "", ".inf"},
		{"-inf", "d", "-.inf"},
		{"nan", "d", ".nan"},
		{"'x'", "s", `"x"`},
		{"''", "s", `""`},
		{`"it's"`, "", `"it's"`},
		{`'it\'s'`, "s", `"it's"`},
		{`'tab\there\nline'`, "s", `"tab\there\nline"`},
		{`'\u00e9\U0001F600'`, "", `"é😀"`},
		{"'true'", "s", `"true"`},
		{"'5'", "", `"5"`},
		{"objectpath '/org/a'", "o", `"/org/a"`},
		{"objectpath '/org/a'", "", `"/org/a"`},
		{"signature 'as'", "g", `"as"`},
		{"['<Alt>q']", "as", `["<Alt>q"]`},
		{"  [ 'a' ,\"b\" ]  ", "", `["a", "b"]`},
		{"@as []", "", "[]"},
		{"@as []", "as", "[]"},
		{"[]", "ai", "[]"},
		{"@av []", "av", "[]"},
		{"[uint32 1, 2]", "au", "[1, 2]"},
		{"[uint32 1, 2]", "", "[1, 2]"},
		{"[1, 2.5]", "", "[1.0, 2.5]"},
		{"@ad [1, 2]", "ad", "[1.0, 2.0]"},
		{"[[], ['a']]", "", `[[], ["a"]]`},
		{"[true, false]", "ab", "[true, false]"},
		{"[byte 1, byte 0xff]", "ay", "[1, 255]"},
		{"{'a': 'x', 'b': 'y'}", "a{ss}", `{"a": "x", "b": "y"}`},
		{"{'b': 1, 'a': 2}", "a{si}", `{"b": 1, "a": 2}`},
		{"{'a': ['x'], 'b': []}", "a{sas}", `{"a": ["x"], "b": []}`},
		{"{objectpath '/a': 1}", "a{oi}", `{"/a": 1}`},
		{"@a{ss} {}", "a{ss}", "{}"},
		{"{}", "a{sv}", "{}"},
		{"{'k', uint32 1}", "{su}", `{"k": 1}`},
		{"('xkb', 'us')", "(ss)", `["xkb", "us"]`},
		{"('a',)", "(s)", `["a"]`},
		{"()", "()", "[]"},
		{"(1, 'a', 2.5, true)", "(isdb)", `[1, "a", 2.5, true]`},
		{"[('xkb', 'us'), ('xkb', 'ua+winkeys')]", "a(ss)", `[["xkb", "us"], ["xkb", "ua+winkeys"]]`},
		{"{'a': ('x', 1)}", "a{s(si)}", `{"a": ["x", 1]}`},
	}
	for _, c := range cases {
		t.Run(c.typ+" "+c.text, func(t *testing.T) {
			n, err := Decode(c.text, c.typ)
			if err != nil {
				t.Fatal(err)
			}
			if got := flow(n); got != c.want {
				t.Fatalf("Decode(%q, %q) = %s; want %s", c.text, c.typ, got, c.want)
			}
			checkRoundTrip(t, n, c.text, c.typ)
		})
	}
}

func TestDecodeKinds(t *testing.T) {
	cases := []struct {
		text string
		kind ytree.ScalarType
	}{
		{"true", ytree.BoolType},
		{"uint32 1", ytree.IntType},
		{"1.0", ytree.FloatType},
		{"'1'", ytree.StringType},
		{"'true'", ytree.StringType},
	}
	for _, c := range cases {
		n, err := Decode(c.text, "")
		if err != nil || !n.IsScalar() || n.Type != c.kind {
			t.Errorf("Decode(%q) = %+v, %v; want scalar of type %d", c.text, n, err, c.kind)
		}
	}
}

func TestDecodeErrors(t *testing.T) {
	cases := []struct{ text, typ, err string }{
		{"<1>", "", "variants are not supported"},
		{"<1>", "v", "variants are not supported"},
		{"{'a': <1>}", "a{sv}", "variants are not supported"},
		{"[<1>]", "", "variants are not supported"},
		{"b'abc'", "", "bytestrings are not supported"},
		{"b'abc'", "ay", "bytestrings are not supported"},
		{"just 5", "", "maybe values are not supported"},
		{"nothing", "", "maybe values are not supported"},
		{"@mi 5", "", "maybe values are not supported"},
		{"@ms nothing", "ms", "maybe values are not supported"},
		{"5", "mi", "maybe values are not supported"},
		{"[just 1, nothing]", "", "maybe values are not supported"},
		{"{1: 'a'}", "", "dict keys of type i are not supported"},
		{"{true: 'a'}", "a{bs}", "dict keys of type b are not supported"},
		{"@a{is} {}", "a{is}", "dict keys of type i are not supported"},
		{"{'a': 1}", "", "a map needs a schema type"},
		{"@a{ss} {}", "", "a map needs a schema type"},
		{"('xkb', 'us')", "", "encodes back as ['xkb', 'us']"},
		{"[('xkb', 'us')]", "", "encodes back as [['xkb', 'us']]"},
		{"(1, 'a')", "", "list mixes int and string"},
		{"()", "", "encodes back as @as []"},
		{"handle 1", "h", "type h is not supported"},
		{"byte 300", "y", "out of range"},
		{"{'a': 1, 'a': 2}", "a{si}", `duplicate dict key "a"`},
		{"", "", "unexpected end of input"},
		{"[1,", "", "unexpected end of input"},
		{"foo", "", `unknown keyword "foo"`},
		{"'abc", "", "unterminated string"},
		{"[1] x", "", "unexpected"},
		{"[1, 'a']", "", "do not match"},
		{"5", "s", "has type i, not s"},
		{"1", "d", "has type i, not d"},
		{"'/a'", "o", "has type s, not o"},
		{"5", "zz", "invalid GVariant type"},
		{"5", "ii", "invalid GVariant type"},
	}
	for _, c := range cases {
		n, err := Decode(c.text, c.typ)
		if err == nil || !strings.Contains(err.Error(), c.err) {
			got := "<nil>"
			if n != nil {
				got = flow(n)
			}
			t.Errorf("Decode(%q, %q) = %s, %v; want error containing %q", c.text, c.typ, got, err, c.err)
		}
	}
}

// Every value Encode writes decodes back to YAML that encodes the same way, except the kinds Decode leaves raw.
func TestDecodeEncodeCases(t *testing.T) {
	raw := map[string]string{
		` {gvariant: "[('xkb', 'us'), ('xkb', 'ua+winkeys')]"}`: "encodes back as",
		`a{sv} {a: 1, b: "x"}`: "variants",
		"mi null":              "maybe",
		`ms "x"`:               "maybe",
		"v 5":                  "variants",
		"a{ias} {1: [a]}":      "dict keys",
	}
	seen := map[string]bool{}
	for _, c := range encodeCases {
		if c.err != "" {
			continue
		}
		name := c.typ + " " + c.yaml
		t.Run(name, func(t *testing.T) {
			n, err := Decode(c.want, c.typ)
			if want, ok := raw[name]; ok {
				seen[name] = true
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("Decode(%q, %q) = %v, %v; want error containing %q", c.want, c.typ, n, err, want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Decode(%q, %q): %v", c.want, c.typ, err)
			}
			checkRoundTrip(t, n, c.want, c.typ)
			if strings.Contains(c.yaml, "gvariant") {
				return
			}
			if enc, _ := Encode(n, c.typ); enc != c.want {
				t.Fatalf("Decode(%q, %q) = %s encodes as %q; want %q", c.want, c.typ, flow(n), enc, c.want)
			}
		})
	}
	for name := range raw {
		if !seen[name] {
			t.Errorf("no encode case %q", name)
		}
	}
}

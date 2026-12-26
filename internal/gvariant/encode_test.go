package gvariant

import (
	"strings"
	"testing"

	"msw/internal/ytree"
)

func yamlValue(t *testing.T, src string) *ytree.Node {
	t.Helper()
	n, err := ytree.Parse("test.yaml", []byte("v: "+src))
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	return n.Get("v")
}

var encodeCases = []struct {
	yaml, typ, want, err string
}{
	{yaml: "true", want: "true"},
	{yaml: "false", want: "false"},
	{yaml: "5", want: "5"},
	{yaml: "-3", want: "-3"},
	{yaml: "5000000000", want: "int64 5000000000"},
	{yaml: "1.5", want: "1.5"},
	{yaml: "1.0", want: "1.0"},
	{yaml: "1.5e3", want: "1500.0"},
	{yaml: ".inf", want: "inf"},
	{yaml: `"nothing"`, want: "'nothing'"},
	{yaml: `"it's"`, want: `'it\'s'`},
	{yaml: `"a\\b"`, want: `'a\\b'`},
	{yaml: `"line\nnext\ttab"`, want: `'line\nnext\ttab'`},
	{yaml: `"\x01"`, want: `'\u0001'`},
	{yaml: `"привіт"`, want: `'привіт'`},
	{yaml: `["<Alt>q"]`, want: `['<Alt>q']`},
	{yaml: `["a", "b"]`, want: `['a', 'b']`},
	{yaml: "[1, 2]", want: "[1, 2]"},
	{yaml: "[1, 2.5]", want: "[1.0, 2.5]"},
	{yaml: "[1, 5000000000]", want: "[int64 1, int64 5000000000]"},
	{yaml: "[true, false]", want: "[true, false]"},
	{yaml: "[]", want: "@as []"},
	{yaml: `[[], ["a"]]`, want: `[@as [], ['a']]`},
	{yaml: `{gvariant: "[('xkb', 'us'), ('xkb', 'ua+winkeys')]"}`, want: "[('xkb', 'us'), ('xkb', 'ua+winkeys')]"},
	{yaml: `[{gvariant: "uint32 1"}, 2]`, want: "[uint32 1, 2]"},
	{yaml: `[1, "a"]`, err: "list mixes int and string"},
	{yaml: "{a: 1}", err: "schema type"},
	{yaml: "null", err: "null"},
	{yaml: "{gvariant: 1}", err: "single string"},
	{yaml: `{gvariant: "1", x: 2}`, err: "single string"},

	{yaml: "true", typ: "b", want: "true"},
	{yaml: `"true"`, typ: "b", err: `expected bool for GVariant type "b", got string`},
	{yaml: `"x"`, typ: "s", want: "'x'"},
	{yaml: `["x"]`, typ: "s", err: `expected string for GVariant type "s", got list`},
	{yaml: "5", typ: "s", err: "got int"},
	{yaml: "5", typ: "i", want: "5"},
	{yaml: "3000000000", typ: "i", err: "out of range"},
	{yaml: "1.5", typ: "i", err: "got float"},
	{yaml: "5", typ: "d", want: "5.0"},
	{yaml: "1.25", typ: "d", want: "1.25"},
	{yaml: `"5"`, typ: "d", err: "expected number"},
	{yaml: "5", typ: "u", want: "uint32 5"},
	{yaml: "-1", typ: "u", err: "out of range"},
	{yaml: "5", typ: "t", want: "uint64 5"},
	{yaml: "18446744073709551615", typ: "t", want: "uint64 18446744073709551615"},
	{yaml: "5", typ: "x", want: "int64 5"},
	{yaml: "5", typ: "n", want: "int16 5"},
	{yaml: "70000", typ: "n", err: "out of range"},
	{yaml: "5", typ: "q", want: "uint16 5"},
	{yaml: "5", typ: "y", want: "byte 0x05"},
	{yaml: "255", typ: "y", want: "byte 0xff"},
	{yaml: "300", typ: "y", err: "out of range"},
	{yaml: "5", typ: "h", err: "not supported"},
	{yaml: `"/org/a"`, typ: "o", want: "objectpath '/org/a'"},
	{yaml: `"as"`, typ: "g", want: "signature 'as'"},
	{yaml: "[]", typ: "as", want: "@as []"},
	{yaml: "[]", typ: "ai", want: "@ai []"},
	{yaml: `["<Super>q"]`, typ: "as", want: "['<Super>q']"},
	{yaml: "[1, 2]", typ: "au", want: "[uint32 1, uint32 2]"},
	{yaml: "[1, 2]", typ: "ad", want: "[1.0, 2.0]"},
	{yaml: `"x"`, typ: "as", err: "expected list"},
	{yaml: "null", typ: "mi", want: "@mi nothing"},
	{yaml: `"x"`, typ: "ms", want: "just 'x'"},
	{yaml: "5", typ: "v", want: "<5>"},
	{yaml: `{a: 1, b: "x"}`, typ: "a{sv}", want: "{'a': <1>, 'b': <'x'>}"},
	{yaml: "{}", typ: "a{sv}", want: "@a{sv} {}"},
	{yaml: "{1: [a]}", typ: "a{ias}", want: "{1: ['a']}"},
	{yaml: "{x: a}", typ: "a{is}", err: `key "x"`},
	{yaml: "{k: 1}", typ: "{su}", want: "{'k', uint32 1}"},
	{yaml: `["xkb", "us"]`, typ: "(ss)", want: "('xkb', 'us')"},
	{yaml: `[["xkb", "us"], ["xkb", "ua"]]`, typ: "a(ss)", want: "[('xkb', 'us'), ('xkb', 'ua')]"},
	{yaml: `["a"]`, typ: "(s)", want: "('a',)"},
	{yaml: `["a"]`, typ: "(ss)", err: "expected a list of 2 items"},
	{yaml: `[["a", 1]]`, typ: "a(ss)", err: "[0]: [1]: expected string"},
	{yaml: `{gvariant: "uint32 7"}`, typ: "u", want: "uint32 7"},
	{yaml: `{gvariant: "7"}`, typ: "u", err: `"7" has type i, not u`},
	{yaml: `[{gvariant: "uint32 1"}, 2]`, typ: "au", want: "[uint32 1, uint32 2]"},
	{yaml: `{gvariant: "[1,"}`, typ: "ai", err: "unexpected end of input"},
	{yaml: "5", typ: "zz", err: "invalid GVariant type"},
	{yaml: "5", typ: "ii", err: "invalid GVariant type"},
}

func TestEncode(t *testing.T) {
	for _, c := range encodeCases {
		t.Run(c.typ+" "+c.yaml, func(t *testing.T) {
			got, err := Encode(yamlValue(t, c.yaml), c.typ)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("got %q, %v; want error containing %q", got, err, c.err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
			if _, err := Normalize(got); err != nil {
				t.Fatalf("encoded %q does not parse: %v", got, err)
			}
		})
	}
}

func TestEncodeMatchesDump(t *testing.T) {
	cases := []struct{ yaml, typ, dump string }{
		{"300", "u", "uint32 300"},
		{"[]", "", "@as []"},
		{`["<Alt>q"]`, "", "['<Alt>q']"},
		{`"it's"`, "s", `"it's"`},
		{"1", "d", "1.0"},
		{"[[xkb, us], [xkb, ua+winkeys]]", "a(ss)", "[('xkb', 'us'), ('xkb', 'ua+winkeys')]"},
		{"{a: true}", "a{sv}", "{'a': <true>}"},
	}
	for _, c := range cases {
		got, err := Encode(yamlValue(t, c.yaml), c.typ)
		if err != nil || !Equal(got, c.dump) {
			t.Errorf("Encode(%s, %q) = %q, %v; not equal to dump %q", c.yaml, c.typ, got, err, c.dump)
		}
	}
}

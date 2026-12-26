package gvariant

import "testing"

func TestNormalize(t *testing.T) {
	cases := []struct{ in, want string }{
		{"@as []", "[]"},
		{"[ ( 'xkb' ,\"us\" ) ]", "[('xkb', 'us')]"},
		{"uint32 300", "300"},
		{"byte 0xff", "255"},
		{"int16 -7", "-7"},
		{"0755", "493"},
		{"uint64 18446744073709551615", "18446744073709551615"},
		{"1.50", "1.5"},
		{"1e3", "1000.0"},
		{"double 2", "2.0"},
		{"-inf", "-inf"},
		{`"it's"`, `'it\'s'`},
		{`'tab\there'`, `'tab\there'`},
		{`'\u00e9\U0001F600'`, "'é😀'"},
		{"@a{sv} {}", "{}"},
		{"{'a': <@as []>, 'b':<uint32 1>}", "{'a': <[]>, 'b': <1>}"},
		{"{ 'k' , 1 }", "{'k', 1}"},
		{"(1)", "(1,)"},
		{"( )", "()"},
		{"@mi 5", "just 5"},
		{"@mmi 5", "just just 5"},
		{"@mmi just nothing", "just nothing"},
		{"@ms nothing", "nothing"},
		{"just <true>", "just <true>"},
		{"b\"a'\\001\"", `b'a\'\001'`},
		{"objectpath '/org/a'", "'/org/a'"},
		{"[1, 2,]", "[1, 2]"},
	}
	for _, c := range cases {
		got, err := Normalize(c.in)
		if err != nil || got != c.want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}

func TestNormalizeErrors(t *testing.T) {
	for _, in := range []string{"", "[1,", "'abc", "foo", "[1] x", "@zz 1", "{'a': 1", "0x", "'\\u12'", "<1"} {
		if got, err := Normalize(in); err == nil {
			t.Errorf("Normalize(%q) = %q; want error", in, got)
		}
	}
}

// Integers and doubles stay distinct: 1 equals 1.0 only when context types it as a double.
func TestEqual(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"[ '<Alt>q' ]", "['<Alt>q']", true},
		{"@as []", "[]", true},
		{"uint32 0", "0", true},
		{`"x"`, "'x'", true},
		{"[('xkb', 'us'), ('xkb', 'ua+winkeys')]", "[ ( 'xkb','us' ),\n('xkb' , 'ua+winkeys')]", true},
		{"byte 0x05", "5", true},
		{"0x10", "16", true},
		{"int64 -3", "-3", true},
		{"objectpath '/a'", "'/a'", true},
		{"signature 'as'", "'as'", true},
		{"1.0", "1.00", true},
		{"1e3", "1000.0", true},
		{"double 1", "1.0", true},
		{"@d 1", "1.0", true},
		{"@ad [1, 2]", "[1.0, 2.0]", true},
		{"[1, 2.5]", "[1.0, 2.5]", true},
		{"(1, 2.5)", "@(dd) (1, 2.5)", false},
		{"@(dd) (1, 2.5)", "(1.0, 2.5)", true},
		{`"it's"`, `'it\'s'`, true},
		{`'\u00e9'`, "'é'", true},
		{"{'a': <1>, 'b': <'x'>}", `{"a":<int32 1>,"b":<"x">}`, true},
		{"@a{sd} {'a': 1}", "{'a': 1.0}", true},
		{"@mi 5", "just 5", true},
		{"@ms nothing", "nothing", true},
		{"(1,)", "(1)", true},
		{" true ", "true", true},
		{`b'abc'`, `b"abc"`, true},
		{"not gvariant", "  not gvariant ", true},
		{"1", "1.0", false},
		{"'a'", "'b'", false},
		{"['a', 'b']", "['b', 'a']", false},
		{"true", "false", false},
		{"(1, 2)", "[1, 2]", false},
		{"{'a': 1}", "{'a', 1}", false},
		{"nothing", "just nothing", false},
		{"not gvariant", "not  gvariant", false},
		{"'x", "'x'", false},
		{"[({}, 1), ({}, 2.5)]", "[({}, 1.0), ({}, 2.5)]", true},
		{"[@mb nothing, true]", "[@mb nothing, just true]", true},
		{"{'a': @ms 'x', 'b': 'y'}", "{'a': just 'x', 'b': just 'y'}", true},
		{"[nothing, true]", "[nothing, false]", false},
	}
	for _, c := range cases {
		if got := Equal(c.a, c.b); got != c.want {
			na, ea := Normalize(c.a)
			nb, eb := Normalize(c.b)
			t.Errorf("Equal(%q, %q) = %v; want %v (normalized %q %v / %q %v)", c.a, c.b, got, c.want, na, ea, nb, eb)
		}
	}
}

func TestNormalizeAs(t *testing.T) {
	cases := []struct{ in, typ, want string }{
		{"300", "", "300"},
		{"uint32 300", "", "uint32 300"},
		{"@u 300", "u", "uint32 300"},
		{"byte 0x2c", "", "byte 44"},
		{"[]", "as", "@as []"},
		{"@as []", "", "@as []"},
		{"['a']", "as", "['a']"},
		{"[uint32 1, 2]", "", "@au [1, 2]"},
		{"[1, 2.5]", "", "[1.0, 2.5]"},
		{"[objectpath '/a', '/b']", "ao", "@ao ['/a', '/b']"},
		{"{'a': <uint32 1>, 'b': <1>, 'c': <@as []>}", "a{sv}", "{'a': <uint32 1>, 'b': <1>, 'c': <@as []>}"},
		{"{'a': 1, 'b': 2.5}", "", "{'a': 1.0, 'b': 2.5}"},
		{"@ms nothing", "", "@ms nothing"},
		{"just 'x'", "ms", "just 'x'"},
		{"(1, 'a')", "(is)", "(1, 'a')"},
		{"@(uu) (1, 2)", "", "@(uu) (1, 2)"},
		{"1.50", "d", "1.5"},
		{"-inf", "d", "-inf"},
		{"({}, 1.5)", "(a{sv}d)", "@(a{sv}d) ({}, 1.5)"},
		{"{'a': {}}", "a{sa{sv}}", "@a{sa{sv}} {'a': {}}"},
		{"true", "mb", "just true"},
		{"[@mb nothing, true]", "", "[nothing, just true]"},
		{"just just 1", "mmi", "just just 1"},
	}
	for _, c := range cases {
		got, err := NormalizeAs(c.in, c.typ)
		if err != nil || got != c.want {
			t.Errorf("NormalizeAs(%q, %q) = %q, %v; want %q", c.in, c.typ, got, err, c.want)
		}
		if again, err := NormalizeAs(got, c.typ); err != nil || again != got {
			t.Errorf("NormalizeAs(%q) is not stable: %q, %v", got, again, err)
		}
	}
	for _, c := range []struct{ in, typ string }{{"300", "u"}, {"'x'", "o"}, {"[1, 'a']", ""}, {"<1", ""}, {"@u 'x'", ""}, {"1.5", "i"}, {"1", "d"}, {"just true", "b"}, {"@b just true", ""}, {"@ab [just true]", ""}, {"@a{sb} {'a': just true}", ""}} {
		if got, err := NormalizeAs(c.in, c.typ); err == nil {
			t.Errorf("NormalizeAs(%q, %q) = %q; want error", c.in, c.typ, got)
		}
	}
}

// A live value of the wrong type never equals the desired one, so msw rewrites it with the schema type.
func TestEqualAs(t *testing.T) {
	cases := []struct {
		a, b, typ string
		want      bool
	}{
		{"uint32 300", "300", "u", false},
		{"uint32 300", "@u  300", "u", true},
		{"@as []", "[]", "as", true},
		{"['<Alt>q']", "[ '<Alt>q' ]", "as", true},
		{"objectpath '/a'", "'/a'", "o", false},
		{"{'a': <uint32 1>}", "{'a': <1>}", "a{sv}", false},
		{"{'a': <1>}", `{"a": <int32 1>}`, "a{sv}", true},
		{"1.0", "1", "d", false},
		{"int64 5", "5", "", false},
		{"'x'", `"x"`, "", true},
		{"[('xkb', 'us')]", "[ ( 'xkb' ,\"us\" ) ]", "a(ss)", true},
	}
	for _, c := range cases {
		if got := EqualAs(c.a, c.b, c.typ); got != c.want {
			t.Errorf("EqualAs(%q, %q, %q) = %v; want %v", c.a, c.b, c.typ, got, c.want)
		}
	}
}

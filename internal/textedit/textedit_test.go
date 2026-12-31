package textedit

import (
	"strings"
	"testing"
)

func TestEqual(t *testing.T) {
	cases := []struct {
		f     Format
		raw   string
		value string
		want  bool
	}{
		{INI, "suspend", "suspend", true},
		{INI, "  suspend ", "suspend", true},
		{INI, "Suspend", "suspend", false},
		{INI, "true", "true", true},
		{INI, "True", "true", false},
		{INI, "10", "10", true},
		{INI, "10", `"10"`, true},
		{INI, "010", "10", false},
		{KV, `"quiet splash"`, "quiet splash", false},
		{KV, `"quiet splash"`, `'"quiet splash"'`, true},
		{KV, `" padded "`, `" padded "`, true},
		{KV, "", "null", true},
		{KV, "a", "[a]", false},
		{Text, "x", "x", true},
		{TOML, `"a"`, "a", true},
		{TOML, `'a'`, "a", true},
		{TOML, `"a\tb"`, `"a\tb"`, true},
		{TOML, "\"\"\"\nline\\\n   two\"\"\"", "linetwo", true},
		{TOML, "'''\nraw\\n'''", `'raw\n'`, true},
		{TOML, "1_000", "1000", true},
		{TOML, "0x10", "16", true},
		{TOML, "0o10", "8", true},
		{TOML, "0b11", "3", true},
		{TOML, "1", `"1"`, false},
		{TOML, "1.0", "1", false},
		{TOML, "1.0", "1.0", true},
		{TOML, "1e3", "1000.0", true},
		{TOML, "inf", ".inf", true},
		{TOML, "-inf", "-.inf", true},
		{TOML, "nan", ".nan", true},
		{TOML, "true", "true", true},
		{TOML, "true", `"true"`, false},
		{TOML, "[1, 2]", "[1, 2]", true},
		{TOML, "[\n  1, # one\n  2,\n]", "[1, 2]", true},
		{TOML, "[1, 2]", "[2, 1]", false},
		{TOML, `[["a"], [1]]`, `[[a], [1]]`, true},
		{TOML, `{ a = 1, b.c = "x" }`, `{a: 1, b: {c: x}}`, true},
		{TOML, "1979-05-27T07:32:00Z", "1979-05-27T07:32:00Z", true},
		{TOML, "1979-05-27", `"1979-05-27"`, true},
		{TOML, "garbage", "garbage", false},
		{TOML, "1", "null", false},
		{JSON, "14", "14", true},
		{JSON, "14.0", "14", true},
		{JSON, "1e2", "100", true},
		{JSON, `"14"`, "14", false},
		{JSON, `"a"`, "a", true},
		{JSON, "null", "null", true},
		{JSON, "true", "true", true},
		{JSON, "true", `"true"`, false},
		{JSON, "[1, 2, ]", "[1, 2]", true},
		{JSON, `{"b": 2, "a": 1}`, "{a: 1, b: 2}", true},
		{JSON, "{\n  // c\n  \"a\": [1], /* x */\n}", "{a: [1]}", true},
		{JSON, `{"a": 1}`, "{a: 1, b: 2}", false},
		{JSON, `{"a": 1} 2`, "{a: 1}", false},
		{JSON, "1", ".inf", false},
		{JSON, "nope", "nope", false},
	}
	for _, c := range cases {
		if got := Equal(c.f, c.raw, node(t, c.value)); got != c.want {
			t.Errorf("Equal(%s, %q, %s) = %v, want %v", c.f, c.raw, c.value, got, c.want)
		}
	}
}

func TestRender(t *testing.T) {
	cases := []struct {
		f     Format
		value string
		want  string
	}{
		{INI, "true", "true"},
		{INI, "10", "10"},
		{INI, "1.5", "1.5"},
		{INI, "a b", "a b"},
		{INI, `" a"`, `" a"`},
		{INI, "null", ""},
		{KV, "0644", "0644"},
		{KV, `"x"`, "x"},
		{Text, "x", "x"},
		{TOML, "x", `"x"`},
		{TOML, `"a\"b\\c\n"`, `"a\"b\\c\n"`},
		{TOML, `"\x01"`, `"\u0001"`},
		{TOML, `"ü"`, `"ü"`},
		{TOML, "10", "10"},
		{TOML, "1.5", "1.5"},
		{TOML, "1.0e+3", "1.0e+3"},
		{TOML, ".5", "0.5"},
		{TOML, ".inf", "inf"},
		{TOML, ".nan", "nan"},
		{TOML, "true", "true"},
		{TOML, "[1, a, true]", `[1, "a", true]`},
		{TOML, "[]", "[]"},
		{JSON, "x", `"x"`},
		{JSON, `"<&>"`, `"<&>"`},
		{JSON, "10", "10"},
		{JSON, ".5", "0.5"},
		{JSON, "null", "null"},
		{JSON, "{b: 1, a: [1, {c: d}]}", `{"b":1,"a":[1,{"c":"d"}]}`},
		{JSON, "{}", "{}"},
	}
	for _, c := range cases {
		got, err := Render(c.f, node(t, c.value))
		if err != nil || got != c.want {
			t.Errorf("Render(%s, %s) = %q, %v; want %q", c.f, c.value, got, err, c.want)
		}
		if !Equal(c.f, got, node(t, c.value)) {
			t.Errorf("Equal(%s, Render(%s)) is false", c.f, c.value)
		}
	}

	errs := []struct {
		f     Format
		value string
		want  string
	}{
		{INI, "[1]", "expected a scalar, got list"},
		{KV, "{a: 1}", "expected a scalar, got map"},
		{TOML, "null", "TOML has no null value"},
		{TOML, "{a: 1}", "a map must be set key by key"},
		{TOML, "[{a: 1}]", "a map must be set key by key"},
		{JSON, ".inf", "cannot be written as JSON"},
		{Format("yaml"), "x", "unknown edit format"},
	}
	for _, c := range errs {
		if _, err := Render(c.f, node(t, c.value)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Render(%s, %s): got %v, want %q", c.f, c.value, err, c.want)
		}
	}
	if _, err := Parse(Format("yaml"), nil, Options{}); err == nil {
		t.Error("Parse of an unknown format")
	}
}

func TestTextDoc(t *testing.T) {
	d, err := Parse(Text, []byte("a\n"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Get([]string{"a"}); ok {
		t.Error("text Get")
	}
	if d.Unset([]string{"a"}) == nil {
		t.Error("text Unset must fail")
	}
	if string(d.Bytes()) != "a\n" {
		t.Errorf("text Bytes = %q", d.Bytes())
	}
}

func TestRawNodeRoundTrip(t *testing.T) {
	cases := []struct {
		f    Format
		doc  string
		path []string
	}{
		{JSON, `{"a": {"b": [1, "x", true, null]}, "c": 2.5}`, []string{"a"}},
		{JSON, `{"c": "q\"uote"}`, []string{"c"}},
		{TOML, "[t]\nk = [1, 2, \"three\"]\n", []string{"t", "k"}},
		{TOML, "k = 'lit'\n", []string{"k"}},
		{INI, "[s]\nk = some value ; not a comment\n", []string{"s", "k"}},
		{KV, "K=\"quoted value\"\n", []string{"K"}},
	}
	for _, c := range cases {
		d, err := Parse(c.f, []byte(c.doc), Options{})
		if err != nil {
			t.Fatal(err)
		}
		raw, ok := d.Get(c.path)
		if !ok {
			t.Fatalf("%s: %v missing", c.f, c.path)
		}
		n, err := RawNode(c.f, raw)
		if err != nil {
			t.Fatalf("%s %q: %v", c.f, raw, err)
		}
		if !Equal(c.f, raw, n) {
			t.Errorf("%s: %q does not equal its own node", c.f, raw)
		}
		if err := d.Set(c.path, n); err != nil {
			t.Fatal(err)
		}
		if got := string(d.Bytes()); got != c.doc {
			t.Errorf("%s: restoring changed the file:\n%s", c.f, got)
		}
	}
}

package textedit

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
)

const vscode = `// Place your settings in this file to overwrite the default settings
{
    // Editor
    "editor.fontSize": 12,
    "editor.tabSize": 4, // spaces
    /* block
       comment */
    "[go]": {
        "editor.formatOnSave": false,
    },
    "files.exclude": {
        "**/.git": true,
    },
}
`

const plainJSON = `{
  "a": 1,
  "b": {
    "c": true
  }
}
`

func TestJSON(t *testing.T) {
	runGoldens(t, JSON, []golden{
		{
			name: "vscode set existing",
			in:   vscode,
			steps: []step{
				set("14", "editor.fontSize"),
				set("true", "[go]", "editor.formatOnSave"),
				set("4", "editor.tabSize"),
			},
			want: strings.NewReplacer(
				`"editor.fontSize": 12,`, `"editor.fontSize": 14,`,
				`"editor.formatOnSave": false,`, `"editor.formatOnSave": true,`,
			).Replace(vscode),
		},
		{
			name: "vscode add with trailing commas",
			in:   vscode,
			steps: []step{
				set(`"golang.go"`, "[go]", "editor.defaultFormatter"),
				set(`"Default Dark+"`, "workbench.colorTheme"),
				set("4", "[python]", "editor.tabSize"),
			},
			want: `// Place your settings in this file to overwrite the default settings
{
    // Editor
    "editor.fontSize": 12,
    "editor.tabSize": 4, // spaces
    /* block
       comment */
    "[go]": {
        "editor.formatOnSave": false,
        "editor.defaultFormatter": "golang.go",
    },
    "files.exclude": {
        "**/.git": true,
    },
    "workbench.colorTheme": "Default Dark+",
    "[python]": {
        "editor.tabSize": 4
    },
}
`,
		},
		{
			name: "vscode objects and arrays",
			in:   vscode,
			steps: []step{
				set(`{"**/node_modules": true, "**/dist": false}`, "files.watcherExclude"),
				set("[80, 120]", "editor.rulers"),
				set(`{"**/.git": true, "**/.hg": true}`, "files.exclude"),
			},
			want: `// Place your settings in this file to overwrite the default settings
{
    // Editor
    "editor.fontSize": 12,
    "editor.tabSize": 4, // spaces
    /* block
       comment */
    "[go]": {
        "editor.formatOnSave": false,
    },
    "files.exclude": {
        "**/.git": true,
        "**/.hg": true
    },
    "files.watcherExclude": {
        "**/node_modules": true,
        "**/dist": false
    },
    "editor.rulers": [
        80,
        120
    ],
}
`,
		},
		{
			name: "vscode unset keeps other comments",
			in:   vscode,
			steps: []step{
				unset("editor.tabSize"),
				unset("files.exclude", "**/.git"),
				unset("missing", "deep"),
				unset("editor.fontSize", "not-an-object"),
			},
			want: `// Place your settings in this file to overwrite the default settings
{
    // Editor
    "editor.fontSize": 12,
    /* block
       comment */
    "[go]": {
        "editor.formatOnSave": false,
    },
    "files.exclude": {
    },
}
`,
		},
		{
			name:  "add after last member without trailing comma",
			in:    plainJSON,
			steps: []step{set(`"x"`, "d"), set("1", "b", "e")},
			want: `{
  "a": 1,
  "b": {
    "c": true,
    "e": 1
  },
  "d": "x"
}
`,
		},
		{
			name:  "unset last member fixes the comma",
			in:    plainJSON,
			steps: []step{unset("b")},
			want:  "{\n  \"a\": 1\n}\n",
		},
		{
			name:  "unset first member",
			in:    plainJSON,
			steps: []step{unset("a"), set("false", "b", "c")},
			want:  "{\n  \"b\": {\n    \"c\": false\n  }\n}\n",
		},
		{
			name:  "single-line objects",
			in:    `{"a": 1, "o": {"x": 1}}`,
			steps: []step{set("2", "b"), set(`[1, {"k": "v"}]`, "o", "y"), unset("a")},
			want:  `{"o": {"x": 1, "y": [1, {"k": "v"}]}, "b": 2}`,
		},
		{
			name:  "empty object in a single-line parent stays inline",
			in:    `{"a": {}, "b": {"c": {}}}`,
			steps: []step{set("1", "a", "x"), set("2", "b", "c", "y"), set("3", "b", "n", "z")},
			want:  `{"a": {"x": 1}, "b": {"c": {"y": 2}, "n": {"z": 3}}}`,
		},
		{
			name:  "single-line unset last",
			in:    `{"a": 1, "b": 2}`,
			steps: []step{unset("b")},
			want:  `{"a": 1}`,
		},
		{
			name:  "empty file",
			in:    "",
			steps: []step{set("1", "a")},
			want:  "{\n  \"a\": 1\n}\n",
		},
		{
			name:  "whitespace-only file",
			in:    "\n  \n",
			steps: []step{set("1", "a", "b")},
			want:  "{\n  \"a\": {\n    \"b\": 1\n  }\n}\n",
		},
		{
			name:  "empty root object",
			in:    "{}\n",
			steps: []step{set("1", "a", "b")},
			want:  "{\n  \"a\": {\n    \"b\": 1\n  }\n}\n",
		},
		{
			name:  "empty object with a comment",
			in:    "{\n  // nothing yet\n}\n",
			steps: []step{set("1", "a")},
			want:  "{\n  \"a\": 1\n  // nothing yet\n}\n",
		},
		{
			name:  "tabs",
			in:    "{\n\t\"a\": {}\n}\n",
			steps: []step{set("1", "a", "b"), set("2", "c")},
			want:  "{\n\t\"a\": {\n\t\t\"b\": 1\n\t},\n\t\"c\": 2\n}\n",
		},
		{
			name:  "crlf",
			in:    "{\r\n  \"a\": 1\r\n}\r\n",
			steps: []step{set("2", "b"), set("{x: 1}", "o")},
			want:  "{\r\n  \"a\": 1,\r\n  \"b\": 2,\r\n  \"o\": {\r\n    \"x\": 1\r\n  }\r\n}\r\n",
		},
		{
			name:  "trailing comment on the last member",
			in:    "{\n  \"a\": 1 // one\n}\n",
			steps: []step{set("2", "b")},
			want:  "{\n  \"a\": 1, // one\n  \"b\": 2\n}\n",
		},
		{
			name:  "closing brace on the last member's line",
			in:    "{\n  \"a\": 1}\n",
			steps: []step{set("2", "b")},
			want:  "{\n  \"a\": 1,\n  \"b\": 2}\n",
		},
		{
			name:  "strings keep html characters and unicode",
			in:    "{}",
			steps: []step{set(`"<a> & ü"`, "s")},
			want:  "{\n  \"s\": \"<a> & ü\"\n}",
		},
		{
			name:  "number equality is numeric",
			in:    "{\"n\": 1.0, \"f\": 1e2}",
			steps: []step{set("1", "n"), set("100", "f")},
			want:  "{\"n\": 1.0, \"f\": 1e2}",
		},
	})
}

func TestJSONGet(t *testing.T) {
	d, err := Parse(JSON, []byte(vscode), Options{})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"editor.fontSize":          "12",
		"[go]":                     `{"editor.formatOnSave":false}`,
		"[go]/editor.formatOnSave": "false",
		"files.exclude":            `{"**/.git":true}`,
		"editor":                   "",
		"editor.fontSize/x":        "",
	}
	for p, want := range cases {
		got, ok := d.Get(strings.Split(p, "/"))
		if got != want || ok != (want != "") {
			t.Errorf("%s: got %q %v, want %q", p, got, ok, want)
		}
	}
}

func TestJSONErrors(t *testing.T) {
	cases := []struct {
		in   string
		s    step
		want string
	}{
		{"[1]", set("1", "a"), "json: root must be an object"},
		{`{"a": 1} x`, set("1", "a"), "unexpected content after the root object"},
		{`{"a": 1 "b": 2}`, set("1", "a"), "expected , or }"},
		{`{"a": tru}`, set("1", "a"), "invalid value"},
		{"{\"a\": 1 /* x", set("1", "a"), "unterminated comment"},
		{`{"a": 1}`, set("1", "a", "b"), "json: a is not an object"},
		{`{}`, set(".inf", "a"), "cannot be written as JSON"},
	}
	for _, c := range cases {
		if err := setErr(t, JSON, Options{}, c.in, c.s); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q %v: got %v, want %q", c.in, c.s.path, err, c.want)
		}
	}
}

func TestJSONMore(t *testing.T) {
	runGoldens(t, JSON, []golden{
		{
			name:  "comment-only file",
			in:    "// settings\n",
			steps: []step{set("1", "a")},
			want:  "// settings\n{\n  \"a\": 1\n}\n",
		},
		{
			name:  "escaped keys",
			in:    "{\n  \"a\\\"b\": 1\n}\n",
			steps: []step{set("2", `a"b`), set("3", `c\d`)},
			want:  "{\n  \"a\\\"b\": 2,\n  \"c\\\\d\": 3\n}\n",
		},
		{
			name:  "duplicate keys: set the last, unset all",
			in:    "{\n  \"a\": 1,\n  \"a\": 2,\n  \"b\": 3\n}\n",
			steps: []step{set("5", "a"), unset("b")},
			want:  "{\n  \"a\": 1,\n  \"a\": 5\n}\n",
		},
		{
			name:  "arrays are leaves",
			in:    "{\n  \"a\": [1, 2,],\n}\n",
			steps: []step{set("[1, 2]", "a"), set("[3]", "b")},
			want:  "{\n  \"a\": [1, 2,],\n  \"b\": [\n    3\n  ],\n}\n",
		},
	})
	d, err := Parse(JSON, []byte("{\"a\": 1, \"a\": 2}"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Unset([]string{"a"}); err != nil || string(d.Bytes()) != "{}" {
		t.Errorf("unset duplicates = %q, %v", d.Bytes(), err)
	}
	for _, in := range []string{`{"a": "x`, "{\"a\": \"x\n\"}", `{"a": [1 2]}`, `{"a": [1,`, `{"a" 1}`, `{1: 2}`, `{"\x": 1}`, `{"a": 1`} {
		if _, err := Parse(JSON, []byte(in), Options{}); err == nil {
			t.Errorf("Parse(%q) must fail", in)
		}
	}
}

func TestJSONRandomEdits(t *testing.T) {
	keys := [][]string{
		{"editor.fontSize"}, {"[go]", "editor.formatOnSave"}, {"[go]", "x"}, {"[go]"},
		{"files.exclude", "**/.git"}, {"new", "deep", "key"}, {"z"}, {"files.exclude"},
	}
	values := []string{"1", `"s"`, "[1, 2]", "{a: 1, b: [true]}", "null", "{}"}
	r := rand.New(rand.NewPCG(1, 2))
	for _, in := range []string{vscode, plainJSON, `{"a": 1}`, "", "{\n\t\"k\": {}\n}\n"} {
		d, err := Parse(JSON, []byte(in), Options{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 300 {
			p := keys[r.IntN(len(keys))]
			if r.IntN(3) == 0 {
				err = d.Unset(p)
			} else {
				v := node(t, values[r.IntN(len(values))])
				if err = d.Set(p, v); err == nil {
					if raw, ok := d.Get(p); !ok || !Equal(JSON, raw, v) {
						t.Fatalf("step %d: Get %v = %q after Set, doc:\n%s", i, p, raw, d.Bytes())
					}
				}
			}
			if err != nil && !strings.Contains(err.Error(), "is not an object") {
				t.Fatalf("step %d: %v: %v", i, p, err)
			}
			out := d.Bytes()
			if !json.Valid([]byte(stripJSONC(string(out)))) && strings.TrimSpace(string(out)) != "" {
				t.Fatalf("step %d: invalid JSON after %v:\n%s", i, p, out)
			}
			if _, err := Parse(JSON, out, Options{}); err != nil {
				t.Fatalf("step %d: reparse: %v\n%s", i, err, out)
			}
		}
	}
}

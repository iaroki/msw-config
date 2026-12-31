package textedit

import (
	"math/rand/v2"
	"strings"
	"testing"
)

const starship = `# Starship config
add_newline = false
format = """
$directory\
$character"""

[character]
success_symbol = "[➜](bold green)" # arrow
error_symbol = "[✗](bold red)"

[directory]
truncation_length = 3
substitutions = [
  "Documents", # docs
  "Downloads",
]

[[battery.display]]
threshold = 10

[git_status]
style = { fg = "red" }
nested.key = 1
`

func TestTOML(t *testing.T) {
	runGoldens(t, TOML, []golden{
		{
			name:  "set existing keeps the comment",
			in:    starship,
			steps: []step{set(`"[>](bold green)"`, "character", "success_symbol")},
			want:  strings.Replace(starship, `"[➜](bold green)" # arrow`, `"[>](bold green)" # arrow`, 1),
		},
		{
			name:  "multi-line array replaced as a whole",
			in:    starship,
			steps: []step{set(`["a", "b"]`, "directory", "substitutions")},
			want: strings.Replace(starship, `substitutions = [
  "Documents", # docs
  "Downloads",
]`, `substitutions = ["a", "b"]`, 1),
		},
		{
			name: "equal values leave bytes alone",
			in:   starship,
			steps: []step{
				set("3", "directory", "truncation_length"),
				set(`["Documents", "Downloads"]`, "directory", "substitutions"),
				set("false", "add_newline"),
				set(`"$directory$character"`, "format"),
			},
			want: starship,
		},
		{
			name: "new keys after multi-line values",
			in:   starship,
			steps: []step{
				set("10", "scan_timeout"),
				set(`" ro"`, "directory", "read_only"),
				set("true", "git_status", "disabled"),
			},
			want: strings.NewReplacer(
				"$character\"\"\"\n", "$character\"\"\"\nscan_timeout = 10\n",
				"  \"Downloads\",\n]\n", "  \"Downloads\",\n]\nread_only = \" ro\"\n",
				"nested.key = 1\n", "nested.key = 1\ndisabled = true\n",
			).Replace(starship),
		},
		{
			name: "new tables",
			in:   starship,
			steps: []step{
				set(`"a"`, "aws", "symbol"),
				set("1", "a", "b", "c"),
				set("true", "my table", "key.with.dot"),
			},
			want: starship + `
[aws]
symbol = "a"

[a.b]
c = 1

["my table"]
"key.with.dot" = true
`,
		},
		{
			name: "unset",
			in:   starship,
			steps: []step{
				unset("character", "error_symbol"),
				unset("directory", "substitutions"),
				unset("missing"),
			},
			want: strings.NewReplacer(
				"error_symbol = \"[✗](bold red)\"\n", "",
				"substitutions = [\n  \"Documents\", # docs\n  \"Downloads\",\n]\n", "",
			).Replace(starship),
		},
		{
			name: "value types",
			in:   "[t]\n",
			steps: []step{
				set("1.5", "t", "f"),
				set("1.0e+3", "t", "e"),
				set("-.inf", "t", "inf"),
				set("-7", "t", "i"),
				set(`"tab\there \"q\" \\"`, "t", "s"),
				set(`[1, [2, 3], "x"]`, "t", "a"),
			},
			want: "[t]\nf = 1.5\ne = 1.0e+3\ninf = -inf\ni = -7\ns = \"tab\\there \\\"q\\\" \\\\\"\na = [1, [2, 3], \"x\"]\n",
		},
		{
			name:  "style of neighbours",
			in:    "[t]\n  a=1\n",
			steps: []step{set("2", "t", "b")},
			want:  "[t]\n  a=1\n  b=2\n",
		},
		{
			name:  "root keys go before the first table",
			in:    "# top\n\n[t]\na = 1\n",
			steps: []step{set("1", "x")},
			want:  "# top\nx = 1\n\n[t]\na = 1\n",
		},
		{
			name:  "empty file",
			in:    "",
			steps: []step{set(`"v"`, "k"), set("1", "t", "k")},
			want:  "k = \"v\"\n\n[t]\nk = 1\n",
		},
		{
			name:  "crlf",
			in:    "[a]\r\nx = 1\r\n",
			steps: []step{set("2", "a", "x"), set("3", "a", "y"), set("4", "b", "z")},
			want:  "[a]\r\nx = 2\r\ny = 3\r\n\r\n[b]\r\nz = 4\r\n",
		},
		{
			name:  "missing final newline",
			in:    "[a]\nx = 1",
			steps: []step{set("2", "a", "x"), set("3", "a", "y")},
			want:  "[a]\nx = 2\ny = 3\n",
		},
		{
			name:  "quoted keys match",
			in:    "[\"a.b\"]\n'c d' = 1\n",
			steps: []step{set("2", "a.b", "c d")},
			want:  "[\"a.b\"]\n'c d' = 2\n",
		},
	})
}

func TestTOMLGet(t *testing.T) {
	d, err := Parse(TOML, []byte(starship), Options{})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"character/success_symbol": `"[➜](bold green)"`,
		"directory/substitutions":  "[\n  \"Documents\", # docs\n  \"Downloads\",\n]",
		"format":                   "\"\"\"\n$directory\\\n$character\"\"\"",
		"git_status/style/fg":      "",
		"missing":                  "",
	}
	for p, want := range cases {
		got, ok := d.Get(strings.Split(p, "/"))
		if got != want || ok != (want != "") {
			t.Errorf("%s: got %q %v, want %q", p, got, ok, want)
		}
	}
}

func TestTOMLErrors(t *testing.T) {
	cases := []struct {
		in   string
		s    step
		want string
	}{
		{starship, set("5", "battery", "display", "threshold"), "unsupported TOML structure: array of tables [[battery.display]]"},
		{starship, unset("battery", "display", "threshold"), "unsupported TOML structure: array of tables"},
		{starship, set(`"blue"`, "git_status", "style", "fg"), "unsupported TOML structure: inline table git_status.style"},
		{starship, set("2", "git_status", "nested", "key"), "unsupported TOML structure: dotted key nested.key"},
		{starship, set("2", "git_status", "nested", "other"), "unsupported TOML structure: dotted key nested.key"},
		{starship, set("1", "character"), "toml: character is a table"},
		{starship, set("1", "add_newline", "x"), "add_newline is not a table"},
		{starship, set("{a: 1}", "x"), "a map must be set key by key"},
		{starship, set("null", "x"), "TOML has no null value"},
		{"a = [1,\n", set("1", "b"), "unterminated array"},
		{"a = \"x\n", set("1", "b"), "unterminated string"},
		{"[a\n", set("1", "b"), "unterminated table header"},
		{"a b = 1\n", set("1", "b"), "expected = after key"},
	}
	for _, c := range cases {
		if err := setErr(t, TOML, Options{}, c.in, c.s); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: got %v, want %q", c.s.path, err, c.want)
		}
	}
}

func TestTOMLMore(t *testing.T) {
	runGoldens(t, TOML, []golden{
		{
			name:  "unset the last line without a final newline",
			in:    "[a]\nx = 1\ny = 2",
			steps: []step{unset("a", "y")},
			want:  "[a]\nx = 1",
		},
		{
			name:  "comments glued to the next table stay with it",
			in:    "[a]\nx = 1\n# about b\n[b]\n",
			steps: []step{set("2", "a", "y")},
			want:  "[a]\nx = 1\ny = 2\n# about b\n[b]\n",
		},
		{
			name:  "table headers with comments and spacing",
			in:    "[ a . \"b c\" ] # t\nx = 1\n",
			steps: []step{set("2", "a", "b c", "x"), set("3", "a", "b c", "y")},
			want:  "[ a . \"b c\" ] # t\nx = 2\ny = 3\n",
		},
		{
			name:  "unicode escapes compare equal",
			in:    "s = \"caf\\u00e9 \\U0001F600\"\n",
			steps: []step{set(`"café 😀"`, "s")},
			want:  "s = \"caf\\u00e9 \\U0001F600\"\n",
		},
		{
			name:  "multi-line literal string replaced",
			in:    "s = '''\na # not a comment\n'''\nt = 1\n",
			steps: []step{set(`"x"`, "s")},
			want:  "s = \"x\"\nt = 1\n",
		},
		{
			name:  "new table key quoted",
			in:    "",
			steps: []step{set("1", "a", "")},
			want:  "[a]\n\"\" = 1\n",
		},
	})
}

func TestTOMLRandomEdits(t *testing.T) {
	keys := [][]string{
		{"add_newline"}, {"character", "success_symbol"}, {"directory", "substitutions"},
		{"directory", "new"}, {"x", "y", "z"}, {"git_status", "disabled"}, {"format"},
	}
	values := []string{"1", `"s"`, "[1, 2]", "true", "1.5", `["a", "b # c"]`}
	r := rand.New(rand.NewPCG(3, 4))
	d, err := Parse(TOML, []byte(starship), Options{})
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
				if raw, ok := d.Get(p); !ok || !Equal(TOML, raw, v) {
					t.Fatalf("step %d: Get %v = %q after Set, doc:\n%s", i, p, raw, d.Bytes())
				}
			}
		}
		if err != nil {
			t.Fatalf("step %d: %v: %v", i, p, err)
		}
		if _, err := Parse(TOML, d.Bytes(), Options{}); err != nil {
			t.Fatalf("step %d: reparse: %v\n%s", i, err, d.Bytes())
		}
	}
}

func TestDropEmptyTable(t *testing.T) {
	cases := []struct{ in, want string }{
		{"a = 1\n\n[t]\n", "a = 1\n"},
		{"a = 1\n\n[t]\n\n[u]\nk = 2\n", "a = 1\n\n[u]\nk = 2\n"},
		{"[t]\n# keep\n", "[t]\n# keep\n"},
		{"[t]\nk = 1\n", "[t]\nk = 1\n"},
	}
	for _, c := range cases {
		d, err := Parse(TOML, []byte(c.in), Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := DropEmptyTable(d, []string{"t"}); err != nil {
			t.Fatal(err)
		}
		if got := string(d.Bytes()); got != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
}

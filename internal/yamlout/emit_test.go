package yamlout

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"msw/internal/lint"
	"msw/internal/ytree"
)

const sample = `# yaml-language-server: $schema=msw.schema.json
---
kind: "spec"
version: 1
when:
  os: "darwin"
packages:
  system:
    install:
      - "git"
      - debian: "7zip"
        fedora: "p7zip-plugins"
      - name: "terraform"
        hold: true
        version: "1.9.*"
    remove: []
files:
  "~/.zshrc": "files/zsh/zshrc"
script: |
  echo one
  echo "two"
mode: "0644"
`

func TestRoundTripStable(t *testing.T) {
	n, err := ytree.Parse("sample.yaml", []byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	out := MarshalDoc(Doc{Pre: []string{"yaml-language-server: $schema=msw.schema.json"}, Root: n})
	if string(out) != sample {
		t.Fatalf("round trip differs:\n%s", out)
	}
	n2, err := ytree.Parse("out.yaml", out)
	if err != nil {
		t.Fatal(err)
	}
	if again := MarshalDoc(Doc{Pre: []string{"yaml-language-server: $schema=msw.schema.json"}, Root: n2}); string(again) != string(out) {
		t.Fatalf("not byte-stable:\n%s", again)
	}
}

func TestFlowMapsExpand(t *testing.T) {
	n, err := ytree.Parse("in.yaml", []byte("when: { os: \"darwin\" }\nitems:\n  - { a: \"b\", c: \"d\" }\nempty: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := "---\nwhen:\n  os: \"darwin\"\nitems:\n  - a: \"b\"\n    c: \"d\"\nempty: {}\n"
	if out := MarshalDoc(Doc{Root: n}); string(out) != want {
		t.Fatalf("got:\n%s", out)
	}
}

func TestQuoteAndKeys(t *testing.T) {
	cases := map[string]string{"a\"b": `"a\"b"`, "x\\y": `"x\\y"`, "tab\t": `"tab\t"`}
	for in, want := range cases {
		if got := Quote(in); got != want {
			t.Errorf("Quote(%q)=%s want %s", in, got, want)
		}
	}
	keys := map[string]string{"plain": "plain", "/org/gnome": "/org/gnome", "true": `"true"`, "1": `"1"`, "a: b": `"a: b"`, "-x": `"-x"`}
	for in, want := range keys {
		if got := Key(in); got != want {
			t.Errorf("Key(%q)=%s want %s", in, got, want)
		}
	}
}

func TestMarshalEscapesAndLiterals(t *testing.T) {
	values := map[string]string{
		"ctrl":          "a\x01b\x7fc\x1bd\x00",
		"breaks":        "a\u0085b\u2028c\u2029d\ufeff",
		"blank_lines":   "a\n\n\n\nb\n",
		"long_line":     "first\n" + strings.Repeat("word ", 50) + "end\n",
		"literal_ls":    "a\u2028b\nc\n",
		"literal_cr":    "a\rb\nc\n",
		"literal_tab":   "a\tb\nc\n",
		"keep_newline":  "a\nb\n\n",
		"lead_space":    " a\nb\n",
		"literal":       "line one\n\n\nline two\n",
		"literal_strip": "a\nb",
	}
	root := ytree.NewMap()
	for _, k := range slices.Sorted(maps.Keys(values)) {
		root.Set(k, ytree.NewString(values[k]))
	}
	root.Set("key\u2028x", ytree.NewString("v"))
	out := Marshal(root)
	back, err := ytree.Parse("out.yaml", out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for k, want := range values {
		if got := back.Get(k); got == nil || got.Value != want {
			t.Errorf("%s: got %v, want %q", k, got, want)
		}
	}
	if back.Get("key\u2028x") == nil {
		t.Errorf("key with LS lost:\n%s", out)
	}
	for _, k := range []string{"literal", "literal_strip"} {
		if !strings.Contains(string(out), k+": |") {
			t.Errorf("%s: want a literal block:\n%s", k, out)
		}
	}
	cfg, err := lint.LoadConfig("../../.yamllint")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range lint.Check(cfg, "out.yaml", out) {
		t.Errorf("lint: %s\n%s", p, out)
	}
}

func TestEmptyAndNested(t *testing.T) {
	root := ytree.NewMap()
	root.Set("empty_list", ytree.NewSeq())
	root.Set("empty_map", ytree.NewMap())
	nested := ytree.NewSeq()
	nested.Items = append(nested.Items, ytree.NewStrings("a", "b"))
	root.Set("nested", nested)
	c := ytree.NewString("v")
	c.LineComment = "note"
	root.Set("commented", c)
	want := "---\nempty_list: []\nempty_map: {}\nnested:\n  -\n    - \"a\"\n    - \"b\"\ncommented: \"v\"  # note\n"
	if got := string(Marshal(root)); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestYamllint(t *testing.T) {
	bin, err := exec.LookPath("yamllint")
	if err != nil {
		t.Skip("yamllint not installed")
	}
	n, err := ytree.Parse("sample.yaml", []byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f := filepath.Join(dir, "out.yaml")
	if err := os.WriteFile(f, Marshal(n), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _ := filepath.Abs("../../.yamllint")
	if out, err := exec.Command(bin, "-c", cfg, f).CombinedOutput(); err != nil {
		t.Fatalf("yamllint: %v\n%s", err, out)
	}
}

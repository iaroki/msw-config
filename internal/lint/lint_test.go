package lint

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func keys(ps []Problem, keep func(string) bool) []string {
	var out []string
	for _, p := range ps {
		if keep(p.Rule) {
			out = append(out, fmt.Sprintf("%d:%d %s [%s] %s", p.Line, p.Col, p.Rule, p.Level, p.Msg))
		}
	}
	slices.Sort(out)
	return out
}

func TestMatchesYamllint(t *testing.T) {
	bin, err := exec.LookPath("yamllint")
	if err != nil {
		t.Skip("yamllint not installed")
	}
	files, err := filepath.Glob("testdata/cases/*.yaml")
	if err != nil || len(files) < 20 {
		t.Fatalf("fixtures: %v %d", err, len(files))
	}
	for _, name := range []string{"repo", "default", "custom"} {
		cfgPath := filepath.Join("testdata", name+".yamllint")
		c, err := LoadConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		want, err := RunYamllint(context.Background(), bin, cfgPath, files)
		if err != nil {
			t.Fatal(err)
		}
		supported := func(rule string) bool { return rule == "syntax" || implemented[rule] }
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			got := keys(Check(c, f, data), supported)
			exp := keys(want[f], supported)
			if !slices.Equal(got, exp) {
				t.Errorf("%s with %s:\n  builtin:  %s\n  yamllint: %s", f, name, strings.Join(got, "\n            "), strings.Join(exp, "\n            "))
			}
		}
	}
}

func TestConfig(t *testing.T) {
	c, err := LoadConfig("testdata/repo.yamllint")
	if err != nil {
		t.Fatal(err)
	}
	if u := c.Unsupported(); len(u) != 0 {
		t.Errorf("repo config unsupported rules: %v", u)
	}
	for path, want := range map[string]bool{"bin/x.yaml": true, "a/dist/y.yaml": true, "./bin/z.yml": true, "spec.yaml": false, "binary.yaml": false} {
		if got := c.Ignored(path); got != want {
			t.Errorf("Ignored(%q) = %v, want %v", path, got, want)
		}
	}
	d, err := parseConfig([]byte("extends: default\nrules:\n  line-length:\n    max: 120\n  comments: enable\n  quoted-strings: enable\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.Unsupported(), ","); got != "anchors,commas,comments-indentation" {
		t.Errorf("Unsupported() = %s", got)
	}
	rules := map[string]*ruleConf{}
	for _, r := range d.rules {
		rules[r.id] = r
	}
	if r := rules["line-length"]; r.opts["max"] != 120 || r.opts["allow-non-breakable-words"] != true || r.level != "error" {
		t.Errorf("line-length = %+v", r)
	}
	if r := rules["comments"]; r.level != "warning" || r.opts["min-spaces-from-content"] != 2 {
		t.Errorf("comments = %+v", r)
	}
	if r := rules["quoted-strings"]; !r.enabled || r.opts["quote-type"] != "any" || r.opts["required"] != true {
		t.Errorf("quoted-strings = %+v", r)
	}
	if rules["truthy"].level != "warning" || rules["document-end"].enabled {
		t.Error("default rule levels not inherited")
	}
	for _, bad := range []string{
		"rules:\n  nope: enable\n",
		"rules:\n  colons:\n    bogus: 1\n",
		"rules:\n  colons:\n    level: fatal\n",
		"rules:\n  brackets:\n    forbid: sometimes\n",
		"rules:\n  quoted-strings:\n    required: true\n    extra-allowed: [\"x\"]\n",
		"- not a map\n",
	} {
		if _, err := parseConfig([]byte(bad), ""); err == nil {
			t.Errorf("parseConfig(%q) succeeded", bad)
		}
	}
}

func TestCheck(t *testing.T) {
	c, err := parseConfig([]byte("rules:\n  truthy: enable\n  document-start: enable\n  trailing-spaces:\n    level: warning\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	got := Check(c, "x.yaml", []byte("a: yes \nb: no  # yamllint disable-line rule:truthy\n"))
	want := []Problem{
		{Line: 1, Col: 1, Rule: "document-start", Level: "error", Msg: `missing document start "---"`},
		{Line: 1, Col: 4, Rule: "truthy", Level: "error", Msg: "truthy value should be one of [false, true]"},
		{Line: 1, Col: 7, Rule: "trailing-spaces", Level: "warning", Msg: "trailing spaces"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	if ps := Check(c, "x.yaml", []byte("# yamllint disable-file\na: yes\n")); len(ps) != 0 {
		t.Errorf("disable-file: %v", ps)
	}
	ps := Check(c, "x.yaml", []byte("---\na: [b\n"))
	if len(ps) != 1 || ps[0].Rule != "syntax" || ps[0].Line != 3 {
		t.Errorf("syntax: %v", ps)
	}
}

func TestRunYamllintCrash(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "yamllint")
	script := "#!/bin/sh\necho 'a.yaml:1:1: [error] too many blank lines (3 > 2) (empty-lines)'\n" +
		"echo 'Traceback (most recent call last):' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if res, err := RunYamllint(context.Background(), bin, "cfg", []string{"a.yaml", "b.yaml"}); err == nil {
		t.Fatalf("crash reported as success: %v", res)
	}
}

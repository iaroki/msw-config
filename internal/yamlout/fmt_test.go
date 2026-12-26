package yamlout

import (
	"bytes"
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"msw/internal/lint"
	"msw/internal/lint/scan"
)

var update = flag.Bool("update", false, "rewrite golden files")

func fmtOptions(name string) FmtOptions {
	switch {
	case strings.HasPrefix(name, "sops"):
		return FmtOptions{Sort: true, StyleOnly: true}
	case strings.HasPrefix(name, "nosort"):
		return FmtOptions{}
	}
	return FmtOptions{Sort: true}
}

func decode(t *testing.T, data []byte) any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal(data, &v); err != nil {
		t.Fatalf("decode: %v\n%s", err, data)
	}
	return v
}

func TestFormatGolden(t *testing.T) {
	cfg, err := lint.LoadConfig("../../.yamllint")
	if err != nil {
		t.Fatal(err)
	}
	ins, _ := filepath.Glob("testdata/fmt/*.in.yaml")
	if len(ins) == 0 {
		t.Fatal("no fixtures")
	}
	for _, in := range ins {
		name := strings.TrimSuffix(filepath.Base(in), ".in.yaml")
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(in)
			if err != nil {
				t.Fatal(err)
			}
			opts := fmtOptions(name)
			got, err := Format(data, opts)
			if err != nil {
				t.Fatal(err)
			}
			golden := strings.TrimSuffix(in, ".in.yaml") + ".out.yaml"
			if *update {
				if err := os.WriteFile(golden, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("output differs from %s:\n%s", golden, got)
			}
			if again, err := Format(got, opts); err != nil || !bytes.Equal(again, got) {
				t.Errorf("not idempotent (%v):\n%s", err, again)
			}
			if changed, err := NeedsFormat(got, opts); err != nil || changed {
				t.Errorf("NeedsFormat(formatted) = %v, %v", changed, err)
			}
			if changed, _ := NeedsFormat(data, opts); changed != !bytes.Equal(data, got) {
				t.Errorf("NeedsFormat(input) = %v", changed)
			}
			for _, o := range []FmtOptions{{}, {StyleOnly: true}} {
				plain, err := Format(data, o)
				if err != nil {
					t.Fatal(err)
				}
				if a, b := decode(t, data), decode(t, plain); !reflect.DeepEqual(a, b) {
					t.Errorf("values changed with %+v:\n%#v\n%#v", o, a, b)
				}
			}
			styled, err := Format(data, FmtOptions{Sort: true, StyleOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if a, b := scalarValues(t, data), scalarValues(t, styled); !reflect.DeepEqual(a, b) {
				t.Errorf("StyleOnly changed scalars:\n%q\n%q", a, b)
			}
			for _, p := range lint.Check(cfg, golden, got) {
				t.Errorf("lint: %s", p)
			}
		})
	}
}

func scalarValues(t *testing.T, data []byte) []string {
	t.Helper()
	toks, err := scan.Tokens([]rune(strings.ReplaceAll(string(data), "\r\n", "\n")))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tok := range toks {
		if tok.Kind == scan.Scalar {
			out = append(out, tok.Value)
		}
	}
	return out
}

func TestFormatOptions(t *testing.T) {
	in, err := os.ReadFile("testdata/fmt/sort.in.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/fmt/nosort.out.yaml")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Format(in, FmtOptions{Sort: true, StyleOnly: true})
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("StyleOnly reordered (%v):\n%s", err, got)
	}
	sops := append([]byte("sops:\n  version: 3.9.0\n"), in...)
	sops = bytes.Replace(sops, []byte("---\n"), nil, 1)
	got, err = Format(sops, FmtOptions{Sort: true})
	if err != nil || bytes.Contains(got, []byte("taps:\n      - \"hashicorp/tap\"")) {
		t.Errorf("sorted a SOPS file (%v):\n%s", err, got)
	}
}

func TestFormatErrors(t *testing.T) {
	for _, in := range []string{
		"a: 1\n---\nb: 2\n",
		"a: [1\n",
		"a: b: c\n",
		"? [a, b]\n: c\n",
		": v\n",
		"a: {{ x }}\n",
		"- {[a]: b}\n",
		"a: 1\x00\n",
		"a: \"x\x01y\"\n",
		"a: x\u2028y\n",
		"# \u0085\na: 1\n",
	} {
		if out, err := Format([]byte(in), FmtOptions{}); err == nil {
			t.Errorf("Format(%q) = %q, want error", in, out)
		}
		if _, err := NeedsFormat([]byte(in), FmtOptions{}); err == nil {
			t.Errorf("NeedsFormat(%q): want error", in)
		}
	}
}

func TestFormatEdgeCases(t *testing.T) {
	cases := map[string]string{
		"? >\n":                        "---\n\"\":\n",
		"a: {b::}\n":                   "---\na: { b:: }\n",
		"- {-}\n":                      "---\n- { \"-\" }\n",
		"a: {b: , c}\n":                "---\na: { b:, c }\n",
		"#\rx: 1\r\ny: 2\n":            "#\n---\nx: 1\ny: 2\n",
		"#!/bin/msw\n#!x\na: 1  #!y\n": "#!/bin/msw\n# !x\n---\na: 1  # !y\n",
		"a: 1\n#ENC[AES256_GCM,data:x,type:comment]\n#c\n": "---\na: 1\n#ENC[AES256_GCM,data:x,type:comment]\n# c\n",
	}
	for in, want := range cases {
		got, err := Format([]byte(in), FmtOptions{})
		if err != nil || string(got) != want {
			t.Errorf("Format(%q) = %q, %v; want %q", in, got, err, want)
			continue
		}
		if again, err := Format(got, FmtOptions{}); err != nil || !bytes.Equal(again, got) {
			t.Errorf("Format(%q) not idempotent: %q, %v", got, again, err)
		}
	}
}

func TestFormatGoldenYamllint(t *testing.T) {
	bin, err := exec.LookPath("yamllint")
	if err != nil {
		t.Skip("yamllint not installed")
	}
	outs, _ := filepath.Glob("testdata/fmt/*.out.yaml")
	res, err := lint.RunYamllint(context.Background(), bin, "../../.yamllint", outs)
	if err != nil {
		t.Fatal(err)
	}
	for f, ps := range res {
		for _, p := range ps {
			t.Errorf("%s: %s", f, p)
		}
	}
}

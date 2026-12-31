package files

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/pmezard/go-difflib/difflib"

	"msw/internal/modules"
)

// mask is a template's output with every secret and sensitive var replaced by a named token,
// so a diff can show the file without its sensitive values.
type mask struct {
	data []byte
	// values maps each token to the real value it stands for.
	values map[string]string
}

func token(name string) string { return "(sensitive:" + name + ")" }

// maskTemplate renders src again with tokens in place of secrets and sensitive vars.
func maskTemplate(rt *modules.Runtime, name string, src []byte) (*mask, error) {
	mk := &mask{values: map[string]string{}}
	var vars map[string]string
	if rt.Spec != nil {
		vars = rt.Spec.Vars
	}
	masked := make(map[string]string, len(vars))
	for k, v := range vars {
		masked[k] = v
	}
	if rt.Spec != nil {
		for _, e := range entries(rt.Spec.Tree.Get("vars")) {
			if v := vars[e.Key]; v != "" && e.Value.AnySensitive() {
				t := token("vars." + e.Key)
				masked[e.Key] = t
				mk.values[t] = v
			}
		}
	}
	funcs := template.FuncMap{
		"secret": func(n string) (string, error) {
			v, ok, err := secretValue(rt, n)
			if err != nil {
				return "", err
			}
			if !ok {
				return "", fmt.Errorf("unknown secret %q", n)
			}
			t := token(n)
			mk.values[t] = v
			return t, nil
		},
		"env": os.Getenv,
	}
	t, err := template.New(name).Option("missingkey=error").Funcs(funcs).Parse(string(src))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, map[string]any{"Vars": masked, "Facts": rt.Facts, "Env": envMap()}); err != nil {
		return nil, err
	}
	mk.data = buf.Bytes()
	return mk, nil
}

// hide replaces current sensitive values with their tokens, and marks a value in a token
// position of a same-shaped line as changed; other live text stays visible.
func (mk *mask) hide(live string) string {
	toks := make([]string, 0, len(mk.values))
	for t, v := range mk.values {
		if strings.TrimSpace(v) != "" {
			toks = append(toks, t)
		}
	}
	slices.SortFunc(toks, func(a, b string) int {
		return cmp.Or(len(mk.values[b])-len(mk.values[a]), strings.Compare(a, b))
	})
	for _, t := range toks {
		live = strings.ReplaceAll(live, mk.values[t], t)
	}
	pats := mk.patterns()
	lines := strings.SplitAfter(live, "\n")
	for i, l := range lines {
		if mk.hasToken(l) {
			continue
		}
		body := strings.TrimSuffix(l, "\n")
		for _, p := range pats {
			m := p.re.FindStringSubmatchIndex(body)
			if m == nil {
				continue
			}
			var b strings.Builder
			last := 0
			for g, name := range p.names {
				s, e := m[2*g+2], m[2*g+3]
				b.WriteString(body[last:s])
				if s < e {
					b.WriteString("(sensitive:" + name + ", changed)")
				}
				last = e
			}
			b.WriteString(body[last:])
			lines[i] = b.String() + l[len(body):]
			break
		}
	}
	return strings.Join(lines, "")
}

func (mk *mask) hasToken(s string) bool {
	for t := range mk.values {
		if strings.Contains(s, t) {
			return true
		}
	}
	return false
}

type linePattern struct {
	re      *regexp.Regexp
	names   []string
	literal int
}

var tokenRe = regexp.MustCompile(`\(sensitive:[^()\s]+\)`)

// patterns turns each masked line that holds a token and some literal text into a regexp
// that captures what a live line has in the token positions; whitespace runs match loosely.
func (mk *mask) patterns() []linePattern {
	var out []linePattern
	ws := regexp.MustCompile(`\s+`)
	for line := range strings.SplitSeq(string(mk.data), "\n") {
		locs := tokenRe.FindAllStringIndex(line, -1)
		if len(locs) == 0 {
			continue
		}
		var expr strings.Builder
		var names []string
		literal, last := 0, 0
		lit := func(s string) {
			literal += len(strings.TrimSpace(s))
			for i, part := range ws.Split(s, -1) {
				if i > 0 {
					expr.WriteString(`\s*`)
				}
				expr.WriteString(regexp.QuoteMeta(part))
			}
		}
		expr.WriteString(`^\s*`)
		for _, loc := range locs {
			tok := line[loc[0]:loc[1]]
			if _, ok := mk.values[tok]; !ok {
				names = nil
				break
			}
			lit(line[last:loc[0]])
			expr.WriteString(`(.*?)`)
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(tok, "(sensitive:"), ")"))
			last = loc[1]
		}
		if names == nil {
			continue
		}
		lit(line[last:])
		expr.WriteString(`\s*$`)
		if literal == 0 {
			continue
		}
		re, err := regexp.Compile(expr.String())
		if err != nil {
			continue
		}
		out = append(out, linePattern{re: re, names: names, literal: literal})
	}
	slices.SortStableFunc(out, func(a, b linePattern) int { return b.literal - a.literal })
	return out
}

// maskedDiff is the unified diff from the masked live file to the masked desired content.
func maskedDiff(d *Data, mk *mask, live *liveFile) string {
	from := d.Dest + " (live)"
	old := ""
	switch {
	case live.Exists && !live.Link && !live.Dir:
		old = mk.hide(string(live.Content))
	case live.Exists:
		from = d.Dest + " (" + liveDesc(live) + ")"
	default:
		from = "/dev/null"
	}
	s, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(old),
		B:        difflib.SplitLines(string(mk.data)),
		FromFile: from,
		ToFile:   d.Key + " (sensitive values masked)",
		Context:  3,
	})
	if err != nil {
		return err.Error()
	}
	if s == "" {
		return "content differs (sensitive values only)"
	}
	return s
}

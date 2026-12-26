package lint

import (
	"fmt"
	"regexp"
	"strings"

	"msw/internal/lint/scan"
)

type resolver struct {
	first string
	re    *regexp.Regexp
}

// PyYAML's implicit resolvers plus the extra int resolver yamllint registers.
var resolvers = []resolver{
	{"yYnNtTfFoO", regexp.MustCompile(`^(?:yes|Yes|YES|no|No|NO|true|True|TRUE|false|False|FALSE|on|On|ON|off|Off|OFF)$`)},
	{"-+0123456789.", regexp.MustCompile(`^(?:[-+]?(?:[0-9][0-9_]*)\.[0-9_]*(?:[eE][-+][0-9]+)?|\.[0-9][0-9_]*(?:[eE][-+][0-9]+)?|[-+]?[0-9][0-9_]*(?::[0-5]?[0-9])+\.[0-9_]*|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN))$`)},
	{"-+0123456789", regexp.MustCompile(`^(?:[-+]?0b[0-1_]+|[-+]?0o?[0-7_]+|[-+]?0[0-7_]+|[-+]?(?:0|[1-9][0-9_]*)|[-+]?0x[0-9a-fA-F_]+|[-+]?[1-9][0-9_]*(?::[0-5]?[0-9])+)$`)},
	{"<", regexp.MustCompile(`^(?:<<)$`)},
	{"~nN", regexp.MustCompile(`^(?:~|null|Null|NULL|)$`)},
	{"0123456789", regexp.MustCompile(`^(?:[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]|[0-9][0-9][0-9][0-9]-[0-9][0-9]?-[0-9][0-9]?(?:[Tt]|[ \t]+)[0-9][0-9]?:[0-9][0-9]:[0-9][0-9](?:\.[0-9]*)?(?:[ \t]*(?:Z|[-+][0-9][0-9]?(?::[0-9][0-9])?))?)$`)},
	{"=", regexp.MustCompile(`^(?:=)$`)},
	{"!&*", regexp.MustCompile(`^(?:!|&|\*)$`)},
}

// resolvesToStr reports whether PyYAML would resolve a plain scalar to a string.
func resolvesToStr(v string) bool {
	if v == "" {
		return false
	}
	first := []rune(v)[0]
	for _, r := range resolvers {
		if strings.ContainsRune(r.first, first) && pyMatch(r.re, v) {
			return false
		}
	}
	return true
}

var nonPrintable = regexp.MustCompile("[^\x09\x0A\x0D\x20-\x7E\u0085\u00A0-\uD7FF\uE000-\uFFFD\U00010000-\U0010FFFF]")

type quotedStrings struct {
	l                           *linter
	quoteType                   string
	required                    any
	extraRequired, extraAllowed []*regexp.Regexp
	allowQuotedQuotes           bool
	checkKeys                   bool
	flowNest                    int
}

func anyMatch(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func (r *quotedStrings) quoteMatch(style rune) bool {
	return r.quoteType == "any" || r.quoteType == "single" && style == '\'' || r.quoteType == "double" && style == '"'
}

func (r *quotedStrings) quotedQuotes(t *scan.Token) bool {
	return !t.Plain && (t.Style == '\'' && strings.Contains(t.Value, `"`) || t.Style == '"' && strings.Contains(t.Value, "'"))
}

func (r *quotedStrings) token(t, prev, _, _ *scan.Token) []Problem {
	switch t.Kind {
	case scan.FlowMappingStart, scan.FlowSequenceStart:
		r.flowNest++
	case scan.FlowMappingEnd, scan.FlowSequenceEnd:
		r.flowNest--
	}
	if t.Kind != scan.Scalar || !is(prev, scan.BlockEntry, scan.FlowEntry, scan.FlowSequenceStart, scan.Tag, scan.Value, scan.Key) {
		return nil
	}
	node := "value"
	if prev.Kind == scan.Key {
		node = "key"
	}
	if node == "key" && !r.checkKeys || prev.Kind == scan.Tag && prev.Handle == "!!" {
		return nil
	}
	isStr := resolvesToStr(t.Value)
	if t.Plain && !isStr || t.Style == '|' || t.Style == '>' {
		return nil
	}
	quoted := t.Style != 0
	styleOK := r.quoteMatch(t.Style) || r.allowQuotedQuotes && r.quotedQuotes(t)
	var msg string
	switch r.required {
	case true:
		if !quoted || !styleOK {
			msg = fmt.Sprintf("string %s is not quoted with %s quotes", node, r.quoteType)
		}
	case false:
		if quoted && !styleOK {
			msg = fmt.Sprintf("string %s is not quoted with %s quotes", node, r.quoteType)
		} else if !quoted && anyMatch(r.extraRequired, t.Value) {
			msg = fmt.Sprintf("string %s is not quoted", node)
		}
	case "only-when-needed":
		switch {
		case quoted && isStr && t.Value != "" && !r.quotesNeeded(t):
			if !anyMatch(r.extraRequired, t.Value) && !anyMatch(r.extraAllowed, t.Value) {
				msg = fmt.Sprintf("string %s is redundantly quoted with %s quotes", node, r.quoteType)
			}
		case quoted && !styleOK:
			msg = fmt.Sprintf("string %s is not quoted with %s quotes", node, r.quoteType)
		case !quoted && anyMatch(r.extraRequired, t.Value):
			msg = fmt.Sprintf("string %s is not quoted", node)
		}
	}
	if msg == "" {
		return nil
	}
	return one(t.Start.Line+1, t.Start.Col+1, msg)
}

func (r *quotedStrings) quotesNeeded(t *scan.Token) bool {
	if r.flowNest > 0 && strings.ContainsAny(t.Value, ",[]{}") {
		return true
	}
	if t.Style == '"' {
		if nonPrintable.MatchString("key: " + t.Value) {
			return true
		}
		if t.Start.Line != t.End.Line {
			inner := string(r.l.buf[t.Start.Offset+1 : max(t.Start.Offset+1, t.End.Offset-1)])
			if strings.Contains(inner, "\\\n") || strings.Contains(inner, "\\\r\n") {
				return true
			}
		}
	}
	s := scan.New([]rune("key: " + t.Value))
	for range 5 {
		if _, err := s.Next(); err != nil {
			return true
		}
	}
	a, err := s.Next()
	if err != nil {
		return true
	}
	b, err := s.Next()
	if err != nil {
		return true
	}
	return !(is(a, scan.Scalar) && a.Plain && is(b, scan.BlockEnd) && a.Value == t.Value)
}

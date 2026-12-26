package scan

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func dump(toks []*Token) string {
	var b strings.Builder
	for _, t := range toks {
		fmt.Fprintf(&b, "%s %d:%d-%d:%d", t.Kind, t.Start.Line, t.Start.Col, t.End.Line, t.End.Col)
		if t.Kind == Scalar {
			fmt.Fprintf(&b, " %q", t.Value)
			if t.Style != 0 {
				fmt.Fprintf(&b, " %c", t.Style)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func TestTokens(t *testing.T) {
	toks, err := Tokens([]rune("---\na: 'it''s'\nb:\n  - [x, \"y\\n\"]\nc: |\n  line\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := `<stream start> 0:0-0:0
<document start> 0:0-0:3
<block mapping start> 1:0-1:0
? 1:0-1:0
<scalar> 1:0-1:1 "a"
: 1:1-1:2
<scalar> 1:3-1:10 "it's" '
? 2:0-2:0
<scalar> 2:0-2:1 "b"
: 2:1-2:2
<block sequence start> 3:2-3:2
- 3:2-3:3
[ 3:4-3:5
<scalar> 3:5-3:6 "x"
, 3:6-3:7
<scalar> 3:8-3:13 "y\n" "
] 3:13-3:14
<block end> 4:0-4:0
? 4:0-4:0
<scalar> 4:0-4:1 "c"
: 4:1-4:2
<scalar> 4:3-6:0 "line\n" |
<block end> 6:0-6:0
<stream end> 6:0-6:0
`
	if got := dump(toks); got != want {
		t.Errorf("tokens:\n%s", got)
	}
	if toks[len(toks)-3].Indent != 2 {
		t.Errorf("block indent = %d", toks[len(toks)-3].Indent)
	}
}

func TestErrors(t *testing.T) {
	for _, c := range []struct {
		src, want string
		scanner   bool
	}{
		{"a: b: c\n", "line 1 column 5: mapping values are not allowed here", true},
		{"a: \"x\n", "line 2 column 1: found unexpected end of stream", true},
		{"a: [1\n", "line 2 column 1: expected ',' or ']', but got '<stream end>'", false},
		{"- a\nb: c\n", "line 2 column 1: expected <block end>, but found '?'", false},
		{"a: *x\n", "", false},
		{"a: 1\nb: \"x\x01\"\n", "line 2 column 6: unacceptable character #x0001: special characters are not allowed", false},
		{"# \x00\n", "line 1 column 3: unacceptable character #x0000: special characters are not allowed", false},
		{"a: \"\u00a0\ufffd\U0001F600\t\"\r\n", "", false},
	} {
		_, serr := Tokens([]rune(c.src))
		perr := Parse([]rune(c.src))
		if c.want == "" {
			if serr != nil || perr != nil {
				t.Errorf("%q: %v, %v", c.src, serr, perr)
			}
			continue
		}
		var e *Error
		if !errors.As(perr, &e) || perr.Error() != c.want {
			t.Errorf("Parse(%q) = %v, want %s", c.src, perr, c.want)
		}
		if (serr != nil) != c.scanner {
			t.Errorf("Tokens(%q) error = %v", c.src, serr)
		}
	}
}

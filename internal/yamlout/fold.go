package yamlout

import (
	"bytes"
	"strings"
)

// MaxLine is the longest line msw writes; longer double-quoted values are folded
// with escaped line breaks, which leave the value unchanged (SOPS MACs stay valid).
const MaxLine = 200

func foldLongLines(out []byte) []byte {
	if !hasLongLine(out) {
		return out
	}
	var b bytes.Buffer
	for line := range bytes.SplitAfterSeq(out, []byte("\n")) {
		s := string(line)
		nl := strings.HasSuffix(s, "\n")
		s = strings.TrimSuffix(s, "\n")
		if len(s) > MaxLine {
			if f, ok := foldLine(s); ok {
				s = f
			}
		}
		b.WriteString(s)
		if nl {
			b.WriteByte('\n')
		}
	}
	return b.Bytes()
}

func hasLongLine(out []byte) bool {
	for line := range bytes.SplitSeq(out, []byte("\n")) {
		if len(line) > MaxLine {
			return true
		}
	}
	return false
}

// foldLine splits a line that ends in a double-quoted scalar into continuation lines.
func foldLine(s string) (string, bool) {
	start := quotedValueStart(s)
	if start < 0 {
		return "", false
	}
	toks, ok := quotedTokens(s[start+1 : len(s)-1])
	if !ok {
		return "", false
	}
	cont := strings.Repeat(" ", continuationIndent(s))
	var b strings.Builder
	b.WriteString(s[:start+1])
	width := start + 1
	for i, t := range toks {
		next := ""
		if i+1 < len(toks) {
			next = toks[i+1]
		}
		b.WriteString(t)
		width += len(t)
		if next == "" || width+len(next)+1 <= MaxLine-4 || !breakable(next) {
			continue
		}
		b.WriteString("\\\n")
		b.WriteString(cont)
		width = len(cont)
	}
	b.WriteByte('"')
	return b.String(), true
}

// breakable is false before white space, which a continuation line would strip.
func breakable(next string) bool {
	return next[0] != ' ' && next[0] != '\t'
}

// quotedValueStart returns the index of the opening quote of a trailing double-quoted value.
func quotedValueStart(s string) int {
	if !strings.HasSuffix(s, "\"") || strings.HasSuffix(s, "\\\"") && !strings.HasSuffix(s, "\\\\\"") {
		return -1
	}
	body := strings.TrimLeft(s, " ")
	off := len(s) - len(body)
	for strings.HasPrefix(body, "- ") {
		body = body[2:]
		off += 2
	}
	if strings.HasPrefix(body, "\"") && !strings.Contains(body, "\": ") {
		return off
	}
	i := strings.Index(body, ": \"")
	if i < 0 || strings.ContainsAny(body[:i], "\"'#") {
		return -1
	}
	return off + i + 2
}

func continuationIndent(s string) int {
	body := strings.TrimLeft(s, " ")
	n := len(s) - len(body)
	for strings.HasPrefix(body, "- ") {
		body = body[2:]
		n += 2
	}
	return n + 2
}

// quotedTokens splits double-quoted content into atoms that must not be broken.
func quotedTokens(c string) ([]string, bool) {
	var toks []string
	for i := 0; i < len(c); {
		switch {
		case c[i] == '"':
			return nil, false
		case c[i] == '\\':
			if i+1 >= len(c) {
				return nil, false
			}
			n := 2
			switch c[i+1] {
			case 'x':
				n = 4
			case 'u':
				n = 6
			case 'U':
				n = 10
			}
			if i+n > len(c) {
				return nil, false
			}
			toks = append(toks, c[i:i+n])
			i += n
		default:
			j := i + 1
			for j < len(c) && c[j] >= 0x80 && c[j] < 0xC0 {
				j++
			}
			toks = append(toks, c[i:j])
			i = j
		}
	}
	return toks, true
}

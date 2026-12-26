// Package yamlout writes YAML that passes the project's yamllint rules:
// document start, double-quoted strings, block lists, 2-space indentation.
package yamlout

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"msw/internal/ytree"
)

// Doc is a document with optional comment lines above the "---" marker.
type Doc struct {
	Pre  []string
	Root *ytree.Node
}

// Marshal renders a tree as one YAML document.
func Marshal(n *ytree.Node) []byte {
	return MarshalDoc(Doc{Root: n})
}

// Encode converts a Go value with ytree.FromValue and renders it.
func Encode(v any) []byte {
	return Marshal(ytree.FromValue(v))
}

func MarshalDoc(d Doc) []byte {
	var b bytes.Buffer
	for _, c := range d.Pre {
		writeComment(&b, "", c)
	}
	b.WriteString("---\n")
	e := &emitter{b: &b}
	n := d.Root
	switch {
	case n == nil || n.Kind == ytree.NullKind:
	case n.Kind == ytree.MapKind && len(n.Entries) > 0:
		e.mapBody(n, 0)
	case n.Kind == ytree.SeqKind && len(n.Items) > 0:
		e.seqBody(n, 0)
	default:
		b.WriteString(e.inline(n))
		b.WriteByte('\n')
	}
	return foldLongLines(b.Bytes())
}

type emitter struct {
	b *bytes.Buffer
}

func pad(indent int) string { return strings.Repeat(" ", indent) }

func writeComment(b *bytes.Buffer, prefix, c string) {
	for line := range strings.SplitSeq(c, "\n") {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			b.WriteString(prefix + "#\n")
			continue
		}
		b.WriteString(prefix + "# " + line + "\n")
	}
}

func lineComment(c string) string {
	if c == "" {
		return ""
	}
	return "  # " + strings.TrimRight(strings.ReplaceAll(c, "\n", " "), " ")
}

func (e *emitter) mapBody(n *ytree.Node, indent int) {
	for _, en := range n.Entries {
		for _, c := range en.Value.HeadComment {
			writeComment(e.b, pad(indent), c)
		}
		e.b.WriteString(pad(indent))
		e.b.WriteString(Key(en.Key))
		e.b.WriteByte(':')
		e.value(en.Value, indent)
	}
}

// value writes what follows "key:" or "- ", including the newline.
func (e *emitter) value(v *ytree.Node, indent int) {
	switch {
	case v != nil && v.Kind == ytree.MapKind && len(v.Entries) > 0 && !e.flowable(v):
		e.b.WriteString(lineComment(v.LineComment) + "\n")
		e.mapBody(v, indent+2)
	case v != nil && v.Kind == ytree.SeqKind && len(v.Items) > 0:
		e.b.WriteString(lineComment(v.LineComment) + "\n")
		e.seqBody(v, indent+2)
	case v != nil && v.Kind == ytree.ScalarKind && v.Type == ytree.StringType && literalOK(v.Value, indent+2):
		hdr := "|"
		if !strings.HasSuffix(v.Value, "\n") {
			hdr = "|-"
		}
		e.b.WriteString(" " + hdr + lineComment(v.LineComment) + "\n")
		e.literal(v.Value, indent+2)
	default:
		e.b.WriteString(" " + e.inline(v) + lineComment(lc(v)) + "\n")
	}
}

func lc(v *ytree.Node) string {
	if v == nil {
		return ""
	}
	return v.LineComment
}

func (e *emitter) seqBody(n *ytree.Node, indent int) {
	for _, it := range n.Items {
		for _, c := range it.HeadComment {
			writeComment(e.b, pad(indent), c)
		}
		e.b.WriteString(pad(indent) + "-")
		switch {
		case it != nil && it.Kind == ytree.MapKind && len(it.Entries) > 0 && !e.flowable(it):
			// First entry shares the dash line.
			first := it.Entries[0]
			e.b.WriteString(" " + Key(first.Key) + ":")
			e.value(first.Value, indent+2)
			rest := &ytree.Node{Kind: ytree.MapKind, Entries: it.Entries[1:]}
			e.mapBody(rest, indent+2)
		case it != nil && it.Kind == ytree.SeqKind && len(it.Items) > 0:
			e.b.WriteString(lineComment(it.LineComment) + "\n")
			e.seqBody(it, indent+2)
		default:
			e.value(it, indent)
		}
	}
}

func (e *emitter) literal(s string, indent int) {
	body := strings.TrimRight(s, "\n")
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" {
			e.b.WriteString("\n")
			continue
		}
		e.b.WriteString(pad(indent) + line + "\n")
	}
}

// literalOK reports whether a multi-line string can be a literal block at indent
// without losing content or breaking trailing-spaces, empty-lines (max 2) or line-length.
func literalOK(s string, indent int) bool {
	body := strings.TrimRight(s, "\n")
	if !strings.Contains(body, "\n") || strings.HasPrefix(s, " ") || strings.HasPrefix(s, "\n") || strings.HasSuffix(s, "\n\n") {
		return false
	}
	blank := 0
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" {
			if blank++; blank > 2 {
				return false
			}
			continue
		}
		blank = 0
		if indent+len(line) > MaxLine || strings.TrimRight(line, " ") != line {
			return false
		}
		for _, r := range line {
			if r == '\t' || escaped(r) {
				return false
			}
		}
	}
	return true
}

// flowable: a small map of scalars marked Flow renders as { k: "v" }.
func (e *emitter) flowable(n *ytree.Node) bool {
	if !n.Flow || n.Kind != ytree.MapKind {
		return false
	}
	for _, en := range n.Entries {
		v := en.Value
		if v == nil || v.Kind == ytree.NullKind {
			continue
		}
		if v.Kind == ytree.ScalarKind && !strings.Contains(v.Value, "\n") && v.LineComment == "" && len(v.HeadComment) == 0 {
			continue
		}
		if (v.Kind == ytree.SeqKind && len(v.Items) == 0) || (v.Kind == ytree.MapKind && len(v.Entries) == 0) {
			continue
		}
		return false
	}
	return true
}

func (e *emitter) inline(n *ytree.Node) string {
	if n == nil {
		return "null"
	}
	switch n.Kind {
	case ytree.NullKind:
		return "null"
	case ytree.MapKind:
		if len(n.Entries) == 0 {
			return "{}"
		}
		parts := make([]string, 0, len(n.Entries))
		for _, en := range n.Entries {
			parts = append(parts, Key(en.Key)+": "+e.inline(en.Value))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	case ytree.SeqKind:
		return "[]"
	}
	return Scalar(n)
}

// Scalar renders a scalar node: strings double-quoted, other types plain.
func Scalar(n *ytree.Node) string {
	switch n.Type {
	case ytree.IntType, ytree.FloatType:
		return n.Value
	case ytree.BoolType:
		return n.Value
	case ytree.NullType:
		return "null"
	}
	return Quote(n.Value)
}

// Quote returns a YAML double-quoted string.
func Quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case 0:
			b.WriteString(`\0`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case 0x1b:
			b.WriteString(`\e`)
		case 0x85:
			b.WriteString(`\N`)
		case 0x2028:
			b.WriteString(`\L`)
		case 0x2029:
			b.WriteString(`\P`)
		default:
			switch {
			case !escaped(r):
				b.WriteRune(r)
			case r < 0x100:
				fmt.Fprintf(&b, `\x%02X`, r)
			default:
				fmt.Fprintf(&b, `\u%04X`, r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// escaped reports whether r must be written as an escape sequence.
func escaped(r rune) bool {
	return r < 0x20 || r == 0x7f || r >= 0x80 && r < 0xa0 || r == 0x2028 || r == 0x2029 || r == 0xfeff || r == 0xfffe || r == 0xffff
}

// Key renders a map key: plain when safe, double-quoted otherwise.
func Key(k string) string {
	if plainKeyOK(k) {
		return k
	}
	return Quote(k)
}

func plainKeyOK(k string) bool {
	if k == "" || strings.TrimSpace(k) != k {
		return false
	}
	switch strings.ToLower(k) {
	case "null", "true", "false", "yes", "no", "on", "off", "y", "n":
		return false
	}
	if _, err := strconv.ParseFloat(k, 64); err == nil {
		return false
	}
	if strings.ContainsAny(k[:1], "-?:,[]{}#&*!|>'\"%@`~") {
		return false
	}
	if strings.Contains(k, ": ") || strings.Contains(k, " #") || strings.HasSuffix(k, ":") {
		return false
	}
	for _, r := range k {
		if escaped(r) || r == '"' || r == '\\' {
			return false
		}
	}
	return true
}

package textedit

import (
	"regexp"
	"slices"
	"strings"
)

type row struct {
	text string
	eol  string
}

func splitLines(s string) []row {
	var out []row
	for s != "" {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, row{text: s})
			break
		}
		l := row{text: s[:i], eol: "\n"}
		if strings.HasSuffix(l.text, "\r") {
			l = row{text: l.text[:len(l.text)-1], eol: "\r\n"}
		}
		out = append(out, l)
		s = s[i+1:]
	}
	return out
}

func joinLines(ls []row) string {
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(l.text)
		b.WriteString(l.eol)
	}
	return b.String()
}

func insertLines(ls []row, at int, eol string, texts ...string) []row {
	if at > 0 && ls[at-1].eol == "" {
		ls[at-1].eol = eol
	}
	ins := make([]row, len(texts))
	for i, t := range texts {
		ins[i] = row{text: t, eol: eol}
	}
	return slices.Insert(ls, at, ins...)
}

// deleteLines keeps a missing final newline missing when the last line goes.
func deleteLines(ls []row, drop func(i int) bool) []row {
	noFinal := len(ls) > 0 && ls[len(ls)-1].eol == ""
	out := make([]row, 0, len(ls))
	for i, l := range ls {
		if !drop(i) {
			out = append(out, l)
		}
	}
	if noFinal && len(out) > 0 && drop(len(ls)-1) {
		out[len(out)-1].eol = ""
	}
	return out
}

func isBlank(t string) bool { return strings.TrimSpace(t) == "" }

func isComment(t string) bool {
	t = strings.TrimLeft(t, " \t")
	return t != "" && (t[0] == '#' || t[0] == ';')
}

func blockMarkers(name string, o Options) (begin, end string) {
	c := o.Comment
	if c == "" {
		c = "#"
	}
	return c + " BEGIN msw " + name, c + " END msw " + name
}

func findBlock(ls []row, name string, o Options) (begin, end int, ok bool) {
	bm, em := blockMarkers(name, o)
	begin = -1
	for i, l := range ls {
		switch strings.TrimSpace(l.text) {
		case bm:
			begin = i
		case em:
			if begin >= 0 {
				return begin, i, true
			}
		}
	}
	return 0, 0, false
}

func GetBlock(data []byte, name string, o Options) (body string, ok bool) {
	ls := splitLines(string(data))
	b, e, ok := findBlock(ls, name, o)
	if !ok {
		return "", false
	}
	var sb strings.Builder
	for _, l := range ls[b+1 : e] {
		sb.WriteString(l.text)
		sb.WriteByte('\n')
	}
	return sb.String(), true
}

func bodyLines(body string) []string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	if body == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(body, "\n"), "\n")
}

func SetBlock(data []byte, name, body string, o Options) []byte {
	s := string(data)
	ls := splitLines(s)
	eol := eolOf(s)
	want := bodyLines(body)
	if b, e, ok := findBlock(ls, name, o); ok {
		cur := ls[b+1 : e]
		if slices.EqualFunc(cur, want, func(l row, t string) bool { return l.text == t }) {
			return data
		}
		out := insertLines(slices.Concat(ls[:b+1], ls[e:]), b+1, eol, want...)
		return []byte(joinLines(out))
	}
	begin, end := blockMarkers(name, o)
	ls = insertLines(ls, len(ls), eol, slices.Concat([]string{begin}, want, []string{end})...)
	return []byte(joinLines(ls))
}

func RemoveBlock(data []byte, name string, o Options) []byte {
	ls := splitLines(string(data))
	b, e, ok := findBlock(ls, name, o)
	if !ok {
		return data
	}
	return []byte(joinLines(deleteLines(ls, func(i int) bool { return i >= b && i <= e })))
}

func HasLine(data []byte, line string) bool {
	for _, l := range splitLines(string(data)) {
		if l.text == line {
			return true
		}
	}
	return false
}

// EnsureLine reports in had whether line was already in place, and in replaced the text of a matching line it overwrote.
func EnsureLine(data []byte, line string, match *regexp.Regexp) (out []byte, replaced string, had bool) {
	s := string(data)
	ls := splitLines(s)
	if match != nil {
		for i, l := range ls {
			if !match.MatchString(l.text) {
				continue
			}
			if l.text == line {
				return data, "", true
			}
			ls[i].text = line
			return []byte(joinLines(ls)), l.text, false
		}
	}
	if HasLine(data, line) {
		return data, "", true
	}
	return []byte(joinLines(insertLines(ls, len(ls), eolOf(s), line))), "", false
}

func RemoveLine(data []byte, line string) []byte {
	ls := splitLines(string(data))
	if !slices.ContainsFunc(ls, func(l row) bool { return l.text == line }) {
		return data
	}
	return []byte(joinLines(deleteLines(ls, func(i int) bool { return ls[i].text == line })))
}

func RestoreLine(data []byte, line, original string) []byte {
	ls := splitLines(string(data))
	for i, l := range ls {
		if l.text == line {
			if line == original {
				return data
			}
			ls[i].text = original
			return []byte(joinLines(ls))
		}
	}
	return data
}

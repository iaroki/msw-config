package lint

import (
	"fmt"

	"msw/internal/lint/scan"
)

const (
	pRoot = iota
	pBMap
	pFMap
	pBSeq
	pFSeq
	pBEnt
	pKey
	pVal
)

type parent struct {
	typ, indent, lineIndent  int
	explicitKey, implicitSeq bool
}

type indentation struct {
	l             *linter
	spaces        int
	spacesKnown   bool
	seqs          string
	multi         bool
	stack         []*parent
	curLine       int
	curLineIndent int
}

type assertion struct{}

func check(ok bool) {
	if !ok {
		panic(assertion{})
	}
}

func (r *indentation) top(i int) *parent { return r.stack[len(r.stack)-i] }

func (r *indentation) push(p *parent) { r.stack = append(r.stack, p) }

func (r *indentation) pop() { r.stack = r.stack[:len(r.stack)-1] }

func (r *indentation) detect(base int, next *scan.Token) int {
	if !r.spacesKnown {
		r.spaces, r.spacesKnown = next.Start.Col-base, true
	}
	return base + r.spaces
}

func (r *indentation) token(t, prev, next, next2 *scan.Token) (ps []Problem) {
	defer func() {
		if rec := recover(); rec != nil {
			if _, ok := rec.(assertion); !ok {
				panic(rec)
			}
			ps = append(ps, Problem{Line: t.Start.Line + 1, Col: t.Start.Col + 1, Msg: "cannot infer indentation: unexpected token"})
		}
	}()
	if r.stack == nil {
		r.stack = []*parent{{typ: pRoot}}
		r.curLine = -1
	}
	visible := !is(t, scan.StreamStart, scan.StreamEnd, scan.BlockEnd) && !(t.Kind == scan.Scalar && t.Value == "")
	first := visible && t.Start.Line+1 > r.curLine
	found := t.Start.Col
	if first {
		expected := r.top(1).indent
		if is(t, scan.FlowMappingEnd, scan.FlowSequenceEnd) {
			expected = r.top(1).lineIndent
		} else if r.top(1).typ == pKey && r.top(1).explicitKey && t.Kind != scan.Value {
			expected = r.detect(expected, t)
		}
		if found != expected {
			msg := fmt.Sprintf("wrong indentation: expected %d but found %d", expected, found)
			if expected < 0 {
				msg = fmt.Sprintf("wrong indentation: expected at least %d", found+1)
			}
			ps = append(ps, Problem{Line: t.Start.Line + 1, Col: found + 1, Msg: msg})
		}
	}
	if t.Kind == scan.Scalar && r.multi {
		ps = append(ps, r.scalarIndentation(t)...)
	}
	if visible {
		r.curLine = r.realEndLine(t)
		if first {
			r.curLineIndent = found
		}
	}
	switch {
	case t.Kind == scan.BlockMappingStart:
		check(is(next, scan.Key) && next.Start.Line == t.Start.Line)
		r.push(&parent{typ: pBMap, indent: t.Start.Col})
	case t.Kind == scan.FlowMappingStart, t.Kind == scan.FlowSequenceStart:
		check(next != nil)
		indent := next.Start.Col
		if next.Start.Line != t.Start.Line {
			indent = r.detect(r.curLineIndent, next)
		}
		typ := pFMap
		if t.Kind == scan.FlowSequenceStart {
			typ = pFSeq
		}
		r.push(&parent{typ: typ, indent: indent, lineIndent: r.curLineIndent})
	case t.Kind == scan.BlockSequenceStart:
		check(is(next, scan.BlockEntry) && next.Start.Line == t.Start.Line)
		r.push(&parent{typ: pBSeq, indent: t.Start.Col})
	case t.Kind == scan.BlockEntry && next != nil && !is(next, scan.BlockEntry, scan.BlockEnd):
		if r.top(1).typ != pBSeq {
			r.push(&parent{typ: pBSeq, indent: t.Start.Col, implicitSeq: true})
		}
		indent := next.Start.Col
		if next.Start.Line != t.End.Line && next.Start.Col != t.Start.Col {
			indent = r.detect(t.Start.Col, next)
		}
		r.push(&parent{typ: pBEnt, indent: indent})
	case t.Kind == scan.Key:
		r.push(&parent{typ: pKey, indent: r.top(1).indent, explicitKey: r.l.explicitKey(t)})
	case t.Kind == scan.Value:
		check(r.top(1).typ == pKey)
		if is(next, scan.Anchor, scan.Tag) && prev != nil && next2 != nil &&
			next.Start.Line == prev.Start.Line && next.Start.Line < next2.Start.Line {
			next = next2
		}
		if next != nil && !is(next, scan.BlockEnd, scan.FlowMappingEnd, scan.FlowSequenceEnd, scan.Key) {
			key := r.top(1)
			var indent int
			switch {
			case key.explicitKey:
				indent = r.detect(key.indent, next)
			case prev != nil && next.Start.Line == prev.Start.Line:
				indent = next.Start.Col
			case is(next, scan.BlockSequenceStart, scan.BlockEntry):
				switch r.seqs {
				case "false":
					indent = key.indent
				case "true":
					if !r.spacesKnown && next.Start.Col-key.indent == 0 {
						indent = -1
					} else {
						indent = r.detect(key.indent, next)
					}
				default:
					if next.Start.Col == key.indent {
						if r.seqs == "consistent" {
							r.seqs = "false"
						}
						indent = key.indent
					} else {
						if r.seqs == "consistent" {
							r.seqs = "true"
						}
						indent = r.detect(key.indent, next)
					}
				}
			default:
				indent = r.detect(key.indent, next)
			}
			r.push(&parent{typ: pVal, indent: indent})
		}
	}
	consumed := false
	for {
		top := r.top(1)
		switch {
		case top.typ == pFSeq && t.Kind == scan.FlowSequenceEnd && !consumed,
			top.typ == pFMap && t.Kind == scan.FlowMappingEnd && !consumed,
			(top.typ == pBMap || top.typ == pBSeq) && t.Kind == scan.BlockEnd && !top.implicitSeq && !consumed:
			r.pop()
			consumed = true
		case top.typ == pBEnt && t.Kind != scan.BlockEntry && r.top(2).implicitSeq && !is(t, scan.Anchor, scan.Tag) && !is(next, scan.BlockEntry):
			r.pop()
			r.pop()
		case top.typ == pBEnt && is(next, scan.BlockEntry, scan.BlockEnd):
			r.pop()
		case top.typ == pVal && t.Kind != scan.Value && !is(t, scan.Anchor, scan.Tag):
			check(r.top(2).typ == pKey)
			r.pop()
			r.pop()
		case top.typ == pKey && is(next, scan.BlockEnd, scan.FlowMappingEnd, scan.FlowSequenceEnd, scan.Key):
			r.pop()
		default:
			return ps
		}
	}
}

func (r *indentation) realEndLine(t *scan.Token) int {
	end := t.End.Line + 1
	if t.Kind != scan.Scalar {
		return end
	}
	for pos := t.End.Offset - 1; pos >= t.Start.Offset-1 && isPySpace(r.l.at(pos)); pos-- {
		if r.l.at(pos) == '\n' {
			end--
		}
	}
	return end
}

func (r *indentation) scalarIndentation(t *scan.Token) []Problem {
	if t.Start.Line == t.End.Line {
		return nil
	}
	buf := r.l.buf
	expected, known := 0, false
	compute := func(found int) int {
		detect := func(base int) int {
			if !r.spacesKnown {
				r.spaces, r.spacesKnown = found-base, true
			}
			return base + r.spaces
		}
		switch {
		case t.Plain:
			return t.Start.Col
		case t.Style == '"' || t.Style == '\'':
			return t.Start.Col + 1
		}
		switch top := r.top(1); top.typ {
		case pBEnt:
			return detect(t.Start.Col)
		case pKey:
			check(top.explicitKey)
			return detect(t.Start.Col)
		case pVal:
			switch {
			case t.Start.Line+1 > r.curLine:
				return detect(top.indent)
			case r.top(2).explicitKey:
				return detect(t.Start.Col)
			default:
				return detect(r.top(2).indent)
			}
		default:
			return detect(top.indent)
		}
	}
	var ps []Problem
	lineNo := t.Start.Line + 1
	lineStart := t.Start.Offset
	for {
		next := -1
		for i := lineStart; i < t.End.Offset-1; i++ {
			if buf[i] == '\n' {
				next = i
				break
			}
		}
		if next < 0 {
			return ps
		}
		lineStart = next + 1
		lineNo++
		indent := 0
		for r.l.at(lineStart+indent) == ' ' {
			indent++
		}
		if r.l.at(lineStart+indent) == '\n' {
			continue
		}
		if !known {
			expected, known = compute(indent), true
		}
		if indent != expected {
			ps = append(ps, Problem{Line: lineNo, Col: indent + 1, Msg: fmt.Sprintf("wrong indentation: expected %dbut found %d", expected, indent)})
		}
	}
}

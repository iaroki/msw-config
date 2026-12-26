package scan

import (
	"fmt"
	"slices"
)

type parser struct {
	s          *Scanner
	state      func()
	states     []func()
	marks      []Mark
	tagHandles map[string]bool
	version    bool
}

// Parse runs PyYAML's event parser over src and returns the first scanner or
// parser error, which is what yamllint reports as a syntax error.
func Parse(src []rune) (err error) {
	if err := checkPrintable(src); err != nil {
		return err
	}
	p := &parser{s: New(src)}
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(*Error)
			if !ok {
				panic(r)
			}
			err = e
		}
	}()
	p.state = p.streamStart
	for p.state != nil {
		p.state()
	}
	return nil
}

// checkPrintable is PyYAML's Reader.check_printable, which runs before the parser.
func checkPrintable(src []rune) error {
	s := New(src)
	for ; s.ptr < len(src); s.forward(1) {
		if ch := s.peek(0); !printable(ch) {
			return &Error{Mark: s.mark(), Problem: fmt.Sprintf("unacceptable character #x%04x: special characters are not allowed", ch)}
		}
	}
	return nil
}

func printable(ch rune) bool {
	return ch == '\t' || ch == '\n' || ch == '\r' || ch >= 0x20 && ch <= 0x7e || ch == 0x85 ||
		ch >= 0xa0 && ch <= 0xd7ff || ch >= 0xe000 && ch <= 0xfffd || ch >= 0x10000 && ch <= 0x10ffff
}

func (p *parser) fail(m Mark, format string, args ...any) {
	panic(&Error{Mark: m, Problem: fmt.Sprintf(format, args...)})
}

func (p *parser) peek() *Token { return p.s.peekTok() }
func (p *parser) get() *Token  { return p.s.getTok() }

func (p *parser) check(kinds ...Kind) bool {
	t := p.s.peekTok()
	return t != nil && slices.Contains(kinds, t.Kind)
}

func (p *parser) push(f func()) { p.states = append(p.states, f) }

func (p *parser) pop() {
	if len(p.states) == 0 {
		p.state = nil
		return
	}
	p.state = p.states[len(p.states)-1]
	p.states = p.states[:len(p.states)-1]
}

func (p *parser) popMark() {
	if len(p.marks) > 0 {
		p.marks = p.marks[:len(p.marks)-1]
	}
}

func defaultTags() map[string]bool { return map[string]bool{"!": true, "!!": true} }

func (p *parser) streamStart() {
	p.get()
	p.state = p.implicitDocumentStart
}

func (p *parser) implicitDocumentStart() {
	if p.check(Directive, DocumentStart, StreamEnd) {
		p.documentStart()
		return
	}
	p.tagHandles = defaultTags()
	p.peek()
	p.push(p.documentEnd)
	p.state = p.blockNode
}

func (p *parser) documentStart() {
	for p.check(DocumentEnd) {
		p.get()
	}
	if p.check(StreamEnd) {
		p.get()
		p.state = nil
		return
	}
	p.peek()
	p.processDirectives()
	if !p.check(DocumentStart) {
		t := p.peek()
		p.fail(t.Start, "expected '<document start>', but found '%s'", t.Kind)
	}
	p.get()
	p.push(p.documentEnd)
	p.state = p.documentContent
}

func (p *parser) documentEnd() {
	p.peek()
	if p.check(DocumentEnd) {
		p.get()
	}
	p.state = p.documentStart
}

func (p *parser) documentContent() {
	if p.check(Directive, DocumentStart, DocumentEnd, StreamEnd) {
		p.peek()
		p.pop()
		return
	}
	p.blockNode()
}

func (p *parser) processDirectives() {
	p.version = false
	p.tagHandles = map[string]bool{}
	for p.check(Directive) {
		t := p.get()
		switch t.Value {
		case "YAML":
			if p.version {
				p.fail(t.Start, "found duplicate YAML directive")
			}
			if t.Version[0] != 1 {
				p.fail(t.Start, "found incompatible YAML document (version 1.* is required)")
			}
			p.version = true
		case "TAG":
			if p.tagHandles[t.Handle] {
				p.fail(t.Start, "duplicate tag handle '%s'", t.Handle)
			}
			p.tagHandles[t.Handle] = true
		}
	}
	for h := range defaultTags() {
		p.tagHandles[h] = true
	}
}

func (p *parser) blockNode() { p.node(true, false) }

func (p *parser) node(block, indentless bool) {
	if p.check(Alias) {
		p.get()
		p.pop()
		return
	}
	props := false
	var tag *Token
	if p.check(Anchor) {
		p.get()
		props = true
		if p.check(Tag) {
			tag = p.get()
		}
	} else if p.check(Tag) {
		tag = p.get()
		props = true
		if p.check(Anchor) {
			p.get()
		}
	}
	if tag != nil && tag.Handle != "" && !p.tagHandles[tag.Handle] {
		p.fail(tag.Start, "found undefined tag handle '%s'", tag.Handle)
	}
	if !props {
		p.peek()
	}
	switch {
	case indentless && p.check(BlockEntry):
		p.peek()
		p.state = p.indentlessSequenceEntry
	case p.check(Scalar):
		p.get()
		p.pop()
	case p.check(FlowSequenceStart):
		p.peek()
		p.state = p.flowSequenceFirstEntry
	case p.check(FlowMappingStart):
		p.peek()
		p.state = p.flowMappingFirstKey
	case block && p.check(BlockSequenceStart):
		p.peek()
		p.state = p.blockSequenceFirstEntry
	case block && p.check(BlockMappingStart):
		p.peek()
		p.state = p.blockMappingFirstKey
	case props:
		p.pop()
	default:
		t := p.peek()
		p.fail(t.Start, "expected the node content, but found '%s'", t.Kind)
	}
}

func (p *parser) blockSequenceFirstEntry() {
	p.marks = append(p.marks, p.get().Start)
	p.blockSequenceEntry()
}

func (p *parser) blockSequenceEntry() {
	if p.check(BlockEntry) {
		p.get()
		if !p.check(BlockEntry, BlockEnd) {
			p.push(p.blockSequenceEntry)
			p.node(true, false)
			return
		}
		p.state = p.blockSequenceEntry
		return
	}
	if !p.check(BlockEnd) {
		t := p.peek()
		p.fail(t.Start, "expected <block end>, but found '%s'", t.Kind)
	}
	p.get()
	p.pop()
	p.popMark()
}

func (p *parser) indentlessSequenceEntry() {
	if p.check(BlockEntry) {
		p.get()
		if !p.check(BlockEntry, Key, Value, BlockEnd) {
			p.push(p.indentlessSequenceEntry)
			p.node(true, false)
			return
		}
		p.state = p.indentlessSequenceEntry
		return
	}
	p.peek()
	p.pop()
}

func (p *parser) blockMappingFirstKey() {
	p.marks = append(p.marks, p.get().Start)
	p.blockMappingKey()
}

func (p *parser) blockMappingKey() {
	if p.check(Key) {
		p.get()
		if !p.check(Key, Value, BlockEnd) {
			p.push(p.blockMappingValue)
			p.node(true, true)
			return
		}
		p.state = p.blockMappingValue
		return
	}
	if !p.check(BlockEnd) {
		t := p.peek()
		p.fail(t.Start, "expected <block end>, but found '%s'", t.Kind)
	}
	p.get()
	p.pop()
	p.popMark()
}

func (p *parser) blockMappingValue() {
	if p.check(Value) {
		p.get()
		if !p.check(Key, Value, BlockEnd) {
			p.push(p.blockMappingKey)
			p.node(true, true)
			return
		}
		p.state = p.blockMappingKey
		return
	}
	p.state = p.blockMappingKey
	p.peek()
}

func (p *parser) flowSequenceFirstEntry() {
	p.marks = append(p.marks, p.get().Start)
	p.flowSequenceEntry(true)
}

func (p *parser) flowSequenceNext() { p.flowSequenceEntry(false) }

func (p *parser) flowSequenceEntry(first bool) {
	if !p.check(FlowSequenceEnd) {
		if !first {
			if !p.check(FlowEntry) {
				t := p.peek()
				p.fail(t.Start, "expected ',' or ']', but got '%s'", t.Kind)
			}
			p.get()
		}
		if p.check(Key) {
			p.peek()
			p.state = p.flowSequenceEntryMappingKey
			return
		}
		if !p.check(FlowSequenceEnd) {
			p.push(p.flowSequenceNext)
			p.node(false, false)
			return
		}
	}
	p.get()
	p.pop()
	p.popMark()
}

func (p *parser) flowSequenceEntryMappingKey() {
	p.get()
	if !p.check(Value, FlowEntry, FlowSequenceEnd) {
		p.push(p.flowSequenceEntryMappingValue)
		p.node(false, false)
		return
	}
	p.state = p.flowSequenceEntryMappingValue
}

func (p *parser) flowSequenceEntryMappingValue() {
	if p.check(Value) {
		p.get()
		if !p.check(FlowEntry, FlowSequenceEnd) {
			p.push(p.flowSequenceEntryMappingEnd)
			p.node(false, false)
			return
		}
		p.state = p.flowSequenceEntryMappingEnd
		return
	}
	p.state = p.flowSequenceEntryMappingEnd
	p.peek()
}

func (p *parser) flowSequenceEntryMappingEnd() {
	p.state = p.flowSequenceNext
	p.peek()
}

func (p *parser) flowMappingFirstKey() {
	p.marks = append(p.marks, p.get().Start)
	p.flowMappingKey(true)
}

func (p *parser) flowMappingNext() { p.flowMappingKey(false) }

func (p *parser) flowMappingKey(first bool) {
	if !p.check(FlowMappingEnd) {
		if !first {
			if !p.check(FlowEntry) {
				t := p.peek()
				p.fail(t.Start, "expected ',' or '}', but got '%s'", t.Kind)
			}
			p.get()
		}
		if p.check(Key) {
			p.get()
			if !p.check(Value, FlowEntry, FlowMappingEnd) {
				p.push(p.flowMappingValue)
				p.node(false, false)
				return
			}
			p.state = p.flowMappingValue
			return
		}
		if !p.check(FlowMappingEnd) {
			p.push(p.flowMappingEmptyValue)
			p.node(false, false)
			return
		}
	}
	p.get()
	p.pop()
	p.popMark()
}

func (p *parser) flowMappingValue() {
	if p.check(Value) {
		p.get()
		if !p.check(FlowEntry, FlowMappingEnd) {
			p.push(p.flowMappingNext)
			p.node(false, false)
			return
		}
		p.state = p.flowMappingNext
		return
	}
	p.state = p.flowMappingNext
	p.peek()
}

func (p *parser) flowMappingEmptyValue() {
	p.state = p.flowMappingNext
	p.peek()
}

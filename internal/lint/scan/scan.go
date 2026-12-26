// Package scan tokenizes YAML the way PyYAML does, so that built-in lint rules
// and the formatter see exactly the token stream yamllint sees.
package scan

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Kind is a token type, named after PyYAML's token classes.
type Kind int

const (
	StreamStart Kind = iota
	StreamEnd
	Directive
	DocumentStart
	DocumentEnd
	BlockSequenceStart
	BlockMappingStart
	BlockEnd
	FlowSequenceStart
	FlowMappingStart
	FlowSequenceEnd
	FlowMappingEnd
	Key
	Value
	BlockEntry
	FlowEntry
	Alias
	Anchor
	Tag
	Scalar
)

var kindIDs = [...]string{
	"<stream start>", "<stream end>", "<directive>", "<document start>", "<document end>",
	"<block sequence start>", "<block mapping start>", "<block end>", "[", "{", "]", "}",
	"?", ":", "-", ",", "<alias>", "<anchor>", "<tag>", "<scalar>",
}

func (k Kind) String() string { return kindIDs[k] }

// Mark is a position in the source. Offset counts runes; Line and Col are zero-based.
type Mark struct {
	Offset, Line, Col int
}

// Token is one scanner token.
type Token struct {
	Kind       Kind
	Start, End Mark
	// Value is the decoded scalar, the anchor or alias name, the tag suffix or the directive name.
	Value string
	Plain bool
	// Style is 0 for plain scalars, otherwise one of ' " | >.
	Style rune
	// Handle is the tag handle ("" for verbatim tags) or the TAG directive handle.
	Handle  string
	Version [2]int
	// Indent is the content indentation of a block scalar.
	Indent int
}

// ZeroWidth reports whether the token occupies no source text.
func (t *Token) ZeroWidth() bool { return t.Start.Offset == t.End.Offset }

// Error is a scanner or parser error at a source position.
type Error struct {
	Mark    Mark
	Problem string
}

func (e *Error) Error() string {
	return fmt.Sprintf("line %d column %d: %s", e.Mark.Line+1, e.Mark.Col+1, e.Problem)
}

type simpleKey struct {
	tokenNumber int
	required    bool
	index, line int
	col         int
	mark        Mark
}

// Scanner produces tokens lazily, with PyYAML's lookahead behaviour.
type Scanner struct {
	buf            []rune
	ptr, line, col int
	done           bool
	flowLevel      int
	tokens         []*Token
	taken          int
	indent         int
	indents        []int
	allowSimpleKey bool
	possible       map[int]*simpleKey
	err            *Error
}

// New returns a scanner over src.
func New(src []rune) *Scanner {
	s := &Scanner{buf: append(slices.Clip(src), 0), indent: -1, allowSimpleKey: true, possible: map[int]*simpleKey{}}
	m := s.mark()
	s.tokens = append(s.tokens, &Token{Kind: StreamStart, Start: m, End: m})
	return s
}

// Tokens scans src completely. On error it returns the tokens produced so far.
func Tokens(src []rune) ([]*Token, error) {
	s := New(src)
	var out []*Token
	for {
		t, err := s.Next()
		if err != nil {
			return out, err
		}
		if t == nil {
			return out, nil
		}
		out = append(out, t)
	}
}

// Next consumes and returns the next token, or nil after the stream end.
func (s *Scanner) Next() (t *Token, err error) {
	defer s.guard(&err)
	return s.getTok(), nil
}

// Peek returns the next token without consuming it, or nil after the stream end.
func (s *Scanner) Peek() (t *Token, err error) {
	defer s.guard(&err)
	return s.peekTok(), nil
}

func (s *Scanner) guard(err *error) {
	r := recover()
	if r == nil {
		return
	}
	e, ok := r.(*Error)
	if !ok {
		panic(r)
	}
	s.err = e
	*err = e
}

func (s *Scanner) fill() {
	if s.err != nil {
		panic(s.err)
	}
	for s.needMore() {
		s.fetchMore()
	}
}

func (s *Scanner) peekTok() *Token {
	s.fill()
	if len(s.tokens) == 0 {
		return nil
	}
	return s.tokens[0]
}

func (s *Scanner) getTok() *Token {
	s.fill()
	if len(s.tokens) == 0 {
		return nil
	}
	t := s.tokens[0]
	s.tokens = s.tokens[1:]
	s.taken++
	return t
}

func (s *Scanner) fail(format string, args ...any) {
	panic(&Error{Mark: s.mark(), Problem: fmt.Sprintf(format, args...)})
}

func (s *Scanner) mark() Mark { return Mark{Offset: s.ptr, Line: s.line, Col: s.col} }

func (s *Scanner) peek(i int) rune {
	if s.ptr+i < len(s.buf) {
		return s.buf[s.ptr+i]
	}
	return 0
}

func (s *Scanner) prefix(n int) string {
	return string(s.buf[s.ptr:min(s.ptr+n, len(s.buf))])
}

func (s *Scanner) forward(n int) {
	for ; n > 0 && s.ptr < len(s.buf); n-- {
		ch := s.buf[s.ptr]
		s.ptr++
		if ch == '\n' || ch == '\u0085' || ch == '\u2028' || ch == '\u2029' || (ch == '\r' && s.peek(0) != '\n') {
			s.line++
			s.col = 0
		} else if ch != '\ufeff' {
			s.col++
		}
	}
}

func isBreak(ch rune) bool {
	return ch == '\r' || ch == '\n' || ch == '\u0085' || ch == '\u2028' || ch == '\u2029'
}

func isBreakZ(ch rune) bool { return ch == 0 || isBreak(ch) }

func isBlankZ(ch rune) bool { return ch == ' ' || ch == '\t' || isBreakZ(ch) }

func isWord(ch rune) bool {
	return ch >= '0' && ch <= '9' || ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch == '-' || ch == '_'
}

func isHex(ch rune) bool {
	return ch >= '0' && ch <= '9' || ch >= 'A' && ch <= 'F' || ch >= 'a' && ch <= 'f'
}

func repr(ch rune) string {
	if ch == 0 {
		return `'\x00'`
	}
	q := strconv.QuoteRune(ch)
	return "'" + q[1:len(q)-1] + "'"
}

func (s *Scanner) push(t *Token) { s.tokens = append(s.tokens, t) }

func (s *Scanner) insert(i int, t *Token) {
	s.tokens = slices.Insert(s.tokens, i, t)
}

func (s *Scanner) needMore() bool {
	if s.done {
		return false
	}
	if len(s.tokens) == 0 {
		return true
	}
	s.staleKeys()
	return s.nextPossibleKey() == s.taken
}

func (s *Scanner) nextPossibleKey() int {
	n := -1
	for _, k := range s.possible {
		if n < 0 || k.tokenNumber < n {
			n = k.tokenNumber
		}
	}
	return n
}

func (s *Scanner) staleKeys() {
	for level, k := range s.possible {
		if k.line != s.line || s.ptr-k.index > 1024 {
			if k.required {
				s.fail("could not find expected ':'")
			}
			delete(s.possible, level)
		}
	}
}

func (s *Scanner) saveKey() {
	required := s.flowLevel == 0 && s.indent == s.col
	if s.allowSimpleKey {
		s.removeKey()
		s.possible[s.flowLevel] = &simpleKey{
			tokenNumber: s.taken + len(s.tokens), required: required,
			index: s.ptr, line: s.line, col: s.col, mark: s.mark(),
		}
	}
}

func (s *Scanner) removeKey() {
	if k, ok := s.possible[s.flowLevel]; ok {
		if k.required {
			s.fail("could not find expected ':'")
		}
		delete(s.possible, s.flowLevel)
	}
}

func (s *Scanner) unwindIndent(col int) {
	if s.flowLevel != 0 {
		return
	}
	for s.indent > col {
		m := s.mark()
		s.indent = s.indents[len(s.indents)-1]
		s.indents = s.indents[:len(s.indents)-1]
		s.push(&Token{Kind: BlockEnd, Start: m, End: m})
	}
}

func (s *Scanner) addIndent(col int) bool {
	if s.indent < col {
		s.indents = append(s.indents, s.indent)
		s.indent = col
		return true
	}
	return false
}

func (s *Scanner) fetchMore() {
	s.scanToNextToken()
	s.staleKeys()
	s.unwindIndent(s.col)
	ch := s.peek(0)
	switch {
	case ch == 0:
		s.fetchStreamEnd()
	case ch == '%' && s.col == 0:
		s.fetchDirective()
	case ch == '-' && s.docIndicator("---"):
		s.fetchDocIndicator(DocumentStart)
	case ch == '.' && s.docIndicator("..."):
		s.fetchDocIndicator(DocumentEnd)
	case ch == '[':
		s.fetchFlowStart(FlowSequenceStart)
	case ch == '{':
		s.fetchFlowStart(FlowMappingStart)
	case ch == ']':
		s.fetchFlowEnd(FlowSequenceEnd)
	case ch == '}':
		s.fetchFlowEnd(FlowMappingEnd)
	case ch == ',':
		s.allowSimpleKey = true
		s.removeKey()
		s.pushSimple(FlowEntry)
	case ch == '-' && isBlankZ(s.peek(1)):
		s.fetchBlockEntry()
	case ch == '?' && (s.flowLevel != 0 || isBlankZ(s.peek(1))):
		s.fetchKey()
	case ch == ':' && (s.flowLevel != 0 || isBlankZ(s.peek(1))):
		s.fetchValue()
	case ch == '*':
		s.saveKey()
		s.allowSimpleKey = false
		s.push(s.scanAnchor(Alias))
	case ch == '&':
		s.saveKey()
		s.allowSimpleKey = false
		s.push(s.scanAnchor(Anchor))
	case ch == '!':
		s.saveKey()
		s.allowSimpleKey = false
		s.push(s.scanTag())
	case (ch == '|' || ch == '>') && s.flowLevel == 0:
		s.allowSimpleKey = true
		s.removeKey()
		s.push(s.scanBlockScalar(ch))
	case ch == '\'' || ch == '"':
		s.saveKey()
		s.allowSimpleKey = false
		s.push(s.scanFlowScalar(ch))
	case s.checkPlain():
		s.saveKey()
		s.allowSimpleKey = false
		s.push(s.scanPlain())
	default:
		s.fail("found character %s that cannot start any token", repr(ch))
	}
}

func (s *Scanner) pushSimple(k Kind) {
	start := s.mark()
	s.forward(1)
	s.push(&Token{Kind: k, Start: start, End: s.mark()})
}

func (s *Scanner) docIndicator(p string) bool {
	return s.col == 0 && s.prefix(3) == p && isBlankZ(s.peek(3))
}

func (s *Scanner) fetchStreamEnd() {
	s.unwindIndent(-1)
	s.removeKey()
	s.allowSimpleKey = false
	s.possible = map[int]*simpleKey{}
	m := s.mark()
	s.push(&Token{Kind: StreamEnd, Start: m, End: m})
	s.done = true
}

func (s *Scanner) fetchDirective() {
	s.unwindIndent(-1)
	s.removeKey()
	s.allowSimpleKey = false
	s.push(s.scanDirective())
}

func (s *Scanner) fetchDocIndicator(k Kind) {
	s.unwindIndent(-1)
	s.removeKey()
	s.allowSimpleKey = false
	start := s.mark()
	s.forward(3)
	s.push(&Token{Kind: k, Start: start, End: s.mark()})
}

func (s *Scanner) fetchFlowStart(k Kind) {
	s.saveKey()
	s.flowLevel++
	s.allowSimpleKey = true
	s.pushSimple(k)
}

func (s *Scanner) fetchFlowEnd(k Kind) {
	s.removeKey()
	s.flowLevel--
	s.allowSimpleKey = false
	s.pushSimple(k)
}

func (s *Scanner) fetchBlockEntry() {
	if s.flowLevel == 0 {
		if !s.allowSimpleKey {
			s.fail("sequence entries are not allowed here")
		}
		if s.addIndent(s.col) {
			m := s.mark()
			s.push(&Token{Kind: BlockSequenceStart, Start: m, End: m})
		}
	}
	s.allowSimpleKey = true
	s.removeKey()
	s.pushSimple(BlockEntry)
}

func (s *Scanner) fetchKey() {
	if s.flowLevel == 0 {
		if !s.allowSimpleKey {
			s.fail("mapping keys are not allowed here")
		}
		if s.addIndent(s.col) {
			m := s.mark()
			s.push(&Token{Kind: BlockMappingStart, Start: m, End: m})
		}
	}
	s.allowSimpleKey = s.flowLevel == 0
	s.removeKey()
	s.pushSimple(Key)
}

func (s *Scanner) fetchValue() {
	if k, ok := s.possible[s.flowLevel]; ok {
		delete(s.possible, s.flowLevel)
		s.insert(k.tokenNumber-s.taken, &Token{Kind: Key, Start: k.mark, End: k.mark})
		if s.flowLevel == 0 && s.addIndent(k.col) {
			s.insert(k.tokenNumber-s.taken, &Token{Kind: BlockMappingStart, Start: k.mark, End: k.mark})
		}
		s.allowSimpleKey = false
	} else {
		if s.flowLevel == 0 {
			if !s.allowSimpleKey {
				s.fail("mapping values are not allowed here")
			}
			if s.addIndent(s.col) {
				m := s.mark()
				s.push(&Token{Kind: BlockMappingStart, Start: m, End: m})
			}
		}
		s.allowSimpleKey = s.flowLevel == 0
		s.removeKey()
	}
	s.pushSimple(Value)
}

func (s *Scanner) checkPlain() bool {
	ch := s.peek(0)
	if !isBlankZ(ch) && !strings.ContainsRune("-?:,[]{}#&*!|>'\"%@`", ch) {
		return true
	}
	return !isBlankZ(s.peek(1)) && (ch == '-' || (s.flowLevel == 0 && (ch == '?' || ch == ':')))
}

func (s *Scanner) scanToNextToken() {
	if s.ptr == 0 && s.peek(0) == '\ufeff' {
		s.forward(1)
	}
	for {
		for s.peek(0) == ' ' {
			s.forward(1)
		}
		if s.peek(0) == '#' {
			for !isBreakZ(s.peek(0)) {
				s.forward(1)
			}
		}
		if s.scanLineBreak() == "" {
			return
		}
		if s.flowLevel == 0 {
			s.allowSimpleKey = true
		}
	}
}

func (s *Scanner) scanLineBreak() string {
	switch ch := s.peek(0); ch {
	case '\r', '\n', '\u0085':
		if ch == '\r' && s.peek(1) == '\n' {
			s.forward(2)
		} else {
			s.forward(1)
		}
		return "\n"
	case '\u2028', '\u2029':
		s.forward(1)
		return string(ch)
	}
	return ""
}

func (s *Scanner) scanDirective() *Token {
	start := s.mark()
	s.forward(1)
	t := &Token{Kind: Directive, Start: start, Value: s.scanDirectiveName()}
	switch t.Value {
	case "YAML":
		t.Version = s.scanYAMLDirectiveValue()
		t.End = s.mark()
	case "TAG":
		t.Handle = s.scanTagDirectiveValue()
		t.End = s.mark()
	default:
		t.End = s.mark()
		for !isBreakZ(s.peek(0)) {
			s.forward(1)
		}
	}
	s.scanIgnoredLine()
	return t
}

func (s *Scanner) scanDirectiveName() string {
	n := 0
	for isWord(s.peek(n)) {
		n++
	}
	if n == 0 {
		s.fail("expected alphabetic or numeric character, but found %s", repr(s.peek(n)))
	}
	v := s.prefix(n)
	s.forward(n)
	if ch := s.peek(0); ch != ' ' && !isBreakZ(ch) {
		s.fail("expected alphabetic or numeric character, but found %s", repr(ch))
	}
	return v
}

func (s *Scanner) scanYAMLDirectiveValue() [2]int {
	for s.peek(0) == ' ' {
		s.forward(1)
	}
	major := s.scanYAMLDirectiveNumber()
	if s.peek(0) != '.' {
		s.fail("expected a digit or '.', but found %s", repr(s.peek(0)))
	}
	s.forward(1)
	minor := s.scanYAMLDirectiveNumber()
	if ch := s.peek(0); ch != ' ' && !isBreakZ(ch) {
		s.fail("expected a digit or ' ', but found %s", repr(ch))
	}
	return [2]int{major, minor}
}

func (s *Scanner) scanYAMLDirectiveNumber() int {
	if ch := s.peek(0); ch < '0' || ch > '9' {
		s.fail("expected a digit, but found %s", repr(ch))
	}
	n := 0
	for ch := s.peek(n); ch >= '0' && ch <= '9'; ch = s.peek(n) {
		n++
	}
	v, _ := strconv.Atoi(s.prefix(n))
	s.forward(n)
	return v
}

func (s *Scanner) scanTagDirectiveValue() string {
	for s.peek(0) == ' ' {
		s.forward(1)
	}
	handle := s.scanTagHandle()
	if ch := s.peek(0); ch != ' ' {
		s.fail("expected ' ', but found %s", repr(ch))
	}
	for s.peek(0) == ' ' {
		s.forward(1)
	}
	s.scanTagURI()
	if ch := s.peek(0); ch != ' ' && !isBreakZ(ch) {
		s.fail("expected ' ', but found %s", repr(ch))
	}
	return handle
}

func (s *Scanner) scanIgnoredLine() {
	for s.peek(0) == ' ' {
		s.forward(1)
	}
	if s.peek(0) == '#' {
		for !isBreakZ(s.peek(0)) {
			s.forward(1)
		}
	}
	if ch := s.peek(0); !isBreakZ(ch) {
		s.fail("expected a comment or a line break, but found %s", repr(ch))
	}
	s.scanLineBreak()
}

func (s *Scanner) scanAnchor(k Kind) *Token {
	start := s.mark()
	s.forward(1)
	n := 0
	for isWord(s.peek(n)) {
		n++
	}
	if n == 0 {
		s.fail("expected alphabetic or numeric character, but found %s", repr(s.peek(n)))
	}
	v := s.prefix(n)
	s.forward(n)
	if ch := s.peek(0); !isBlankZ(ch) && !strings.ContainsRune("?:,]}%@`", ch) {
		s.fail("expected alphabetic or numeric character, but found %s", repr(ch))
	}
	return &Token{Kind: k, Start: start, End: s.mark(), Value: v}
}

func (s *Scanner) scanTag() *Token {
	start := s.mark()
	t := &Token{Kind: Tag, Start: start}
	switch ch := s.peek(1); {
	case ch == '<':
		s.forward(2)
		t.Value = s.scanTagURI()
		if s.peek(0) != '>' {
			s.fail("expected '>', but found %s", repr(s.peek(0)))
		}
		s.forward(1)
	case isBlankZ(ch):
		t.Handle, t.Value = "", "!"
		s.forward(1)
	default:
		n, useHandle := 1, false
		for ch != ' ' && !isBreakZ(ch) {
			if ch == '!' {
				useHandle = true
				break
			}
			n++
			ch = s.peek(n)
		}
		if useHandle {
			t.Handle = s.scanTagHandle()
		} else {
			t.Handle = "!"
			s.forward(1)
		}
		t.Value = s.scanTagURI()
	}
	if ch := s.peek(0); ch != ' ' && !isBreakZ(ch) {
		s.fail("expected ' ', but found %s", repr(ch))
	}
	t.End = s.mark()
	return t
}

func (s *Scanner) scanTagHandle() string {
	if ch := s.peek(0); ch != '!' {
		s.fail("expected '!', but found %s", repr(ch))
	}
	n := 1
	if ch := s.peek(n); ch != ' ' {
		for isWord(ch) {
			n++
			ch = s.peek(n)
		}
		if ch != '!' {
			s.forward(n)
			s.fail("expected '!', but found %s", repr(ch))
		}
		n++
	}
	v := s.prefix(n)
	s.forward(n)
	return v
}

func (s *Scanner) scanTagURI() string {
	var b strings.Builder
	n := 0
	for ch := s.peek(n); isWord(ch) || strings.ContainsRune(";/?:@&=+$,.!~*'()[]%", ch); ch = s.peek(n) {
		if ch != '%' {
			n++
			continue
		}
		b.WriteString(s.prefix(n))
		s.forward(n)
		n = 0
		b.WriteString(s.scanURIEscapes())
	}
	if n > 0 {
		b.WriteString(s.prefix(n))
		s.forward(n)
	}
	if b.Len() == 0 {
		s.fail("expected URI, but found %s", repr(s.peek(0)))
	}
	return b.String()
}

func (s *Scanner) scanURIEscapes() string {
	var bs []byte
	for s.peek(0) == '%' {
		s.forward(1)
		for k := range 2 {
			if !isHex(s.peek(k)) {
				s.fail("expected URI escape sequence of 2 hexadecimal numbers, but found %s", repr(s.peek(k)))
			}
		}
		v, _ := strconv.ParseUint(s.prefix(2), 16, 8)
		bs = append(bs, byte(v))
		s.forward(2)
	}
	if !utf8.Valid(bs) {
		s.fail("invalid UTF-8 in URI escape")
	}
	return string(bs)
}

func (s *Scanner) scanBlockScalar(style rune) *Token {
	folded := style == '>'
	var b strings.Builder
	start := s.mark()
	s.forward(1)
	chomping, increment := s.scanBlockScalarIndicators()
	s.scanIgnoredLine()
	minIndent := max(s.indent+1, 1)
	var (
		breaks []string
		indent int
		end    Mark
	)
	if increment == 0 {
		var maxIndent int
		breaks, maxIndent, end = s.scanBlockScalarIndentation()
		indent = max(minIndent, maxIndent)
	} else {
		indent = minIndent + increment - 1
		breaks, end = s.scanBlockScalarBreaks(indent)
	}
	lineBreak := ""
	for s.col == indent && s.peek(0) != 0 {
		b.WriteString(strings.Join(breaks, ""))
		leadingNonSpace := s.peek(0) != ' ' && s.peek(0) != '\t'
		n := 0
		for !isBreakZ(s.peek(n)) {
			n++
		}
		b.WriteString(s.prefix(n))
		s.forward(n)
		lineBreak = s.scanLineBreak()
		breaks, end = s.scanBlockScalarBreaks(indent)
		if s.col != indent || s.peek(0) == 0 {
			break
		}
		if folded && lineBreak == "\n" && leadingNonSpace && s.peek(0) != ' ' && s.peek(0) != '\t' {
			if len(breaks) == 0 {
				b.WriteByte(' ')
			}
		} else {
			b.WriteString(lineBreak)
		}
	}
	if chomping != '-' {
		b.WriteString(lineBreak)
	}
	if chomping == '+' {
		b.WriteString(strings.Join(breaks, ""))
	}
	return &Token{Kind: Scalar, Start: start, End: end, Value: b.String(), Style: style, Indent: indent}
}

func (s *Scanner) scanBlockScalarIndicators() (rune, int) {
	var chomping rune
	increment := 0
	digit := func() {
		if ch := s.peek(0); ch >= '0' && ch <= '9' {
			if ch == '0' {
				s.fail("expected indentation indicator in the range 1-9, but found 0")
			}
			increment = int(ch - '0')
			s.forward(1)
		}
	}
	if ch := s.peek(0); ch == '+' || ch == '-' {
		chomping = ch
		s.forward(1)
		digit()
	} else if ch >= '0' && ch <= '9' {
		digit()
		if ch := s.peek(0); ch == '+' || ch == '-' {
			chomping = ch
			s.forward(1)
		}
	}
	if ch := s.peek(0); ch != ' ' && !isBreakZ(ch) {
		s.fail("expected chomping or indentation indicators, but found %s", repr(ch))
	}
	return chomping, increment
}

func (s *Scanner) scanBlockScalarIndentation() ([]string, int, Mark) {
	var breaks []string
	maxIndent := 0
	end := s.mark()
	for ch := s.peek(0); ch == ' ' || isBreak(ch); ch = s.peek(0) {
		if ch != ' ' {
			breaks = append(breaks, s.scanLineBreak())
			end = s.mark()
			continue
		}
		s.forward(1)
		maxIndent = max(maxIndent, s.col)
	}
	return breaks, maxIndent, end
}

func (s *Scanner) scanBlockScalarBreaks(indent int) ([]string, Mark) {
	var breaks []string
	end := s.mark()
	for s.col < indent && s.peek(0) == ' ' {
		s.forward(1)
	}
	for isBreak(s.peek(0)) {
		breaks = append(breaks, s.scanLineBreak())
		end = s.mark()
		for s.col < indent && s.peek(0) == ' ' {
			s.forward(1)
		}
	}
	return breaks, end
}

var escapeReplacements = map[rune]rune{
	'0': 0, 'a': '\a', 'b': '\b', 't': '\t', '\t': '\t', 'n': '\n', 'v': '\v', 'f': '\f',
	'r': '\r', 'e': '\x1b', ' ': ' ', '"': '"', '\\': '\\', '/': '/',
	'N': '\u0085', '_': '\u00a0', 'L': '\u2028', 'P': '\u2029',
}

var escapeCodes = map[rune]int{'x': 2, 'u': 4, 'U': 8}

func (s *Scanner) scanFlowScalar(style rune) *Token {
	double := style == '"'
	var b strings.Builder
	start := s.mark()
	quote := s.peek(0)
	s.forward(1)
	s.scanFlowScalarNonSpaces(double, &b)
	for s.peek(0) != quote {
		s.scanFlowScalarSpaces(&b)
		s.scanFlowScalarNonSpaces(double, &b)
	}
	s.forward(1)
	return &Token{Kind: Scalar, Start: start, End: s.mark(), Value: b.String(), Style: style}
}

func (s *Scanner) scanFlowScalarNonSpaces(double bool, b *strings.Builder) {
	for {
		n := 0
		for ch := s.peek(n); !isBlankZ(ch) && ch != '\'' && ch != '"' && ch != '\\'; ch = s.peek(n) {
			n++
		}
		if n > 0 {
			b.WriteString(s.prefix(n))
			s.forward(n)
		}
		ch := s.peek(0)
		switch {
		case !double && ch == '\'' && s.peek(1) == '\'':
			b.WriteByte('\'')
			s.forward(2)
		case double && ch == '\'' || !double && (ch == '"' || ch == '\\'):
			b.WriteRune(ch)
			s.forward(1)
		case double && ch == '\\':
			s.forward(1)
			ch = s.peek(0)
			if r, ok := escapeReplacements[ch]; ok {
				b.WriteRune(r)
				s.forward(1)
			} else if n, ok := escapeCodes[ch]; ok {
				s.forward(1)
				for k := range n {
					if !isHex(s.peek(k)) {
						s.fail("expected escape sequence of %d hexadecimal numbers, but found %s", n, repr(s.peek(k)))
					}
				}
				code, _ := strconv.ParseUint(s.prefix(n), 16, 32)
				b.WriteRune(rune(code))
				s.forward(n)
			} else if isBreak(ch) {
				s.scanLineBreak()
				b.WriteString(strings.Join(s.scanFlowScalarBreaks(), ""))
			} else {
				s.fail("found unknown escape character %s", repr(ch))
			}
		default:
			return
		}
	}
}

func (s *Scanner) scanFlowScalarSpaces(b *strings.Builder) {
	n := 0
	for s.peek(n) == ' ' || s.peek(n) == '\t' {
		n++
	}
	ws := s.prefix(n)
	s.forward(n)
	switch ch := s.peek(0); {
	case ch == 0:
		s.fail("found unexpected end of stream")
	case isBreak(ch):
		lb := s.scanLineBreak()
		breaks := s.scanFlowScalarBreaks()
		if lb != "\n" {
			b.WriteString(lb)
		} else if len(breaks) == 0 {
			b.WriteByte(' ')
		}
		b.WriteString(strings.Join(breaks, ""))
	default:
		b.WriteString(ws)
	}
}

func (s *Scanner) scanFlowScalarBreaks() []string {
	var breaks []string
	for {
		if p := s.prefix(3); (p == "---" || p == "...") && isBlankZ(s.peek(3)) {
			s.fail("found unexpected document separator")
		}
		for s.peek(0) == ' ' || s.peek(0) == '\t' {
			s.forward(1)
		}
		if !isBreak(s.peek(0)) {
			return breaks
		}
		breaks = append(breaks, s.scanLineBreak())
	}
}

func (s *Scanner) scanPlain() *Token {
	var b strings.Builder
	start := s.mark()
	end := start
	indent := s.indent + 1
	var spaces []string
	for s.peek(0) != '#' {
		n := 0
		for {
			ch := s.peek(n)
			if isBlankZ(ch) ||
				ch == ':' && (isBlankZ(s.peek(n+1)) || s.flowLevel != 0 && strings.ContainsRune(",[]{}", s.peek(n+1))) ||
				s.flowLevel != 0 && strings.ContainsRune(",?[]{}", ch) {
				break
			}
			n++
		}
		if n == 0 {
			break
		}
		s.allowSimpleKey = false
		b.WriteString(strings.Join(spaces, ""))
		b.WriteString(s.prefix(n))
		s.forward(n)
		end = s.mark()
		spaces = s.scanPlainSpaces()
		if len(spaces) == 0 || s.peek(0) == '#' || s.flowLevel == 0 && s.col < indent {
			break
		}
	}
	return &Token{Kind: Scalar, Start: start, End: end, Value: b.String(), Plain: true}
}

func (s *Scanner) docSeparator() bool {
	p := s.prefix(3)
	return (p == "---" || p == "...") && isBlankZ(s.peek(3))
}

func (s *Scanner) scanPlainSpaces() []string {
	n := 0
	for s.peek(n) == ' ' {
		n++
	}
	ws := s.prefix(n)
	s.forward(n)
	if !isBreak(s.peek(0)) {
		if ws != "" {
			return []string{ws}
		}
		return nil
	}
	lb := s.scanLineBreak()
	s.allowSimpleKey = true
	if s.docSeparator() {
		return nil
	}
	var breaks []string
	for ch := s.peek(0); ch == ' ' || isBreak(ch); ch = s.peek(0) {
		if ch == ' ' {
			s.forward(1)
			continue
		}
		breaks = append(breaks, s.scanLineBreak())
		if s.docSeparator() {
			return nil
		}
	}
	var chunks []string
	if lb != "\n" {
		chunks = append(chunks, lb)
	} else if len(breaks) == 0 {
		chunks = append(chunks, " ")
	}
	return append(chunks, breaks...)
}

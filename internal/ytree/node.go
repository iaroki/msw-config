// Package ytree is an ordered YAML tree with source positions. Specs are parsed
// into it, merged on it with provenance, and decoded from it into typed structs.
package ytree

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type Kind int

const (
	NullKind Kind = iota
	ScalarKind
	MapKind
	SeqKind
)

type ScalarType int

const (
	StringType ScalarType = iota
	IntType
	FloatType
	BoolType
	NullType
)

type Pos struct {
	File string
	Line int
	Col  int
}

func (p Pos) String() string {
	if p.File == "" {
		return ""
	}
	if p.Line == 0 {
		return p.File
	}
	return fmt.Sprintf("%s:%d", p.File, p.Line)
}

func (p Pos) IsZero() bool { return p.File == "" && p.Line == 0 }

type Entry struct {
	Key    string
	KeyPos Pos
	Value  *Node
}

type Node struct {
	Kind Kind
	Type ScalarType
	// Value is the scalar text: the string itself, decimal ints, "true"/"false".
	Value string
	// Quoted marks a scalar that was quoted in its source.
	Quoted bool
	// Flow marks a map or sequence written in flow style.
	Flow bool
	// Octal marks a plain scalar such as 0644 that YAML 1.1 would read as octal.
	Octal   bool
	Entries []*Entry
	Items   []*Node
	Pos     Pos
	// Sensitive marks a value that came from SOPS ciphertext or interpolated a secret.
	Sensitive bool
	// HeadComment lines are emitted above the node's key or item, LineComment after it.
	HeadComment []string
	LineComment string
}

func NewMap() *Node            { return &Node{Kind: MapKind} }
func NewSeq() *Node            { return &Node{Kind: SeqKind} }
func NewNull() *Node           { return &Node{Kind: NullKind, Type: NullType} }
func NewString(s string) *Node { return &Node{Kind: ScalarKind, Type: StringType, Value: s} }
func NewInt(i int64) *Node {
	return &Node{Kind: ScalarKind, Type: IntType, Value: strconv.FormatInt(i, 10)}
}
func NewBool(b bool) *Node {
	return &Node{Kind: ScalarKind, Type: BoolType, Value: strconv.FormatBool(b)}
}
func NewFloat(f float64) *Node {
	return &Node{Kind: ScalarKind, Type: FloatType, Value: strconv.FormatFloat(f, 'g', -1, 64)}
}
func NewStrings(ss ...string) *Node {
	n := NewSeq()
	for _, s := range ss {
		n.Items = append(n.Items, NewString(s))
	}
	return n
}

func (n *Node) IsNull() bool { return n == nil || n.Kind == NullKind }
func (n *Node) IsMap() bool  { return n != nil && n.Kind == MapKind }
func (n *Node) IsSeq() bool  { return n != nil && n.Kind == SeqKind }
func (n *Node) IsScalar() bool {
	return n != nil && n.Kind == ScalarKind
}
func (n *Node) IsString() bool { return n.IsScalar() && n.Type == StringType }

func (n *Node) Get(key string) *Node {
	if n == nil || n.Kind != MapKind {
		return nil
	}
	for _, e := range n.Entries {
		if e.Key == key {
			return e.Value
		}
	}
	return nil
}

func (n *Node) Entry(key string) *Entry {
	if n == nil || n.Kind != MapKind {
		return nil
	}
	for _, e := range n.Entries {
		if e.Key == key {
			return e
		}
	}
	return nil
}

// Lookup walks a path of map keys and sequence indexes, as produced by Walk.
func (n *Node) Lookup(path ...string) *Node {
	cur := n
	for _, p := range path {
		if cur.IsSeq() {
			i, err := strconv.Atoi(p)
			if err != nil || i < 0 || i >= len(cur.Items) {
				return nil
			}
			cur = cur.Items[i]
			continue
		}
		cur = cur.Get(p)
		if cur == nil {
			return nil
		}
	}
	return cur
}

// Set replaces or appends a map entry.
func (n *Node) Set(key string, v *Node) {
	for _, e := range n.Entries {
		if e.Key == key {
			e.Value = v
			return
		}
	}
	n.Entries = append(n.Entries, &Entry{Key: key, KeyPos: v.Pos, Value: v})
}

func (n *Node) Delete(key string) {
	for i, e := range n.Entries {
		if e.Key == key {
			n.Entries = append(n.Entries[:i], n.Entries[i+1:]...)
			return
		}
	}
}

func (n *Node) Keys() []string {
	out := make([]string, 0, len(n.Entries))
	for _, e := range n.Entries {
		out = append(out, e.Key)
	}
	return out
}

// SortKeys sorts map entries recursively.
func (n *Node) SortKeys() {
	if n == nil {
		return
	}
	switch n.Kind {
	case MapKind:
		sort.SliceStable(n.Entries, func(i, j int) bool { return n.Entries[i].Key < n.Entries[j].Key })
		for _, e := range n.Entries {
			e.Value.SortKeys()
		}
	case SeqKind:
		for _, it := range n.Items {
			it.SortKeys()
		}
	}
}

func (n *Node) Clone() *Node {
	if n == nil {
		return nil
	}
	c := *n
	c.HeadComment = append([]string(nil), n.HeadComment...)
	if n.Entries != nil {
		c.Entries = make([]*Entry, len(n.Entries))
		for i, e := range n.Entries {
			c.Entries[i] = &Entry{Key: e.Key, KeyPos: e.KeyPos, Value: e.Value.Clone()}
		}
	}
	if n.Items != nil {
		c.Items = make([]*Node, len(n.Items))
		for i, it := range n.Items {
			c.Items[i] = it.Clone()
		}
	}
	return &c
}

// Walk calls fn for every node with its key path; fn returns false to skip children.
func (n *Node) Walk(fn func(path []string, n *Node) bool) {
	n.walk(nil, fn)
}

func (n *Node) walk(path []string, fn func([]string, *Node) bool) {
	if n == nil || !fn(path, n) {
		return
	}
	switch n.Kind {
	case MapKind:
		for _, e := range n.Entries {
			e.Value.walk(append(append([]string(nil), path...), e.Key), fn)
		}
	case SeqKind:
		for i, it := range n.Items {
			it.walk(append(append([]string(nil), path...), strconv.Itoa(i)), fn)
		}
	}
}

// AnySensitive reports whether n or any descendant is sensitive.
func (n *Node) AnySensitive() bool {
	found := false
	n.Walk(func(_ []string, c *Node) bool {
		if c.Sensitive {
			found = true
		}
		return !found
	})
	return found
}

// Plain converts the tree to plain Go values: map[string]any, []any, string, int64, float64, bool, nil.
func (n *Node) Plain() any {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case MapKind:
		m := make(map[string]any, len(n.Entries))
		for _, e := range n.Entries {
			m[e.Key] = e.Value.Plain()
		}
		return m
	case SeqKind:
		s := make([]any, 0, len(n.Items))
		for _, it := range n.Items {
			s = append(s, it.Plain())
		}
		return s
	case ScalarKind:
		switch n.Type {
		case IntType:
			i, err := strconv.ParseInt(n.Value, 10, 64)
			if err == nil {
				return i
			}
			return n.Value
		case FloatType:
			f, _ := strconv.ParseFloat(n.Value, 64)
			return f
		case BoolType:
			return n.Value == "true"
		case NullType:
			return nil
		}
		return n.Value
	}
	return nil
}

func (n *Node) KindName() string {
	if n == nil {
		return "null"
	}
	switch n.Kind {
	case MapKind:
		return "map"
	case SeqKind:
		return "list"
	case NullKind:
		return "null"
	}
	switch n.Type {
	case IntType:
		return "int"
	case FloatType:
		return "float"
	case BoolType:
		return "bool"
	case NullType:
		return "null"
	}
	return "string"
}

// Error is a decode or validation error tied to a position.
type Error struct {
	Pos Pos
	Msg string
}

func (e *Error) Error() string {
	if p := e.Pos.String(); p != "" {
		return p + ": " + e.Msg
	}
	return e.Msg
}

func Errorf(pos Pos, format string, args ...any) error {
	return &Error{Pos: pos, Msg: fmt.Sprintf(format, args...)}
}

// JoinPath renders a key path for messages.
func JoinPath(path []string) string { return strings.Join(path, ".") }
